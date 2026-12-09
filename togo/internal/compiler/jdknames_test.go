package compiler

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/baselines"
)

// jdkNamesFrom reads the table of jdknames.txt off the jmods of the JDK at home.
func jdkNamesFrom(t *testing.T, home string) map[string]jdkClassNames {
	t.Helper()
	jmods, err := filepath.Glob(filepath.Join(home, "jmods", "*.jmod"))
	if err != nil || len(jmods) == 0 {
		t.Fatalf("no jmods under %s: %v", home, err)
	}
	classes := map[string]*ClassFile{}
	for _, jmod := range jmods {
		for _, entry := range readJmodEntries(jmod) {
			if !strings.HasPrefix(entry.Name, "classes/") || !strings.HasSuffix(entry.Name, ".class") ||
				strings.HasSuffix(entry.Name, "module-info.class") {
				continue
			}
			read, err := ReadClassFile(entry.Read())
			if err != nil {
				t.Fatalf("%s: %v", entry.Name, err)
			}
			classes[read.ThisClass] = read
		}
	}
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
				t.Fatalf("%s extends %s, which no jmod holds", read.ThisClass, super)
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
		entry := jdkClassNames{supers: sorted(supers), names: sorted(names), methods: map[string][]int{}}
		for method := range methods {
			entry.methods[method] = nil
		}
		table[name] = entry
	}
	return table
}

