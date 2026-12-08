package dapserver

// The source of a frame outside the project's source paths (issue #63): a
// class of a dependency or of the JDK. Its frames get a source with a
// sourceReference, and the `source` request serves the text: a dependency's
// from its -sources.jar when the package store holds one, a JDK class's from
// the JDK's lib/src.zip, any other from cappu's decompiler. A decompiled
// text has lines of its own (#78): its frames, breakpoints and steps go by
// the line each line of the class's methods ended up on (compiler.LineMap).

import (
	"archive/zip"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/nikeee/cappu/internal/cli"
	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dap"
	"github.com/nikeee/cappu/internal/install"
	"github.com/nikeee/cappu/internal/jdwp"
	"github.com/nikeee/cappu/internal/lockfile"
	jtest "github.com/nikeee/cappu/internal/testing"
)

// librarySource is where the text of a class comes from: an entry of a zip (a
// -sources.jar or src.zip), else the top-level class it is written in, to
// decompile.
type librarySource struct {
	name    string // the file name, "ArrayList.java"
	key     string // the text's: the classes of one file or top-level class share it
	archive string
	entry   string
	class   func() ([]byte, compiler.Siblings)
	// For a decompiled text: what it is decompiled from, for the process's
	// cache (decompiledTexts; "" for none), and the class files there by
	// binary name, which a loaded class must be to be shown in it
	// (isTextClass).
	cacheKey string
	files    compiler.Siblings
	// Read on first use (load), which a stack trace does outside the
	// session's lock: the text, err when it cannot be read, and for a
	// decompiled class the line of the text that each line of its methods and
	// of the ones written inside it is on (#78), from the one decompilation
	// the text is from.
	mu      sync.Mutex
	loaded  bool
	content string
	lines   compiler.LineMap
	err     error
}

// librarySourceOf is the source of a frame in a class outside the project, by
// reference; nil when there is none. A class's source is looked up once per
// session, and the frames of the classes of one text share one reference. A
// decompiled text is only a class's that has its code: one of the same name
// from another class loader can be another class. Caller holds s.mu.
func (s *Session) librarySourceOf(classID uint64) *dap.Source {
	ref, known := s.sourceRefByClass[classID]
	if !known {
		binary := strings.TrimSuffix(strings.TrimPrefix(s.classSignature(classID), "L"), ";")
		if src, ok := s.findLibrarySource(binary, s.sourceFile(classID)); ok {
			ref = slices.IndexFunc(s.sourceRefs, func(o *librarySource) bool { return o.key == src.key }) + 1
			if ref == 0 {
				s.sourceRefs = append(s.sourceRefs, src)
				ref = len(s.sourceRefs)
			}
			if s.sourceRefs[ref-1].class != nil && !s.isTextClass(s.sourceRefs[ref-1], classID) {
				ref = 0
			}
		}
		s.sourceRefByClass[classID] = ref
	}
	if ref == 0 {
		return nil
	}
	src := &dap.Source{Name: s.sourceRefs[ref-1].name, SourceReference: ref, PresentationHint: "deemphasize"}
	if s.sourceRefs[ref-1].class != nil {
		src.Origin = "decompiled"
	}
	return src
}

// frameSource is the source of a frame in the class: a file of the project's,
// else a library's by reference (librarySourceOf); nil when there is none.
// library is a decompiled text's, whose lines are not the class's own; it is
// read when loaded. Caller holds s.mu.
func (s *Session) frameSource(classID uint64, fqcn string) (src *dap.Source, library *librarySource) {
	if path := s.sourcePathForClass(classID, fqcn); path != "" {
		return &dap.Source{Name: filepath.Base(path), Path: path}, nil
	}
	src = s.librarySourceOf(classID)
	if src != nil && src.Origin == "decompiled" {
		library = s.sourceRefs[src.SourceReference-1]
	}
	return src, library
}

