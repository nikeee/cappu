package compiler

import (
	"archive/zip"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/baselines"
)

// ctSymClasses are the classes lib/ct.sym of a JDK holds for each release
// its javac's --release takes, by internal name: an entry
// `9ABC/java.base/java/util/List.sig` is the class of releases 9 to 12.
func ctSymClasses(t *testing.T, path string) map[int]map[string]*ClassFile {
	t.Helper()
	archive, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archive.Close() }()
	out := map[int]map[string]*ClassFile{}
	for _, file := range archive.File {
		dir, rest, ok := strings.Cut(file.Name, "/")
		if !ok || !strings.HasSuffix(rest, ".sig") || strings.HasSuffix(rest, "module-info.sig") ||
			strings.Trim(dir, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
			continue
		}
		in, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(in)
		in.Close()
		if err != nil {
			t.Fatal(err)
		}
		read, err := ReadClassFile(b)
		if err != nil {
			t.Fatalf("%s: %v", file.Name, err)
		}
		for _, letter := range dir {
			release := int(letter - '0')
			if letter >= 'A' {
				release = int(letter-'A') + 10
			}
			if out[release] == nil {
				out[release] = map[string]*ClassFile{}
			}
			out[release][read.ThisClass] = read
		}
	}
	return out
}

// jdkNamesOf is the table of one release, of its classes: every generic
// method in it, unmarked.
func jdkNamesOf(t *testing.T, classes map[string]*ClassFile) map[string]jdkClassNames {
	t.Helper()
	const reachable = accPublic | accProtected
	// accessible: public or protected, and so is every class around it.
	var accessible func(name string) bool
	accessible = func(name string) bool {
		read := classes[name]
		if read == nil {
			return false
		}
		cut := strings.LastIndexByte(name, '$')
		if cut < 0 {
			return read.Flags&accPublic != 0
		}
		outer := classes[name[:cut]]
		if outer == nil {
			return false
		}
		flags, declared := memberClasses(outer)[name[cut+1:]]
		return declared && flags&reachable != 0 && accessible(name[:cut])
	}
	listed := func(name string) bool {
		return (strings.HasPrefix(name, "java/") || strings.HasPrefix(name, "javax/") || strings.HasPrefix(name, "org/")) && accessible(name)
	}
	own := func(read *ClassFile, into, methods map[string]bool) {
		for _, field := range read.Fields {
			if field.Flags&reachable != 0 {
				into[field.Name] = true
			}
		}
		for simple, flags := range memberClasses(read) {
			if flags&reachable != 0 {
				into[simple] = true
			}
		}
		for _, method := range read.Methods {
			if method.Flags&reachable != 0 && method.Flags&(accStatic|accBridge|accSynthetic) == 0 && method.Name != "<init>" &&
				takesTypeVariable(SignatureOf(method.Attributes, read.Pool)) {
				methods[method.Name+method.Descriptor[:strings.IndexByte(method.Descriptor, ')')+1]] = true
			}
		}
	}
	// A supertype that is not listed hands its names, and the listed classes
	// above it, to the class that is.
	var above func(read *ClassFile, supers, names, methods map[string]bool)
	above = func(read *ClassFile, supers, names, methods map[string]bool) {
		for _, super := range append([]string{read.SuperClass}, read.Interfaces...) {
			switch {
			case super == "" || super == "java/lang/Object":
			case listed(super):
				supers[super] = true
			case classes[super] == nil:
				t.Fatalf("%s extends %s, which ct.sym does not hold", read.ThisClass, super)
			default:
				own(classes[super], names, methods)
				above(classes[super], supers, names, methods)
			}
		}
	}
	sorted := func(set map[string]bool) []string { return slices.Sorted(maps.Keys(set)) }
	table := map[string]jdkClassNames{}
	for name, read := range classes {
		if !listed(name) {
			continue
		}
		supers, names, methods := map[string]bool{}, map[string]bool{}, map[string]bool{}
		own(read, names, methods)
		above(read, supers, names, methods)
		entry := jdkClassNames{supers: sorted(supers), names: sorted(names), methods: map[string][]int{},
			generic: strings.HasPrefix(SignatureOf(read.Attributes, read.Pool), "<")}
		for method := range methods {
			entry.methods[method] = nil
		}
		table[name] = entry
	}
	return table
}

