package compiler

import (
	"errors"
	"strings"
)

// A module-info.class read back as the `module` declaration it was compiled
// from (#68). It carries no members: everything is in its Module attribute
// (JVMS 4.7.25).

const (
	accOpen        = 0x0020 // module_flags
	accTransitive  = 0x0020 // requires_flags
	accStaticPhase = 0x0040 // requires_flags
	accMandated    = 0x8000
)

type moduleRequire struct {
	Name  string
	Flags uint16
}

// modulePackage is one `exports` or `opens`.
type modulePackage struct {
	Package string
	Flags   uint16
	To      []string
}

type moduleProvide struct {
	Service string
	With    []string
}

type moduleDescriptor struct {
	Name, Version string
	Flags         uint16
	Requires      []moduleRequire
	Exports       []modulePackage
	Opens         []modulePackage
	Uses          []string
	Provides      []moduleProvide
}

// poolNamed is the name behind a CONSTANT_Module or CONSTANT_Package index.
func poolNamed(pool []*Constant, index uint16) string {
	if entry := PoolAt(pool, index); entry != nil && (entry.Tag == TagModule || entry.Tag == TagPackage) {
		return PoolUtf8(pool, entry.Index)
	}
	return ""
}

func readModule(classFile *ClassFile) (*moduleDescriptor, error) {
	attribute, ok := FindAttribute(classFile.Attributes, "Module")
	if !ok {
		return nil, errors.New("a module descriptor without a Module attribute")
	}
	c := &cursor{b: attribute.Bytes}
	// A truncated attribute stops the reading at the first value that is not
	// there; what is reported is that, once.
	var failed error
	u2 := func() uint16 {
		value, err := c.u2()
		if err != nil && failed == nil {
			failed = errors.New("a truncated Module attribute")
		}
		return value
	}
	// list reads a count and that many entries, stopping where the bytes end.
	list := func(read func()) {
		for count := int(u2()); count > 0 && failed == nil; count-- {
			read()
		}
	}
	pool := classFile.Pool
	module := &moduleDescriptor{Name: poolNamed(pool, u2()), Flags: u2(), Version: PoolUtf8(pool, u2())}
	list(func() {
		module.Requires = append(module.Requires, moduleRequire{Name: poolNamed(pool, u2()), Flags: u2()})
		u2() // the version it was compiled against
	})
	packages := func(into *[]modulePackage) {
		list(func() {
			one := modulePackage{Package: internalToJava(poolNamed(pool, u2())), Flags: u2()}
			list(func() { one.To = append(one.To, poolNamed(pool, u2())) })
			*into = append(*into, one)
		})
	}
	packages(&module.Exports)
	packages(&module.Opens)
	list(func() { module.Uses = append(module.Uses, PoolClassName(pool, u2())) })
	list(func() {
		one := moduleProvide{Service: PoolClassName(pool, u2())}
		list(func() { one.With = append(one.With, PoolClassName(pool, u2())) })
		module.Provides = append(module.Provides, one)
	})
	if failed != nil {
		return nil, failed
	}
	if module.Name == "" {
		return nil, errors.New("a module descriptor without a name")
	}
	return module, nil
}

func (m *moduleDescriptor) head() string {
	if m.Flags&accOpen != 0 {
		return "open module " + m.Name
	}
	return "module " + m.Name
}

// decompileModule writes the declaration as source does. What javac added on
// its own - the `requires java.base` every module has - is left out.
func decompileModule(classFile *ClassFile) (string, error) {
	module, err := readModule(classFile)
	if err != nil {
		return "", err
	}
	// Source names a nested class through the class around it; which `$` of a
	// name is such a step is in the InnerClasses attribute.
	inner := InnerClassFlags(classFile)
	var typeText func(name string) string
	typeText = func(name string) string {
		if at := strings.LastIndex(name, "$"); at > 0 {
			if _, nested := inner[name]; nested {
				return typeText(name[:at]) + "." + name[at+1:]
			}
		}
		return internalToJava(name)
	}
	generated := func(flags uint16) bool { return flags&(accSynthetic|accMandated) != 0 }
	lines := append(annotationsOf(classFile.Attributes, classFile).front(), module.head()+" {")
	for _, one := range module.Requires {
		if generated(one.Flags) {
			continue
		}
		text := "requires "
		if one.Flags&accTransitive != 0 {
			text += "transitive "
		}
		if one.Flags&accStaticPhase != 0 {
			text += "static "
		}
		lines = append(lines, "  "+text+one.Name+";")
	}
	packages := func(keyword string, all []modulePackage) {
		for _, one := range all {
			if generated(one.Flags) {
				continue
			}
			text := keyword + " " + one.Package
			if len(one.To) > 0 {
				text += " to " + strings.Join(one.To, ", ")
			}
			lines = append(lines, "  "+text+";")
		}
	}
	packages("exports", module.Exports)
	packages("opens", module.Opens)
	for _, one := range module.Uses {
		lines = append(lines, "  uses "+typeText(one)+";")
	}
	for _, one := range module.Provides {
		with := make([]string, len(one.With))
		for i, name := range one.With {
			with[i] = typeText(name)
		}
		lines = append(lines, "  provides "+typeText(one.Service)+" with "+strings.Join(with, ", ")+";")
	}
	return strings.Join(append(lines, "}"), "\n") + "\n", nil
}

// renderModule is the declaration in `javap` layout, which lists every
// directive the attribute holds and breaks a list after its keyword.
func renderModule(classFile *ClassFile) (string, error) {
	module, err := readModule(classFile)
	if err != nil {
		return "", err
	}
	var lines []string
	if source := SourceFileName(classFile); source != "" {
		lines = append(lines, `Compiled from "`+source+`"`)
	}
	head := module.head()
	if module.Version != "" {
		head += "@" + module.Version
	}
	lines = append(lines, head+" {")
	// listed writes `<text> <keyword>` and the names below it, one a line.
	listed := func(text, keyword string, names []string) {
		if len(names) == 0 {
			lines = append(lines, "  "+text+";")
			return
		}
		lines = append(lines, "  "+text+" "+keyword)
		for i, name := range names {
			end := ","
			if i == len(names)-1 {
				end = ";"
			}
			lines = append(lines, "    "+name+end)
		}
	}
	for _, one := range module.Requires {
		text := "requires"
		if one.Flags&accStaticPhase != 0 {
			text += " static"
		}
		if one.Flags&accTransitive != 0 {
			text += " transitive"
		}
		lines = append(lines, "  "+text+" "+one.Name+";")
	}
	for _, one := range module.Exports {
		listed("exports "+one.Package, "to", one.To)
	}
	for _, one := range module.Opens {
		listed("opens "+one.Package, "to", one.To)
	}
	for _, one := range module.Uses {
		lines = append(lines, "  uses "+internalToJava(one)+";")
	}
	for _, one := range module.Provides {
		with := make([]string, len(one.With))
		for i, name := range one.With {
			with[i] = internalToJava(name)
		}
		// javap writes two spaces after `provides`.
		listed("provides  "+internalToJava(one.Service), "with", with)
	}
	return strings.Join(append(lines, "}"), "\n") + "\n", nil
}