// isTextClass reports whether the loaded class is the class file of its name
// that the decompiled text src was decompiled from, or written in: whether
// each of the file's methods with code has, as loaded, the same lines in the
// order of its code. A class of the same name from another class loader can
// be another class, whose lines are not the text's; the same bytes are the
// same class, and so is one a java agent instruments (JaCoCo, an inline mock
// maker, an APM agent), which moves the code but not its lines. Caller holds
// s.mu.
func (s *Session) isTextClass(src *librarySource, classID uint64) bool {
	if same, ok := s.textClasses[classID]; ok {
		return same
	}
	same := false
	binary := strings.TrimSuffix(strings.TrimPrefix(s.classSignature(classID), "L"), ";")
	if b, ok := src.files(binary); ok {
		same = s.hasCodeOf(classID, b)
	}
	s.textClasses[classID] = same
	return same
}

// hasCodeOf reports whether the loaded class has the methods of the class
// file b with their lines (isTextClass). A method without a line table as
// loaded (ABSENT_INFORMATION) is the file's when the file's has none either.
// Caller holds s.mu.
func (s *Session) hasCodeOf(classID uint64, b []byte) bool {
	cf, err := compiler.ReadClassFile(b)
	if err != nil {
		return false
	}
	loaded := s.classMethods(classID)
	for _, m := range cf.Methods {
		code, err := compiler.ReadCode(m, cf.Pool)
		if err != nil {
			return false
		}
		if code == nil {
			continue // abstract or native
		}
		i := slices.IndexFunc(loaded, func(l jdwp.MethodInfo) bool { return l.Name == m.Name && l.Signature == m.Descriptor })
		if i < 0 {
			return false
		}
		if !slices.Equal(lineOrder(s.lineTable(classID, loaded[i].MethodID)), lineOrder(fileLines(code))) {
			return false
		}
	}
	return true
}

// lineOrder is the lines of a line table in the order of the code (sorted by
// code index, without duplicate entries), not where they start in it.
func lineOrder(table []jdwp.LineTableEntry) []int32 {
	var lines []int32
	for _, e := range sortedLines(table) {
		lines = append(lines, e.LineNumber)
	}
	return lines
}

// fileLines is the LineNumberTable of a method's code in a class file (JVMS
// 4.7.12).
func fileLines(code *compiler.Code) []jdwp.LineTableEntry {
	var lines []jdwp.LineTableEntry
	for _, a := range code.Attributes {
		if a.Name != "LineNumberTable" || len(a.Bytes) < 2 {
			continue
		}
		// A u2 count, then a u2 start_pc and line_number each.
		for row := a.Bytes[2:]; len(row) >= 4; row = row[4:] {
			lines = append(lines, jdwp.LineTableEntry{LineCodeIndex: uint64(binary.BigEndian.Uint16(row)), LineNumber: int32(binary.BigEndian.Uint16(row[2:]))})
		}
	}
	return lines
}

// sortedLines is a line table sorted by code index and line, without
// duplicates.
func sortedLines(lines []jdwp.LineTableEntry) []jdwp.LineTableEntry {
	sorted := slices.Clone(lines)
	slices.SortFunc(sorted, func(a, b jdwp.LineTableEntry) int {
		return cmp.Or(cmp.Compare(a.LineCodeIndex, b.LineCodeIndex), cmp.Compare(a.LineNumber, b.LineNumber))
	})
	return slices.Compact(sorted)
}

