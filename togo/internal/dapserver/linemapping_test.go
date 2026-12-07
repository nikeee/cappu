package dapserver

import (
	"testing"

	"github.com/nikeee/cappu/internal/jdwp"
)

func lines(pairs ...[2]int) []jdwp.LineTableEntry {
	out := make([]jdwp.LineTableEntry, len(pairs))
	for i, p := range pairs {
		out[i] = jdwp.LineTableEntry{LineCodeIndex: uint64(p[0]), LineNumber: int32(p[1])}
	}
	return out
}

func anyLine(int32) bool { return true }
func noLine(int32) bool  { return false }

func TestLocationsOnLine(t *testing.T) {
	methods := []MethodLines{{MethodID: 1, Lines: lines([2]int{0, 3}, [2]int{5, 4}, [2]int{12, 6})}}
	got := LocationsOnLine(methods, 4)
	if len(got) != 1 || got[0] != (ResolvedLocation{1, 5, 4}) {
		t.Fatalf("got %+v", got)
	}
	if got := LocationsOnLine(methods, 5); got != nil {
		t.Fatalf("line 5 has no code, got %+v", got)
	}
}

// A line with code in two methods (a lambda and the method around it) binds in
// both, each at its lowest code index for the line.
func TestLocationsOnLineEveryMethod(t *testing.T) {
	methods := []MethodLines{
		{MethodID: 1, Lines: lines([2]int{20, 8}, [2]int{9, 8}, [2]int{0, 7})},
		{MethodID: 2, Lines: lines([2]int{4, 8})},
		{MethodID: 3, Lines: lines([2]int{0, 12})},
	}
	got := LocationsOnLine(methods, 8)
	if len(got) != 2 || got[0] != (ResolvedLocation{1, 9, 8}) || got[1] != (ResolvedLocation{2, 4, 8}) {
		t.Fatalf("got %+v", got)
	}
}

func TestNextLine(t *testing.T) {
	methods := []MethodLines{{MethodID: 1, Lines: lines([2]int{0, 3}, [2]int{5, 4}, [2]int{20, 9}, [2]int{12, 6})}}
	if got, ok := NextLine(methods, 4, anyLine); !ok || got != 6 { // strictly after the request
		t.Fatalf("got %d ok %v", got, ok)
	}
	if _, ok := NextLine(methods, 9, anyLine); ok {
		t.Fatal("nothing after the last line")
	}
}

// A line without code never moves into another method: line 5 sits between
// method 1 (lines 3-4, 10) and method 2 (lines 6-7), and only method 1's lines
// are in its method.
func TestNextLineNeverMovesIntoAnotherMethod(t *testing.T) {
	methods := []MethodLines{
		{MethodID: 1, Lines: lines([2]int{0, 3}, [2]int{8, 4}, [2]int{12, 10})},
		{MethodID: 2, Lines: lines([2]int{0, 6}, [2]int{4, 7})},
	}
	inMethod1 := func(line int32) bool { return line == 3 || line == 4 || line == 10 }
	if got, ok := NextLine(methods, 5, inMethod1); !ok || got != 10 { // skips method 2's lines 6 and 7
		t.Fatalf("got %d ok %v", got, ok)
	}
	if _, ok := NextLine(methods, 5, noLine); ok {
		t.Fatal("a line in no method must stay unresolved")
	}
}

