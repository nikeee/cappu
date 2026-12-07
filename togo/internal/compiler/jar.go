package compiler

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The classes of a jar file, for the decompiler (#68, #69): `cappu decompile
// lib.jar` and the MCP `decompile` tool both read a jar through this. A jar is
// untrusted input: nothing here turns an entry's path into a path on disk, and
// an entry that cannot be read is a JarProblem, not a failure of the whole jar.

// Jar is the classes of a jar file, as the release it was opened for loads
// them.
type Jar struct {
	// byName is the entry of every class, by binary name in internal form
	// (`com/acme/Foo$Bar`): the name its path gives it and, once Classes has
	// read it, the name it carries itself where the two differ.
	byName   map[string]*zip.File
	problems []JarProblem
	classes  []JarClass
	listed   bool
}

// JarClass is one class of a jar.
type JarClass struct {
	// Name is the binary name in internal form, as the class file states it.
	Name string
	// Entry is the path of its entry in the jar.
	Entry string
	// Kind is `class`, `interface`, `enum`, `record`, `annotation`, `module`
	// (a module-info) or `package` (a package-info).
	Kind string
	// Access is `public`, `protected`, `private` or `package`.
	Access string
	// Nested are the classes it declares (NestedClasses).
	Nested []string
	// Enclosed is set for a class that is not a top-level one: a member of
	// another class, or one local to a method (Local).
	Enclosed, Local bool
}

// JarProblem is an entry that looks like a class and could not be read as one.
type JarProblem struct {
	Entry string
	Err   error
}

const versionsPrefix = "META-INF/versions/"

// multiRelease reports a manifest whose main section says `Multi-Release:
// true` (JEP 238). Without it the JVM takes `META-INF/versions/` for ordinary
// resources and so does this.
func multiRelease(manifest []byte) bool {
	for line := range strings.SplitSeq(string(manifest), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			return false // the main section ends at the first empty line
		}
		name, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(name), "Multi-Release") {
			return strings.EqualFold(strings.TrimSpace(value), "true")
		}
	}
	return false
}

// maxJarEntry bounds what one entry may inflate to. A class file is a few
// megabytes at the very most; an entry beyond this is a jar built to exhaust
// memory, and is refused by name instead of being read.
const maxJarEntry = 64 << 20

func readZipFile(f *zip.File) ([]byte, error) {
	tooLarge := fmt.Errorf("larger than %d MiB, not read", maxJarEntry>>20)
	if f.UncompressedSize64 > maxJarEntry {
		return nil, tooLarge
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	// The size in the directory is the jar's own claim: the reading is
	// bounded too.
	b, err := io.ReadAll(io.LimitReader(rc, maxJarEntry+1))
	if err == nil && len(b) > maxJarEntry {
		return nil, tooLarge
	}
	return b, err
}

// OpenJar reads the directory of a jar. In a multi-release jar a class comes
// from the highest `META-INF/versions/<n>` that is not above release, and
// from the base entries when there is none; release 0 stands for the newest
// version the jar holds.
func OpenJar(data []byte, release int) (*Jar, error) {
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	// An entry named `../x` is reported by archive/zip when GODEBUG asks for
	// it; such a name is harmless here, no path on disk is ever made from it.
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return nil, errors.New("not a jar file")
	}
	versioned := false
	for _, f := range r.File {
		if f.Name == "META-INF/MANIFEST.MF" {
			manifest, err := readZipFile(f)
			versioned = err == nil && multiRelease(manifest)
			break
		}
	}
	jar := &Jar{byName: map[string]*zip.File{}}
	versionOf := map[string]int{}
	for _, f := range r.File {
		name, isClass := strings.CutSuffix(f.Name, ".class")
		if !isClass || f.FileInfo().IsDir() {
			continue
		}
		version := 0
		if rest, ok := strings.CutPrefix(name, versionsPrefix); ok {
			number, path, _ := strings.Cut(rest, "/")
			n, err := strconv.Atoi(number)
			if !versioned || err != nil || n < 9 || path == "" {
				continue // a resource, as the JVM sees it
			}
			if release != 0 && n > release {
				continue
			}
			name, version = path, n
		}
		if _, ok := jar.byName[name]; !ok || version > versionOf[name] {
			jar.byName[name], versionOf[name] = f, version
		} else if version == versionOf[name] {
			jar.problems = append(jar.problems, JarProblem{f.Name, errors.New("a second entry of that name, left out")})
		}
	}
	return jar, nil
}