// findLibrarySource finds the text of the class binary, whose SourceFile
// attribute is sourceFile ("" for none): in the class path the program runs
// with, then in the JDK. What it reads (jars, jmods, the VM's answers) is not
// the adapter's: a panic there means no source, not a dead adapter.
func (s *Session) findLibrarySource(binary, sourceFile string) (src *librarySource, ok bool) {
	defer func() {
		if recover() != nil {
			src, ok = nil, false
		}
	}()
	src = &librarySource{}
	// The source file within its tree: the one SourceFile names, in the
	// class's package, else the one of the top-level class it is written in.
	rel := func(top string) string {
		if sourceFile != "" {
			return path.Join(path.Dir(binary), sourceFile)
		}
		return top + ".java"
	}
	if s.attached && s.classPath == nil {
		s.classPath = s.attachedClassPath()
	}
	if jars := s.jarsOf(binary); len(jars) > 0 {
		read := s.classesOfJar(jars[0].path)
		top := outermostClass(binary, read)
		src.name = path.Base(rel(top))
		// The first jar is the one the class loads from. A later jar's
		// sources jar serves too when it holds the same class: the first can
		// be one no package maps to (a fat jar the attached VM runs), the
		// project's own has one. Another version's sources have other lines.
		for _, jar := range jars {
			if jar.crc != jars[0].crc {
				continue
			}
			if sources := sourcesJar(s.cfg, jar.path); sources != "" && zipHas(sources, rel(top)) {
				src.archive, src.entry, src.key = sources, rel(top), sources+"!"+rel(top)
				return src, true
			}
		}
		jar := jars[0].path
		src.key, src.files = jar+"!"+top, read
		if info, err := os.Stat(jar); err == nil {
			src.cacheKey = fmt.Sprintf("%s %d %d %d %s", jar, info.Size(), info.ModTime().UnixNano(), s.compileRelease(), top)
		}
		src.class = func() ([]byte, compiler.Siblings) { b, _ := read(top); return b, read }
		return src, true
	}
	for _, dir := range s.classPath {
		if strings.HasSuffix(dir, ".jar") {
			continue
		}
		file := filepath.Join(dir, filepath.FromSlash(binary)+".class")
		if _, err := os.Stat(file); err != nil {
			continue
		}
		if s.isProjectOutput(dir) {
			// Compiled from a source of the project that sourcePathForClass did
			// not find: no text rather than a decompiled stand-in.
			return src, false
		}
		read := compiler.SiblingsBeside(file, binary)
		top := outermostClass(binary, read)
		src.name, src.key, src.files = path.Base(rel(top)), dir+"!"+top, read
		if info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(top)+".class")); err == nil {
			src.cacheKey = fmt.Sprintf("%s %d %d %s", dir, info.Size(), info.ModTime().UnixNano(), top)
		}
		src.class = func() ([]byte, compiler.Siblings) { b, _ := read(top); return b, read }
		return src, true
	}
	home := s.jdkHome()
	if home == "" {
		return src, false
	}
	if s.jdkSources == nil {
		s.jdkSources = jdkSourceEntries(filepath.Join(home, "lib", "src.zip"))
	}
	if s.jdkClassFiles == nil {
		s.jdkClassFiles = jdkClasses(compiler.NewJdkImage(home))
	}
	read := s.jdkClassFiles
	top := binary
	if sourceFile == "" || s.jdkSources[rel(top)] == "" {
		top = outermostClass(binary, read) // not for src.zip's file: the image's first read indexes every module
	}
	src.name = path.Base(rel(top))
	if entry := s.jdkSources[rel(top)]; entry != "" {
		src.archive, src.entry = filepath.Join(home, "lib", "src.zip"), entry
		src.key = src.archive + "!" + entry
		return src, true
	}
	if _, ok := read(top); !ok {
		return src, false
	}
	src.key, src.files = home+"!"+top, read
	if release, err := os.ReadFile(filepath.Join(home, "release")); err == nil {
		src.cacheKey = fmt.Sprintf("%s %08x %s", home, crc32.ChecksumIEEE(release), top)
	}
	src.class = func() ([]byte, compiler.Siblings) { b, _ := read(top); return b, read }
	return src, true
}

// outermostClass is the top-level class that the class name is written in:
// the class that each class's InnerClasses entry for itself names as the one
// it is a member of, or for a local or anonymous class its EnclosingMethod,
// up to one that names none, as read gives them. Not the name before a $,
// which a top-level class's name can have too. A class that cannot be read
// ends the walk.
func outermostClass(name string, read compiler.Siblings) string {
	b, ok := read(name)
	for i := 0; ok && i < 100; i++ { // the entries of broken classes could go round
		outer := enclosingClass(b)
		if outer == "" {
			break
		}
		var next []byte
		if next, ok = read(outer); ok {
			name, b = outer, next
		}
	}
	return name
}

