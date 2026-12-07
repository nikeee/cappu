package mcp

// The file-shaped MCP tools: `cappu decompile` and `cappu format` as read-only
// tools. Neither needs the Java program - they work on one file (or one class
// on the configured classPath) and return text; nothing is written. Errors go
// back to the caller as the tool's error. Port of src/services/mcpFiles.ts.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/format"
)

// DecompileArgs are the `decompile` tool's arguments.
type DecompileArgs struct {
	// File is the path to a `.class` file.
	File *string `json:"file"`
	// ClassName is the binary name of a class (`com.acme.Foo$Bar`): on the
	// configured classPath, or in Jar when that is given. `Type#method` names
	// a member of it, as Member does. With Jar, a pattern (`com.acme.*`)
	// narrows the listing.
	ClassName *string `json:"className"`
	// Jar is the path to a jar file, on the classPath or not. Without a
	// ClassName naming one class, the result is the list of its classes.
	Jar *string `json:"jar"`
	// Member narrows the result to the methods of that name: `name`,
	// `name(int, String)` or `name(ILjava/lang/String;)V` to pick an overload.
	Member *string `json:"member"`
	// Outline leaves every body out: declarations and signatures only.
	Outline bool `json:"outline"`
	// Disasm asks for bytecode in `javap -c -p` layout instead of source.
	Disasm bool `json:"disasm"`
}

// JarClassInfo is one class of a jar's listing.
type JarClassInfo struct {
	// Name is the binary name (`com.acme.Foo$Bar`), as ClassName takes it.
	Name string `json:"name"`
	// Kind is class, interface, enum, record, annotation, module or package.
	Kind string `json:"kind"`
	// Access is public, protected, private or package.
	Access string `json:"access"`
}

// DecompileResult is the `decompile` tool's result: Source, or for the
// listing of a jar its Classes and the entries that could not be read.
type DecompileResult struct {
	Source   string         `json:"source"`
	Classes  []JarClassInfo `json:"classes,omitzero"` // a jar without classes lists none: []
	Problems []string       `json:"problems,omitempty"`
}

// FormatResult is the `format` tool's result.
type FormatResult struct {
	Formatted string `json:"formatted"`
	Changed   bool   `json:"changed"`
}

// readErrorText words I/O failures the way the CLI does (the TS build maps
// Node's codes to the same text; see src/cli/decompile.ts).
func readErrorText(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "no such file or directory"
	case errors.Is(err, syscall.EISDIR):
		return "is a directory"
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	}
	return "cannot read file"
}

func readFile(file string) ([]byte, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("%s: %s", file, readErrorText(err))
	}
	return b, nil
}

// openJar reads a jar the way `cappu decompile` does (compiler.OpenJar): a
// multi-release jar gives the classes of the project's compilerOptions.release,
// and the newest ones when there is no project or it names no release.
func openJar(cfg *config.Config, path string) (*compiler.Jar, error) {
	data, err := readFile(path)
	if err != nil {
		return nil, err
	}
	release := 0
	if cfg != nil && cfg.CompilerOptions.Release != nil {
		release = *cfg.CompilerOptions.Release
	}
	jar, err := compiler.OpenJar(data, release)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return jar, nil
}

// findClass is the bytes of className from classPath, the resolved entries
// the server's program is loaded from: a jar entry (the jar given directly, or
// found anywhere under a directory entry, in path order), or the `.class` at
// its binary-name path under a directory entry.
func findClass(cfg *config.Config, classPath []string, className string) ([]byte, error) {
	if cfg == nil {
		return nil, errors.New("className needs a project config (cappu.json) with a classPath")
	}
	binaryName := strings.ReplaceAll(className, ".", "/")
	entryName := binaryName + ".class"
	inJar := func(path string) []byte {
		jar, err := openJar(cfg, path)
		if err != nil {
			return nil // an unreadable jar matches nothing
		}
		b, _ := jar.Read(binaryName)
		return b
	}
	for _, entry := range classPath {
		if strings.HasSuffix(entry, ".jar") {
			if b := inJar(entry); b != nil {
				return b, nil
			}
			continue
		}
		if b, err := os.ReadFile(filepath.Join(entry, entryName)); err == nil {
			return b, nil
		}
		var found []byte
		// WalkDir is in path order, as the TS build sorts its glob.
		_ = filepath.WalkDir(entry, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".jar") {
				return nil
			}
			if b := inJar(path); b != nil {
				found = b
				return fs.SkipAll
			}
			return nil
		})
		if found != nil {
			return found, nil
		}
	}
	return nil, fmt.Errorf("class %s not found on the classPath", className)
}

// thisClassOf is the binary name in a class file, or "" when it cannot be read.
func thisClassOf(b []byte) string {
	read, err := compiler.ReadClassFile(b)
	if err != nil {
		return ""
	}
	return read.ThisClass
}

// formatted is cli.DecompileToSource's second half (that package wires `cappu
// mcp`, so this one cannot import it): the formatter lays out the decompiler's
// rough text, and a body it refuses stays unformatted.
func formatted(source string, err error) (string, error) {
	if err != nil {
		return "", err
	}
	laidOut, err := format.FormatSource(source, format.FormatOptions{}, "")
	if err != nil {
		return source, nil
	}
	return laidOut, nil
}

