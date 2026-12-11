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
// jdknames.txt is generated from lib/ct.sym of a JDK, which holds the API of
// the releases javac's --release takes, its own perhaps not (JDK 21's holds
// 8 to 20). TestJdkNamesAreTheJdks writes it under UPDATE_BASELINES=1, from a
// JDK whose ct.sym holds every release the table does, and it is checked in,
// so that what is decompiled does not depend on the JDK of the machine. Its
// first line names the releases. It lists every public or protected class of
// the `java.`, `javax.` and `org.` packages: a line that names a package,
// then one line per class of it,
//
//	 SequencedMap<@21-25:Map putFirst(Ljava/lang/Object;Ljava/lang/Object;) putLast(Ljava/lang/Object;Ljava/lang/Object;)
//
// which is the class, a `<` where it has type parameters in any release
// (`javax.xml.crypto.NodeSetData` from 9), with the releases that have it
// where not all do, the classes it extends and implements among those listed
// (one of the same package without it), and the public and protected member
// classes and fields it declares itself - or takes from a type that is not
// listed, a superclass internal to the JDK - in any release: a name one of
// them hands down is taken in a class compiled against it. `java/lang/Object`
// declares nothing and is left out of every list. Then, by name and erased
// parameters, the public and protected instance methods it declares or takes
// from a type not listed whose generic signature gives a parameter a type
// variable, also in a type argument or the method's own: as declaresAbove
// asks a sibling's. A supertype or a method not all of the class's releases
// have is marked with those that do (`ScheduledExecutorService@25`): they are
// read for the release a class was compiled for, an older one than the
// table's as its oldest, a newer one as its newest (jdkRelease).

//go:embed jdknames.txt
var jdkNamesText string

// jdkNamesReleases are the JDK releases the table was written for.
var jdkNamesReleases = sync.OnceValue(func() []int {
	header, _, _ := strings.Cut(jdkNamesText, "\n")
	var releases []int
	for _, one := range strings.Fields(strings.TrimPrefix(header, "# JDK")) {
		if release, err := strconv.Atoi(one); err == nil {
			releases = append(releases, release)
		}
	}
	return releases
})

// jdkNamesNewest is the newest of them.
var jdkNamesNewest = sync.OnceValue(func() int {
	return slices.Max(jdkNamesReleases())
})

// jdkRelease is the table's release a class file of that major version reads:
// its own, or the table's oldest or newest outside them.
func jdkRelease(major uint16) int {
	return min(max(int(major)-44, slices.Min(jdkNamesReleases())), jdkNamesNewest())
}

type jdkClassNames struct {
	// supers are the class's supertypes in any release, names what it hands
	// down in any.
	supers, names []string
	// in are the releases that have the class, nil for all of the table's;
	// superIn and methods are, by supertype and by generic method (its name
	// and erased parameters), the releases of those that have it, nil for all
	// of in.
	in      []int
	superIn map[string][]int
	methods map[string][]int
	// generic is set on a class with type parameters in any release.
	generic bool
}

// releaseOf is the release a class the table lists in `in` is read as of
// for a class file of release: that one where the class is in it; else the
// newest before it, as for a library's `javax.xml.bind` after 10, which
// in jakarta.xml.bind-api 2.3.3 has the API of the JDK's last one (jaxb-api
// 2.2.12 has 8's); else, for a class the JDK gained after it,
// which a class file compiled without --release names, the newest, as the
// JDK that compiled it had the class, if not always its newest API, and a
// recompile against a JDK that has it reads that JDK's. One compiled against
// a library that has the class is read so too, which is a guess there.
func releaseOf(in []int, release int) int {
	if inReleases(in, release) {
		return release
	}
	at := in[len(in)-1]
	for _, one := range in {
		if one <= release {
			at = one
		}
	}
	return at
}

// inReleases reports whether release is one of in, nil for all.
func inReleases(in []int, release int) bool {
	return in == nil || slices.Contains(in, release)
}

// hasMethod reports whether the class has the generic method in release.
func (entry jdkClassNames) hasMethod(method string, release int) bool {
	in, ok := entry.methods[method]
	return ok && inReleases(entry.in, release) && inReleases(in, release)
}

// supersIn are the class's supertypes in release.
func (entry jdkClassNames) supersIn(release int) []string {
	if !inReleases(entry.in, release) {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(entry.supers), func(super string) bool { return !inReleases(entry.superIn[super], release) })
}

// parseReleases reads a list of releases and ranges of them (`9,17-25`).
func parseReleases(text string) []int {
	var releases []int
	for _, one := range strings.Split(text, ",") {
		from, to, ranged := strings.Cut(one, "-")
		first, err := strconv.Atoi(from)
		last, err2 := strconv.Atoi(to)
		if err != nil || ranged && err2 != nil {
			panic("jdknames.txt: no releases " + text)
		}
		if !ranged {
			last = first
		}
		for release := first; release <= last; release++ {
			releases = append(releases, release)
		}
	}
	return releases
}

var jdkNames = sync.OnceValue(func() map[string]jdkClassNames {
	return parseJdkNames(jdkNamesText)
})

// parseJdkNames reads a table as jdknames.txt holds it.
func parseJdkNames(text string) map[string]jdkClassNames {
	table := map[string]jdkClassNames{}
	pkg := ""
	for _, line := range strings.Split(text, "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		if line[0] != ' ' {
			pkg = line + "/"
			continue
		}
		fields := strings.Fields(line)
		head, supers, _ := strings.Cut(fields[0], ":")
		name, in, marked := strings.Cut(head, "@")
		name, generic := strings.CutSuffix(name, "<")
		entry := jdkClassNames{superIn: map[string][]int{}, methods: map[string][]int{}, generic: generic}
		if marked {
			entry.in = parseReleases(in)
		}
		for _, one := range fields[1:] {
			if !strings.Contains(one, "(") {
				entry.names = append(entry.names, one)
				continue
			}
			method, in, marked := strings.Cut(one, "@")
			entry.methods[method] = nil
			if marked {
				entry.methods[method] = parseReleases(in)
			}
		}
		// A release list holds commas too (`@9,17-25`): what follows one
		// that begins with a digit is still the supertype's mark, as a
		// class's name never does.
		var marks []string
		for _, one := range strings.Split(supers, ",") {
			if len(marks) > 0 && one != "" && one[0] >= '0' && one[0] <= '9' {
				marks[len(marks)-1] += "," + one
				continue
			}
			marks = append(marks, one)
		}
		if supers != "" {
			for _, one := range marks {
				super, in, marked := strings.Cut(one, "@")
				if !strings.Contains(super, "/") {
					super = pkg + super
				}
				entry.supers = append(entry.supers, super)
				if marked {
					entry.superIn[super] = parseReleases(in)
				}
			}
		}
		table[pkg+name] = entry
	}
	return table
}