// enclosingClass is the class the class file b is written in: the outer class
// of its own InnerClasses entry (JVMS 4.7.6), else the class of its
// EnclosingMethod (4.7.7); "" for a top-level class.
func enclosingClass(b []byte) string {
	cf, err := compiler.ReadClassFile(b)
	if err != nil {
		return ""
	}
	if a, ok := compiler.FindAttribute(cf.Attributes, "InnerClasses"); ok && len(a.Bytes) >= 2 {
		// A u2 count, then a u2 inner class, outer class, name and flags each.
		for row := a.Bytes[2:]; len(row) >= 8; row = row[8:] {
			if compiler.PoolClassName(cf.Pool, binary.BigEndian.Uint16(row)) != cf.ThisClass {
				continue
			}
			if outer := binary.BigEndian.Uint16(row[2:]); outer != 0 {
				return compiler.PoolClassName(cf.Pool, outer)
			}
			break // a local or anonymous class: its EnclosingMethod says
		}
	}
	if a, ok := compiler.FindAttribute(cf.Attributes, "EnclosingMethod"); ok && len(a.Bytes) >= 2 {
		return compiler.PoolClassName(cf.Pool, binary.BigEndian.Uint16(a.Bytes))
	}
	return ""
}

// classesOfJar reads the classes of the jar by binary name, as the release
// the project compiles for sees a multi-release jar's (0, the newest, for
// none). A jar is read once per session; its classes can be read at once.
// Caller holds s.mu.
func (s *Session) classesOfJar(jar string) compiler.Siblings {
	read, ok := s.jarClasses[jar]
	if !ok {
		read = func(string) ([]byte, bool) { return nil, false }
		if data, err := os.ReadFile(jar); err == nil {
			if opened, err := compiler.OpenJar(data, s.compileRelease()); err == nil {
				read = opened.Read
			}
		}
		if s.jarClasses == nil {
			s.jarClasses = map[string]compiler.Siblings{}
		}
		s.jarClasses[jar] = read
	}
	return read
}

// compileRelease is the Java release the project compiles for, 0 for none.
func (s *Session) compileRelease() int {
	if s.cfg.CompilerOptions.Release != nil {
		return *s.cfg.CompilerOptions.Release
	}
	return 0
}

// jdkClasses reads the classes of a JDK's image by binary name. The image
// keeps a class with the ones whose names go on with a $ (ReadClassFamily);
// a family is read once. Its classes can be read at once, one at a time.
func jdkClasses(image *compiler.JdkImage) compiler.Siblings {
	var mu sync.Mutex
	families := map[string]map[string][]byte{}
	return func(name string) ([]byte, bool) {
		if image == nil {
			return nil, false
		}
		mu.Lock()
		defer mu.Unlock()
		family := name
		slash := strings.LastIndexByte(name, '/')
		if dollar := strings.IndexByte(name[slash+1:], '$'); dollar >= 0 {
			family = name[:slash+1+dollar]
		}
		byName, ok := families[family]
		if !ok {
			byName = map[string][]byte{}
			for _, b := range image.ReadClassFamily(family) {
				if cf, err := compiler.ReadClassFile(b); err == nil {
					byName[cf.ThisClass] = b
				}
			}
			families[family] = byName
		}
		b, ok := byName[name]
		return b, ok
	}
}

