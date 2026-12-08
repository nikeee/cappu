package compiler

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// A refusal says why, and the reason is what the JDK sweep counts the refused
// bodies by. A reason several unrelated places give is a bucket nobody can
// work on (#73, #75), so a reason belongs to one place - but for the ones
// listed here, where every place makes the same check on another way into the
// same construct.
func TestARefusalNamesItsCause(t *testing.T) {
	shared := map[string]int{
		"an enum switch":                  7,
		"a lambda that binds differently": 5,
		"dup of a non-trivial value":      4,
		"stack underflow":                 3,
		"an assignment with a value that could see it on the stack":     3,
		"a lambda without an implementation":                            3,
		"bad invokedynamic reference":                                   2,
		"bad field reference":                                           2,
		"an exception handler that keeps the exception":                 2,
		"an anonymous class with a body of its own":                     2,
		"an anonymous class whose constructor has no code":              2,
		"an anonymous class whose constructor does not decode":          2,
		"an anonymous class holding an enclosing instance with no name": 2,
		"a variable used as both a number and a boolean":                2,
		"a monitor that is not held in a local":                         2,
		"a lambda without a body":                                       2,
		"a lambda that is not a call":                                   2,
		"a concatenation without a recipe":                              2,
		"a variable used as both an int and a %s":                       2,
	}
	files, err := filepath.Glob("decompile*.go")
	if err != nil {
		t.Fatal(err)
	}
	reason := regexp.MustCompile(`bail\("([^"]+)"[,)]`)
	counts := map[string]int{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range reason.FindAllSubmatch(source, -1) {
			counts[string(match[1])]++
		}
	}
	if len(counts) < 100 {
		t.Fatalf("only %d reasons found: the scan does not read the refusals any more", len(counts))
	}
	reasons := make([]string, 0, len(counts))
	for one := range counts {
		reasons = append(reasons, one)
	}
	slices.Sort(reasons)
	for _, one := range reasons {
		if allowed := max(shared[one], 1); counts[one] > allowed {
			t.Errorf("%d places refuse with %q, want %d at most: name the cause of each", counts[one], one, allowed)
		}
	}
	for _, one := range slices.Sorted(maps.Keys(shared)) {
		if counts[one] < shared[one] {
			t.Errorf("%d places refuse with %q, not %d: lower the number here", counts[one], one, shared[one])
		}
	}
	for _, gone := range []string{"unstructured control flow", "values left on the stack", "an unstructured loop"} {
		if counts[gone] > 0 {
			t.Errorf("%q is back: it says nothing about the cause", gone)
		}
	}
}