// jdkNamesMerged is the table of the tables of each release: a class marked
// with the releases that have it, a supertype or a method with those of the
// class's that have it, a name the class hands down in any.
func jdkNamesMerged(releases []int, byRelease map[int]map[string]jdkClassNames) map[string]jdkClassNames {
	in, superIn, methodIn, names := map[string][]int{}, map[string]map[string][]int{}, map[string]map[string][]int{}, map[string]map[string]bool{}
	generic := map[string]bool{}
	for _, release := range releases {
		for name, entry := range byRelease[release] {
			if in[name] == nil {
				superIn[name], methodIn[name], names[name] = map[string][]int{}, map[string][]int{}, map[string]bool{}
			}
			in[name] = append(in[name], release)
			generic[name] = generic[name] || entry.generic
			for _, super := range entry.supers {
				superIn[name][super] = append(superIn[name][super], release)
			}
			for method := range entry.methods {
				methodIn[name][method] = append(methodIn[name][method], release)
			}
			for _, one := range entry.names {
				names[name][one] = true
			}
		}
	}
	table := map[string]jdkClassNames{}
	for name, classIn := range in {
		entry := jdkClassNames{names: slices.Sorted(maps.Keys(names[name])), superIn: map[string][]int{}, methods: map[string][]int{},
			generic: generic[name]}
		if !slices.Equal(classIn, releases) {
			entry.in = classIn
		}
		for super, at := range superIn[name] {
			entry.supers = append(entry.supers, super)
			if !slices.Equal(at, classIn) {
				entry.superIn[super] = at
			}
		}
		slices.Sort(entry.supers)
		for method, at := range methodIn[name] {
			entry.methods[method] = nil
			if !slices.Equal(at, classIn) {
				entry.methods[method] = at
			}
		}
		table[name] = entry
	}
	return table
}