// attachedClassPath is the class path of the VM the session attached to: the
// entries of its own (VirtualMachine.ClassPaths) that are on this machine when
// it is attached through a loopback port, then the project's test run's,
// which stands in for the rest. A loopback port can lead elsewhere (a
// container behind a forwarded port, an ssh tunnel), whose paths are not ours.
func (s *Session) attachedClassPath() []string {
	var classPath []string
	if s.attachLocal {
		if base, entries, err := jdwp.ClassPaths(s.client); err == nil {
			for _, entry := range entries {
				if !filepath.IsAbs(entry) {
					entry = filepath.Join(base, entry)
				}
				if _, err := os.Stat(entry); err == nil {
					classPath = append(classPath, entry)
				}
			}
		}
	}
	return append(classPath, jtest.TestRuntimeClassPath(s.cfg)...)
}

// isProjectOutput reports whether dir is a class directory the project's
// sources compile to: the debug build's, the test launch's, `cappu test`'s (an
// attach stands in the latter's class path) or `cappu run`'s (an attached VM
// can run from it), by any path to it.
func (s *Session) isProjectOutput(dir string) bool {
	real := func(path string) string {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return resolved
		}
		return filepath.Clean(path)
	}
	dir = real(dir)
	testCfg := DebugTestConfig(s.cfg)
	for _, out := range []string{DebugClassesDir(s.cfg), jtest.MainClassesDir(testCfg), jtest.TestClassesDir(testCfg), jtest.MainClassesDir(s.cfg), jtest.TestClassesDir(s.cfg), cli.RunClassesDir(s.cfg)} {
		if real(out) == dir {
			return true
		}
	}
	return false
}

// classJar is a jar of the class path that holds a class, with the CRC32 of
// the class's entry: the same class in another jar has the same one.
type classJar struct {
	path string
	crc  uint32
}

// jarsOf are the jars of the class path that hold the class binary, in class
// path order. The classes of every jar are indexed on first use.
func (s *Session) jarsOf(binary string) []classJar {
	if s.classJars == nil {
		s.classJars = map[string][]classJar{}
		for _, entry := range s.classPath {
			if !strings.HasSuffix(entry, ".jar") {
				continue
			}
			r, err := zip.OpenReader(entry)
			if err != nil {
				continue
			}
			for _, f := range r.File {
				name, ok := strings.CutSuffix(f.Name, ".class")
				if ok && !slices.ContainsFunc(s.classJars[name], func(j classJar) bool { return j.path == entry }) {
					s.classJars[name] = append(s.classJars[name], classJar{entry, f.CRC32})
				}
			}
			_ = r.Close()
		}
	}
	return s.classJars[binary]
}

// sourcesJar is the -sources.jar in the package store of the locked package
// that `cappu install` installed as jar, "" when the store has none.
func sourcesJar(cfg *config.Config, jar string) string {
	lock := lockfile.Read(cfg)
	if lock == nil {
		return ""
	}
	for _, installed := range []struct {
		dir      string
		packages []lockfile.LockedPackage
	}{
		{config.DefaultClassPath, lock.Packages},
		{config.DefaultCompileOnlyPath, lock.CompileOnlyPackages},
		{config.DefaultRuntimeOnlyPath, lock.RuntimeOnlyPackages},
		{config.DefaultTestClassPath, lock.TestPackages},
	} {
		for _, pkg := range installed.packages {
			c := pkg.Coords()
			if filepath.Join(cfg.ResolvePath(installed.dir), c.ArtifactJarName()) != jar {
				continue
			}
			if path, ok := install.StorePathFor(c.GAV().WithClassifier("sources")); ok {
				if _, err := os.Stat(path); err == nil {
					return path
				}
			}
			return ""
		}
	}
	return ""
}

// jdkHome is the JDK the program runs on as far as the adapter can tell: the
// one it starts java from. After an attach only when its version (the release
// file's JAVA_VERSION) is the VM's: the sources of another one have other
// lines. "" when there is none.
func (s *Session) jdkHome() string {
	java, err := exec.LookPath(jtest.ResolveJava(s.cfg))
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(java); err == nil {
		java = real
	}
	home := filepath.Dir(filepath.Dir(java))
	if s.attached {
		release, _ := os.ReadFile(filepath.Join(home, "release"))
		m := javaVersionRe.FindSubmatch(release)
		vm, err := jdwp.VirtualMachineVersion(s.client)
		if m == nil || err != nil || javaVersion(vm) != javaVersion(string(m[1])) {
			return ""
		}
	}
	return home
}

