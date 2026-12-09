package compiler

import (
	_ "embed"
	"strconv"
	"strings"
	"sync"
)

// What a class of the JDK hands down to a class that extends it, for the
// decompiler: the names of its member classes and fields. A simple name the
// decompiler writes for an imported class means something else inside a class
// that inherits a member of that name, and the class files being decompiled
// do not hold the JDK's.
//
// jdknames.txt is generated from the jmods of the JDK releases its first line
// names (TestJdkNamesAreTheJdks adds the one on PATH under UPDATE_BASELINES=1)
// and checked in, so that what is decompiled does not depend on the JDK of the
// machine. It holds what any of those releases says: a name one of them hands
// down is taken in a class compiled against it. It lists every public or
// protected class of the `java.`, `javax.` and `org.` packages: a line that
// names a package, then one line per class of it,
//
//	 AbstractList:AbstractCollection,List modCount
//
// which is the class, the classes it extends and implements among those listed
// (one of the same package without it), and the public and protected member
// classes and fields it declares itself - or takes from a class that is not
// listed, a superclass internal to the JDK. `java/lang/Object` declares nothing
// and is left out of every list. Then, by name and erased parameters
// (`compareTo(Ljava/lang/Object;)`), the public and protected instance methods
// whose generic signature gives a parameter a type variable: a class that
// overrides one of them with its type arguments has javac write the bridge.

//go:embed jdknames.txt
var jdkNamesText string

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
	supers, names, methods []string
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
		entry := jdkClassNames{}
		for _, one := range fields[1:] {
			if strings.Contains(one, "(") {
				entry.methods = append(entry.methods, one)
			} else {
				entry.names = append(entry.names, one)
			}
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