// jdkNamesFile writes a table as jdknames.txt holds it.
func jdkNamesFile(releases []int, table map[string]jdkClassNames) string {
	byPackage := map[string][]string{}
	for name, entry := range table {
		cut := strings.LastIndexByte(name, '/')
		pkg, line := name[:cut], " "+name[cut+1:]
		if len(entry.supers) > 0 {
			short := make([]string, len(entry.supers))
			for i, super := range entry.supers {
				if strings.HasPrefix(super, pkg+"/") && !strings.Contains(super[len(pkg)+1:], "/") {
					super = super[len(pkg)+1:]
				}
				short[i] = super
			}
			sort.Strings(short)
			line += ":" + strings.Join(short, ",")
		}
		for _, one := range entry.names {
			line += " " + one
		}
		for _, one := range slices.Sorted(maps.Keys(entry.methods)) {
			line += " " + one
			for i, release := range entry.methods[one] {
				line += string(",@"[min(i, 1)^1]) + strconv.Itoa(release)
			}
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

var javaVersionLine = regexp.MustCompile(`(?m)^JAVA_VERSION="(\d+)`)

// jdknames.txt holds what the jmods of the JDK on PATH say, where that JDK is
// of a release the table was written from. `UPDATE_BASELINES=1` adds what the
// one on PATH says: run it once under each release the table is to know.
func TestJdkNamesAreTheJdks(t *testing.T) {
	jmod := jmodOf("java.base")
	if jmod == "" {
		t.Skip("no JDK with jmods/")
	}
	home := filepath.Dir(filepath.Dir(jmod))
	file, err := os.ReadFile(filepath.Join(home, "release"))
	if err != nil {
		t.Skipf("no release file: %v", err)
	}
	match := javaVersionLine.FindSubmatch(file)
	if match == nil {
		t.Skip("the release file names no JAVA_VERSION")
	}
	release, _ := strconv.Atoi(string(match[1]))
	releases := jdkNamesReleases()
	if !slices.Contains(releases, release) && !baselines.Update {
		t.Skipf("jdknames.txt is of the releases %v, the JDK on PATH is %d", releases, release)
	}
	got := jdkNamesFrom(t, home)
	if baselines.Update {
		both := func(a, b []string) []string {
			return slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(a), b...))))
		}
		// A method is marked with the releases that have it, unless all do:
		// this one has those its classes have.
		had := releases
		if !slices.Contains(releases, release) {
			releases = append(slices.Clone(releases), release)
			slices.Sort(releases)
		}
		merged := map[string]jdkClassNames{}
		for name, entry := range jdkNames() {
			methods := map[string][]int{}
			for method, in := range entry.methods {
				if in == nil {
					in = had
				}
				methods[method] = slices.DeleteFunc(slices.Clone(in), func(one int) bool { return one == release })
			}
			merged[name] = jdkClassNames{supers: entry.supers, names: entry.names, methods: methods}
		}
		for name, entry := range got {
			one := merged[name]
			one.supers, one.names = both(one.supers, entry.supers), both(one.names, entry.names)
			if one.methods == nil {
				one.methods = map[string][]int{}
			}
			for method := range entry.methods {
				one.methods[method] = append(one.methods[method], release)
			}
			merged[name] = one
		}
		for _, entry := range merged {
			for method, in := range entry.methods {
				if slices.Sort(in); slices.Equal(in, releases) {
					entry.methods[method] = nil
				}
			}
		}
		if err := os.WriteFile("jdknames.txt", []byte(jdkNamesFile(releases, merged)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	for name, entry := range got {
		had, ok := jdkNames()[name]
		if !ok {
			t.Fatalf("jdknames.txt does not list %s of JDK %d; run with UPDATE_BASELINES=1", name, release)
		}
		for _, one := range entry.supers {
			if !slices.Contains(had.supers, one) {
				t.Fatalf("jdknames.txt: %s does not extend %s as in JDK %d; run with UPDATE_BASELINES=1", name, one, release)
			}
		}
		for _, one := range entry.names {
			if !slices.Contains(had.names, one) {
				t.Fatalf("jdknames.txt: %s does not hand down %s as in JDK %d; run with UPDATE_BASELINES=1", name, one, release)
			}
		}
		// The methods are exact, as a class compiled for the release reads
		// them.
		for method := range entry.methods {
			if in, ok := had.methods[method]; !ok || !jdkMethodIn(in, release) {
				t.Fatalf("jdknames.txt: %s does not have %s as in JDK %d; run with UPDATE_BASELINES=1", name, method, release)
			}
		}
		for method, in := range had.methods {
			if _, ok := entry.methods[method]; !ok && jdkMethodIn(in, release) {
				t.Fatalf("jdknames.txt: %s has %s, which JDK %d does not; run with UPDATE_BASELINES=1", name, method, release)
			}
		}
	}
}

// A class file of a release after the ones the table knows is told nothing.
func TestJdkNamesAreNotReadForALaterRelease(t *testing.T) {
	newest := uint16(jdkNamesNewest() + 44)
	if !handedDown("java/lang/Runnable", newest, nil, map[string]bool{}, map[string]bool{}) {
		t.Error("the newest release of the table is not answered")
	}
	if handedDown("java/lang/Runnable", newest+1, nil, map[string]bool{}, map[string]bool{}) {
		t.Error("a release after the table's is answered from it")
	}
}

// A method the table has in some of its releases (17, 21 and 25) is one of
// a release as the newest of them not after it has it, of an older one as
// the oldest.
func TestJdkNamesReadAMethodByRelease(t *testing.T) {
	for _, c := range []struct {
		in      []int
		release int
		want    bool
	}{
		{nil, 8, true}, {[]int{21, 25}, 17, false}, {[]int{21, 25}, 21, true}, {[]int{21, 25}, 23, true},
		{[]int{21}, 25, false}, {[]int{21}, 24, true}, {[]int{17}, 11, true}, {[]int{21, 25}, 26, true},
	} {
		if got := jdkMethodIn(c.in, c.release); got != c.want {
			t.Errorf("jdkMethodIn(%v, %d) = %v", c.in, c.release, got)
		}
	}
	if in, ok := jdkNames()["java/util/ArrayList"].methods["addFirst(Ljava/lang/Object;)"]; !ok || !slices.Equal(in, []int{21, 25}) {
		t.Errorf("ArrayList's addFirst is of %v, not 21 and 25", in)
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