var javaVersionRe = regexp.MustCompile(`(?m)^JAVA_VERSION="([^"]+)"`)

// javaVersion is a Java version without its pre-release and build parts:
// "25" for "25-ea" and "25-ea+3", "21.0.5" for "21.0.5" (java.version and a
// release file's JAVA_VERSION have no build part, java.vm.version would).
func javaVersion(version string) string {
	if i := strings.IndexAny(version, "+-"); i >= 0 {
		return version[:i]
	}
	return version
}

// jdkSourceEntries maps the path of each source in a JDK's src.zip within its
// package tree ("java/util/ArrayList.java") to its entry, which since JDK 9
// is below the module's directory ("java.base/java/util/ArrayList.java").
// Empty when there is no src.zip.
func jdkSourceEntries(srcZip string) map[string]string {
	entries := map[string]string{}
	r, err := zip.OpenReader(srcZip)
	if err != nil {
		return entries
	}
	defer func() { _ = r.Close() }()
	for _, f := range r.File {
		if !strings.HasSuffix(f.Name, ".java") {
			continue
		}
		rel := f.Name
		if first, rest, ok := strings.Cut(f.Name, "/"); ok && strings.Contains(first, ".") {
			rel = rest // a module directory: the JDK's packages have no dot-named top level
		}
		if entries[rel] == "" {
			entries[rel] = f.Name
		}
	}
	return entries
}

// zipHas reports whether the zip at path has the entry.
func zipHas(path, entry string) bool {
	r, err := zip.OpenReader(path)
	if err != nil {
		return false
	}
	defer func() { _ = r.Close() }()
	_, err = r.Open(entry)
	return err == nil
}

// load reads the source once: its text, and for a decompiled class the lines
// of its methods in that text, which the process may have decompiled already.
func (src *librarySource) load() error {
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.loaded {
		return src.err
	}
	src.loaded = true
	if src.class == nil || src.cacheKey == "" {
		src.content, src.lines, src.err = src.read()
		return src.err
	}
	decompiledTexts.Lock()
	d := decompiledTexts.m[src.cacheKey]
	if d == nil {
		if len(decompiledTexts.m) >= maxDecompiledTexts {
			for key := range decompiledTexts.m { // any one
				delete(decompiledTexts.m, key)
				break
			}
		}
		d = &decompiledText{}
		decompiledTexts.m[src.cacheKey] = d
	}
	decompiledTexts.Unlock()
	d.once.Do(func() { d.text, d.lines, d.err = src.read() })
	src.content, src.lines, src.err = d.text, d.lines, d.err
	return src.err
}

// decompiledTexts are the decompiled texts of the process with their line
// maps, by what they are decompiled from (librarySource.cacheKey): a big class
// takes most of a second, and the debug sessions of one process (the build
// server's) show the same ones. At most maxDecompiledTexts are kept.
var decompiledTexts = struct {
	sync.Mutex
	m map[string]*decompiledText
}{m: map[string]*decompiledText{}}

const maxDecompiledTexts = 1000

type decompiledText struct {
	once  sync.Once
	text  string
	lines compiler.LineMap
	err   error
}

// loadTexts loads the sources at once, each on a goroutine of its own, up to
// as many at a time as there are processors. Caller does not hold s.mu: the
// decompiler takes its time, and other requests wait for that lock.
func loadTexts(srcs []*librarySource) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for _, src := range srcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			_ = src.load()
		}()
	}
	wg.Wait()
}

