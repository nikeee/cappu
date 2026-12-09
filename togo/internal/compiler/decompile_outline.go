package compiler

import (
	"errors"
	"fmt"
	"strings"
)

// Smaller views of a class than its whole source (#69): the outline - every
// declaration, no body - and single methods. Both are read by the decompiler
// as it stands; nothing here reconstructs anything on its own.

// outlineBody stands in an outline for a body that was left out.
const outlineBody = "/* left out */"

// DecompileOutline renders the declarations of a class file - the class, its
// fields, the signatures of its methods and the classes it declares - with
// every body left out. Like DecompileWith the text is unformatted.
func DecompileOutline(b []byte, siblings Siblings) (string, error) {
	classFile, err := ReadClassFile(b)
	if err != nil {
		return "", err
	}
	classFile.Siblings = siblings
	if classFile.Flags&accModule != 0 {
		return decompileModule(classFile) // a module declaration has no bodies
	}
	classFile.outline = true
	return DecompileClass(classFile)
}

// memberSelector is what names the methods of a class to show: `name` is
// every method of that name, `name(int, String)` the one taking those
// parameters and `name(ILjava/lang/String;)V` the one of that descriptor.
type memberSelector struct {
	text, name  string
	descriptor  string   // set for the descriptor form
	parameters  []string // set for the parameter form
	anyOverload bool
}

func parseMemberSelector(text string) (memberSelector, error) {
	selector := memberSelector{text: text, name: strings.TrimSpace(text), anyOverload: true}
	open := strings.Index(text, "(")
	if open >= 0 {
		end := strings.LastIndex(text, ")")
		if end < open {
			return selector, fmt.Errorf("member %q: a parameter list that does not close", text)
		}
		selector.name, selector.anyOverload = strings.TrimSpace(text[:open]), false
		inside, after := text[open+1:end], strings.TrimSpace(text[end+1:])
		// A head copied from the source ends in what it throws, which selects
		// nothing; anything else after the list is a descriptor's return type.
		if strings.HasPrefix(after, "throws ") {
			after = ""
		}
		if after != "" {
			selector.descriptor = "(" + inside + ")" + after
		} else if strings.TrimSpace(inside) != "" {
			// Type arguments are not in a descriptor, and a varargs parameter
			// is an array there.
			var erased strings.Builder
			depth := 0
			for _, r := range inside {
				switch {
				case r == '<':
					depth++
				case r == '>':
					depth--
				case depth == 0:
					erased.WriteRune(r)
				}
			}
			for one := range strings.SplitSeq(erased.String(), ",") {
				// `String [] args`, as a head copied from the source has it:
				// the type with its brackets, and not the name after it.
				typ := ""
				for i, word := range strings.Fields(strings.ReplaceAll(one, "...", "[]")) {
					if i > 0 && !strings.HasPrefix(word, "[") {
						break
					}
					typ += word
				}
				selector.parameters = append(selector.parameters, strings.ReplaceAll(typ, "$", "."))
			}
		}
	}
	if selector.name == "" {
		return selector, fmt.Errorf("member %q: no method name", text)
	}
	return selector, nil
}

// names reports a method the selector's name stands for: its own name, or -
// for a constructor - `<init>` or the name of the class.
func (s memberSelector) names(method Member, classFile *ClassFile) bool {
	if method.Name == s.name {
		return true
	}
	simple := simpleClassName(classFile.ThisClass)
	return method.Name == "<init>" && (s.name == simple || s.name == simple[strings.LastIndex(simple, "$")+1:])
}

// takes reports a method of the overload the selector asks for. A parameter
// type may be written in full or by the name source uses for it: `String`
// and `Map.Entry` stand for `java.lang.String` and `java.util.Map$Entry`.
// The types are the erased ones a descriptor holds. A constructor is also
// found by the parameters source declares: without the name and ordinal of
// an enum's, and without the enclosing instance of an inner class's.
func (s memberSelector) takes(method Member, classFile *ClassFile) bool {
	if s.anyOverload {
		return true
	}
	if s.descriptor != "" {
		return method.Descriptor == s.descriptor
	}
	parameters, _ := methodDescriptorTypes(method.Descriptor)
	matches := func(parameters []string) bool {
		if len(parameters) != len(s.parameters) {
			return false
		}
		for i, want := range s.parameters {
			got := strings.ReplaceAll(parameters[i], "$", ".")
			if got != want && !strings.HasSuffix(got, "."+want) {
				return false
			}
		}
		return true
	}
	if matches(parameters) {
		return true
	}
	if method.Name != "<init>" {
		return false
	}
	if isEnumDeclaration(classFile) {
		return len(parameters) >= 2 && matches(parameters[2:])
	}
	access, nested := InnerClassFlags(classFile)[classFile.ThisClass]
	return nested && access&accStatic == 0 && len(parameters) >= 1 && matches(parameters[1:])
}