func TestSameMethod(t *testing.T) {
	src := "class A {\n" + // 1
		"  int f = 1;\n" + // 2
		"\n" + // 3
		"  // doc\n" + // 4
		"  void m() {\n" + // 5
		"\n" + // 6
		"    run(() -> {\n" + // 7
		"\n" + // 8
		"      a();\n" + // 9
		"    });\n" + // 10
		"    Object o = new Object() {\n" + // 11
		"\n" + // 12
		"      public String toString() {\n" + // 13
		"        return \"\";\n" + // 14
		"      }\n" + // 15
		"    };\n" + // 16
		"    b();\n" + // 17
		"  }\n" + // 18
		"\n" + // 19
		"  A() {\n" + // 20
		"    c();\n" + // 21
		"  }\n" + // 22
		"  static {\n" + // 23
		"    d();\n" + // 24
		"  }\n" + // 25
		"}\n" // 26
	scopes := parseSourceScopes(src)
	cases := []struct {
		a, b int32
		want bool
	}{
		{5, 7, true},    // header of m -> the line that starts the lambda
		{6, 17, true},   // blank line in m -> a later statement of m
		{6, 9, false},   // m -> lambda body
		{8, 9, true},    // inside the lambda
		{8, 17, false},  // lambda -> m
		{6, 11, true},   // both start in m
		{12, 14, false}, // anonymous class body -> its method
		{13, 14, true},  // header of toString -> its statement
		{14, 17, false}, // toString -> m
		{3, 9, false},   // class body -> anything
		{4, 17, false},  // comment above m is not in m
		{19, 21, false}, // between members -> constructor
		{20, 21, true},  // constructor
		{23, 24, true},  // initializer block
		{18, 21, false}, // closing brace of m -> constructor
		{17, 18, true},  // the closing brace still belongs to m
		{0, 1, false},
		{99, 100, false},
		// A line that opens another body after its first character can hold
		// that body's code, so it never moves: the lambda (7) and the anonymous
		// class (11) start in m.
		{7, 17, false},
		{11, 17, false},
	}
	for _, c := range cases {
		if got := scopes.sameMethod(c.a, c.b); got != c.want {
			t.Errorf("sameMethod(%d, %d) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestSignatureToType(t *testing.T) {
	cases := map[string]string{
		"I":                  "int",
		"Z":                  "boolean",
		"Ljava/lang/String;": "java.lang.String",
		"[I":                 "int[]",
		"[[Ljava/util/List;": "java.util.List[][]",
	}
	for sig, want := range cases {
		if got := SignatureToType(sig); got != want {
			t.Errorf("SignatureToType(%q) = %q, want %q", sig, got, want)
		}
	}
}

func TestSignatureTagByte(t *testing.T) {
	if SignatureTagByte("I") != 'I' || SignatureTagByte("Ljava/lang/String;") != 'L' || SignatureTagByte("[I") != '[' {
		t.Fatal("wrong tag byte")
	}
}

func TestCompilesTo(t *testing.T) {
	src := "class A {\n" + // 1
		"  A() {\n" + // 2
		"  }\n" + // 3
		"  { init(); }\n" + // 4
		"  static { init(); }\n" + // 5
		"  <T> T run(T t) {\n" + // 6
		"    f(() -> {\n" + // 7
		"      g();\n" + // 8
		"    });\n" + // 9
		"    return t;\n" + // 10
		"  }\n" + // 11
		"  int f = 1;\n" + // 12
		"}\n" + // 13
		"record R(int x) {\n" + // 14
		"  R {\n" + // 15
		"  }\n" + // 16
		"}\n" // 17
	scopes := parseSourceScopes(src)
	cases := []struct {
		line int32
		name string
		want bool
	}{
		{2, "<init>", true}, {2, "run", false}, {2, "<clinit>", false},
		{4, "<init>", true}, {5, "<clinit>", true}, {5, "run", false},
		{6, "run", true}, {10, "run", true}, {6, "<init>", false}, {6, "lambda$run$0", false},
		{8, "lambda$run$0", true}, {8, "run", false},
		{15, "<init>", true},
		{12, "<init>", false}, {13, "run", false}, {99, "run", false},
	}
	for _, c := range cases {
		if got := scopes.compilesTo(c.line, c.name); got != c.want {
			t.Errorf("compilesTo(%d, %q) = %v, want %v", c.line, c.name, got, c.want)
		}
	}
}

func TestLineSpan(t *testing.T) {
	if got := lineSpan(MethodLines{Lines: lines([2]int{0, 7}, [2]int{4, 4}, [2]int{9, 6})}); got != 3 {
		t.Fatalf("span %d", got)
	}
	if got := lineSpan(MethodLines{}); got != -1 {
		t.Fatalf("span of no lines %d", got)
	}
}