// read is the source's text, with the lines of a decompiled class's methods
// in it. The class reader and the decompiler read whatever someone packed: a
// class they trip over is this request's error, not the end of the adapter
// (dap.Conn recovers no handler's panic).
func (src *librarySource) read() (text string, lines compiler.LineMap, err error) {
	defer func() {
		if r := recover(); r != nil {
			text, lines, err = "", nil, fmt.Errorf("%s cannot be read back (%v)", src.name, r)
		}
	}()
	if src.archive != "" {
		r, err := zip.OpenReader(src.archive)
		if err != nil {
			return "", nil, err
		}
		defer func() { _ = r.Close() }()
		f, err := r.Open(src.entry)
		if err != nil {
			return "", nil, err
		}
		defer func() { _ = f.Close() }()
		b, err := io.ReadAll(f)
		return string(b), nil, err
	}
	b, siblings := src.class()
	if b == nil {
		return "", nil, fmt.Errorf("the class of %s cannot be read", src.name)
	}
	return cli.DecompileToSourceMapped(b, siblings)
}

// textLine is the line of the decompiled text that shows the code at loc: the
// one the line of its instruction is on, else the one of the closest
// instruction before it whose line is on one, in the order of the code, not
// of the lines - the code that runs into an instruction comes before it, and
// lines do not go up with the code: a for loop's update is compiled after its
// body. 0 when the text shows none. src is loaded. Caller holds s.mu.
func (s *Session) textLine(src *librarySource, loc jdwp.Location) int32 {
	lines := src.lines[s.methodKey(loc)]
	if len(lines) == 0 {
		return 0
	}
	table := slices.Clone(s.lineTable(loc.ClassID, loc.MethodID))
	slices.SortFunc(table, func(a, b jdwp.LineTableEntry) int { return cmp.Compare(b.LineCodeIndex, a.LineCodeIndex) })
	for _, e := range table {
		if line, ok := lines[int(e.LineNumber)]; ok && e.LineCodeIndex <= loc.Index {
			return int32(line)
		}
	}
	return 0
}

// textLines is a method's line table in the lines of a decompiled text, which
// lines maps its own to; a line the text does not show is left out.
func textLines(lines map[int]int, table []jdwp.LineTableEntry) []jdwp.LineTableEntry {
	var out []jdwp.LineTableEntry
	for _, e := range table {
		if line, ok := lines[int(e.LineNumber)]; ok {
			out = append(out, jdwp.LineTableEntry{LineCodeIndex: e.LineCodeIndex, LineNumber: int32(line)})
		}
	}
	return out
}

// classes are the classes a decompiled text shows code of, by internal name.
func (src *librarySource) classes() []string {
	var names []string
	for key := range src.lines {
		if !slices.Contains(names, key.Class) {
			names = append(names, key.Class)
		}
	}
	slices.Sort(names)
	return names
}

// methodKey names the method of loc as a LineMap does. Caller holds s.mu.
func (s *Session) methodKey(loc jdwp.Location) compiler.MethodKey {
	key := compiler.MethodKey{Class: strings.TrimSuffix(strings.TrimPrefix(s.classSignature(loc.ClassID), "L"), ";")}
	for _, m := range s.classMethods(loc.ClassID) {
		if m.MethodID == loc.MethodID {
			key.Name, key.Descriptor = m.Name, m.Signature
		}
	}
	return key
}

func (s *Session) onSource(raw json.RawMessage) (any, error) {
	var args dap.SourceArguments
	_ = json.Unmarshal(raw, &args)
	ref := args.SourceReference
	if args.Source != nil && args.Source.SourceReference > 0 {
		ref = args.Source.SourceReference // it wins, says the protocol
	}
	s.mu.Lock()
	if ref <= 0 || ref > len(s.sourceRefs) {
		s.mu.Unlock()
		return nil, fmt.Errorf("no source has the reference %d", ref)
	}
	src := s.sourceRefs[ref-1]
	s.mu.Unlock()
	if err := src.load(); err != nil { // without the lock, as in a stack trace
		return nil, err
	}
	return dap.SourceResponseBody{Content: src.content, MimeType: "text/x-java"}, nil
}