// selectMethods are the methods of a class the selector names, in the order
// the class file holds them.
func selectMethods(classFile *ClassFile, member string) ([]Member, error) {
	selector, err := parseMemberSelector(member)
	if err != nil {
		return nil, err
	}
	var selected []Member
	var overloads []string
	for _, method := range classFile.Methods {
		if !selector.names(method, classFile) {
			continue
		}
		parameters, _ := methodDescriptorTypes(method.Descriptor)
		overloads = append(overloads, method.Name+"("+strings.Join(parameters, ", ")+")")
		if selector.takes(method, classFile) {
			selected = append(selected, method)
		}
	}
	// A name alone means the methods source declares under it: the bridge
	// javac added to one of them is not another overload. A name only javac's
	// own methods carry (`lambda$run$0`) still finds those.
	if selector.anyOverload {
		var declared []Member
		for _, method := range selected {
			if method.Flags&(accSynthetic|accBridge) == 0 {
				declared = append(declared, method)
			}
		}
		if len(declared) > 0 {
			selected = declared
		}
	}
	class := internalToJava(classFile.ThisClass)
	switch {
	case len(overloads) == 0:
		return nil, fmt.Errorf("no method %s in %s", selector.name, class)
	case len(selected) == 0:
		return nil, fmt.Errorf("no %s in %s; it has %s", selector.text, class, strings.Join(overloads, ", "))
	}
	return selected, nil
}

// DecompileMember renders the methods of a class that member names
// (`name`, `name(int, String)`, `name(ILjava/lang/String;)V`; a constructor
// is `<init>` or the name of the class) inside the declaration of the class,
// which is otherwise left empty. The text is unformatted.
func DecompileMember(b []byte, siblings Siblings, member string) (string, error) {
	classFile, err := ReadClassFile(b)
	if err != nil {
		return "", err
	}
	if classFile.Flags&accModule != 0 {
		return "", errors.New("a module descriptor declares no methods")
	}
	classFile.Siblings = siblings
	methods, err := selectMethods(classFile, member)
	if err != nil {
		return "", err
	}
	classFile.written, classFile.around = &[]*ClassFile{classFile}, nil
	var lines []string
	if slash := strings.LastIndex(classFile.ThisClass, "/"); slash > 0 {
		lines = append(lines, "package "+internalToJava(classFile.ThisClass[:slash])+";", "")
	}
	notes := annotationsOf(classFile.Attributes, classFile)
	head := classHead(classFile, recordComponents(classFile), notes)
	lines = append(append(lines, notes.front()...), head)
	if isEnumDeclaration(classFile) {
		lines = append(lines, ";") // where the constants are; a member needs it before it
	}
	for _, method := range methods {
		body, _, err := methodSource(method, classFile, nil)
		if err != nil {
			return "", err
		}
		lines = append(append(lines, ""), body...)
	}
	return withSimpleNames(strings.Join(append(lines, "}"), "\n")+"\n", classFile), nil
}

// DisassembleMember is DecompileMember for the listing: the methods member
// names in `javap -c -p` layout, inside the declaration of the class.
func DisassembleMember(b []byte, member string) (string, error) {
	classFile, err := ReadClassFile(b)
	if err != nil {
		return "", err
	}
	if classFile.Flags&accModule != 0 {
		return "", errors.New("a module descriptor declares no methods")
	}
	methods, err := selectMethods(classFile, member)
	if err != nil {
		return "", err
	}
	var lines []string
	if source := SourceFileName(classFile); source != "" {
		lines = append(lines, `Compiled from "`+source+`"`)
	}
	lines = append(lines, classDeclaration(classFile))
	for i, method := range methods {
		if i > 0 {
			lines = append(lines, "")
		}
		block, err := memberBlock(classFile, method)
		if err != nil {
			return "", err
		}
		lines = append(lines, block...)
	}
	return strings.Join(append(lines, "}"), "\n") + "\n", nil
}
