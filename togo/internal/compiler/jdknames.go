package compiler

import (
	_ "embed"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// What a class of the JDK hands down to a class that extends it, for the
// decompiler: the names of its member classes and fields, and its generic
// methods. A simple name the decompiler writes for an imported class means
// something else inside a class that inherits a member of that name, a method
// whose parameter takes a type variable has javac write the bridges a class
// overriding it needs, and the class files being decompiled do not hold the
// JDK's.
//
// jdknames.txt is generated from the jmods of the JDK releases its first line
// names (TestJdkNamesAreTheJdks adds the one on PATH under UPDATE_BASELINES=1)
// and checked in, so that what is decompiled does not depend on the JDK of the
// machine. It holds what any of those releases says: a name one of them hands
// down is taken in a class compiled against it. It lists every public or
// protected class of the `java.`, `javax.` and `org.` packages: a line that
// names a package, then one line per class of it,
//
//	 ArrayList:AbstractList,List,... modCount add(Ljava/lang/Object;) addFirst(Ljava/lang/Object;)@21,25
//
// which is the class, the classes it extends and implements among those listed
// (one of the same package without it), and the public and protected member
// classes and fields it declares itself - or takes from a type that is not
// listed, a superclass internal to the JDK. `java/lang/Object` declares nothing
// and is left out of every list. Then, by name and erased parameters, the
// public and protected instance methods it declares or takes from a type not
// listed whose generic signature gives a parameter a type variable, also in a
// type argument or the method's own: as declaresAbove asks a sibling's. A
// method not all of the releases have is marked with those that do
// (`@21,25`), of which a class compiled for a release reads the newest not
// after it, or the oldest (jdkMethodIn).

//go:embed jdknames.txt
var jdkNamesText string

// jdkMethodIn reports whether a method the table has in releases (nil for
// all of its) is one of release: as the newest of the table's releases not
// after it has it, or for an older release, the oldest.
func jdkMethodIn(releases []int, release int) bool {
	if releases == nil {
		return true
	}
	all := jdkNamesReleases()
	at := all[0]
	for _, one := range all {
		if one <= release {
			at = one
		}
	}
	return slices.Contains(releases, at)
}

// jdkNamesReleases are the JDK releases the table was written from.
func jdkNamesReleases() []int {
	header, _, _ := strings.Cut(jdkNamesText, "\n")
	var releases []int
	for _, one := range strings.Fields(strings.TrimPrefix(header, "# JDK")) {
		if release, err := strconv.Atoi(one); err == nil {
			releases = append(releases, release)
		}
	}
	return releases
}

// jdkNamesNewest is the newest of them.
var jdkNamesNewest = sync.OnceValue(func() int {
	newest := 0
	for _, release := range jdkNamesReleases() {
		newest = max(newest, release)
	}
	return newest
})

type jdkClassNames struct {
	supers, names []string
	// methods are the generic methods by name and erased parameters, each
	// with the table's releases that have it, nil for all of them.
	methods map[string][]int
}

var jdkNames = sync.OnceValue(func() map[string]jdkClassNames {
	table := map[string]jdkClassNames{}
	pkg := ""
	for _, line := range strings.Split(jdkNamesText, "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		if line[0] != ' ' {
			pkg = line + "/"
			continue
		}
		fields := strings.Fields(line)
		name, supers, _ := strings.Cut(fields[0], ":")
		entry := jdkClassNames{methods: map[string][]int{}}
		for _, one := range fields[1:] {
			method, in, marked := strings.Cut(one, "@")
			if !strings.Contains(method, "(") {
				entry.names = append(entry.names, one)
				continue
			}
			var releases []int
			for _, release := range strings.Split(in, ",") {
				if number, err := strconv.Atoi(release); marked && err == nil {
					releases = append(releases, number)
				}
			}
			entry.methods[method] = releases
		}
		if supers != "" {
			for _, one := range strings.Split(supers, ",") {
				if !strings.Contains(one, "/") {
					one = pkg + one
				}
				entry.supers = append(entry.supers, one)
			}
		}
		table[pkg+name] = entry
	}
	return table
})