// releasesText writes releases as jdknames.txt holds them, a run of them as a
// range (`9,17-25`).
func releasesText(releases []int) string {
	var parts []string
	for i := 0; i < len(releases); i++ {
		first := releases[i]
		for i+1 < len(releases) && releases[i+1] == releases[i]+1 {
			i++
		}
		part := strconv.Itoa(first)
		if releases[i] != first {
			part += "-" + strconv.Itoa(releases[i])
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ",")
}

// jdkNamesFile writes a table as jdknames.txt holds it.
func jdkNamesFile(releases []int, table map[string]jdkClassNames) string {
	marked := func(text string, in []int) string {
		if in == nil {
			return text
		}
		return text + "@" + releasesText(in)
	}
	byPackage := map[string][]string{}
	for name, entry := range table {
		cut := strings.LastIndexByte(name, '/')
		simple := name[cut+1:]
		if entry.generic {
			simple += "<"
		}
		pkg, line := name[:cut], " "+marked(simple, entry.in)
		if len(entry.supers) > 0 {
			short := make([]string, len(entry.supers))
			for i, super := range entry.supers {
				written := super
				if strings.HasPrefix(super, pkg+"/") && !strings.Contains(super[len(pkg)+1:], "/") {
					written = super[len(pkg)+1:]
				}
				short[i] = marked(written, entry.superIn[super])
			}
			sort.Strings(short)
			line += ":" + strings.Join(short, ",")
		}
		for _, one := range entry.names {
			line += " " + one
		}
		for _, one := range slices.Sorted(maps.Keys(entry.methods)) {
			line += " " + marked(one, entry.methods[one])
		}
		byPackage[pkg] = append(byPackage[pkg], line)
	}
	var out strings.Builder
	out.WriteString("# JDK")
	for _, release := range releases {
		out.WriteString(" " + strconv.Itoa(release))
	}
	out.WriteString("\n")
	for _, pkg := range slices.Sorted(maps.Keys(byPackage)) {
		sort.Strings(byPackage[pkg])
		out.WriteString(pkg + "\n" + strings.Join(byPackage[pkg], "\n") + "\n")
	}
	return out.String()
}

// javaHome is the JDK of JAVA_HOME, or of the javac on PATH, "" for none.
func javaHome() string {
	if home := os.Getenv("JAVA_HOME"); home != "" {
		return home
	}
	javac, err := exec.LookPath("javac")
	if err != nil {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(javac)
	if err != nil {
		return ""
	}
	return filepath.Dir(filepath.Dir(resolved))
}

// jdknames.txt holds what lib/ct.sym of the JDK (javaHome) says of each
// release from 8 up to the table's newest, exactly but for the names, which
// are those of any release, and the mark of a class with type parameters,
// which is one of a release the table lists the class in: checked where
// ct.sym holds every one of them, as an older JDK's may lack the release a
// class gained them in. A newer release ct.sym holds is logged: the table
// reads class files of it as of its newest, and answers no names for them
// but which of its classes are nested, until it is updated under that JDK.
// `UPDATE_BASELINES=1` writes it anew from that JDK, whose ct.sym has to hold
// every release the table does.
func TestJdkNamesAreTheJdks(t *testing.T) {
	sym := filepath.Join(javaHome(), "lib", "ct.sym")
	if _, err := os.Stat(sym); javaHome() == "" || err != nil {
		t.Skip("no JDK with lib/ct.sym")
	}
	classes := ctSymClasses(t, sym)
	releases := slices.Sorted(maps.Keys(classes))
	byRelease := map[int]map[string]jdkClassNames{}
	for _, release := range releases {
		byRelease[release] = jdkNamesOf(t, classes[release])
	}
	if baselines.Update {
		for _, release := range jdkNamesReleases() {
			if !slices.Contains(releases, release) {
				t.Fatalf("%s does not hold release %d, which jdknames.txt does: update it under a JDK whose ct.sym holds them all",
					sym, release)
			}
		}
		if err := os.WriteFile("jdknames.txt", []byte(jdkNamesFile(releases, jdkNamesMerged(releases, byRelease))), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	update := "; run with UPDATE_BASELINES=1"
	for _, release := range releases {
		// JDK 25's ct.sym, which wrote the table, holds none before 8.
		if !slices.Contains(jdkNamesReleases(), release) {
			if release > jdkNamesNewest() {
				t.Logf("%s holds release %d, newer than jdknames.txt's newest, as of which class files of it are read%s",
					sym, release, update)
			} else if release >= 8 {
				t.Fatalf("jdknames.txt does not know release %d, which %s holds%s", release, sym, update)
			}
			continue
		}
		got := byRelease[release]
		for name, entry := range got {
			had, ok := jdkNames()[name]
			if !ok || !inReleases(had.in, release) {
				t.Fatalf("jdknames.txt does not list %s of release %d%s", name, release, update)
			}
			if entry.generic && !had.generic {
				t.Fatalf("jdknames.txt: %s is not generic as in release %d%s", name, release, update)
			}
			if supers := slices.Sorted(slices.Values(had.supersIn(release))); !slices.Equal(supers, entry.supers) {
				t.Fatalf("jdknames.txt: %s extends %v in release %d, not %v%s", name, supers, release, entry.supers, update)
			}
			for _, one := range entry.names {
				if !slices.Contains(had.names, one) {
					t.Fatalf("jdknames.txt: %s does not hand down %s as in release %d%s", name, one, release, update)
				}
			}
			for method := range entry.methods {
				if !had.hasMethod(method, release) {
					t.Fatalf("jdknames.txt: %s does not have %s in release %d%s", name, method, release, update)
				}
			}
			for method := range had.methods {
				if _, ok := entry.methods[method]; !ok && had.hasMethod(method, release) {
					t.Fatalf("jdknames.txt: %s has %s, which release %d does not%s", name, method, release, update)
				}
			}
		}
		for name, had := range jdkNames() {
			if _, ok := got[name]; !ok && inReleases(had.in, release) {
				t.Fatalf("jdknames.txt lists %s, which release %d does not have%s", name, release, update)
			}
		}
	}
	for name, had := range jdkNames() {
		held, generic := true, false
		for _, release := range jdkNamesReleases() {
			if inReleases(had.in, release) {
				entry, ok := byRelease[release][name]
				held, generic = held && ok, generic || ok && entry.generic
			}
		}
		if had.generic && held && !generic {
			t.Fatalf("jdknames.txt: %s has type parameters in no release%s", name, update)
		}
	}
}

// The table reads back as it is written, its release lists and marks with
// it: a run of releases as a range, others with commas (`@9,17-25`), also on
// a supertype, whose list is of commas too. Merged from what each release
// has, it is itself again.
func TestJdkNamesWriteAndReadBack(t *testing.T) {
	if got := jdkNamesFile(jdkNamesReleases(), jdkNames()); got != jdkNamesText {
		t.Error("jdknames.txt written back from what it reads is another text")
	}
	releases := jdkNamesReleases()
	byRelease := map[int]map[string]jdkClassNames{}
	for _, release := range releases {
		byRelease[release] = map[string]jdkClassNames{}
		for name, entry := range jdkNames() {
			if !inReleases(entry.in, release) {
				continue
			}
			one := jdkClassNames{supers: slices.Sorted(slices.Values(entry.supersIn(release))), names: entry.names,
				methods: map[string][]int{}, generic: entry.generic}
			for method := range entry.methods {
				if entry.hasMethod(method, release) {
					one.methods[method] = nil
				}
			}
			byRelease[release][name] = one
		}
	}
	if got := jdkNamesFile(releases, jdkNamesMerged(releases, byRelease)); got != jdkNamesText {
		t.Error("jdknames.txt merged from what each release has is another text")
	}
	table := map[string]jdkClassNames{"p/A": {in: []int{9, 17, 18}, supers: []string{"p/B", "q/C"},
		superIn: map[string][]int{"p/B": {9, 17}}, names: []string{"N"},
		methods: map[string][]int{"m(Ljava/lang/Object;)": {9, 18}, "n()": nil}, generic: true}}
	text := jdkNamesFile([]int{8, 9, 17, 18}, table)
	if !strings.Contains(text, " A<@9,17-18:B@9,17,q/C N m(Ljava/lang/Object;)@9,18 n()") {
		t.Errorf("a table is written:\n%s", text)
	}
	if got := parseJdkNames(text); !reflect.DeepEqual(got, table) {
		t.Errorf("%s reads back as %+v", text, got)
	}
	// What each release has merges into the marks of the releases that have
	// it, the names and the type parameters of any.
	merged := jdkNamesMerged([]int{8, 9, 17, 18}, map[int]map[string]jdkClassNames{
		8:  {"p/A": {supers: []string{"q/C"}, names: []string{"M"}, methods: map[string][]int{}}},
		9:  {"p/A": {supers: []string{"p/B", "q/C"}, names: []string{"N"}, methods: map[string][]int{"m()": nil}}},
		17: {"p/A": {supers: []string{"p/B", "q/C"}, methods: map[string][]int{"n()": nil}, generic: true}},
		18: {"p/A": {supers: []string{"q/C"}, methods: map[string][]int{"m()": nil, "n()": nil}}},
	})
	want := map[string]jdkClassNames{"p/A": {supers: []string{"p/B", "q/C"}, superIn: map[string][]int{"p/B": {9, 17}},
		names: []string{"M", "N"}, methods: map[string][]int{"m()": {9, 18}, "n()": {17, 18}}, generic: true}}
	if !reflect.DeepEqual(merged, want) {
		t.Errorf("merged as %+v", merged)
	}
}

// A class file of a release after the ones the table knows is told nothing,
// nor one asking for a class its release does not have.
func TestJdkNamesAreNotReadForALaterRelease(t *testing.T) {
	newest := uint16(jdkNamesNewest() + 44)
	if !handedDown("java/lang/Runnable", newest, nil, map[string]bool{}, map[string]bool{}) {
		t.Error("the newest release of the table is not answered")
	}
	if handedDown("java/lang/Runnable", newest+1, nil, map[string]bool{}, map[string]bool{}) {
		t.Error("a release after the table's is answered from it")
	}
	// XmlAdapter is the JDK's up to 10, a library's after.
	adapter := "javax/xml/bind/annotation/adapters/XmlAdapter"
	if !handedDown(adapter, 52, nil, map[string]bool{}, map[string]bool{}) {
		t.Error("a class of release 8 is not answered for it")
	}
	if handedDown(adapter, 61, nil, map[string]bool{}, map[string]bool{}) {
		t.Error("a class release 17 does not have is answered from the table")
	}
}

// The table reads a class's generic methods for the release a class was
// compiled for, and a class outside its releases as declaring and reaching
// none (reachesGenericJDK); declaresAbove asks it for the release releaseOf
// says: that one, else the newest before it, else the newest.
func TestJdkNamesReadAMethodByRelease(t *testing.T) {
	schedule := "schedule(Ljava/util/concurrent/Callable;JLjava/util/concurrent/TimeUnit;)"
	for _, c := range []struct {
		class, method string
		release       int
		want          bool
	}{
		{"java/util/ArrayList", "addFirst(Ljava/lang/Object;)", 17, false},
		{"java/util/ArrayList", "addFirst(Ljava/lang/Object;)", 21, true},
		{"java/util/concurrent/ForkJoinPool", schedule, 21, false},
		{"java/util/concurrent/ForkJoinPool", schedule, 25, true},
		{"java/util/stream/Gatherer$Downstream", "push(Ljava/lang/Object;)", 24, true},
		{"java/util/concurrent/CompletableFuture", "completeOnTimeout(Ljava/lang/Object;JLjava/util/concurrent/TimeUnit;)", 8, false},
		{"java/util/concurrent/CompletableFuture", "completeOnTimeout(Ljava/lang/Object;JLjava/util/concurrent/TimeUnit;)", 9, true},
		{"java/util/SequencedCollection", "addFirst(Ljava/lang/Object;)", 17, false},
		{"java/util/SequencedCollection", "add(Ljava/lang/Object;)", 17, false},
		{"java/util/SequencedCollection", "add(Ljava/lang/Object;)", 21, true},
		{"java/lang/Comparable", "compareTo(Ljava/lang/Object;)", jdkRelease(50), true},
		{"java/util/ArrayList", "addFirst(Ljava/lang/Object;)", jdkRelease(99), true},
	} {
		if got := reachesGenericJDK(c.class, c.method, c.release); got != c.want {
			t.Errorf("%s %s in %d: %v", c.class, c.method, c.release, got)
		}
	}
	if jdkRelease(52) != 8 || jdkRelease(44+17) != 17 || jdkRelease(50) != 8 || jdkRelease(99) != jdkNamesNewest() {
		t.Error("jdkRelease reads a class file's release wrong")
	}
	for _, c := range []struct {
		in            []int
		release, want int
	}{
		{nil, 17, 17}, {[]int{8, 9, 10}, 9, 9}, {[]int{8, 9, 10}, 17, 10}, {[]int{9, 10, 11}, 8, 11},
		{[]int{9, 17, 18}, 12, 9}, {[]int{9, 10, 17, 18}, 12, 10}, {[]int{9, 17, 18}, 20, 18},
	} {
		if got := releaseOf(c.in, c.release); got != c.want {
			t.Errorf("releaseOf(%v, %d) = %d, want %d", c.in, c.release, got, c.want)
		}
	}
}

// A class compiled for 17 sees ForkJoinPool below AbstractExecutorService
// only, one compiled for 25 below ScheduledExecutorService too; SequencedMap
// is not known before 21.
func TestJdkNamesReachTheSupertypesOfTheRelease(t *testing.T) {
	pool, scheduled := "java/util/concurrent/ForkJoinPool", "java/util/concurrent/ScheduledExecutorService"
	for _, c := range []struct {
		major              uint16
		class, want        string
		reached, wantKnown bool
	}{
		{61, pool, scheduled, false, true},
		{69, pool, scheduled, true, true},
		{61, pool, "java/util/concurrent/ExecutorService", true, true},
		{61, "java/util/SequencedMap", "java/util/Map", false, false},
		{65, "java/util/SequencedMap", "java/util/Map", true, true},
	} {
		d := &bodyDecompiler{classFile: &ClassFile{Major: c.major}}
		if reached, known := d.reaches(c.class, c.want); reached != c.reached || known != c.wantKnown {
			t.Errorf("%s reaches %s for major %d: %v, %v", c.class, c.want, c.major, reached, known)
		}
	}
}

func TestJdkNamesKnowWhatAClassHandsDown(t *testing.T) {
	cases := []struct {
		class  string
		has    []string
		hasNot []string
	}{
		{"java/util/HashMap", []string{"Entry", "SimpleEntry"}, []string{"Node", "table"}},
		{"java/util/ArrayList", []string{"modCount"}, []string{"elementData"}},
		{"java/lang/Thread", []string{"State", "Builder", "MAX_PRIORITY", "UncaughtExceptionHandler"}, nil},
		{"javax/swing/JPanel", []string{"TOP_ALIGNMENT", "AccessibleJPanel", "ui"}, nil},
		{"java/lang/Runnable", nil, []string{"run"}},
	}
	for _, c := range cases {
		names := map[string]bool{}
		if !handedDown(c.class, 65, nil, names, map[string]bool{}) {
			t.Errorf("%s is not known", c.class)
			continue
		}
		for _, one := range c.has {
			if !names[one] {
				t.Errorf("%s does not hand down %s", c.class, one)
			}
		}
		for _, one := range c.hasNot {
			if names[one] {
				t.Errorf("%s hands down %s", c.class, one)
			}
		}
	}
	if handedDown("com/example/Unknown", 65, nil, map[string]bool{}, map[string]bool{}) {
		t.Error("a class nothing knows is said to hand down nothing")
	}
}