// listClasses is the `decompile` tool for a jar and no single class: what the
// jar holds, narrowed by pattern (`com.acme.*`) when there is one. A local or
// anonymous class is left out - it is read as part of the class around it.
func listClasses(jar *compiler.Jar, pattern string) DecompileResult {
	matches := func(string) bool { return true }
	if pattern != "" {
		matches = compiler.ClassNamePattern(pattern)
	}
	classes, problems := jar.Classes()
	result := DecompileResult{Classes: []JarClassInfo{}}
	for _, class := range classes {
		if !class.Local && matches(class.Name) {
			result.Classes = append(result.Classes, JarClassInfo{
				Name: strings.ReplaceAll(class.Name, "/", "."), Kind: class.Kind, Access: class.Access,
			})
		}
	}
	for _, problem := range problems {
		result.Problems = append(result.Problems, problem.Entry+": "+problem.Err.Error())
	}
	return result
}

// DecompileTool is the `decompile` tool. What it reads is whatever someone
// packed: a class the decompiler trips over is that call's error, not the end
// of the server.
func DecompileTool(cfg *config.Config, classPath []string, args DecompileArgs) (result DecompileResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			result, err = DecompileResult{}, fmt.Errorf("the class cannot be read back (%v)", r)
		}
	}()
	return decompileTool(cfg, classPath, args)
}

func decompileTool(cfg *config.Config, classPath []string, args DecompileArgs) (DecompileResult, error) {
	file, className, jarPath, member := "", "", "", ""
	if args.File != nil {
		file = *args.File
	}
	if args.ClassName != nil {
		className = *args.ClassName
	}
	if args.Jar != nil {
		jarPath = *args.Jar
	}
	if args.Member != nil {
		member = *args.Member
	}
	// `Type#method` names a member the way the other tools' refs do.
	if class, named, ok := strings.Cut(className, "#"); ok {
		if member != "" {
			return DecompileResult{}, errors.New("give the member once: in className (Type#method) or as member")
		}
		if class == "" || named == "" {
			return DecompileResult{}, fmt.Errorf("className %q: Type#method needs a class and a method name", className)
		}
		className, member = class, named
	}
	if (file == "") == (className == "" && jarPath == "") {
		return DecompileResult{}, errors.New("give exactly one of file or className (a jar may come with className; alone it lists its classes)")
	}
	if args.Outline && (args.Disasm || member != "") {
		return DecompileResult{}, errors.New("outline goes with neither disasm nor member")
	}
	var b []byte
	var err error
	// The classes javac wrote beside this one: next to the file, in the jar,
	// or on the same classPath the class itself came from.
	var siblings compiler.Siblings
	switch {
	case file != "":
		b, err = readFile(file)
		siblings = compiler.SiblingsBeside(file, thisClassOf(b))
	case jarPath != "":
		jar, err := openJar(cfg, jarPath)
		if err != nil {
			return DecompileResult{}, err
		}
		if className == "" || strings.Contains(className, "*") {
			if args.Outline || args.Disasm || member != "" {
				return DecompileResult{}, errors.New("outline, disasm and member need the className of one class")
			}
			return listClasses(jar, className), nil
		}
		binaryName := strings.ReplaceAll(className, ".", "/")
		found, ok := jar.Read(binaryName)
		if !ok {
			// A class under a prefix (`BOOT-INF/classes/`) is known by its
			// name once every class was read.
			jar.Classes()
			found, ok = jar.Read(binaryName)
		}
		if !ok {
			return DecompileResult{}, fmt.Errorf("class %s not found in %s", className, jarPath)
		}
		b, siblings = found, jar.Read
	default:
		b, err = findClass(cfg, classPath, className)
		siblings = func(binaryName string) ([]byte, bool) {
			b, err := findClass(cfg, classPath, strings.ReplaceAll(binaryName, "/", "."))
			return b, err == nil
		}
	}
	if err != nil {
		return DecompileResult{}, err
	}
	var text string
	switch {
	case member != "" && args.Disasm:
		text, err = compiler.DisassembleMember(b, member)
	case member != "":
		text, err = formatted(compiler.DecompileMember(b, siblings, member))
	case args.Outline:
		text, err = formatted(compiler.DecompileOutline(b, siblings))
	case args.Disasm:
		text, err = compiler.Disassemble(b)
	default:
		text, err = formatted(compiler.DecompileWith(b, siblings))
	}
	if err != nil {
		// A class-file error names what it was read from, like the I/O ones.
		return DecompileResult{}, fmt.Errorf("%s: %s", file+className, err.Error())
	}
	return DecompileResult{Source: text}, nil
}

// FormatTool is the `format` tool: the file as `cappu format --write` would
// leave it. Changed is false when it is already formatted.
func FormatTool(options format.FormatOptions, file string) (FormatResult, error) {
	b, err := readFile(file)
	if err != nil {
		return FormatResult{}, err
	}
	text := string(b)
	formatted, err := format.FormatSource(text, options, file)
	if errors.Is(err, format.ErrUnsupportedSyntax) {
		// Both builds word this the same, whichever unsupported construct it was.
		// Anything else is a formatter bug and stays one.
		return FormatResult{}, fmt.Errorf("%s: unsupported syntax", file)
	}
	if err != nil {
		return FormatResult{}, err
	}
	return FormatResult{Formatted: formatted, Changed: formatted != text}, nil
}