// Read is the bytes of the class with that binary name (internal form), and
// whether the jar holds a readable one. It is a Siblings.
func (j *Jar) Read(binaryName string) ([]byte, bool) {
	f, ok := j.byName[binaryName]
	if !ok {
		return nil, false
	}
	b, err := readZipFile(f)
	return b, err == nil
}

// classKind names what a class file declares.
func classKind(classFile *ClassFile) string {
	switch {
	case classFile.Flags&accModule != 0:
		return "module"
	case simpleClassName(classFile.ThisClass) == "package-info":
		return "package"
	case classFile.Flags&accAnnotation != 0:
		return "annotation"
	case classFile.Flags&accInterface != 0:
		return "interface"
	case isEnumDeclaration(classFile):
		return "enum"
	case classFile.SuperClass == "java/lang/Record":
		return "record"
	}
	return "class"
}

// Classes reads every class of the jar, in the order of their names, and
// reports the entries that could not be read as one. A class whose path does
// not spell its name - one under `BOOT-INF/classes/` of an application jar -
// is listed under the name it carries, and Read finds it by that name
// afterwards.
func (j *Jar) Classes() ([]JarClass, []JarProblem) {
	if j.listed {
		return j.classes, j.problems
	}
	j.listed = true
	paths := make([]string, 0, len(j.byName))
	for name := range j.byName {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	for _, path := range paths {
		f := j.byName[path]
		b, err := readZipFile(f)
		if err != nil {
			j.problems = append(j.problems, JarProblem{f.Name, fmt.Errorf("cannot read the entry (%w)", err)})
			continue
		}
		classFile, err := ReadClassFile(b)
		if err != nil {
			j.problems = append(j.problems, JarProblem{f.Name, err})
			continue
		}
		name := classFile.ThisClass
		if other, ok := j.byName[name]; ok && other != f {
			j.problems = append(j.problems, JarProblem{f.Name,
				fmt.Errorf("holds class %s, which %s holds too; left out", internalToJava(name), other.Name)})
			continue
		}
		j.byName[name] = f
		inner := InnerClassFlags(classFile)
		access, enclosed := inner[name]
		if !enclosed {
			access = classFile.Flags
		}
		modifiers := accessModifiers(access)
		if modifiers == nil {
			modifiers = []string{"package"}
		}
		_, local := FindAttribute(classFile.Attributes, "EnclosingMethod")
		j.classes = append(j.classes, JarClass{
			Name: name, Entry: f.Name, Kind: classKind(classFile), Access: modifiers[0],
			Nested: NestedClasses(classFile), Enclosed: enclosed || local, Local: local,
		})
	}
	sort.Slice(j.classes, func(a, b int) bool { return j.classes[a].Name < j.classes[b].Name })
	sort.SliceStable(j.problems, func(a, b int) bool { return j.problems[a].Entry < j.problems[b].Entry })
	return j.classes, j.problems
}

// ClassNamePattern compiles what selects classes by name: `com.acme.Foo` is
// that class, `*` stands for any run of characters inside one package
// (`com.acme.*` is every class of the package) and `**` for any run across
// packages (`com.acme.**` takes the packages below too). The result takes a
// binary name, in internal or in dotted form.
func ClassNamePattern(pattern string) func(binaryName string) bool {
	var source strings.Builder
	source.WriteString("^")
	rest := strings.ReplaceAll(pattern, "/", ".")
	for rest != "" {
		at := strings.Index(rest, "*")
		if at < 0 {
			source.WriteString(regexp.QuoteMeta(rest))
			break
		}
		source.WriteString(regexp.QuoteMeta(rest[:at]))
		if strings.HasPrefix(rest[at:], "**") {
			source.WriteString(".*")
			rest = rest[at+2:]
		} else {
			source.WriteString("[^.]*")
			rest = rest[at+1:]
		}
	}
	source.WriteString("$")
	compiled := regexp.MustCompile(source.String())
	return func(binaryName string) bool {
		return compiled.MatchString(strings.ReplaceAll(binaryName, "/", "."))
	}
}
