package cli

// `cappu decompile <file>.jar` and `--out <dir>` (#68). The jar itself is read
// by compiler.OpenJar, which the MCP `decompile` tool reads jars through too.
// A jar is untrusted input: an entry that cannot be read is reported and the
// rest still written, and a file under --out is placed by the name a class
// carries, checked, never by the path of an entry.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nikeee/cappu/internal/compiler"
)

// IsJarPath reports an argument `cappu decompile` reads as a jar.
func IsJarPath(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".jar")
}

// decompileInput is one file of the command line; a jar comes with the names
// that select classes of it.
type decompileInput struct {
	path      string
	jar       bool
	selectors []string
}

// decompileInputs reads the arguments: a jar, then the names that select
// from it (`com.acme.Foo`, `com.acme.*`) up to the next file - which is what
// ends in `.class` or `.jar`. Before any jar every argument is a file. A
// class may be called `Jar`: after a jar, `com.acme.Jar` is a name unless
// there is such a file or it is written as a path.
func decompileInputs(args []string) []decompileInput {
	var inputs []decompileInput
	for _, arg := range args {
		last := len(inputs) - 1
		afterJar := last >= 0 && inputs[last].jar
		isJar := IsJarPath(arg)
		if isJar && afterJar && !strings.ContainsAny(arg, `/\`) {
			_, err := os.Stat(arg)
			isJar = err == nil
		}
		switch {
		case isJar:
			inputs = append(inputs, decompileInput{path: arg, jar: true})
		case afterJar && !strings.HasSuffix(arg, ".class"):
			inputs[last].selectors = append(inputs[last].selectors, arg)
		default:
			inputs = append(inputs, decompileInput{path: arg})
		}
	}
	return inputs
}

// decompileOutput is where the text of a class goes: stdout, or a file under
// dir named for the class.
type decompileOutput struct {
	dir, extension string
	// written are the files of this run, by their path in lower case: a file
	// system that folds case keeps `a.java` and `A.java` in one file.
	written map[string][]string
}

func newDecompileOutput(options DecompileOptions) *decompileOutput {
	extension := ".java"
	if options.Disasm {
		extension = ".javap"
	}
	return &decompileOutput{dir: options.Out, extension: extension, written: map[string][]string{}}
}

// classFilePath is the path under dir for a class of that binary name
// (internal form). The name comes out of a class file, so it is only taken
// when every part of it is one a class name can have (JVMS 4.2.1) and a plain
// file name: nothing that walks up, is absolute, or means something else to a
// file system.
func classFilePath(dir, binaryName, extension string) (string, error) {
	for part := range strings.SplitSeq(binaryName, "/") {
		odd := strings.ContainsFunc(part, func(r rune) bool {
			return r < 0x20 || r == 0x7f || strings.ContainsRune(`.;[\:`, r)
		})
		if part == "" || odd {
			return "", fmt.Errorf("class name %q does not name a file to write", binaryName)
		}
	}
	relative := filepath.FromSlash(binaryName) + extension
	if !filepath.IsLocal(relative) {
		return "", fmt.Errorf("class name %q does not name a file to write", binaryName)
	}
	return filepath.Join(dir, relative), nil
}

// sameFile reports two paths that name one existing file.
func sameFile(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

// write prints the text of a class, or writes it to the file under dir that
// the name in its bytes gives it. A file this run wrote already is left as it
// is: two classes of one name are two texts, and the second one is reported
// rather than written over the first.
func (o *decompileOutput) write(classBytes []byte, text string) error {
	if o.dir == "" {
		fmt.Print(text)
		return nil
	}
	if text == "" {
		return nil // a package-info of the unnamed package declares nothing
	}
	read, err := compiler.ReadClassFile(classBytes)
	if err != nil {
		return err
	}
	path, err := classFilePath(o.dir, read.ThisClass, o.extension)
	if err != nil {
		return err
	}
	key := strings.ToLower(path)
	for _, earlier := range o.written[key] {
		if earlier == path || sameFile(earlier, path) {
			return fmt.Errorf("%s was already written by this run, left as it is", earlier)
		}
	}
	o.written[key] = append(o.written[key], path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(text), 0o644)
}

// jarClassText is the text of one class of a jar. The classes of a jar are
// whatever someone packed: a class the decompiler trips over is an error of
// that class, and the run goes on to the next.
func jarClassText(b []byte, jar *compiler.Jar, disasm bool) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("cannot be read back (%v)", r)
		}
	}()
	if disasm {
		return compiler.Disassemble(b)
	}
	return DecompileToSourceWith(b, jar.Read)
}

// decompileJar writes the classes of one jar and reports whether all of it
// came out: every top-level class with the classes it declares, or - a listing
// being of one class file - every class with --disasm. Selectors narrow that
// down; a class named exactly is written whatever it is nested in.
func decompileJar(input decompileInput, options DecompileOptions, output *decompileOutput) bool {
	data, err := os.ReadFile(input.path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cappu: %s: %s\n", input.path, readErrorText(err))
		return false
	}
	jar, err := compiler.OpenJar(data, options.Release)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cappu: %s: %s\n", input.path, err)
		return false
	}
	ok := true
	report := func(entry string, err error) {
		fmt.Fprintf(os.Stderr, "cappu: %s!/%s: %s\n", input.path, entry, err)
		ok = false
	}
	classes, problems := jar.Classes()
	for _, problem := range problems {
		report(problem.Entry, problem.Err)
	}
	byName := map[string]compiler.JarClass{}
	for _, class := range classes {
		byName[class.Name] = class
	}
	// inside are the classes another one's file writes: what a top-level class
	// declares, and those theirs, as far as the decompiler follows them.
	inside := map[string]bool{}
	var follow func(class compiler.JarClass, depth int)
	follow = func(class compiler.JarClass, depth int) {
		if depth >= compiler.NestedDepth {
			return
		}
		for _, name := range class.Nested {
			if nested, held := byName[name]; held {
				inside[name] = true
				follow(nested, depth+1)
			}
		}
	}
	// held reports a class of the jar whose name, up to a `$`, begins this one:
	// the class a local or anonymous one is read back in.
	held := func(name string) bool {
		for cut := strings.LastIndex(name, "$"); cut > 0; cut = strings.LastIndex(name[:cut], "$") {
			if _, ok := byName[name[:cut]]; ok {
				return true
			}
		}
		return false
	}
	// own are the classes written on their own. A member class nothing writes
	// - its outer class is not in the jar, or too far up - is one of them, and
	// so is a local class the jar holds no class around, or they would be
	// lost. The names sort an outer class before what it declares.
	own, orphan := map[string]bool{}, map[string]bool{}
	for _, class := range classes {
		switch {
		case options.Disasm:
			own[class.Name] = true
		case !class.Enclosed, !class.Local && !inside[class.Name], class.Local && !held(class.Name):
			own[class.Name], orphan[class.Name] = true, class.Enclosed
			follow(class, 0)
		}
	}
	if len(classes) == 0 {
		fmt.Fprintf(os.Stderr, "cappu: %s: holds no classes\n", input.path)
	}
	chosen := own
	if len(input.selectors) > 0 {
		chosen = map[string]bool{}
		for _, selector := range input.selectors {
			matches := compiler.ClassNamePattern(selector)
			exact := !strings.Contains(selector, "*")
			found := false
			for _, class := range classes {
				if (exact || own[class.Name]) && matches(class.Name) {
					chosen[class.Name], found = true, true
					if exact {
						orphan[class.Name] = false // asked for by name
					}
				}
			}
			if !found {
				fmt.Fprintf(os.Stderr, "cappu: %s: no class matches %s\n", input.path, selector)
				ok = false
			}
		}
	}
	for _, class := range classes {
		if !chosen[class.Name] {
			continue
		}
		if orphan[class.Name] {
			fmt.Fprintf(os.Stderr, "cappu: %s!/%s: written on its own, outside the class that declares it\n", input.path, class.Entry)
		}
		b, read := jar.Read(class.Name)
		if !read {
			report(class.Entry, errors.New("cannot read the entry"))
			continue
		}
		text, err := jarClassText(b, jar, options.Disasm)
		if err == nil {
			err = output.write(b, text)
		}
		if err != nil {
			report(class.Entry, err)
		}
	}
	return ok
}
