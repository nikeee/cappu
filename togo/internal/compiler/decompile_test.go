package compiler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Port of src/compiler/decompile.test.ts (tiers 2 and 3). The text baselines are
// shared with the TS build and compared in internal/cli, where the formatter is
// reachable; here the reconstruction itself is under test.

// Every class our emitter produced whose methods this phase reconstructs in
// full - straight-line arithmetic, conversions, fields, arrays and casts.
var fullyDecompiled = []string{
	"AnnAll",
	"Arithmetic",
	"ArrayLoad",
	"ArrayStore",
	"BoundErasure",
	"Boxing",
	"CastInstance",
	"Cl",
	"ClassLit",
	"Compute",
	"Concat",
	"Constants",
	"ControlFlow",
	"Empty",
	"EnumAbstract$1",
	"EnumAbstract$2",
	"EnumMixed$1",
	"EnumMixed$2",
	"EnumUnqualified",
	"Fields",
	"FloatArith",
	"FloatConst",
	"FloatConv",
	"Fold",
	"Hello",
	"ICast",
	"ICast$A",
	"ICast$B",
	"ISA",
	"ISB",
	"ImplicitSealed",
	"IntConv",
	"IntLiterals",
	"Invoke",
	"Locals",
	"LongArith",
	"Methods",
	"ModifiedFields",
	"Nest",
	"Nest$Counter",
	"Nest$Point",
	"NewArray",
	"PrivateCall",
	"Pt",
	"QualifiedAnon$1",
	"QualifiedAnon$Inner",
	"QualifiedNew",
	"QualifiedNew$Inner",
	"ReturnLiterals",
	"Returns",
	"Rt",
	"Sealed",
	"SealedI",
	"StaticFields",
	"SubA",
	"SubB",
	"SubC",
	"Switches",
	"VarargsAndAbstract",
	"VarargsPack",
}

// Classes kept for the bail-out rendering: an anonymous class and the members
// javac generates for an enum are not this phase's job, and must say so. A
// constant with a body of its own is an anonymous subclass of the enum.
var notDecompiled = []string{"EnumAbstract", "EnumMixed", "QualifiedAnon"}

// `ClassLit.prim()` reads `Integer.TYPE`, which javac accepts and the
// decompiler gets right, but our JDK stub does not declare - so re-emitting it
// degrades to aconst_null and checking it reports an unresolved symbol. Both
// oracles are only as good as the stub, so that class is held to its text
// baseline alone.
var stubGap = map[string]bool{"ClassLit": true}

// `Nest$Counter.tick()` reconstructs `this.n = this.n + 1` exactly, but our
// emitter writes it as `aload_0; aload_0; getfield` where javac used
// `aload_0; dup; getfield` - the same statement, a different codegen strategy,
// which this instruction-identical oracle cannot express.
// The class javac writes for an enum constant with a body is not expressible as
// source at all - `class X$1 extends X` where X is an enum is exactly what Java
// forbids anyone to write - so nothing can re-emit it.
// Reconstructions this oracle cannot judge, for reasons of its own:
//   - `ICast` names two nested types that live outside the one class the
//     decompiler writes, so re-emitting the file alone cannot resolve them;
//   - `BoundErasure` declares `T get()`, and the decompiler works off the
//     descriptor, so what comes back is the erased `CharSequence get()` - a
//     different member, not different code;
//   - `EnumUnqualified` declares a local inside a loop, which is hoisted to the
//     top of the method and shifts every slot after it;
//   - `Boxing` calls `Integer.intValue()`, and our emitter writes the
//     *declaring* class into the method ref (`Number.intValue`) where javac
//     writes the receiver's static type. That is an emitter bug, not a
//     decompiler one.
//   - `QualifiedAnon$Inner` and `QualifiedNew$Inner` fail for two reasons at
//     once: the constructor assigns the synthetic enclosing field *before* the
//     `super()`, an order Java source cannot express, so written back it
//     follows the implicit `super()` and the bytes differ; and `get()`/`sum()`
//     read a field of the enclosing class, which cannot be resolved when the
//     file is emitted alone, so they degrade to a constant the way `ICast`
//     does;
//   - `QualifiedNew` and `QualifiedAnon$1` write `outer.new Inner(5)` and
//     `outer.super(v)`, whose enclosing instance and null check our emitter
//     does not pass (it compiles the inner class without one).
var noRoundtrip = map[string]bool{
	"ClassLit": true, "Nest$Counter": true,
	"EnumAbstract$1": true, "EnumAbstract$2": true, "EnumMixed$1": true, "EnumMixed$2": true,
	"ICast": true, "BoundErasure": true, "EnumUnqualified": true, "Boxing": true,
	"QualifiedAnon$Inner": true, "QualifiedNew$Inner": true,
	"QualifiedNew": true, "QualifiedAnon$1": true,
}

func decompileBaseline(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(emitBaselinesDir, name+".class"))
	if err != nil {
		t.Fatalf("read baseline: %v", err)
	}
	source, err := Decompile(b)
	if err != nil {
		t.Fatalf("decompile %s: %v", name, err)
	}
	return source
}

func TestDecompileReportsWhatItCannotReconstruct(t *testing.T) {
	// The marker is the comment, not the `throw`: a bailed-out static initializer
	// has no value to return, so it renders as the disassembly alone.
	for _, name := range fullyDecompiled {
		if strings.Contains(decompileBaseline(t, name), "/* cappu:") {
			t.Errorf("%s: expected a full reconstruction", name)
		}
	}
	for _, name := range notDecompiled {
		if !strings.Contains(decompileBaseline(t, name), "/* cappu:") {
			t.Errorf("%s: expected the bail-out body", name)
		}
	}
}

// The roundtrip: re-emit the decompiled source and require the same normalized
// instruction stream, which proves the output is valid Java that means what the
// input meant. Type arguments are stripped from the member signature - the
// decompiler works off descriptors, so the re-emitted class has erased generics
// by design.
func TestDecompileRecompilesToTheSameBytecode(t *testing.T) {
	for _, name := range fullyDecompiled {
		if noRoundtrip[name] {
			continue
		}
		t.Run(name, func(t *testing.T) {
			original, err := os.ReadFile(filepath.Join(emitBaselinesDir, name+".class"))
			if err != nil {
				t.Fatalf("read baseline: %v", err)
			}
			reEmitted := emitClassBytes(t, name, decompileBaseline(t, name))
			want := instructionStreams(t, original, name)
			got := instructionStreams(t, reEmitted, name)
			for member, instructions := range want {
				if strings.Join(got[member], "\n") != strings.Join(instructions, "\n") {
					t.Errorf("%s %s:\n got %q\nwant %q", name, member, got[member], instructions)
				}
			}
		})
	}
}

func instructionStreams(t *testing.T, b []byte, name string) map[string][]string {
	t.Helper()
	text, err := Disassemble(b)
	if err != nil {
		t.Fatalf("disassemble %s: %v", name, err)
	}
	disasm := ParseJavapText(text)[name]
	if disasm == nil {
		t.Fatalf("no disassembly for %s", name)
	}
	out := map[string][]string{}
	for _, entry := range disasm.Code {
		out[eraseTypeArguments(entry.Signature)] = entry.Instructions
	}
	return out
}

// `Class<?> ref();` -> `Class ref();`
func eraseTypeArguments(member string) string {
	for {
		open := strings.IndexByte(member, '<')
		if open < 0 {
			return member
		}
		close := strings.IndexByte(member[open:], '>')
		if close < 0 {
			return member
		}
		member = member[:open] + member[open+close+1:]
	}
}

const debuggySource = "class Debuggy { int f(int seed) { int doubled = seed * 2; return doubled; } }"

func TestDecompileUsesLocalVariableTableNames(t *testing.T) {
	source, err := Decompile(emitClassBytes(t, "Debuggy", debuggySource))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{"int f(int seed)", "int doubled = seed * 2;"} {
		if !strings.Contains(source, want) {
			t.Errorf("missing %q in:\n%s", want, source)
		}
	}
}

func TestDecompileFallsBackToSlotNames(t *testing.T) {
	source, err := Decompile(emitClassBytesNoDebug(t, "Debuggy", debuggySource))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{"int f(int arg0)", "int var2 = arg0 * 2;"} {
		if !strings.Contains(source, want) {
			t.Errorf("missing %q in:\n%s", want, source)
		}
	}
}

// emitClassBytes emits with a LocalVariableTable; this is the -g-less variant.
func emitClassBytesNoDebug(t *testing.T, name, source string) []byte {
	t.Helper()
	program := NewProgram()
	LoadJdkStub(program)
	uri := URI("file:///" + name + ".java")
	program.SetOpenDocument(uri, source, 1)
	classes := EmitSourceFile(program.GetSourceFile(uri), program, NewChecker(program), false)
	for _, c := range classes {
		if strings.HasSuffix(c.Name, name) {
			return c.Bytes
		}
	}
	t.Fatalf("class %s was not emitted", name)
	return nil
}

// --- the output has to be valid Java --------------------------------------------------

// diagnosticsOf parses and type-checks a reconstruction the way `cappu check` would.
func diagnosticsOf(name, source string) []string {
	program := NewProgram()
	LoadJdkStub(program)
	uri := URI("file:///" + name + ".java")
	program.SetOpenDocument(uri, source, 1)
	sourceFile := program.GetSourceFile(uri)
	var out []string
	for _, d := range sourceFile.AsSourceFile().ParseDiagnostics {
		out = append(out, "parse: "+d.MessageText)
	}
	for _, d := range NewChecker(program).GetSemanticDiagnostics(sourceFile) {
		out = append(out, "semantic: "+d.MessageText)
	}
	return out
}

func TestDecompileOutputTypeChecks(t *testing.T) {
	for _, name := range append(append([]string{}, fullyDecompiled...), notDecompiled...) {
		if stubGap[name] {
			continue
		}
		t.Run(name, func(t *testing.T) {
			if found := diagnosticsOf(name, decompileBaseline(t, name)); len(found) > 0 {
				t.Errorf("%s: %v", name, found)
			}
		})
	}
}

// javac (and our emitter) reuse a slot once a variable goes out of scope, so a
// slot is not a variable: the second one needs its own name and type, or the
// output does not compile.
const reusedSlotSource = "public class Reuse { static int f(int n) {" +
	" { int a = n + 1; n = a; } { long b = n * 2L; n = (int) b; } return n; } }"

func TestDecompileDeclaresASecondVariableForAReusedSlot(t *testing.T) {
	source, err := Decompile(emitClassBytesNoDebug(t, "Reuse", reusedSlotSource))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{"int var1 = arg0 + 1;", "long var1_2 = (long) arg0 * 2L;"} {
		if !strings.Contains(source, want) {
			t.Errorf("missing %q in:\n%s", want, source)
		}
	}
	// Reusing the name would assign a long to an int; the checker says so.
	if found := diagnosticsOf("Reuse", source); len(found) > 0 {
		t.Errorf("reconstruction does not type-check: %v\n%s", found, source)
	}
}

func TestDecompileKeepsBothDebugNamesForAReusedSlot(t *testing.T) {
	source, err := Decompile(emitClassBytes(t, "Reuse", reusedSlotSource))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{"int a = n + 1;", "long b = (long) n * 2L;"} {
		if !strings.Contains(source, want) {
			t.Errorf("missing %q in:\n%s", want, source)
		}
	}
}

// --- constants javac inlines and javap prints unsourceably --------------------------

// Only javac produces these: NaN and the infinities reach the constant pool
// because `Float.NaN` and friends are constant variables, and our own emitter
// does not fold float division. javap prints them as `NaNf`/`Infinity`, which is
// not Java - the wrapper constants are.
const nonFiniteSource = `public class NonFinite {
  static float nan() { return Float.NaN; }
  static float inf() { return Float.POSITIVE_INFINITY; }
  static double negInf() { return Double.NEGATIVE_INFINITY; }
  static double dnan() { return Double.NaN; }
}`

func TestDecompileRendersNonFiniteConstants(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "NonFinite", nonFiniteSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, constant := range []string{
		"Float.NaN", "Float.POSITIVE_INFINITY",
		"Double.NEGATIVE_INFINITY", "Double.NaN",
	} {
		if !strings.Contains(source, constant) {
			t.Errorf("missing %q in:\n%s", constant, source)
		}
	}
	// Not checked with diagnosticsOf: our JDK stub declares no fields on Float
	// and Double, so our own checker calls these unresolved (the same gap that
	// exempts ClassLit above). javac is the oracle here instead - it inlines
	// them right back, so the bytecode has to come out identical.
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "NonFinite", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s", javapText(t, roundTripped))
	}
}

// compileDir compiles every .java file in one directory together, which is
// what a hierarchy split across files needs.
func compileDir(t *testing.T, dir string) {
	t.Helper()
	sources, err := filepath.Glob(filepath.Join(dir, "*.java"))
	if err != nil || len(sources) == 0 {
		t.Fatalf("no sources in %s: %v", dir, err)
	}
	out, err := exec.Command("javac", append([]string{"--release", "21", "-d", dir}, sources...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("javac %s: %v\n%s", dir, err, out)
	}
}

func compileWithJavac(t *testing.T, dir, name, source string) string {
	t.Helper()
	return compileWithJavacOn(t, dir, name, source, "")
}

func compileWithJavacOn(t *testing.T, dir, name, source, classPath string) string {
	t.Helper()
	return compileWithJavacFlags(t, dir, name, source, classPath, false)
}

// compileWithJavacFlags compiles with `-g` (a LocalVariableTable) when debug is set.
func compileWithJavacFlags(t *testing.T, dir, name, source, classPath string, debug bool) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	javaFile := filepath.Join(dir, name+".java")
	if err := os.WriteFile(javaFile, []byte(source), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	args := []string{"--release", "21"}
	if debug {
		args = append(args, "-g")
	}
	args = append(args, "-d", dir)
	if classPath != "" {
		args = append(args, "-cp", classPath)
	}
	if out, err := exec.Command("javac", append(args, javaFile)...).CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, out)
	}
	return filepath.Join(dir, name+".class")
}

func javapText(t *testing.T, classFile string) string {
	t.Helper()
	out, err := exec.Command("javap", "-c", "-p", classFile).Output()
	if err != nil {
		t.Fatalf("javap: %v", err)
	}
	return string(out)
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

// --- shapes the reconstruction has to get right ---------------------------------------

// Each case is emitted by our own emitter, decompiled, and held to the text it
// has to produce; selfContained cases are type-checked on top (the others
// reference a class that lives in another file).
var reconstructions = []struct {
	name          string
	source        string
	want          []string
	reject        []string
	selfContained bool
}{
	{
		name:   "Neg",
		source: "class Neg { static int f(int a) { return -(-a); } }",
		// `--arg0` would decrement it
		want:          []string{"return -(-arg0);"},
		selfContained: true,
	},
	{
		name: "Jag",
		source: "class Jag { static String[][] f(int n) " +
			"{ return new String[n][]; } }",
		want:          []string{"new String[arg0][]"},
		selfContained: true,
	},
	{
		// A no-arg constructor is only javac's when it is the only one.
		name:          "Ctors",
		source:        "class Ctors { int v; Ctors() { this.v = 1; } Ctors(int x) { this.v = x; } }",
		want:          []string{"Ctors() {", "Ctors(int arg0) {"},
		selfContained: true,
	},
	{
		name:   "Single",
		source: "class Single { private Single() {} }",
		// dropping it would make the class instantiable
		want:          []string{"private Single() {"},
		selfContained: true,
	},
	{
		// Only the use says these are not ints: the store opcode is the same.
		name: "Erased",
		source: "class Erased { static boolean b() { boolean v = true; return v; }" +
			" static char c() { char v = 'a'; return v; } }",
		want:          []string{"boolean var0 = true;", "char var0 = 'a';"},
		selfContained: true,
	},
	// --- phase 1.8: array initializers ---
	{
		// The `dup; index; value; store` chain is one literal, not three statements.
		name:          "ArrLit",
		source:        "class ArrLit { static int[] f() { return new int[]{1, 2}; } }",
		want:          []string{"return new int[]{1, 2};"},
		reject:        []string{"new int[2]"},
		selfContained: true,
	},
	{
		// No `dup`, so this stays the sized form with the write as a statement.
		name:          "ArrSized",
		source:        "class ArrSized { static int[] f() { int[] a = new int[2]; a[1] = 3; return a; } }",
		want:          []string{"int[] var0 = new int[2];", "var0[1] = 3;"},
		selfContained: true,
	},
	{
		name:          "ArrNest",
		source:        "class ArrNest { static int[][] f() { return new int[][]{{1}, {2}}; } }",
		want:          []string{"return new int[][]{new int[]{1}, new int[]{2}};"},
		selfContained: true,
	},
	// --- phase 1.4: acyclic control flow ---
	{
		name:          "IfOnly",
		source:        "class IfOnly { static int f(int a) { int r = 0; if (a > 0) { r = a; } return r; } }",
		want:          []string{"int var1 = 0;", "if (arg0 > 0) {", "var1 = arg0;"},
		selfContained: true,
	},
	{
		// The arm that leaves the method is the whole `if`; the rest follows it.
		name:          "IfElse",
		source:        "class IfElse { static int f(int a) { if (a > 0) return 1; else return 2; } }",
		want:          []string{"if (arg0 > 0) {", "return 1;", "}", "return 2;"},
		reject:        []string{"} else {"},
		selfContained: true,
	},
	{
		// Java scopes a variable to the branch it is declared in, the bytecode
		// does not: assigned in both arms, it has to be declared before the `if`.
		name: "Hoist",
		source: "class Hoist { static int f(boolean c) { int x; if (c) { x = 1; }" +
			" else { x = 2; } return x; } }",
		want:          []string{"int var1;", "if (arg0) {", "var1 = 1;", "} else {", "var1 = 2;"},
		selfContained: true,
	},
	{
		name: "Short",
		source: "class Short { static boolean f(int a, int b) { return a > 0 && b < 10; }" +
			" static boolean g(int a, int b) { return a > 0 || b < 10; } }",
		want:          []string{"return arg0 > 0 && arg1 < 10;", "return arg0 > 0 || arg1 < 10;"},
		selfContained: true,
	},
	{
		// Nested short-circuits share the block the value comes from, so the
		// parenthesization is the only thing that says which grouping was written.
		name: "Mixed",
		source: "class Mixed { static boolean f(int a, int b, int c) { return (a > 0 && b > 0) || c > 0; }" +
			" static boolean g(int a, int b, int c) { return a > 0 && (b > 0 || c > 0); } }",
		want: []string{
			"return arg0 > 0 && arg1 > 0 || arg2 > 0;",
			"return arg0 > 0 && (arg1 > 0 || arg2 > 0);",
		},
		selfContained: true,
	},
	{
		name: "Tern",
		source: "class Tern { static int f(int a, int b) { return (a > b ? a : b) + 1; }" +
			" static int g(boolean c) { int[] xs = new int[3]; xs[c ? 0 : 1] = 7; return xs[0]; } }",
		// The condition is a boolean, so an index has to ask for the int back -
		// and the int form keeps the branch's own arms, not the boolean reading.
		want:          []string{"return (arg0 > arg1 ? arg0 : arg1) + 1;", "var1[arg0 ? 0 : 1] = 7;"},
		selfContained: true,
	},
	{
		// `istore` is what an int uses, so a materialized condition starts as one -
		// and a use that needs a boolean (`return b`) is what narrows it. With no
		// such use it stays an int, which still compiles and still branches.
		name: "BoolVar",
		source: "class BoolVar { static boolean f(int a) { boolean b = a > 10;" +
			" if (b) { return b; } return false; }" +
			" static int g(int a) { boolean b = a > 10; if (b) { return 1; } return 0; }" +
			" static int h(int a) { int x = a > 0 ? 1 : 0; return x + 1; } }",
		want: []string{
			"boolean var1 = arg0 > 10;",
			"if (var1) {",
			// Our emitter branches on the true arm, so the int form reads
			// inverted - the same value, written the way this branch is laid out.
			"int var1 = arg0 <= 10 ? 0 : 1;",
			"if (var1 != 0) {",
			"int var1 = arg0 > 0 ? 1 : 0;",
			"return var1 + 1;",
		},
		selfContained: true,
	},
	{
		// A materialized condition in a position that wants a number: arithmetic
		// and an array index splice the text in as it stands, so it has to be the
		// ternary again rather than the boolean it reads as elsewhere.
		name: "AsNumber",
		source: "class AsNumber { static int f(boolean q, int[] xs) { return xs[q ? 2 : 0] + (q ? 1 : 0); }" +
			" static int g(int a) { return -(a > 0 ? 1 : 0); }" +
			" static long h(int a) { return (long) (a > 0 ? 1 : 0); } }",
		want: []string{
			"arg0 ? 2 : 0", "+ (arg0 ? 1 : 0)",
			"-(arg0 > 0 ? 1 : 0)", "(long) (arg0 > 0 ? 1 : 0)",
		},
		selfContained: true,
	},
	{
		// lcmp/dcmpg have no source form: the comparison they feed is what was written.
		name: "Cmp",
		source: "class Cmp { static boolean f(long a, long b) { return a < b; }" +
			" static boolean g(double a, double b) { return a >= b; } }",
		want:          []string{"return arg0 < arg1;", "return arg0 >= arg1;"},
		selfContained: true,
	},
	{
		name: "Throwing",
		source: "class Throwing { static int f(int a, RuntimeException e) {" +
			" if (a < 0) throw e; return a; } }",
		want:          []string{"if (arg0 < 0) {", "throw arg1;"},
		selfContained: true,
	},
	{
		// Only the *use* says the slot is a boolean, and the use comes after the
		// branch the assignments sit in - so the rewrite has to reach into it.
		name: "Retype",
		source: "class Retype { static boolean f(int a) { boolean b; if (a > 0) { b = true; }" +
			" else { b = false; } return b; } }",
		want:          []string{"boolean var1;", "var1 = true;", "var1 = false;"},
		reject:        []string{"var1 = 1;", "var1 = 0;"},
		selfContained: true,
	},
	{
		name: "SwitchLabeled",
		// A `switch` catches an unlabeled `break`, so one that leaves the loop
		// around it needs a label, which names the loop.
		source: "class SwitchLabeled { static int f(int n, int x) { int r = 0;" +
			" outer: while (r < n) { switch (x) { case 1: r += 1; break; case 2: break outer;" +
			" default: r += 3; } r += 1; } return r; } }",
		want:          []string{"label1: while (var2 < arg0) {", "break label1;"},
		selfContained: true,
	},
	{
		name: "SwitchDefaultPad",
		// The gaps a tableswitch pads with its default target say nothing a
		// `default:` does not, so they are not written back as cases.
		source: "class SwitchDefaultPad { static int f(int x) { int r = 0;" +
			" switch (x) { case 1: r = 1; break; case 4: r = 4; break; default: r = 9; }" +
			" return r; } }",
		want:          []string{"case 1:", "case 4:", "default:"},
		reject:        []string{"case 2:", "case 3:", "not decompiled"},
		selfContained: true,
	},
	{
		// A `for` is a `while` whose update sits at the bottom of the body - the
		// same bytecode, so that is what it comes back as.
		name: "Loop",
		source: "class Loop { static int f(int n) { int s = 0; for (int i = 0; i < n; i++) s += i;" +
			" return s; } }",
		want:          []string{"while (var2 < arg0) {", "var1 = var1 + var2;", "var2++;"},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		name: "WhileLoop",
		source: "class WhileLoop { static int f(int n) { int c = 0; while (n > 0) { c++; n--; }" +
			" return c; } }",
		want:          []string{"while (arg0 > 0) {"},
		reject:        []string{"while (true)", "not decompiled"},
		selfContained: true,
	},
	{
		// The test is at the foot, so the body runs before it is asked.
		name: "DoLoop",
		source: "class DoLoop { static int f(int n) { int i = 0; do { i += 3; } while (i < n);" +
			" return i; } }",
		want:          []string{"do {", "var1 = var1 + 3;", "} while (var1 < arg0);"},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		name: "Forever",
		source: "class Forever { static int f(int n) { int i = 0; while (true) { i += 2;" +
			" if (i > n) { break; } i += n; } return i; } }",
		want:          []string{"while (true) {", "break;"},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		name: "BreakOut",
		source: "class BreakOut { static int f(int[] xs, int stop) { int t = 0;" +
			" for (int i = 0; i < xs.length; i++) { if (xs[i] == stop) { break; } t += xs[i]; }" +
			" return t; } }",
		want:          []string{"while (var3 < arg0.length) {", "break;"},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		name: "Nested",
		source: "class Nested { static int f(int n, int m) { int t = 0;" +
			" for (int i = 0; i < n; i++) { for (int j = 0; j < m; j++) { t += i * j; } }" +
			" return t; } }",
		want:          []string{"while (var3 < arg0) {", "while (var4 < arg1) {"},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		// Both tests belong to the loop's own condition, not to an `if` inside it.
		name: "LoopAnd",
		source: "class LoopAnd { static int f(int a, int b) { int t = 0;" +
			" while (a > 0 && b > 0) { t++; a--; b--; } return t; } }",
		want:          []string{"while (arg0 > 0 && arg1 > 0) {"},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		name: "LoopContinue",
		source: "class LoopContinue { static int f(int[] xs) { int t = 0; int i = 0;" +
			" while (i < xs.length) { int v = xs[i]; i++; if (v < 0) { continue; } t += v; }" +
			" return t; } }",
		want:          []string{"while (var2 < arg0.length) {"},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		name: "Catching",
		source: "class Catching { static int f(int[] xs, int i) { try { return xs[i]; }" +
			" catch (RuntimeException e) { return -1; } } }",
		want: []string{"try {", "return arg0[arg1];",
			"} catch (RuntimeException e) {", "return -1;"},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		// One clause per handler, one handler per `catch`: the two types of a
		// multi-catch share theirs, the two clauses of a chain do not.
		name: "MultiCatch",
		source: "class MultiCatch { static int f(int[] xs, int i) { try { return xs[i] / i; }" +
			" catch (ArithmeticException | NullPointerException e) { return 0; } }" +
			" static int g(int[] xs) { int r = 0; try { r = xs[0]; }" +
			" catch (RuntimeException e) { r = 1; } catch (Error e2) { r = 2; }" +
			" return r; } }",
		want: []string{
			"} catch (ArithmeticException | NullPointerException e) {",
			"} catch (RuntimeException e) {",
			"} catch (Error e_2) {",
		},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		// The `try` sits inside the loop, and what leaves the loop from a
		// handler is a `break` - not the statement's own end.
		name: "CatchBreak",
		source: "class CatchBreak { static int f(int[] xs) { int s = 0; int i = 0;" +
			" while (i < xs.length) { try { s += xs[i]; }" +
			" catch (RuntimeException e) { break; } i++; } return s; } }",
		want:          []string{"while (var2 < arg0.length) {", "try {", "break;", "var2++;"},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		name: "CatchEmpty",
		source: "class CatchEmpty { static void f(int a) { try { System.out.println(a); }" +
			" catch (RuntimeException e) { } } }",
		want:   []string{"} catch (RuntimeException e) {"},
		reject: []string{"not decompiled"},
		// Not checked: an empty `catch` is what the source had, and our own
		// checker flags it as a swallowed exception.
	},
	{
		// A loop inside a handler: a handler is only reachable by throwing, so
		// the loop analysis has to see the throwing edges or it never finds this
		// one.
		name: "CatchLoop",
		source: "class CatchLoop { static int f(int[] xs) { int s = 0; try { s = xs[0]; }" +
			" catch (RuntimeException e) { for (int k = 0; k < 3; k++) { s += k; } }" +
			" return s; } }",
		want:          []string{"} catch (RuntimeException e) {", "while (var3 < 3) {"},
		reject:        []string{"not decompiled"},
		selfContained: true,
	},
	{
		// The catch parameter's scope is its clause: javac hands the slot to the
		// next variable, and with no debug table only the scope says so.
		name: "CatchSlot",
		source: "class CatchSlot { static int f(int a) { int r = 0; try { r = 100 / a; }" +
			" catch (ArithmeticException e) { r = -1; } int q = r * 2; return q; } }",
		want:          []string{"} catch (ArithmeticException e) {", "int var2 = var1 * 2;"},
		reject:        []string{"not decompiled", "e = "},
		selfContained: true,
	},
	{
		// The `finally` is copied into every exit path and the rest is guarded
		// by a catch-all that rethrows. Reading the copy back needs javac's
		// layout, where the copy sits right after the protected range; this
		// emitter lays the same method out differently, so what comes back is
		// the catch-all itself - the same code, with the copy left where it is.
		name: "Finally",
		source: "class Finally { static int f(int a) { try { return a; }" +
			" finally { System.out.println(a); } } }",
		want: []string{
			"} catch (Throwable e) {", "throw e;",
			"System.out.println(arg0);\nreturn var1;",
		},
		reject: []string{"UnsupportedOperationException"},
	},
	{
		name: "Blank",
		source: "class Blank { static int v() { return 1; } static final int N;" +
			" static { N = v(); } }",
		// A blank `static final` is only assignable in the initializer, so the
		// initializer has to come back for the `final` to stand.
		want:          []string{"static final int N;", "N = v();"},
		reject:        []string{"UnsupportedOperationException"},
		selfContained: true,
	},
}

func TestDecompileReconstructions(t *testing.T) {
	for _, c := range reconstructions {
		t.Run(c.name, func(t *testing.T) {
			source, err := Decompile(emitClassBytesNoDebug(t, c.name, c.source))
			if err != nil {
				t.Fatalf("decompile: %v", err)
			}
			for _, want := range c.want {
				if !strings.Contains(source, want) {
					t.Errorf("missing %q in:\n%s", want, source)
				}
			}
			for _, reject := range c.reject {
				if strings.Contains(source, reject) {
					t.Errorf("unexpected %q in:\n%s", reject, source)
				}
			}
			if c.selfContained {
				if found := diagnosticsOf(c.name, source); len(found) > 0 {
					t.Errorf("does not type-check: %v\n%s", found, source)
				}
			}
		})
	}
}

// `i++` in a concatenation reads the variable before the increment and again
// after it: javac pushes the old value and increments behind it, so the value on
// top of the stack is the one the `++` belongs to.
func TestDecompileWritesAnIncrementBehindAValueOnTheStack(t *testing.T) {
	source, err := Decompile(emitClassBytesNoDebug(t, "Inc",
		`public class Inc { static String f(int i) { return "x" + i++ + i; } }`))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(source, `return "x" + arg0++ + arg0;`) {
		t.Errorf("expected the post-increment:\n%s", source)
	}
}

// A condition javac materialized as `1`/`0` reads as the condition itself, so
// every place that wants a *number* has to ask for the ternary back. A switch
// selector is one of them: `switch (flag)` is not Java.
// `|`, `&` and `^` take a boolean, so a materialized one on either side used to
// make the whole operation a boolean - `c & x` for `(c ? 1 : 0) & x`, which is
// not Java. Only an operand that is itself `1`/`0` or a boolean makes it one;
// where every operand is a boolean javac erased, the result carries the int
// form too, since `(a > b) ^ true` and `((a > b) ? 1 : 0) ^ 1` are the same
// bytecode and only the consumer knows. `==` against a boolean is the same
// story, and a conditional over two erased arms keeps its int form as well.
const bitwiseSource = `public class Bitwise {
  static int[] arr = {7, 8};
  static int and(boolean c, int x) { return (c ? 1 : 0) & x; }
  static int or(boolean c) { return (c ? 1 : 0) | 2; }
  static int xor(boolean c) { return (c ? 1 : 0) ^ 1; }
  static int not(boolean c) { return ~(c ? 1 : 0); }
  static int both(boolean c, boolean k) { return (c ? 1 : 0) & (k ? 1 : 0); }
  static boolean asBool(int a, int b) { return (a > b) ^ true; }
  static boolean eq(boolean c) { return c == (arr[0] > 5); }
  static int nested(boolean k, boolean c) { int r = k ? (c ? 1 : 0) : (c ? 0 : 1); return r; }
  static boolean proven(int a, int b, boolean f) { boolean x = (a > b) ^ true; return x ^ f; }
  static boolean provenEq(int a, int b, boolean f) { boolean x = (a > b) ^ (b > a); return x == f; }
  static int shortCircuit(boolean f, int a, int b) { return arr[f ? (a > b ? 1 : 0) : 0]; }
}`

const bitwiseDriverSource = `public class BitwiseDriver {
  public static void main(String[] args) {
    for (boolean c : new boolean[] { true, false })
      System.out.println(Bitwise.and(c, 3) + " " + Bitwise.or(c) + " " + Bitwise.xor(c)
        + " " + Bitwise.not(c) + " " + Bitwise.both(c, !c) + " " + Bitwise.asBool(2, 1)
        + " " + Bitwise.eq(c) + " " + Bitwise.nested(c, !c)
        + " " + Bitwise.proven(2, 1, c) + " " + Bitwise.provenEq(1, 2, c)
        + " " + Bitwise.shortCircuit(c, 2, 1));
  }
}`

func TestDecompileWritesAMaterializedBooleanAsANumberInABitwiseOperation(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Bitwise", bitwiseSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	for _, want := range []string{
		"(arg0 ? 1 : 0) & arg1", "(arg0 ? 1 : 0) | 2",
		// The same operation as a boolean, where the consumer says so.
		"arg0 > arg1 ^ true", "arg0 == arr[0] > 5",
		// An int-typed local against a real boolean: Java has no `int ^ boolean`,
		// so the use proves the local a boolean.
		"boolean var3 = arg0 > arg1 ^ true;", "var3 == arg2",
		// A short-circuit whose arms are both erased keeps its int form.
		"arr[arg0 ? arg1 > arg2 ? 1 : 0 : 0]",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Bitwise", source)
	compileWithJavacOn(t, dir, "BitwiseDriver", bitwiseDriverSource, dir)
	expected := runJava(t, dir, "BitwiseDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "BitwiseDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

// A lambda has no type of its own, so where it is stored *as a value* the type
// has to come from the variable it is assigned to. That crosses the assignment
// path with the lambda one, and neither fixture covered the pair. cappu's own
// emitter cannot build this source, so the class has to come from javac.
func TestDecompileWritesALambdaStoredAsAValue(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "LamValue", `public class LamValue { static Object obj; static int log;
  static void assignLambda() { Runnable r; obj = (r = () -> { log += 5; }); r.run(); }
  static String methodRef() {
    java.util.function.Supplier<String> s; obj = (s = LamValue::name);
    return s.get(); }
  static String name() { return "abcd"; }
}`)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	// The target type is the variable's, so neither needs the interface named.
	for _, want := range []string{"obj = var0 = () ->", "obj = var0 = LamValue::name;"} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
}

func TestDecompileWritesAMaterializedBooleanWhereANumberIsWanted(t *testing.T) {
	source, err := Decompile(emitClassBytesNoDebug(t, "AsInt",
		`public class AsInt { static int[] a = {10, 20};
  static int f(int v) { return v; }
  static int index(boolean c) { return a[c ? 1 : 0]; }
  static int length(boolean c) { return new int[c ? 1 : 0].length; }
  static int arith(boolean c) { return (c ? 1 : 0) + 5; }
  static int shift(boolean c) { return 1 << (c ? 1 : 0); }
  static int argument(boolean c) { return f(c ? 1 : 0); }
  static int selector(boolean c) {
    switch (c ? 1 : 0) { case 0: return 100; default: return 200; } }
}`))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	for _, want := range []string{
		// The selector is the one this missed: it used to write `switch (arg0)`.
		"switch (arg0 ? 1 : 0) {",
		"a[arg0 ? 1 : 0]",
		"new int[arg0 ? 1 : 0]",
		"(arg0 ? 1 : 0) + 5",
		"1 << (arg0 ? 1 : 0)",
		"f(arg0 ? 1 : 0)",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
}

// javac copies a value with `dup` and stores the copy where source wrote an
// assignment as a value: `while ((line = read()) != null)`. The store is the
// expression, in the place the value was, so nothing is written twice.
const assignySource = `import java.util.*;
public class Assigny {
  static int log;
  static String poll(Deque<String> q) { log++; return q.poll(); }
  static String whileAssign(Deque<String> q) {
    String s = "", line; while ((line = poll(q)) != null) { s += line; } return s; }
  static int ifAssign(Deque<String> q) {
    String line; if ((line = poll(q)) != null) { return line.length(); } return -1; }
  static int chain(Deque<String> q) {
    String a, b; a = b = poll(q);
    return (a == null ? 0 : a.length()) + (b == null ? 0 : 100); }
  static int arg(Deque<String> q) {
    String line; return len(line = poll(q)) + (line == null ? 7 : 0); }
  static int len(String s) { return s == null ? 0 : s.length(); }
  static int readsTarget() { int v = 7; return two(v, v = len("ab")) * 10 + v; }
  static int two(int a, int b) { return a * 100 + b; }
}`

// log counts the call, so a value copied instead of assigned prints twice.
const assignyDriverSource = `import java.util.*;
public class AssignyDriver {
  public static void main(String[] args) {
    for (int n = 0; n < 3; n++) {
      Deque<String> q = new ArrayDeque<>();
      for (int i = 0; i < n; i++) q.add("x" + i);
      Assigny.log = 0;
      System.out.println(Assigny.whileAssign(new ArrayDeque<>(q))
        + " " + Assigny.ifAssign(new ArrayDeque<>(q))
        + " " + Assigny.chain(new ArrayDeque<>(q))
        + " " + Assigny.arg(new ArrayDeque<>(q))
        + " " + Assigny.readsTarget() + " " + Assigny.log);
    }
  }
}`

func TestDecompileReconstructsAnAssignmentUsedAsAValue(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Assigny", assignySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	for _, want := range []string{"(var2 = poll(arg0)) != null", `two(var0, var0 = len("ab"))`} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Assigny", source)
	compileWithJavacOn(t, dir, "AssignyDriver", assignyDriverSource, dir)
	expected := runJava(t, dir, "AssignyDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "AssignyDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

// Written as a value, an assignment's text is coerced to the type its variable
// has at that moment and can never be rewritten. Without a debug table an
// int-family variable's type is only inferred, and a later use that would
// narrow it to a boolean or a char has nothing to rewrite: it says so. The value
// form itself stays - a statement instead would run before what is already on
// the stack, and a copy would evaluate the value twice - and the type it hands
// on is the `int` it was erased to, not what the inner variable happened to be.
const untypedSource = `public class Untyped {
  static int counter;
  static int g() { throw new RuntimeException("boom"); }
  static void f(int a, int b) { counter += a + b; }
  static int[] arr() { counter++; return new int[counter]; }
  static int ordered() { int x = 0; try { f(g(), x = 5); } catch (RuntimeException e) {} return x; }
  static int once() { int x, y; x = y = arr().length; return x * 10 + y; }
  static String erased(String s) { char c; int i = (c = s.charAt(0)); return "" + c + i; }
  static char narrowed() { char c; int i = (c = 65); return c; }
  static int asBool(boolean k) { boolean b; if ((b = k) && counter > 0) return 1; return b ? 2 : 3; }
  static int boolChain(boolean k) { boolean a, b; a = b = k; return (a ? 1 : 0) + (b ? 10 : 0); }
  static int reused(boolean q) { { boolean b = q; f(b ? 1 : 0, 0); } { int y = 1; y++; f(y, 0); } return counter; }
  static int counterThenFlag(int n, boolean k) { int s = 0; for (int i = 1; i < n; i++) { s += i; } boolean d = k; f(d ? 1 : 0, s); return counter; }
  static boolean returned() { boolean b; return b = true; }
  static int toggles(int n, boolean k) { boolean w = k; int c = 0; for (int i = 0; i < n; i++) { if (w) c++; w = !w; } return c; }
  static int flag(int n, boolean k) { boolean rel = k; int c = 0; for (int i = 0; i < n; i++) { if (rel) c++; if (i == 1) rel = true; } return c; }
  static int partner(int n, boolean[] fl) { boolean a = fl[0]; boolean b = n == 2 || n == 4; if (b != a) return 1; return 0; }
  static int callThenFlag(int a, int b, boolean[] fl) { { int m = Math.min(a, b); f(m, 0); } boolean any = false; any = any | fl[0]; return any ? 1 : -1; }
  static String appended() { StringBuilder sb = new StringBuilder(); char c; sb.append(c = 'y'); return sb.toString(); }
}`

const untypedDriverSource = `public class UntypedDriver {
  public static void main(String[] args) {
    Untyped.counter = 0;
    System.out.println(Untyped.ordered() + " " + Untyped.once() + " " + Untyped.erased("z")
      + " " + Untyped.asBool(true) + Untyped.asBool(false) + " " + Untyped.boolChain(true)
      + " " + Untyped.counterThenFlag(4, true)
      + " " + Untyped.toggles(5, true) + Untyped.toggles(4, false) + " " + Untyped.flag(5, false)
      + " " + Untyped.partner(2, new boolean[] { true }) + Untyped.partner(3, new boolean[] { true })
      + " " + Untyped.counter);
  }
}`

func TestDecompileKeepsAnAssignmentAsAValueWithoutADebugTable(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Untyped", untypedSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		// The store must not move ahead of g(), which throws first.
		"f(g(), var0 = 5);",
		// arr() must run once, not once per variable.
		"int var0 = var1 = arr().length;",
		// The outer variable is an int, whatever c was inferred to be.
		"int var2 = var1 = arg0.charAt(0);",
		// `return c` would narrow c to a char after its assignment was written.
		"cappu: a retyped assignment used as a value",
		// A boolean is not erased: a Z-typed value proves the variable, and the
		// assignment is a boolean wherever it is used.
		"if ((var1 = arg0) && counter > 0)", "boolean var1 = var2 = arg0;",
		// A boolean reassigned in a loop is the same variable, and a variable
		// stored a boolean call result proves the int-typed one beside it.
		"var2 = !var2;", "var2 = true;", "if (var3 != var2)",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	// narrowed, returned and appended are the ones that say so: a use that would
	// narrow the assigned variable after the fact finds its text frozen.
	if strings.Count(source, "cappu: a retyped assignment used as a value") != 3 {
		t.Errorf("expected three frozen-text bails, got:\n%s", source)
	}
	// reused and callThenFlag are the reused slots.
	if strings.Count(source, "cappu: a variable used as both a number and a boolean") != 2 {
		t.Errorf("expected two reused-slot bails:\n%s", source)
	}
	if strings.Count(source, "cappu: ") != 10 {
		t.Errorf("expected five bailed methods, got:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Untyped", source)
	compileWithJavacOn(t, dir, "UntypedDriver", untypedDriverSource, dir)
	expected := runJava(t, dir, "UntypedDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "UntypedDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

// A dead boolean's slot reused for an int, where the int's later use is not
// `++` but any other place a number belongs: an int argument, `return y + n`,
// an int field, a concatenation, a widening, or an operand of `|` beside a
// materialized boolean whose result an int method returns. javac never puts a
// boolean bare in any of those - it materializes one - so the value there is
// the int the slot's boolean type hid, and every one says so - as does one
// compared with anything but `0`/`1`, or ordered. `y == 0` alone reads the same
// either way and is reconstructed.
const reusedSource = `public class Reused {
  static int fld;
  static boolean g() { return true; }
  static void takeB(boolean b) {}
  static void takeI(int i) { fld += i; }
  static int arg(boolean q) { { boolean b = g(); takeB(b); } { int y = 1; takeI(y); } return fld; }
  static int ret(int n) { { boolean b = g(); takeB(b); } { int y = 1; return y + n; } }
  static int fieldStore() { { boolean b = g(); takeB(b); } { int y = 1; fld = y; } return fld; }
  static String concat() { { boolean b = g(); takeB(b); } { int y = 1; return "v" + y; } }
  static int eqZero() { { boolean b = g(); takeB(b); } { int y = 1; return y == 0 ? 5 : 6; } }
  static int eqFive() { { boolean b = g(); takeB(b); } { int y = 1; return y == 5 ? 5 : 6; } }
  static int eqParam(int p) { { boolean b = g(); takeB(b); } { int y = 1; return y == p ? 5 : 6; } }
  static int gtZero() { { boolean b = g(); takeB(b); } { int y = 1; return y > 0 ? 5 : 6; } }
  static int ltZero() { { boolean b = g(); takeB(b); } { int y = 1; if (y < 0) return 1; return 2; } }
  static int mat(int x) { { boolean b = g(); takeB(b); } { int y = x > 3 ? 1 : 0; takeI(y); } return fld; }
  static long widen() { { boolean b = g(); takeB(b); } { int y = 1; long l = y; return l; } }
  static int proven(boolean f) { { boolean b = g(); takeB(b); } { int y = 1; return y | (f ? 1 : 0); } }
}
`

func TestDecompileSaysSoWhereAReusedBooleanSlotsIntReachesANumber(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Reused", reusedSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	// Eleven bodies (the reason in the comment, then the throw).
	if strings.Count(source, "cappu: a variable used as both a number and a boolean") != 11 {
		t.Errorf("expected eleven reused-slot bails:\n%s", source)
	}
	if strings.Count(source, "cappu: ") != 22 {
		t.Errorf("expected eleven bailed methods, got:\n%s", source)
	}
	// The one that reads the same either way.
	if !strings.Contains(source, "return !var0 ? 5 : 6;") {
		t.Errorf("expected eqZero reconstructed:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Reused", source)
	if _, err := os.Stat(filepath.Join(again, "Reused.class")); err != nil {
		t.Fatalf("the decompiled class did not recompile: %v", err)
	}
	driver := `public class ReusedDriver {
  public static void main(String[] args) {
    System.out.println(Reused.eqZero());
  }
}`
	compileWithJavacOn(t, dir, "ReusedDriver", driver, dir)
	expected := runJava(t, dir, "ReusedDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "ReusedDriver")
	if actual != expected || actual != "6\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// With a debug table, a variable's slot is free once its range is over, and
// javac hands it to the next scope: `sUID` is declared after the first loop and
// takes its array copy's slot, so the second loop's unnamed index lands where
// the first loop's `boolean bit` was. The table has no row for the index, and the
// store is a boolean's slot no more - `b = 0; while (b < n)` was what came out
// of reading it as one.
const slotFreedSource = `public class SlotFreed {
  static String bits(boolean[] a, boolean[] b) {
    StringBuilder sb = new StringBuilder();
    boolean[] iUID = a;
    if (iUID != null) { for (boolean bit : iUID) { sb.append(bit ? 1 : 0); } }
    boolean[] sUID = b;
    if (sUID != null) { for (boolean bit : sUID) { sb.append(bit ? 1 : 0); } }
    return sb.toString();
  }
}
`

func TestDecompileStartsANewVariableWhereADebugTableRangeIsOver(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavacFlags(t, dir, "SlotFreed", slotFreedSource, "", true)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	for _, want := range []string{"boolean bit;", "boolean bit_2;"} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if regexp.MustCompile(`while \(bit(?:_2)? <`).MatchString(source) {
		t.Errorf("a boolean is the loop index:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "SlotFreed", source)
	if _, err := os.Stat(filepath.Join(again, "SlotFreed.class")); err != nil {
		t.Fatalf("the decompiled class did not recompile: %v", err)
	}
	driver := `public class SlotFreedDriver {
  public static void main(String[] args) {
    System.out.println(SlotFreed.bits(new boolean[] { true, false, true }, new boolean[] { false, true }));
  }
}`
	compileWithJavacOn(t, dir, "SlotFreedDriver", driver, dir)
	expected := runJava(t, dir, "SlotFreedDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "SlotFreedDriver")
	if actual != expected || actual != "10101\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// An inner class's constructor takes the enclosing instance first, and source
// passes it another way: implicitly, from a method of the enclosing class, or
// as the qualifier of `outer.new In(...)` / `outer.super(...)`. javac
// null-checks the qualifier (`dup; requireNonNull; pop`) and stores it before
// `super()`, neither of which source writes. The callers are top-level classes
// so each decompiled file recompiles on its own against the original classes.
const innerlySource = `public class Innerly {
  int f;
  Innerly(int f) { this.f = f; }
  class In { int g; In(int a) { g = a + f; } In() { this(0); } int plus() { return g + f; }
    In(String s) { this(new Object() {}.hashCode() & 0); }
    class Deep { int h() { return g * 10; } } }
  In own() { return new In(1); }
  static Runnable ref(Object x) { return x::notify; }
  static int rec() { record Q(int x) {} return new Q(3).x(); }
  static class SN { int v = 5; SN(Innerly o) { v += o.f; } }
  static SN sn(Innerly o) { return new SN(o); }
}
class InnerlySub extends Innerly.In {
  InnerlySub(Innerly o) { o.super(5); }
  InnerlySub(Innerly o, boolean c) { o.super(); if (c) { int t = g; System.out.println(t); } }
  InnerlySub(Innerly o, String s) { o.super(new Object() {}.hashCode() & 0); }
  int twice() { return g * 2; }
}
class InnerlyMk {
  static Innerly.In make(Innerly o) { return o.new In(2); }
  static Innerly.In.Deep deep(Innerly o) { return o.new In(3).new Deep(); }
  static int sum(Innerly o) {
    return make(o).g + deep(o).h() + new InnerlySub(o).twice() + o.own().plus(); }
}
`

func TestDecompilePassesAnInnerClassItsEnclosingInstance(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	orig := filepath.Join(dir, "orig")
	compileWithJavac(t, orig, "Innerly", innerlySource)
	sources := map[string]string{}
	for _, name := range []string{"Innerly", "Innerly$In", "Innerly$In$Deep", "InnerlySub", "InnerlyMk"} {
		source, err := Decompile(readFile(t, filepath.Join(orig, name+".class")))
		if err != nil {
			t.Fatalf("decompile %s: %v", name, err)
		}
		sources[name] = source
	}
	for _, want := range []struct{ name, text string }{
		{"Innerly", "return new Innerly.In(1);"},
		// A static nested class taking the outer type first: the InnerClasses
		// flag says so, and the argument stays one.
		{"Innerly", "return new Innerly.SN(arg0);"},
		// A bound method reference is written as a lambda, so the null check
		// javac put in front of it stays a statement.
		{"Innerly", "Objects.requireNonNull(arg0);"},
		// A local record is a local class: named for its method, not writable.
		{"Innerly", "cappu: a local class"},
		{"Innerly$In", "this.this$0 = arg0;"},
		// Its own constructors keep the parameter, so a `this(...)` passes it
		// on - the stub of one that gave up too.
		{"Innerly$In", "this(arg0, 0);"},
		{"Innerly$In", "this((Innerly) null, (int) 0);"},
		{"Innerly$In$Deep", "this.this$1 = arg0;"},
		{"InnerlySub", "arg0.super(5);"},
		// A qualified `super()` with no arguments is not the implicit one, and
		// the hoisted declaration follows it.
		{"InnerlySub", "arg0.super();\nint var3;"},
		// A chain call never reached is stubbed with its qualifier.
		{"InnerlySub", "((Innerly) null).super((int) 0);"},
		{"InnerlyMk", "return arg0.new In(2);"},
		{"InnerlyMk", "return arg0.new In(3).new Deep();"},
	} {
		if !strings.Contains(sources[want.name], want.text) {
			t.Errorf("%s: expected %q:\n%s", want.name, want.text, sources[want.name])
		}
	}
	if strings.Contains(sources["Innerly$In"], "requireNonNull") || strings.Contains(sources["InnerlyMk"], "/* cappu:") ||
		strings.Contains(sources["Innerly$In$Deep"], "/* cappu:") {
		t.Errorf("unexpected bail or null check:\n%s\n%s", sources["InnerlyMk"], sources["Innerly$In"])
	}
	// The nested files carry their binary names, which the enclosing file
	// cannot resolve on its own yet - and javac, seeing the original `Innerly`
	// name them in its InnerClasses, compiles a `class Innerly$In` as the inner
	// class itself, enclosing instance and all. The top-level callers recompile.
	again := filepath.Join(dir, "again")
	for _, name := range []string{"InnerlySub", "InnerlyMk"} {
		compileWithJavacOn(t, again, name, sources[name], orig)
		if _, err := os.Stat(filepath.Join(again, name+".class")); err != nil {
			t.Fatalf("%s did not recompile: %v", name, err)
		}
	}
	driver := `public class InnerlyDriver {
  public static void main(String[] args) {
    System.out.println(InnerlyMk.sum(new Innerly(7)) + " " + new InnerlySub(new Innerly(1), true).twice());
    try { Innerly.ref(null); System.out.println("no NPE"); } catch (NullPointerException e) { System.out.println("NPE"); }
  }
}`
	compileWithJavacOn(t, dir, "InnerlyDriver", driver, orig)
	sep := string(os.PathListSeparator)
	expected := runJava(t, orig+sep+dir, "InnerlyDriver")
	actual := runJava(t, again+sep+orig+sep+dir, "InnerlyDriver")
	// 9 + 100 + 24 + 15; the subclass prints its g first
	if actual != expected || actual != "1\n148 2\nNPE\n" {
		t.Errorf("the decompiled classes run differently: %q vs %q", actual, expected)
	}
}

// A condition is rendered against the types its locals have when it is
// written, and a local that is only inferred may turn out a boolean later. A
// condition stored into a variable is rewritten then, like one branched on -
// `w = !w` - but one written into anything else is text by then, and says so.
// A materialized condition is no constant, so it takes the cast an int would
// where a byte, short or char belongs.
const frozenSource = `public class Frozen {
  static int count;
  static void takeB(boolean b) {}
  static void takeByte(byte b) { count += b; }
  static boolean lv(int a) { boolean w = false; for (int i = 0; i < a; i++) { w = !w; } return w; }
  static boolean m(int a, int b) { boolean ok = a > b; count += ok ? 1 : 0; return ok; }
  static boolean arg(int a, int b) { boolean ok = a > b; takeB(ok == false); return ok; }
  static byte by(boolean flag) { byte b = flag ? (byte) 1 : (byte) 0; return b; }
  static short sh(boolean flag) { return flag ? (short) 1 : (short) 0; }
  static char ch(boolean flag) { return flag ? (char) 1 : (char) 0; }
  static void bya(boolean flag) { byte[] a = new byte[1]; a[0] = flag ? (byte) 1 : (byte) 0; takeByte(a[0]); }
}
`

func TestDecompileRewritesAStoredConditionOnARetype(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Frozen", frozenSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"boolean var1 = false;", "var1 = !var1;",
		"byte var1 = (byte) (arg0 ? 1 : 0);", "return (short) (arg0 ? 1 : 0);",
		"return (char) (arg0 ? 1 : 0);", "var1[0] = (byte) (arg0 ? 1 : 0);",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	// m and arg: the condition over ok went into an operand, an argument.
	if strings.Count(source, "cappu: a retyped variable in a condition already written") != 2 ||
		strings.Count(source, "cappu: ") != 4 {
		t.Errorf("expected two frozen-condition bails:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Frozen", source)
	if _, err := os.Stat(filepath.Join(again, "Frozen.class")); err != nil {
		t.Fatalf("the decompiled class did not recompile: %v", err)
	}
	driver := `public class FrozenDriver {
  public static void main(String[] args) {
    Frozen.bya(true);
    System.out.println(Frozen.lv(3) + " " + Frozen.lv(4) + " " + Frozen.by(true) + Frozen.sh(false)
      + (int) Frozen.ch(true) + " " + Frozen.count);
  }
}`
	compileWithJavacOn(t, dir, "FrozenDriver", driver, dir)
	expected := runJava(t, dir, "FrozenDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "FrozenDriver")
	if actual != expected || actual != "true false 101 1\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// An arm of a conditional expression may allocate - `r != null ? r : new
// SecureRandom()` - as it may call: the arm runs once, in its place. Only an
// arm two branches share (the merge of a `||`) has to be pure.
const ternewSource = `import java.security.SecureRandom;
public class Ternew {
  static int calls;
  static SecureRandom mk() { calls++; return new SecureRandom(); }
  static byte[] nonce(SecureRandom r) { byte[] n = new byte[12]; SecureRandom rng = (r != null) ? r : new SecureRandom(); rng.nextBytes(n); return n; }
  static Object pick(boolean c, Object o) { return c ? o : new int[3]; }
  static int len(boolean c) { return (c ? new int[2] : new int[5]).length; }
  static Object call(boolean c) { return c ? mk() : new Object(); }
  static boolean cond() { return new Object().hashCode() != 0 && calls >= 0; }
  static RuntimeException nul(boolean c) { RuntimeException e = c ? null : new IllegalStateException("x"); return e == null ? new IllegalArgumentException("y") : e; }
  static Exception ret(boolean c, java.io.IOException io) { return c ? new IllegalStateException("z") : io; }
  static Exception store(boolean c, java.io.IOException io) { Exception e = c ? new IllegalStateException("z") : io; return e; }
  Object impl; int[] cache = new int[4];
  Object compute() { calls++; return new Object(); }
  Object impl() { Object i = impl; return i != null ? i : (impl = compute()); }
  int cached(int k) { int v = cache[k]; return v != 0 ? v : (cache[k] = k * 7); }
  static int loc(boolean c, int x) { int r; return c ? (r = x + 1) : (r = 2); }
}
`

func TestDecompileAllocatesInATernaryArm(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Ternew", ternewSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"SecureRandom var2 = arg0 != null ? arg0 : new SecureRandom();",
		"return arg0 ? arg1 : new int[3];",
		"return (arg0 ? new int[2] : new int[5]).length;",
		"return arg0 ? mk() : new Object();",
		"return new Object().hashCode() != 0 && calls >= 0;",
		// A `null` arm is of the other arm's type; a return is target-typed.
		"IllegalStateException var1 = arg0 ? null : new IllegalStateException(\"x\");",
		"return var1 == null ? new IllegalArgumentException(\"y\") : var1;",
		"return arg0 ? new IllegalStateException(\"z\") : arg1;",
		// A variable typed from arms that differ needs their least upper bound,
		// which only a debug table can say.
		"cappu: a conditional whose arms differ in type",
		// An arm may carry an assignment used as a value: an expression.
		"return var1 != null ? var1 : (this.impl = this.compute());",
		"return var2 != 0 ? var2 : (this.cache[arg0] = arg0 * 7);",
		"return arg0 ? (var2 = arg1 + 1) : (var2 = 2);",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Count(source, "/* cappu:") != 1 {
		t.Errorf("expected one bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Ternew", source)
	driver := `public class TernewDriver {
  public static void main(String[] a) {
    System.out.println(Ternew.nonce(null).length + " " + ((int[]) Ternew.pick(false, null)).length + " "
      + Ternew.len(true) + " " + (Ternew.call(true) != null) + " " + Ternew.cond() + " " + Ternew.calls
      + " " + Ternew.nul(true).getMessage() + Ternew.nul(false).getMessage() + " " + Ternew.ret(false, null));
    Ternew t = new Ternew();
    System.out.println((t.impl() == t.impl()) + " " + t.cached(2) + t.cached(2) + " " + Ternew.loc(true, 5) + Ternew.loc(false, 5) + " " + Ternew.calls);
  }
}`
	compileWithJavacOn(t, dir, "TernewDriver", driver, dir)
	expected := runJava(t, dir, "TernewDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "TernewDriver")
	if actual != expected || actual != "12 3 2 true true 1 yx null\ntrue 1414 62 2\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// An arm may build an array literal - a `dup` and a store into the copy per
// element - or create an inner class against an instance, which javac checks
// with `dup; requireNonNull; pop`. Neither is a statement: the arm is still a
// value (#75).
func TestDecompileWritesAnArrayLiteralInATernaryArm(t *testing.T) {
	source := roundTrip(t, "Literal", `import java.util.Arrays;
public class Literal {
  int[] f;
  static Object[] keys(String c) { return c != null ? new Object[] {c.length()} : null; }
  void set(int[] a) { this.f = a == null ? new int[] {1} : (int[]) a.clone(); }
  static String join(String a, String b) { return String.join(",", a == null ? new String[] {b} : new String[] {a, b}); }
  static int[][] nested(boolean c) { return c ? new int[][] {{1, 2}, {3}} : new int[0][]; }
  class In { int v = 3; }
  static int inner(Literal t, boolean b) { return (b ? t.new In() : null) == null ? 0 : 1; }
  public static void main(String[] args) {
    Literal t = new Literal();
    t.set(null);
    System.out.println(Arrays.toString(keys("ab")) + keys(null) + Arrays.toString(t.f) + join(null, "x") + join("y", "z")
        + Arrays.deepToString(nested(true)) + nested(false).length + inner(t, true) + inner(t, false));
  }
}
`)
	wantText(t, source,
		"return arg0 != null ? new Object[]{Integer.valueOf(arg0.length())} : null;",
		"this.f = arg0 == null ? new int[]{1} : (int[]) arg0.clone();",
		"arg0 == null ? new String[]{arg1} : new String[]{arg0, arg1}",
		"return arg0 ? new int[][]{new int[]{1, 2}, new int[]{3}} : new int[0][];",
		"return (arg1 ? arg0.new In() : null) == null ? 0 : 1;")
	wantNoText(t, source, "cappu:")
}

// An arm may take several conditionals as operands, one after another - a
// concatenation javac wrote with a StringBuilder, as java.base is built (#75).
func TestDecompileWritesConditionalOperandsInARowInATernaryArm(t *testing.T) {
	source := roundTripAll(t, "Operands", map[string]string{"Operands.java": `public class Operands {
  String date, time, chrono;
  Operands(String d, String t, String c) { date = d; time = t; chrono = c; }
  public String toString() {
    return "Localized(" + (chrono != null ? chrono : (date != null ? date : "") + "," + (time != null ? time : "")) + ")";
  }
  static int sum(boolean c, int a, int b) { return c ? 0 : (a > 0 ? a : -a) + (b > 0 ? b : -b); }
  public static void main(String[] args) {
    System.out.println(new Operands(null, "t", null) + " " + new Operands("d", null, "c") + " " + sum(false, -2, 3) + sum(true, 1, 1));
  }
}
`}, "-XDstringConcat=inline")["Operands"]
	wantText(t, source, "return arg0 ? 0 : (arg1 > 0 ? arg1 : -arg1) + (arg2 > 0 ? arg2 : -arg2);")
	wantNoText(t, source, "cappu:")
}

// A `?:` returned from inside a loop has its arms meet at the `return`, past
// the loop's body: where the loop's own merge points end, the method's say
// where the value goes (#75). So do the arms of one assigned on the way out,
// where the block they meet in ends the method. Not where that block goes on:
// a `?:` assigned before a `break` meets past the loop, where the code that
// follows is not the loop's to write.
func TestDecompileWritesATernaryReturnedInsideALoop(t *testing.T) {
	source := roundTrip(t, "Returned", `public class Returned {
  static boolean bit(char[] g, int pt) {
    for (int i = 0; i < g.length; i++) { if (pt <= g[i]) return (g[i] & 2) != 0; }
    return true;
  }
  static int pick(int[] g, int pt) {
    int i = 0;
    while (i < g.length) { if (pt <= g[i]) return g[i] > 2 ? 7 : 8; i++; }
    return 0;
  }
  static boolean pairs(char[] g, int pt) {
    if (g.length > 0) {
      for (int i = 0; i < g.length; i += 2) {
        if (pt <= g[i]) return (g[i + 1] & 2) != 0;
      }
      return true;
    }
    return pt > 3;
  }
  static int mismatch(long[] a, long[] b, boolean big) {
    for (int i = 0; i < a.length; i++) {
      if (a[i] != b[i]) {
        long x = a[i] ^ b[i];
        int o = big ? Long.numberOfLeadingZeros(x) >> 3 : Long.numberOfTrailingZeros(x) >> 3;
        return (i << 3) + o;
      }
    }
    return -1;
  }
  public static void main(String[] args) {
    long[] l = {1, 2, 3};
    System.out.println(mismatch(l, new long[] {1, 2, 3}, true) + " " + mismatch(l, new long[] {1, 6, 3}, true) + " " +
        mismatch(l, new long[] {1, 2, 3 << 20}, false));
    char[] g = {5, 2, 9, 0};
    System.out.println(bit(g, 3) + " " + bit(g, 7) + " " + bit(g, 12) + " " + pick(new int[] {1, 5, 2}, 4) + " " +
        pick(new int[] {1, 2}, 2) + " " + pick(new int[0], 1) + " " + pairs(g, 3) + " " + pairs(g, 7) + " " +
        pairs(new char[0], 4));
  }
}
`)
	wantText(t, source, "return (arg0[var2] & 2) != 0;", "return arg0[var2] > 2 ? 7 : 8;",
		" = arg2 ? Long.numberOfLeadingZeros(")
	wantNoText(t, source, "cappu:")
}

// Inside `synchronized` too: the block the arms meet in releases the monitor
// and returns, which the statement writes as its `return` (#96).
func TestDecompileWritesATernaryReturnedInsideALoopInsideSynchronized(t *testing.T) {
	source := roundTrip(t, "Locked", `public class Locked {
  static int pick(Object lock, int[] a, boolean big) {
    synchronized (lock) {
      for (int i = 0; i < a.length; i++) {
        if (a[i] > 2) return big ? a[i] >> 1 : a[i] << 1;
      }
      return -1;
    }
  }
  static int out(Object lock, int[] a, boolean big) {
    synchronized (lock) {
      for (int i = 0; i < a.length; i++) {
        if (a[i] > 2) {
          int o = big ? a[i] >> 1 : a[i] << 1;
          return i + o;
        }
      }
    }
    return -1;
  }
  static int fail(Object lock, int[] a, boolean big) {
    synchronized (lock) {
      for (int i = 0; i < a.length; i++) {
        if (a[i] > 2) throw big ? new IllegalStateException("s" + i) : new IllegalArgumentException("a" + i);
      }
      return a.length;
    }
  }
  static String failed(Object lock, int[] a, boolean big) {
    try {
      return "" + fail(lock, a, big);
    } catch (RuntimeException e) {
      return e.getMessage() + (Thread.holdsLock(lock) ? " held" : "");
    }
  }
  public static void main(String[] args) {
    Object lock = new Object();
    int[] a = {1, 6, 3};
    System.out.println(pick(lock, a, true) + " " + pick(lock, a, false) + " " + pick(lock, new int[] {1}, true) + " " +
        out(lock, a, true) + " " + out(lock, a, false) + " " + out(lock, new int[0], true) + " " +
        failed(lock, a, true) + " " + failed(lock, a, false) + " " + failed(lock, new int[] {1}, true));
  }
}
`)
	wantText(t, source, "synchronized (", "return arg2 ? arg1[var4] >> 1 : arg1[var4] << 1;",
		"var5 = arg2 ? arg1[var4] >> 1 : arg1[var4] << 1;", "throw arg2 ? ")
	wantNoText(t, source, "cappu:")
}

// `null` is of every reference type: `T x = null; ... x = get();` is one
// variable, typed by the first real value, and `x = null` later does not begin
// another one. Without a debug table the store's type was all a slot had to go
// on, and either shape split the variable in two - the second read stale, or
// never initialized.
const nullishSource = `public class Nullish {
  static String a(boolean c) { String s = null; if (c) { s = "x"; } return s == null ? "-" : s; }
  static String b(boolean c) { String s = "y"; if (c) { s = null; } return s == null ? "-" : s; }
  static int[] arr(boolean c) { int[] a = null; if (c) { a = new int[2]; } return a == null ? new int[0] : a; }
  static Object caught(boolean c) { Object o = null; try { o = c ? "q" : Integer.valueOf(1); } catch (RuntimeException e) { return o; } return o; }
  static String f(Object o) { return "O"; }
  static String f(String s) { return "S"; }
  static void use(Object o) {}
  // Read before the first real value: what the reads ask for types it, not
  // the value - javac chose f(Object) by the declared type.
  static String readFirst(boolean c) { Object o = null; String r = f(o); if (c) o = "x"; return r + f(o); }
  // The value says nothing about the declared type either way: the use does.
  static String typedByUse(boolean c) { Object o = null; if (c) o = "s"; return f(o); }
  static String typedByUse2(boolean c) { String o = null; if (c) o = "s"; return f(o); }
  // Carried around a loop: the read before the store and the store are one variable.
  static int loop(String[] a) { Object x = null; int n = 0; for (String s : a) { if (x != null) n++; x = s.trim(); } return n; }
  static String carried(int[] a) { Object x = "a"; String r = ""; for (int i : a) { r += x; x = Integer.valueOf(i); } return r; }
  static String erased(String[] s) { int x = 0; String r = ""; for (int i = 0; i < s.length; i++) { r += x; x = s[i].charAt(0); } return r; }
  static boolean compared(boolean c, Integer i) { Object o = null; boolean r = o == i; if (c) o = "s"; return r; }
  // A dead variable's slot, reused: the new one is its own, and its type is
  // what its first use asks for.
  static String reused() { { String s = "a"; f(s); } { Object o = null; return f(o); } }
  static Integer afterLoop(java.util.List<String> l) { for (String s : l) { use(s); } Integer r = null; return r; }
  static Object nested(boolean c, boolean d, Integer i, String s, Integer j) { Object o = c ? (d ? i : s) : j; return o; }
  static Object bound(boolean c, Object p) { String s = "a"; use(s); Object o = c ? p : "s"; return o; }
}
`

func TestDecompileKeepsANullStoreInItsVariable(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Nullish", nullishSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"String var1 = null;", "var1 = \"x\";",
		"String var1 = \"y\";", "var1 = null;",
		"int[] var1 = null;", "var1 = new int[2];",
		"Object var1 = null;", "var1 = arg0 ? \"q\" : Integer.valueOf(1);",
		"Object var2 = null;", "boolean var3 = var2 == arg1;",
		"Object var0_2 = null;", "return f(var0_2);",
		"Object var1 = null;\nString var2 = f(var1);", "return var2 + f((Object) var1);",
		"var1 = var6.trim();", "Object var1 = \"a\";", "var1 = Integer.valueOf(var6);", "int var1 = 0;", "var1 = arg0[var3].charAt(0);",
		"Integer var1_2 = null;", "return var1_2;",
		"cappu: a conditional whose arms differ in type",
		"Object var3 = arg0 ? arg1 : \"s\";",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	// nested: the store of a conditional whose arms differ.
	if strings.Count(source, "/* cappu:") != 1 {
		t.Errorf("expected one bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Nullish", source)
	driver := `public class NullishDriver {
  public static void main(String[] x) {
    System.out.println(Nullish.a(true) + Nullish.a(false) + Nullish.b(true) + Nullish.b(false) + Nullish.arr(true).length + Nullish.caught(false)
      + Nullish.compared(true, 1) + Nullish.reused() + Nullish.afterLoop(java.util.List.of("q")) + Nullish.bound(false, 2)
      + Nullish.readFirst(true) + Nullish.typedByUse(true) + Nullish.typedByUse2(true) + " " + Nullish.loop(new String[]{"a", "b", "c"})
      + Nullish.carried(new int[]{1, 2}) + Nullish.erased(new String[]{"q", "z"}));
  }
}`
	compileWithJavacOn(t, dir, "NullishDriver", driver, dir)
	expected := runJava(t, dir, "NullishDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "NullishDriver")
	if actual != expected || actual != "x--y21falseOnullsOOOS 2a10113\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A literal `null` passed where `Object` is declared: the bytecode's choice of
// the `Object` overload (`String.valueOf`, `println`, `append` have a `char[]`
// one beside it) means source cast it, and the cast is written back. On a
// method of a call's result the `Object` is as likely a generic `T`, where the
// cast would not compile against the parameterized type and its absence may
// take another overload: the receiver is cast to the raw class the call names,
// whose members are erased, so `(Object) null` is what they take (#75). The
// receiver has to be the call's own, not whatever a static call's arguments
// happen to sit on, and not a `new`, which names its type arguments itself.
const nullArgSource = `import java.util.Optional;
public class NullArg {
  static String v() { return String.valueOf((Object) null); }
  static String o(Optional<String> op) { return op.orElse(null); }
  static Object w() { return new java.lang.ref.WeakReference<Object>(null).get(); }
  static long s() { return java.util.stream.Stream.of((Object) null).count(); }
  static String chained(java.util.Map<String, Optional<String>> m) { return m.get("k").orElse(null); }
  static Object direct(NullArgFinder f) { return f.find("k").orElse(null); }
  static String use(String a, String b) { return a + b; }
  static String foo() { return "f"; }
  static String underStatic() { return use(foo(), String.valueOf((Object) null)); }
  static String underConcat() { return foo() + String.valueOf((Object) null); }
  static String underAppend(StringBuilder sb) { return sb.append(foo()).append((Object) null).toString(); }
  String bar(Object o) { return "O"; }
  String bar(String s) { return "S"; }
  static NullArg make() { return new NullArg(); }
  String onNew() { return new NullArg().bar((Object) null); }
  String onCall() { return make().bar((Object) null); }
}
interface NullArgFinder { Optional<Object> find(String k); }
`

// A class read beside this one has its overloads known too: a method of it
// whose signature gives no parameter a type variable gets the argument cast
// like one of the file's own, to the parameter with its type arguments
// (`add((Collection<String>) l)`): cast raw, the method would take it by
// unchecked conversion only and return its result erased, whose overloads bind
// another way (Api10's `m(..).put(sb)`, decompiled on its own; written whole,
// Bag is erased and its `put(T)` binds no more). A value goes through the raw
// type first, which a cast types on its own (`Collections.emptyList()`, a
// field source cast raw). A parameter naming a class this class may not name,
// also one nested in a parameterized one (`Api10<String>.Priv`), is cast raw;
// a public one is named (`Api10<String>.Pub`), and a class the file names
// nowhere else (Use2's Integer) is imported. One with a type variable does not
// count, as the cast to its erased parameter may not compile against its type
// arguments, and a private overload, which the call does not see, a wider one,
// which never binds instead (`m(Object)` beside a package-private
// `m(Hidden)`), and a call of a known type no other takes, do not either. One
// of a class's type variable is not wider (`Bag<StringBuilder>`'s `put(T)`,
// also behind a parameter with nested type arguments, and an inner class's
// constructor, whose signature leaves out the outer instance, but
// `Outer.make()`, of a class beside, which a whole program writes erased,
// is cast raw, where `Inner(T)` is `Inner(Object)`), nor one of the
// method's own it bounds (`<X extends T> gen2(X)`); one in a type argument
// (`n(Collection<T>)`) or of the method's own (`<X> gen(X)`) is. A type this
// class may not name is no cast, also for a variable of a tentative type
// (`(Hidden)`, a private `(Api2.Key)`, a protected `(Api5.Key)` outside a
// subclass, which Sub5, a class nested in it and one of Api5's package name),
// nor to type arguments it may not name, where the cast is raw (`h((List) ..)`
// for a `List<Hidden>`). A literal `null` passed to an anonymous class's `new`
// with type arguments, or to an inner class's made through an instance, is not
// cast to the erased parameter, which the type arguments refuse: the receiver
// is cast to its raw class, or, an anonymous one's, the body is refused
// decompiled on its own.
func TestDecompileCastsAnArgumentWhereAnOverloadBesideWouldTakeIt(t *testing.T) {
	sources := map[string]string{
		"Pm.java": `public class Pm {
  String take(CharSequence c) { return "c"; }
  String take(String s) { return "s"; }
  String hid(Object o) { return "o"; }
  private String hid(String s) { return "s"; }
  String any(Object o) { return "a"; }
  String any(String s) { return "s"; }
}
`,
		"Box.java": `public class Box<T> {
  String put(T t) { return "t"; }
  String put(String s) { return "s"; }
  static Box<Integer> of() { return new Box<>(); }
}
`,
		"Reg.java": `import java.util.*;
public class Reg {
  String add(List<String> l) { return "L"; }
  String add(Collection<String> c) { return "C"; }
}
`,
		"Hidden.java": `package p;
class Hidden {}
`,
		"Pub.java": `package p;
public class Pub extends Hidden { public String t() { return "t"; } }
`,
		"A.java": `package p;
public class A extends Pub {}
`,
		"B.java": `package p;
public class B extends Pub {}
`,
		"Api.java": `package p;
public class Api {
  public String m(Hidden h) { return "h"; }
  public String m(Object o) { return "o"; }
  public String n(Hidden h) { return "h"; }
  public String n(String s) { return "s"; }
}
`,
		"Api2.java": `public class Api2 {
  private static class Key {}
  public static class PubKey extends Key { public String t() { return "t"; } }
  public static class K1 extends PubKey {}
  public static class K2 extends PubKey {}
  public String m(Key k) { return "k"; }
  public String m(String s) { return "s"; }
}
`,
		"Bag.java": `import java.util.*;
public class Bag<T> {
  public String put(T t) { return "T"; }
  public String put(CharSequence c) { return "C"; }
  public String at(int k, T t) { return "T"; }
  public String at(int k, CharSequence c) { return "C"; }
  public String deep(Map<String, List<String>> m, T t) { return "T"; }
  public String deep(Map<String, List<String>> m, CharSequence c) { return "C"; }
  public String arr(T[] t) { return "T"; }
  public String arr(CharSequence[] c) { return "C"; }
  public <X> String gen(X x) { return "X"; }
  public String gen(CharSequence c) { return "C"; }
  public <X extends T> String gen2(X x) { return "X"; }
  public String gen2(CharSequence c) { return "C"; }
  public static Bag<StringBuilder> make() { return new Bag<>(); }
}
`,
		"Api10.java": `import java.util.*;
public class Api10<T> {
  public Bag<StringBuilder> m(List<String> l) { return new Bag<>(); }
  public String m(T t) { return "t"; }
  public String n(List<String> l) { return "L"; }
  public String n(Collection<T> c) { return "C"; }
  public static Api10<Integer> make() { return new Api10<>(); }
  public static ArrayList<String> list() { return new ArrayList<>(List.of("a")); }
  public String c(Collection<String> c) { return "C"; }
  public String c(T t) { return "t"; }
  public static ArrayList<Object> objs() { return new ArrayList<>(); }
  public String e(Map.Entry<String, Integer> e) { return "E"; }
  public String e(T t) { return "t"; }
  public static AbstractMap.SimpleEntry<String, Integer> entry() { return new AbstractMap.SimpleEntry<>("k", 1); }
  private class Priv {}
  public String q(List<Api10<String>.Priv> l) { return "Q"; }
  public String q(T t) { return "t"; }
  public Bag<StringBuilder> i(List<Integer> l) { return new Bag<>(); }
  public String i(T t) { return "t"; }
  public static ArrayList<Integer> ints() { return new ArrayList<>(); }
  public class Pub {}
  public Bag<StringBuilder> u(List<Api10<String>.Pub> l) { return new Bag<>(); }
  public String u(T t) { return "t"; }
  public static ArrayList<Api10<String>.Pub> pubs() { return new ArrayList<>(); }
  public static final ArrayList<Object> OBJS = new ArrayList<>();
  public static ArrayList<Api10<String>.Priv> privs() { return new ArrayList<>(); }
}
`,
		"Api5.java": `package p;
public class Api5<T> {
  protected static class Key {}
  public static class PubKey extends Key {}
  public String m(Key k) { return "k"; }
  public String m(T t) { return "t"; }
  public static Api5<PubKey> make() { return new Api5<>(); }
}
`,
		"Same.java": `package p;
public class Same { public static String use(Api5.PubKey k) { return Api5.make().m((Api5.Key) k); } }
`,
		"Outer.java": `public class Outer<T> {
  public class Inner {
    public final String r;
    public Inner(T t) { r = "T"; }
    public Inner(CharSequence c) { r = "C"; }
  }
  public class Taker { public String put(T t) { return "t"; } }
  public static Outer<StringBuilder> make() { return new Outer<>(); }
}
`,
		"Use.java": `import java.util.*;
public class Use {
  static <X> X id(X x) { return x; }
  static String merged(boolean f) {
    p.Pub x;
    if (f) x = new p.A(); else x = new p.B();
    String r = new p.Api().n(x) + new p.Api().m(x);
    return r + x.t();
  }
  static String keyed(boolean f) {
    Api2.PubKey x;
    if (f) x = new Api2.K1(); else x = new Api2.K2();
    return new Api2().m(x) + x.t();
  }
  public static void main(String[] args) {
    StringBuilder sb = new StringBuilder("b");
    Pm pm = new Pm();
    List<String> l = new ArrayList<>();
    System.out.println(pm.take((CharSequence) "s") + pm.take("s") + Box.of().put(5) + pm.hid("h")
        + pm.any(Integer.valueOf(4)) + new Reg().add((Collection<String>) l) + new p.Api().m(new p.Pub())
        + Box.of().put(id(6)) + merged(true) + keyed(false) + Bag.make().put((CharSequence) sb)
        + Bag.make().at(1, (CharSequence) sb));
    StringBuilder[] sbs = { sb };
    p.Api5.PubKey k5 = new p.Api5.PubKey();
    System.out.println(Api10.make().n(Api10.list()) + new p.Api5<String>().m(k5)
        + Outer.make().new Inner((CharSequence) sb).r + Bag.make().deep(Map.of(), (CharSequence) sb)
        + Bag.make().arr((CharSequence[]) sbs) + Bag.make().gen((CharSequence) sb) + (args.length > 0 && added())
        + new p.Api6<String>().h(p.Api6.hiddens()));
    System.out.println(Api10.make().c(Collections.emptyList()) + Api10.make().c((List) Api10.objs()) + Api10.make().c((List) Api10.OBJS)
        + Api10.make().q(Api10.privs()) + Bag.make().gen2((CharSequence) sb) + Sub5.N.use(k5) + p.Same.use(k5)
        + (args.length > 0 ? taken() : ""));
  }
  static String taken() { return Outer.make().new Taker().put(null); }
  static boolean added() { return new ArrayList<String>(List.of("a")) {}.add(null); }
}
`,
		"Api6.java": `package p;
import java.util.*;
public class Api6<T> {
  public String h(List<Hidden> l) { return "l"; }
  public String h(T t) { return "t"; }
  public static ArrayList<Hidden> hiddens() { return new ArrayList<>(); }
}
`,
		"Sub5.java": `public class Sub5 extends p.Api5<String> {
  public static String use(p.Api5.PubKey k) { return new p.Api5<String>().m(k); }
  public static class N { public static String use(p.Api5.PubKey k) { return p.Api5.make().m((p.Api5.Key) k); } }
}
`,
		"Use2.java": `public class Use2 {
  public static void main(String[] args) {
    System.out.println(Api10.make().m(Api10.list()).put(new StringBuilder()) + Api10.make().e(Api10.entry())
        + Api10.make().i(Api10.ints()).put(new StringBuilder()) + Api10.make().u(Api10.pubs()).put(new StringBuilder()));
  }
}
`,
	}
	for _, flags := range [][]string{nil, {"-g"}} {
		text := roundTripAll(t, "Use", sources, flags...)["Use"]
		wantText(t, text, `.take((CharSequence) "s")`, `.take("s")`, `.put(Integer.valueOf(5))`, `.hid("h")`,
			`.any(Integer.valueOf(4))`, `.add((Collection<String>) `)
		wantNoText(t, text, "(Api5.Key)")
	}
	// Decompiled on its own, the call of `id(6)` is cast to Box<Integer>'s
	// type argument, not to put's erased parameter.
	classes, _ := decompileProgram(t, sources)
	at := filepath.Join(classes, "Use.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Use"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, ".put((Integer) id(", ".put((CharSequence) ", ".at(1, (CharSequence) ",
		"((Outer) Outer.make()).new Inner(var1)", ", (CharSequence) var1)", ".arr((CharSequence[]) ")
	wantText(t, text, "(Collection<String>) (Collection) Collections.emptyList()",
		"(Collection<String>) (Collection) Api10.objs()", "(Collection<String>) (Collection) Api10.OBJS",
		".q((List) ", ".gen2((CharSequence) ")
	wantNoText(t, text, "(Api5.Key)", ".gen((CharSequence) ", ".n((List", "{\n}.add((Object) null)")
	wantRefusedWhole(t, text, 1)
	wantText(t, text, "a null argument to a method of a call's result", "((Outer.Taker) ((Outer) Outer.make()).new Taker()).put((Object) null)")
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "again"), "Use", text, classes)
	at = filepath.Join(classes, "Use2.class")
	if text, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "Use2")); err != nil {
		t.Fatal(err)
	}
	wantText(t, text, ".m((List<String>) ", ".i((List<Integer>) ", ".u((List<Api10<String>.Pub>) ", "import java.util.Map;")
	wantNoText(t, text, "java.lang.System.")
	// Sub5's N is written inside Sub5, and may name Key like Sub5 itself; on
	// its own, it may not. Sub5's own call needs none: on a raw `new Api5()`,
	// m(T) is m(Object), which a PubKey binds after m(Key).
	for _, one := range []struct {
		name  string
		casts int
	}{{"Sub5", 1}, {"p/Same", 1}, {"Sub5$N", 0}} {
		at = filepath.Join(classes, filepath.FromSlash(one.name)+".class")
		nested, err := DecompileWith(readFile(t, at), SiblingsBeside(at, one.name))
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(nested, "(Api5.Key) "); n != one.casts {
			t.Errorf("%s: want %d casts to Api5.Key, not %d:\n%s", one.name, one.casts, n, nested)
		}
		compileWithJavacOn(t, filepath.Join(t.TempDir(), "nested"), filepath.Base(filepath.FromSlash(one.name)), nested, classes)
	}
	at = filepath.Join(classes, "Sub5.class")
	sub, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Sub5"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, sub, "(Api5.Key) ")
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "sub"), "Sub5", sub, classes)
	again := filepath.Join(t.TempDir(), "again2")
	compileWithJavacOn(t, again, "Use2", text, classes)
	if actual, expected := runJava(t, again+string(os.PathListSeparator)+classes, "Use2"), runJava(t, classes, "Use2"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
	// An inner class of a class without type parameters, made through an
	// instance, is of no parameterized type: a null passed to its method is
	// cast as to any, and the body with a lambda is written.
	own := roundTrip(t, "Own", `public class Own {
  public class Inner { public String take(Object o) { return "o"; } public String take(String s) { return "s"; } }
  public class Other {
    public String go() { java.util.List.of(1).forEach(x -> System.out.print(x)); return new Inner().take((Object) null); }
  }
  public static void main(String[] a) { System.out.println(new Own().new Other().go()); }
}
`)
	wantNoText(t, own, "cappu:", "((Own.Inner) ")
}

// Decompiled on its own against classes read beside, as a jar's are: a value
// declared of a generic class without type arguments is cast raw, which
// source passed by unchecked conversion, so that javac erases the call's
// result as before (a char[] read off it is an Object to `String.valueOf`);
// a null passed to an inner class's method goes through its raw class where
// a class further out has type parameters or is not read; and a type
// argument nested in a class not read is named as the class declaring the
// method knows it, not by its binary name.
func TestDecompileCastsAnArgumentAsItsSourceDeclaresIt(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	sources := map[string]string{
		"Api12.java": `import java.util.*;
public class Api12<T> {
  public List<char[]> g(List<Long> l) { return List.<char[]>of(new char[] {'a', 'b'}); }
  public String g(T t) { return "t"; }
  public String n(List<q.Lib.Item.Deep> l) { return "D"; }
  public String n(T t) { return "t"; }
  public static Api12<String> make() { return new Api12<>(); }
  @SuppressWarnings("rawtypes") public static ArrayList raw() { return new ArrayList(); }
  @SuppressWarnings("rawtypes") public static ArrayList RAW = new ArrayList();
  public static ArrayList<Long> longs() { return new ArrayList<>(); }
  public static ArrayList<q.Lib.Item.Deep> deeps() { return new ArrayList<>(); }
}
`,
		"Lib.java": `package q;
public class Lib<T> {
  public class Taker { public String put(T t) { return "t" + t; } }
  public static Lib<StringBuilder> make() { return new Lib<>(); }
  public static class Item { public static class Deep {} }
}
`,
		"Outer3.java": `public class Outer3<T> {
  public class Mid { public class Inner { public String take(T t) { return "T" + t; } } }
  public static Outer3<Integer> make() { return new Outer3<>(); }
  public static Outer3<Integer>.Mid mid() { return make().new Mid(); }
}
`,
		"UseRaw.java": `public class UseRaw {
  @SuppressWarnings("unchecked")
  public static void main(String[] a) {
    Runnable r = () -> System.out.print("");
    r.run();
    System.out.println(String.valueOf(Api12.make().g(Api12.raw()).get(0)).startsWith("[C")
        + " " + String.valueOf(Api12.make().g(Api12.RAW).get(0)).startsWith("[C")
        + " " + String.valueOf(Api12.make().g(Api12.longs()).get(0)).startsWith("[C")
        + Api12.make().n(Api12.deeps()) + taker() + mid());
  }
  static String taker() { return q.Lib.make().new Taker().put(null); }
  static String mid() { return Outer3.mid().new Inner().take(null); }
}
`,
	}
	classes, _ := decompileProgram(t, sources)
	at := filepath.Join(classes, "UseRaw.class")
	beside := SiblingsBeside(at, "UseRaw")
	jar := func(name string) ([]byte, bool) {
		if strings.HasPrefix(name, "q/") {
			return nil, false
		}
		return beside(name)
	}
	// Of the jar, only Lib itself may be missing, not its nested classes.
	nested := func(name string) ([]byte, bool) {
		if strings.TrimSuffix(name, ".class") == "q/Lib" {
			return nil, false
		}
		return beside(name)
	}
	text, err := DecompileWith(readFile(t, at), nested)
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "((Lib.Taker) ")
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "nested"), "UseRaw", text, classes)
	if text, err = DecompileWith(readFile(t, at), jar); err != nil {
		t.Fatal(err)
	}
	wantText(t, text, ".g((List) Api12.raw())", ".g((List) Api12.RAW)", ".g((List<Long>) (List) Api12.longs())",
		".n((List<Lib.Item.Deep>) (List) Api12.deeps())", "((Lib.Taker) ", "((Outer3.Mid.Inner) ")
	wantNoText(t, text, "Lib$Item")
	again := filepath.Join(t.TempDir(), "again")
	compileWithJavacOn(t, again, "UseRaw", text, classes)
	if actual, expected := runJava(t, again+string(os.PathListSeparator)+classes, "UseRaw"), runJava(t, classes, "UseRaw"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
}

// Which overloads a call of an inherited method sees: the superclass chain's
// method before an interface's of the same erasure (Own17's m(Object), not
// I17's m(T)); a private overload of the owner where this file declares it
// (P17's m(String)), not one above the owner (of P217) or of a class beside
// (Q17's); and above a class this file writes, which it names raw (`extends
// Gen17`), no type variable narrows an overload, also further up (N2's) and
// of its interfaces (Im's IG17): Gen17's put(T) is put(Object) there, beside
// which put(CharSequence) binds a StringBuilder. An anonymous class keeps
// the type arguments of its `new`, which an overload's type variable takes
// (GenC17(T) beside GenC17(CharSequence), GenL17(T), which takes no list,
// also of an array), each its own (Sw17's B, G2L17's B after a bounded A),
// and a method's, written as its bound (bound's X), also one that names an
// inner class of a parameterized one (Box17<String>.In), and the constructor
// its `super(..)` calls is the one called, also where a type variable's
// argument is not its erasure (Gen217's); of a class this file writes,
// written erased, the erased one (GenW's), but not of a class beside whose
// name has a `$` (Use17$Gen).
func TestDecompileSeesTheOverloadsJavaSeesAbove(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	sources := map[string]string{
		"Gen17.java": `public class Gen17<T> {
  public String put(T t) { return "G.t "; }
  public String put(CharSequence c) { return "G.c "; }
}
`,
		"Base17.java": `public class Base17 {
  public String m(Object o) { return "B.obj "; }
  public String m(String s) { return "B.str "; }
}
`,
		"BaseP17.java": "public class BaseP17 { public String m(Object o) { return \"P.obj \"; } }\n",
		"I17.java":     "public interface I17<T> { default String m(T t) { return \"I.t \"; } }\n",
		"IG17.java": `public interface IG17<T> {
  default String m(T t) { return "IG.t "; }
  default String m(CharSequence c) { return "IG.c "; }
}
`,
		"Mid17.java":  "public class Mid17 extends Base17 {}\n",
		"Own17.java":  "public class Own17 extends Mid17 implements I17<Object> {}\n",
		"Mid17G.java": "public class Mid17G<T> extends Gen17<T> {}\n",
		"GSub17.java": `public class GSub17<U> extends Gen17<U> {
  public static GSub17<StringBuilder> make() { return new GSub17<>(); }
  @SuppressWarnings("rawtypes") public static GSub17 raw() { return new GSub17<>(); }
}
`,
		"Sb17.java": "public class Sb17 extends Gen17<StringBuilder> {}\n",
		"GenC17.java": `public class GenC17<T> {
  public final String s;
  public GenC17(T t) { s = "C.t "; }
  public GenC17(CharSequence c) { s = "C.c "; }
}
`,
		"GenL17.java": `public class GenL17<T> {
  public final String s;
  public GenL17(java.util.List<T> l) { s = "L.list "; }
  public GenL17(Iterable<String> i) { s = "L.iter "; }
  public GenL17(T t) { s = "L.t "; }
}
`,
		"Hold17.java": `public class Hold17 {
  public static java.util.ArrayList<StringBuilder> f = new java.util.ArrayList<>();
  public static java.util.ArrayList<StringBuilder[]> g = new java.util.ArrayList<>();
  public static java.util.ArrayList<int[]> h = new java.util.ArrayList<>();
  public static java.util.ArrayList<Object> o = new java.util.ArrayList<>();
  public static java.util.ArrayList<Box17<String>.In> bf = new java.util.ArrayList<>();
  public static java.util.ArrayList<java.util.List<Box17<String>.In>> bg = new java.util.ArrayList<>();
}
`,
		"Box17.java": "public class Box17<A> { public class In {} }\n",
		"Use17$Gen.java": `public class Use17$Gen<T> {
  public final String s;
  public Use17$Gen(T t) { s = "D.t "; }
  public Use17$Gen(CharSequence c) { s = "D.c "; }
}
`,
		"Sw17.java": `public class Sw17<A, B> {
  public final String s;
  public Sw17(B b) { s = "S.b "; }
  public Sw17(CharSequence c) { s = "S.c "; }
}
`,
		"G2L17.java": `public class G2L17<A extends Comparable<A>, B> {
  public final String s;
  public G2L17(java.util.List<B> l) { s = "G.list "; }
  public G2L17(Iterable<String> i) { s = "G.iter "; }
  public G2L17(B b) { s = "G.b "; }
}
`,
		"Out17.java": `public class Out17<A> {
  public class In<T> {
    public final String s;
    public In(T t) { s = "O.t "; }
    public In(CharSequence c) { s = "O.c "; }
  }
}
`,
		"Gen217.java": `public class Gen217<T> {
  public final String s;
  public Gen217(T t, CharSequence c) { s = "2.cs "; }
  public Gen217(T t, String c) { s = "2.str "; }
}
`,
		"Q17.java": `public class Q17 {
  public String m(Object o) { return "Q.obj "; }
  private String m(String s) { return "Q.str "; }
}
`,
		"Use17.java": `public class Use17 extends Gen17<StringBuilder> {
  static class N<T> extends Gen17<T> {}
  static class S extends Gen17<StringBuilder> {}
  static class N2 extends Mid17G<StringBuilder> {}
  static class P17 extends BaseP17 { private String m(String s) { return "P.str "; } }
  static class P217 extends P17 {}
  static class Im implements IG17<StringBuilder> {}
  static class GenW<T> {
    final String s;
    GenW(T t) { s = "W.t "; }
    GenW(CharSequence c) { s = "W.c "; }
  }
  String go(StringBuilder sb) {
    return put(sb) + this.put(sb) + new N<StringBuilder>().put(sb) + new S().put(sb) + new N2().put(sb)
        + new Im().m(sb);
  }
  static String anon(StringBuilder sb) {
    return new Gen17<StringBuilder>() { String go(StringBuilder b) { return put(b); } }.go(sb)
        + new GenC17<StringBuilder>(sb) {}.s + new GenC17<Object>((Object) sb) {}.s
        + new GenC17<StringBuilder>((CharSequence) sb) {}.s + new GenL17<StringBuilder>(Hold17.f) {}.s
        + new GenL17<StringBuilder[]>(Hold17.g) {}.s + new GenL17<int[]>(Hold17.h) {}.s
        + new Gen217<StringBuilder>(sb, (CharSequence) "s") {}.s + new GenW<StringBuilder>(sb) {}.s
        + new GenW<StringBuilder>((CharSequence) sb) {}.s + new Use17$Gen<StringBuilder>(sb) {}.s
        + new Use17$Gen<StringBuilder>((CharSequence) sb) {}.s + new Sw17<Object, StringBuilder>((CharSequence) sb) {}.s
        + new Sw17<Object, StringBuilder>(sb) {}.s + new Sw17<StringBuilder, Object>(sb) {}.s
        + new GenL17<Object>(Hold17.o) {}.s + new G2L17<String, Object>(Hold17.o) {}.s
        + new GenL17<Box17<String>.In>(Hold17.bf) {}.s + new GenL17<java.util.List<Box17<String>.In>>(Hold17.bg) {}.s
        + bound(sb);
  }
  static <X extends StringBuilder> String bound(X x) {
    return new GenC17<X>(x) {}.s + new GenC17<X>((CharSequence) x) {}.s;
  }
  public static void main(String[] a) {
    System.out.println(new Use17().go(new StringBuilder()) + anon(new StringBuilder()) + new Own17().m((Object) "x")
        + new P17().m((Object) "y") + new P217().m("z") + new Q17().m("q") + raw(new StringBuilder()));
  }
  @SuppressWarnings({"rawtypes", "unchecked"})
  static String raw(StringBuilder sb) {
    GSub17<StringBuilder> g = new GSub17<>();
    Sb17 s = new Sb17();
    Gen17 r = s;
    return r.put((Object) sb) + g.put(sb) + new GSub17<StringBuilder>().put(sb) + GSub17.raw().put((Object) sb) + s.put(sb)
        + GSub17.make().put(sb) + new GenC17<StringBuilder>(sb).s;
  }
}
`,
	}
	classes, _ := decompileProgram(t, sources)
	at := filepath.Join(classes, "Use17.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Use17"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "return this.put((Object) arg0) + this.put((Object) arg0) + new Use17.N().put((Object) arg0)",
		"new Use17.S().put((Object) arg0) + new Use17.N2().put((Object) arg0)", "new Use17.Im().m((Object) arg0)", "return this.put(arg0);", "new GenC17<StringBuilder>(arg0) {", "new GenC17<Object>((Object) arg0) {",
		"new GenC17<StringBuilder>((CharSequence) arg0) {", "new GenL17<StringBuilder>(Hold17.f) {",
		"new GenL17<StringBuilder[]>(Hold17.g) {", "new GenL17<int[]>(Hold17.h) {", "new Use17.GenW<StringBuilder>((Object) arg0) {",
		"new Use17.GenW<StringBuilder>(arg0) {", "new Use17$Gen<StringBuilder>(arg0) {",
		"new Use17$Gen<StringBuilder>((CharSequence) arg0) {", "new Sw17<Object, StringBuilder>((CharSequence) arg0) {",
		"new GenL17<Object>(Hold17.o) {", "new G2L17<String, Object>(Hold17.o) {", "new GenL17<Box17<String>.In>(Hold17.bf) {",
		"new GenL17<List<Box17<String>.In>>(Hold17.bg) {",
		`new Gen217<StringBuilder>(arg0, (CharSequence) "s") {`,
		`new Own17().m((Object) "x")`, `P17().m((Object) "y")`, `P217().m("z")`, `new Q17().m("q")`,
		"return var3.put(arg0) + var1.put((Object) arg0) + new GSub17().put((Object) arg0) + GSub17.raw().put((Object) arg0)",
		"+ var2.put(arg0) + GSub17.make().put(arg0)",
		"new GenC17((Object) arg0).s;")
	again := filepath.Join(t.TempDir(), "again")
	compileWithJavacOn(t, again, "Use17", text, classes)
	if actual, expected := runJava(t, again+string(os.PathListSeparator)+classes, "Use17"), runJava(t, classes, "Use17"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
}

// An anonymous class of an inner class of a parameterized class names the
// outer class's type arguments before its superclass's: none of them is the
// argument of an overload's type variable (In(T) beside In(CharSequence)), so
// the cast stays. The text itself does not compile yet (the `new` names
// `Out17<String>.In` and passes the outer instance as an argument): only the
// cast is checked.
func TestDecompileTakesNoTypeArgumentOfAnOuterClass(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	sources := map[string]string{
		"Out17.java": `public class Out17<A> {
  public class In<T> {
    public final String s;
    public In(T t) { s = "O.t "; }
    public In(CharSequence c) { s = "O.c "; }
  }
}
`,
		"Use.java": `public class Use {
  static String go(StringBuilder sb) { return new Out17<String>().new In<StringBuilder>((CharSequence) sb) {}.s; }
  public static void main(String[] a) { System.out.println(go(new StringBuilder())); }
}
`,
	}
	classes, _ := decompileProgram(t, sources)
	at := filepath.Join(classes, "Use.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Use"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "(CharSequence) arg0) {")
}

// A program written whole writes a generic class erased, where an overload
// whose type variable the `new` of an anonymous class gives an argument takes
// what its erasure takes (GenB18(T) of a GenB18<T extends CharSequence> is
// GenB18(CharSequence)): the cast stays for it, and is right beside the
// class read too. It names the parameter's type arguments, as the `new`
// names the superclass's: raw, the argument would take GenR19(List<String>)
// and GenR19(Collection<Integer>) both, ambiguous.
func TestDecompileCastsAnAnonymousNewForTheErasureOfAnOverload(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	sources := map[string]string{
		"GenB18.java": `public class GenB18<T extends CharSequence> {
  public final String s;
  public GenB18(T t) { s = "B.t "; }
  public GenB18(Object o) { s = "B.o "; }
}
`,
		"UseB18.java": `public class UseB18 {
  static String go(StringBuilder sb) { return new GenB18<String>((Object) sb) {}.s + new GenB18<StringBuilder>(sb) {}.s; }
  static String raw() {
    return new GenR19<java.util.Vector<String>>(HoldR19.l) {}.s + new GenR19<java.util.Vector<String>>(HoldR19.n) {}.s
      + new GenR19<java.util.Vector<String>>(HoldR19.v) {}.s;
  }
  public static void main(String[] a) { System.out.println(go(new StringBuilder()) + raw()); }
}
`,
		"GenR19.java": `public class GenR19<T extends java.util.RandomAccess> {
  public final String s;
  public GenR19(T t) { s = "R.t "; }
  public GenR19(java.util.List<String> l) { s = "R.list "; }
  public GenR19(java.util.Collection<Integer> c) { s = "R.coll "; }
  public GenR19(java.util.Set<T> v) { s = "R.set "; }
}
`,
		"HoldR19.java": `public class HoldR19 {
  public static java.util.ArrayList<String> l = new java.util.ArrayList<>();
  public static java.util.ArrayList<Integer> n = new java.util.ArrayList<>();
  public static java.util.HashSet<java.util.Vector<String>> v = new java.util.HashSet<>();
}
`,
	}
	classes, decompiled := decompileProgram(t, sources)
	wantText(t, decompiled["UseB18"], "new GenB18<String>((Object) arg0) {", "new GenB18<StringBuilder>(arg0) {",
		"new GenR19<Vector<String>>((List<String>) ", "new GenR19<Vector<String>>((Collection<Integer>) ")
	expected := runJava(t, classes, "UseB18")
	alone := filepath.Join(t.TempDir(), "alone")
	compileWithJavacOn(t, alone, "UseB18", decompiled["UseB18"], classes)
	if actual := runJava(t, alone+string(os.PathListSeparator)+classes, "UseB18"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
	whole := filepath.Join(t.TempDir(), "whole")
	if err := os.MkdirAll(whole, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range decompiled {
		if err := os.WriteFile(filepath.Join(whole, name+".java"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	compileDir(t, whole)
	if actual := runJava(t, whole, "UseB18"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
}

// A nested class whose own file lost its InnerClasses and EnclosingMethod is
// written all the same in the file of the class it is named for, where that
// class's InnerClasses lists it: the private overloads of the classes it
// writes are seen, and their type variables erased, as of a class written
// here (Wo19's `priv`, `ipriv` and `m(T)` and Wo19$1's own `p`, called in
// Wo19$1, Wo19$In's private `m`, also in Wo19$2, Wo19$G's `G(U)`), also
// four deep (Wo19$A$B$C$1).
// A nested class decompiled on its own is at the top of its file, and writes
// no class around it: Sn19's G is generic there, and Al19$1's `this$0` and
// Al19$2's `val$o` are declared raw.
func TestDecompileWritesANestedClassItsOuterClassLists(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	classes, _ := decompileProgram(t, map[string]string{"Wo19.java": `public class Wo19<T> {
  private static String priv(Object o) { return "obj "; }
  private static String priv(String s) { return "str "; }
  private String ipriv(Object o) { return "iobj "; }
  private String ipriv(CharSequence s) { return "ics "; }
  String m(T t) { return "t "; }
  String m(String s) { return "s "; }
  static class In {
    private String m(Object o) { return "obj "; }
    private String m(String s) { return "str "; }
  }
  public static class G<U> {
    public final String s;
    public G(U u) { s = "G.u "; }
    public G(CharSequence c) { s = "G.c "; }
  }
  @SuppressWarnings("unchecked")
  String go(String s) {
    return new Object() {
        private String p(Object o) { return "pobj "; }
        private String p(String o) { return "pstr "; }
        public String toString() { return priv((Object) s) + ipriv((Object) s) + m((T) "x") + m("y") + p((Object) s); }
      }
      + new Object() { public String toString() { return new In().m((Object) s); } }.toString() + new In().m((Object) s) + new G<StringBuilder>((CharSequence) new StringBuilder()) { }.s
      + new G<StringBuilder>(new StringBuilder()) { }.s + A.B.C.f(s);
  }
  static class A { static class B { static class C {
    static String f(String s) {
      return new Object() {
        private String p(Object o) { return "pobj "; }
        private String p(String o) { return "pstr "; }
        public String toString() { return priv((Object) s) + p((Object) s); }
      }.toString();
    }
  } } }
  public static void main(String[] a) { System.out.println(new Wo19<Integer>().go("x")); }
}
`, "Wp19.java": `public class Wp19 {
  static String go(String s) {
    return new Object() {
      private String p(Object o) { return "pobj "; }
      private String p(String o) { return "pstr "; }
      public String toString() { return p((Object) s); }
    }.toString();
  }
  public static void main(String[] a) { System.out.println(go("x")); }
}
`, "Al19.java": `public class Al19<T> {
  String m(T t) { return "t "; }
  String m(String s) { return "s "; }
  @SuppressWarnings("unchecked")
  String go() { return new Object() { public String toString() { return m((T) "x") + m("y"); } }.toString(); }
  @SuppressWarnings({"unchecked", "rawtypes"})
  static String go(Al19<Integer> o) {
    return new Object() { public String toString() { return o.m((Integer) (Object) 1) + ((Al19) o).m((Object) "x") + o.m("y"); } }.toString();
  }
  public static void main(String[] a) { System.out.println(new Al19<Integer>().go() + go(new Al19<Integer>())); }
}
`, "Sn19.java": `public class Sn19 {
  public static class G<T> {
    public final String s;
    public G(T t) { s = "G.t "; }
    public G(CharSequence c) { s = "G.c "; }
  }
  public static class In { public static String go(StringBuilder sb) { return new G<StringBuilder>((CharSequence) sb) { }.s; } }
  public static void main(String[] a) { System.out.println(In.go(new StringBuilder())); }
}
`})
	expected := runJava(t, classes, "Wo19")
	for name, attributes := range map[string][]string{"Wo19$1": {"InnerClasses", "EnclosingMethod"}, "Wo19$In": {"InnerClasses"}, "Wo19$G": {"InnerClasses"}} {
		at := filepath.Join(classes, name+".class")
		b := readFile(t, at)
		for _, attribute := range attributes {
			stripped := bytes.Replace(b, []byte(attribute), []byte(attribute[:len(attribute)-1]+"z"), 1)
			if bytes.Equal(stripped, b) {
				t.Fatalf("%s has no %s", name, attribute)
			}
			b = stripped
		}
		if err := os.WriteFile(at, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	at := filepath.Join(classes, "Wo19.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Wo19"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "priv((Object) ", "ipriv((Object) ", "p((Object) ", "new Wo19.In().m((Object) ")
	alone := filepath.Join(t.TempDir(), "alone")
	compileWithJavacOn(t, alone, "Wo19", text, classes)
	if actual := runJava(t, alone+string(os.PathListSeparator)+classes, "Wo19"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q\n%s", actual, expected, text)
	}
	expected = runJava(t, classes, "Sn19")
	at = filepath.Join(classes, "Sn19$In.class")
	text, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "Sn19$In"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "((CharSequence) arg0) {")
	alone = filepath.Join(t.TempDir(), "nested")
	compileWithJavacOn(t, alone, "Sn19$In", text, classes)
	if actual := runJava(t, alone+string(os.PathListSeparator)+classes, "Sn19"); actual != expected {
		t.Errorf("the class decompiled on its own runs differently: %q vs %q\n%s", actual, expected, text)
	}
	// Only the outer class lost its InnerClasses: the anonymous class's own
	// tell it is nested, and its private overloads are seen.
	expected = runJava(t, classes, "Wp19")
	at = filepath.Join(classes, "Wp19.class")
	if err := os.WriteFile(at, bytes.Replace(readFile(t, at), []byte("InnerClasses"), []byte("InnerClassez"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if text, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "Wp19")); err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "p((Object) ")
	alone = filepath.Join(t.TempDir(), "outer")
	compileWithJavacOn(t, alone, "Wp19", text, classes)
	if actual := runJava(t, alone+string(os.PathListSeparator)+classes, "Wp19"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q\n%s", actual, expected, text)
	}
	// Decompiled on its own, an anonymous class declares the fields javac
	// added raw (`final Al19 this$0`, `val$o`): the calls through them are
	// cast for the erasure.
	expected = runJava(t, classes, "Al19")
	alone = filepath.Join(t.TempDir(), "synthetic")
	for _, name := range []string{"Al19$1", "Al19$2"} {
		at = filepath.Join(classes, name+".class")
		if text, err = DecompileWith(readFile(t, at), SiblingsBeside(at, name)); err != nil {
			t.Fatal(err)
		}
		wantText(t, text, `.m((Object) "x")`)
		compileWithJavacOn(t, alone, name, text, classes)
	}
	if actual := runJava(t, alone+string(os.PathListSeparator)+classes, "Al19"); actual != expected {
		t.Errorf("the classes decompiled on their own run differently: %q vs %q", actual, expected)
	}
}

// A top-level class whose name has a `$` (Dg19$Gen beside Dg19) is no class
// this file writes: a call of it takes the receiver's type arguments
// (`m(T)` of a `Dg19$Gen<CharSequence>`), and an argument of a variable whose
// type is only guessed is not cast for the overload's erasure.
func TestDecompileReadsAClassWithADollarBesideAsNotWrittenHere(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	classes := t.TempDir()
	for _, source := range [][2]string{{"Dg19$Gen", `public class Dg19$Gen<T> {
  public String m(T t) { return "m.t "; }
  public String m(Integer i) { return "m.i "; }
}
`}, {"Hold19", `public class Hold19 {
  public static Dg19$Gen<CharSequence> g = new Dg19$Gen<>();
}
`}, {"Dg19", `public class Dg19 {
  public static void main(String[] a) {
    CharSequence x = "s" + a.length;
    System.out.println(Hold19.g.m(x));
  }
}
`}} {
		compileWithJavacFlags(t, classes, source[0], source[1], classes, false)
	}
	expected := runJava(t, classes, "Dg19")
	at := filepath.Join(classes, "Dg19.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Dg19"))
	if err != nil {
		t.Fatal(err)
	}
	wantNoText(t, text, "(Object)")
	alone := filepath.Join(t.TempDir(), "alone")
	compileWithJavacOn(t, alone, "Dg19", text, classes)
	if actual := runJava(t, alone+string(os.PathListSeparator)+classes, "Dg19"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q\n%s", actual, expected, text)
	}
}

// A `new` of an inner class of a generic class through an instance is of
// that instance's type, which the text names raw or with its type arguments,
// and javac erases the members of a raw one, the constructors too: there
// a cast keeps the overload source bound. A field of this file is written
// erased, raw, and so is a raw one (`own`, `raw`), a local (`o`), a `new`
// (`new Outer22<String>()`) and `this` of Sub22, written `extends Outer22`,
// also as `Sub22.this` in its anonymous and member classes. One the text names
// with type arguments, a call of a sibling (`Outer22.make()`, `H22.of("s")`),
// a field a sibling declares (`H22.F`, Base22's `f`), an anonymous class
// (`new Outer22<String>() {}`, also its own `this`), or a variable, a `new`,
// an anonymous class or Sc22 below Sb22, which the file does not write and
// which names its superclass's, is raw where the whole program is decompiled,
// which writes Outer22 and Sb22 erased: it is cast to Outer22, raw, which
// reads the same both ways, and so is a generic method's call whose type
// argument javac infers from nothing in the text (`H22.<String>gen()`). A
// member of this file written erased is cast as source declared it where
// it is passed (`(List<String>) (List) this.names`), which keeps javac from
// erasing the call, and read raw where it is a receiver (E22's `b`, R22's
// `b()`). A `new` of an inner class with type parameters of its own, which
// the text never gives it, is raw through any instance (Pl22's `In<T>`),
// also where Pl22$1 is decompiled on its own; there Sub22$1's `this$0` is
// of a class that names its superclass with type arguments, and is cast.
func TestDecompileReadsAnInnerClassThroughItsOuterInstance(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	sources := map[string]string{
		"Outer22.java": `public class Outer22<T> {
  public class In {
    public final String s;
    public In() { s = ""; }
    public In(T t) { s = "cT "; }
    public In(CharSequence c) { s = "cC "; }
    public String put(T t) { return "T "; }
    public String put(CharSequence c) { return "C "; }
    public class In2 {
      public final String s2;
      public In2(T t) { s2 = "dT "; }
      public In2(CharSequence c) { s2 = "dC "; }
    }
  }
  public static Outer22<String> make() { return new Outer22<>(); }
}
`,
		"Base22.java": `public class Base22 { protected Outer22<String> f = new Outer22<>(); }
`,
		"H22.java": `public class H22 {
  public static Outer22<String> F = new Outer22<>();
  public static <X> Outer22<X> gen() { return new Outer22<>(); }
  public static <X> Outer22<X> of(X x) { return new Outer22<>(); }
}
`,
		"Sb22.java": `public class Sb22 extends Outer22<String> { }
`,
		"Pl22.java": `public class Pl22 {
  public class In<T> { public String put(T t) { return "T "; } public String put(CharSequence c) { return "C "; } }
  String go() { return new Object() { public String toString() { return Pl22.this.new In<String>().put("s"); } }.toString(); }
  static Pl22 make() { return new Pl22(); }
}
`,
		"Sc22.java": `public class Sc22 extends Sb22 {
  String go() { return new In("s").s; }
  public static void main(String[] a) { System.out.println(new Sc22().go()); }
}
`,
		"Box22.java": `public class Box22<T> {
  public String put(T t) { return "T "; }
  public String put(CharSequence c) { return "C "; }
}
`,
		"M22.java": `import java.util.*;
public class M22 {
  public static Box22<String> m(List<String> l) { return new Box22<>(); }
  public static Box22<String> m(RandomAccess r) { return new Box22<>(); }
}
`,
		"Use22.java": `import java.util.*;
public class Use22 extends Base22 {
  static Outer22<String> own = new Outer22<>();
  @SuppressWarnings("rawtypes") static Outer22 raw = new Outer22<String>();
  ArrayList<String> names = new ArrayList<>(List.of("a"));
  static ArrayList<String> names() { return new ArrayList<>(List.of("a")); }
  enum E22 { A; Box22<String> b = new Box22<>(); }
  record R22(Box22<String> b) { }
  String go() {
    Outer22<String> o = Outer22.make();
    Sb22 v = new Sb22();
    Pl22 p = new Pl22();
    return Outer22.make().new In().put("s") + f.new In().put("s") + H22.F.new In().put("s")
      + Outer22.make().new In("s").s + own.new In("s").s + raw.new In((Object) "s").s
      + own.new In().put("s") + raw.new In().put((Object) "s") + new Outer22<String>() { }.new In().put("s")
      + H22.<String>gen().new In().put("s") + H22.of("s").new In().put("s") + o.new In("s").s + v.new In("s").s + new Sb22().new In("s").s
      + new Outer22<String>().new In("s").s + H22.F.new In().new In2("s").s2
      + new Outer22<String>() { String g() { return new In("s").s; } }.g() + new Sb22() { String g() { return new In("s").s; } }.g()
      + M22.m((List<String>) names).put("s") + M22.m((List<String>) names()).put("s")
      + E22.A.b.put("s") + new R22(new Box22<>()).b().put("s") + p.new In<String>().put("s") + p.go()
      + Pl22.make().new In<String>().put("s") + new Pl22().new In<String>().put("s");
  }
  public static void main(String[] a) { System.out.println(new Use22().go()); }
}
`,
		"Sub22.java": `public class Sub22 extends Outer22<String> {
  String go() {
    return new In().put("s") + new Object() { String g() { return Sub22.this.new In().put("s"); } }.g() + new M().g();
  }
  class M { String g() { return Sub22.this.new In("s").s + Sub22.this.new In().put("s"); } }
  public static void main(String[] a) { System.out.println(new Sub22().go()); }
}
`,
	}
	classes, decompiled := decompileProgram(t, sources)
	text := decompiled["Use22"]
	wantText(t, text, `((Outer22) Outer22.make()).new In().put((Object) "s")`, `((Outer22) this.f).new In().put((Object) "s")`,
		`((Outer22) H22.F).new In().put((Object) "s")`, `((Outer22) Outer22.make()).new In((Object) "s")`,
		`own.new In((Object) "s")`, `raw.new In((Object) "s")`, `own.new In().put((Object) "s")`, `raw.new In().put((Object) "s")`,
		`}).new In().put((Object) "s")`, `((Outer22) H22.gen()).new In().put((Object) "s")`,
		`((Outer22) H22.of("s")).new In().put((Object) "s")`, `var1.new In((Object) "s")`, `((Outer22) var2).new In((Object) "s")`,
		`((Outer22) new Sb22()).new In((Object) "s")`, `new Outer22().new In((Object) "s")`,
		`((Outer22) H22.F).new In().new In2((Object) "s")`, `return ((Outer22) this).new In((Object) "s").s;`,
		`(List<String>) (List) this.names`,
		`(List<String>) (List) names()`, `A.b.put((Object) "s")`, `.b().put((Object) "s")`,
		`var3.new In().put((Object) "s")`, `Pl22.make().new In().put((Object) "s")`, `new Pl22().new In().put((Object) "s")`)
	expected := runJava(t, classes, "Use22")
	alone := filepath.Join(t.TempDir(), "alone")
	compileWithJavacOn(t, alone, "Use22", text, classes)
	if actual := runJava(t, alone+string(os.PathListSeparator)+classes, "Use22"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q\n%s", actual, expected, text)
	}
	text = decompiled["Sub22"]
	wantText(t, text, `this.new In().put((Object) "s")`, `Sub22.this.new In().put((Object) "s")`,
		`Sub22.this.new In((Object) "s")`)
	expected = runJava(t, classes, "Sub22")
	compileWithJavacOn(t, alone, "Sub22", text, classes)
	if actual := runJava(t, alone+string(os.PathListSeparator)+classes, "Sub22"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q\n%s", actual, expected, text)
	}
	text = decompiled["Sc22"]
	wantText(t, text, `((Outer22) this).new In((Object) "s")`)
	expected = runJava(t, classes, "Sc22")
	compileWithJavacOn(t, alone, "Sc22", text, classes)
	if actual := runJava(t, alone+string(os.PathListSeparator)+classes, "Sc22"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q\n%s", actual, expected, text)
	}
	nested := filepath.Join(t.TempDir(), "nested")
	for _, one := range []struct{ name, want string }{
		{"Sub22$1", `((Outer22) this.this$0).new In().put((Object) "s")`}, {"Pl22$1", `this.this$0.new In().put((Object) "s")`},
	} {
		at := filepath.Join(classes, one.name+".class")
		text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, one.name))
		if err != nil {
			t.Fatal(err)
		}
		wantText(t, text, one.want)
		compileWithJavacOn(t, nested, one.name, text, classes)
	}
	for _, main := range []string{"Sub22", "Use22"} {
		if actual, expected := runJava(t, nested+string(os.PathListSeparator)+classes, main), runJava(t, classes, main); actual != expected {
			t.Errorf("the classes decompiled on their own run differently: %q vs %q", actual, expected)
		}
	}
}

// The text names an outer instance with type arguments where it reads them
// off a class the siblings declare, `Sub24 extends Outer24<String>` (a
// variable, a `new`, a sibling's field, also in Outer24's own file, where the
// cast changes nothing, as the file writes Outer24 erased, and the anonymous
// class Ai24 makes, its own `this`), or a generic method infers them from
// nothing, its bound (`<X extends String> Outer24<X> genS()`, also
// `<X, Y extends Outer24<X>> Y genY()`); a whole program writes those classes
// erased, which names it raw. Such an instance is cast to its class, raw
// (`((Outer24) new Sub24()).new In(..)`), and so is a receiver of the method's
// call (`((Box24) H24.boxS()).put(..)`), which reads the same both ways. So
// is one with type arguments through which a class with type parameters of
// its own is made (`((Og24) H24.F).new Gi()`, also `Og24.this`), whose raw
// `new` javac takes for no type. A class this file writes names its superclass
// erased, a nested one (N24, also G24 to its anonymous class's `G24.this`),
// a local one and an anonymous one at the top of its own file, decompiled on
// its own (Lc24's), and one whose superclass the siblings do not read (Hm24's
// Mid24), which its Signature tells has type arguments. A variable or a `new`
// of a class the siblings do not read (Use24's Sub24) is cast, raw, too. A
// constructor's `super(..)` (Og24's Gk, Gq24's `o.super()`) takes no cast, nor
// does a value source cast already, which the text names raw
// (`(Outer24<String>) o`), nor one of a class this one may not name (Pv24's
// Po). What a call returns through a receiver the text names raw, also a
// variable, a `new`, a checkcast (`(Box24<String>) b`) and the raw cast of a
// pass for a null argument (wrapN), is raw where a class with type parameters
// declares the method and it returns one (`.self()`, `ls()` as the text reads
// it, not as source did, not Np24), not Base24's bx nor IB24's bi through
// a raw Gb24, nor Ag24's bb, which IN24 declares too; raw as source read
// it too where source read the receiver raw (`H24.rawOuter()`). So is what
// a call returns that takes a value the text names raw where a parameter,
// or the bound of the method's own type variable, has type arguments (W24's
// wrap, al, two and takeX, IB24's wrapD, Base24's wrap through Der24; not
// obj, nor wild's `Outer24<?>.In` or wo's `List<? extends Object>`), also as
// source read it where source passed one raw (`H24.rawIn()`); not a static
// call after a raw value (W24.pass, `Outer24.make()`). An anonymous
// `new` names its type arguments, also through its outer class (Si24's
// `new In() {}`), but a raw one (Use24's anon), and so does a variable
// it types (Pu24's typed), nor is a variable of a class without type
// parameters raw (Sub24); what a class of the JDK's declares is taken
// as not erased, as its table does not tell which (`accessFlags()` of
// Executable, `getClass()` through a List); the interfaces above an
// interface are walked (IC24), a type variable's bound through another
// (m2), and the lookup stops at a class of the chain the siblings do not
// read (Bh24, hidden from Pu24), but the JDK's (Ct24 extends Thread, Cj24
// jdk.jfr.Event, Ca24 an ArrayList, Ch17 a library's XmlAdapter of JAXB at
// release 17), and takes `Map<?, ? extends Object>` as no type arguments.
func TestDecompileCastsAnOuterInstanceRawThatAWholeProgramErases(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	sources := map[string]string{
		"Outer24.java": `public class Outer24<T> {
  public class In {
    public final String s;
    public In() { s = ""; }
    public In(T t) { s = "cT "; }
    public In(CharSequence c) { s = "cC "; }
    public String put(T t) { return "T "; }
    public String put(CharSequence c) { return "C "; }
    public In self() { return this; }
  }
  public Np24 np() { return new Np24(); }
  public java.util.ArrayList<String> ls() { return new java.util.ArrayList<>(); }
  public Box24<T> box() { return new Box24<>(); }
  public Box24<T> wrapN(Object o) { return new Box24<>(); }
  public static Outer24<String> make() { return new Outer24<>(); }
  public String mine() { return new In("s").s + H24.S.new In("s").s + H24.S.new In().put("s"); }
}
`,
		"Box24.java": `public class Box24<T> {
  public String put(T t) { return "T "; }
  public String put(CharSequence c) { return "C "; }
}
`,
		"Sub24.java": `public class Sub24 extends Outer24<String> { }
`,
		"Np24.java": `public class Np24 { public Box24<String> box() { return new Box24<>(); } }
`,
		"Base24.java": `public class Base24 {
  public Box24<String> bx() { return new Box24<>(); }
  public Box24<String> wrap(Outer24<String>.In i) { return new Box24<>(); }
}
`,
		"Der24.java": `public class Der24 extends Base24 { }
`,
		"IB24.java": `public interface IB24 {
  default Box24<String> bi() { return new Box24<>(); }
  default Box24<String> wrapD(Outer24<String>.In i) { return new Box24<>(); }
}
`,
		"Gb24.java": `public class Gb24<T> extends Base24 implements IB24 { }
`,
		"IC24.java": `public interface IC24 extends IB24 { }
`,
		"Cc24.java": `public class Cc24 implements IC24 { }
`,
		"Ct24.java": `public class Ct24 extends Thread implements IB24 { }
`,
		"Cj24.java": `public class Cj24 extends jdk.jfr.Event implements IB24 { }
`,
		"Ca24.java": `public class Ca24 extends java.util.ArrayList<String> implements IB24 { }
`,
		"Si24.java": `public class Si24 extends Outer24<String> { public String go() { return W24.wInX(new In() { }).put("s"); } }
`,
		"Bh24.java": `public class Bh24 { @SuppressWarnings("rawtypes") public Box24<String> wrapD(Outer24.In i) { return new Box24<>(); } }
`,
		"Ch24.java": `@SuppressWarnings("unchecked") public class Ch24 extends Bh24 implements IB24 { }
`,
		"IG24.java": `public interface IG24<T> { Box24<String> bb(); }
`,
		"IN24.java": `public interface IN24 { Box24<String> bb(); }
`,
		"Ag24.java": `public abstract class Ag24<T> implements IN24, IG24<T> {
  public static Ag24<String> make() { return new Ag24<String>() { public Box24<String> bb() { return new Box24<>(); } }; }
}
`,
		"Ap24.java": `public class Ap24<T> {
  public String m(java.util.List<String> l) { return "l "; }
  public String m(T t) { return "t "; }
  public Box24<String> mb(java.util.List<String> l) { return new Box24<>(); }
  public Box24<String> mb(T t) { return new Box24<>(); }
  public static Ap24<Integer> make() { return new Ap24<>(); }
}
`,
		"W24.java": `public class W24 {
  public static Box24<String> wrap(Outer24<String>.In i) { return new Box24<>(); }
  public static Box24<String> one(java.util.List<String> l) { return new Box24<>(); }
  public static Box24<String> obj(Object o) { return new Box24<>(); }
  public static Box24<String> wild(Outer24<?>.In i) { return new Box24<>(); }
  public static java.util.ArrayList<String> al(Outer24<String>.In i) { return new java.util.ArrayList<>(); }
  public static java.util.ArrayList<String> two(Outer24<String>.In a, Outer24<String>.In b) { return new java.util.ArrayList<>(); }
  public static <X extends Outer24<String>.In> Box24<String> takeX(X x) { return new Box24<>(); }
  public static Box24<String> wo(java.util.List<? extends Object> l) { return new Box24<>(); }
  public static String pass(Object o, String s) { return s; }
  public static <Y extends Outer24<String>.In, X extends Y> Box24<String> m2(X x) { return new Box24<>(); }
  public static Box24<String> af(java.util.Set<java.lang.reflect.AccessFlag> s) { return new Box24<>(); }
  public static Box24<String> wout(Outer24<String> o) { return new Box24<>(); }
  public static Box24<String> wm(java.util.Map<?, ? extends Object> m) { return new Box24<>(); }
  public static <T> Box24<String> c(Class<T> c) { return new Box24<>(); }
  public static <X> Box24<String> wInX(Outer24<X>.In i) { return new Box24<>(); }
}
`,
		"IBox24.java": `public interface IBox24<T> {
  default String put(T t) { return "T "; }
  default String put(CharSequence c) { return "C "; }
}
`,
		"Pv24.java": `public class Pv24 {
  private static class Po<T> {
    class In { String s = "c "; In(T t) { s = "cT "; } In(CharSequence c) { s = "cC "; } Box24<String> bs() { return new Box24<>(); } }
    class Gi<U> { String r(U u) { return "U "; } String r(CharSequence c) { return "rC "; } }
  }
  public static class Ps extends Po<String> { }
}
`,
		"Pu24.java": `public class Pu24 {
  public static void main(String[] a) {
    Pv24.Ps v = new Pv24.Ps();
    System.out.println(v.new In("s").s + new Pv24.Ps().new In("s").s + W24.one(H24.listOf()).put("s")
      + v.new Gi<StringBuilder>().r(new StringBuilder()) + H24.<String>genS().np().box().put("s")
      + W24.obj(new Sub24().new In()).put("s") + W24.wild(new Sub24().new In()).put("s")
      + new Gb24<String>().bx().put("s") + new Gb24<String>().bi().put("s") + W24.wo(H24.rawL()).put("s")
      + W24.pass(H24.rawIn(), W24.obj("o").put("s")) + W24.pass(H24.rawIn(), Outer24.make().box().put("s")) + ag()
      + v.new In("s").bs().put("s") + W24.wm(H24.rawM()).put("s")
      + new Ch24().wrapD(new Sub24().new In()).put("s") + typed() + new Si24().go());
  }
  static String typed() {
    Sub24 sv = new Sub24();
    Outer24<String> ao = new Outer24<String>() { };
    Box24<StringBuilder> tb = new Box24<StringBuilder>() { };
    java.util.List<String> gl = new java.util.ArrayList<>();
    java.lang.reflect.Constructor<?> pc = Pu24.class.getDeclaredConstructors()[0];
    return W24.c(gl.getClass()).put("s") + W24.af(pc.accessFlags()).put("s")
      + tb.put(new StringBuilder()) + sv.box().put("s") + W24.wout(sv).put("s") + new Outer24<String>() { }.box().put("s") + ao.box().put("s")
      + W24.wout(new Outer24<String>() { }).put("s") + W24.wout(ao).put("s");
  }
  @SuppressWarnings("rawtypes") static String ag() {
    Ag24 r = Ag24.make();
    return r.bb().put("s");
  }
}
`,
		"Og24.java": `public class Og24<V> {
  public class Gi<U> { public String r(U u) { return "U "; } public String r(CharSequence c) { return "rC "; } }
  class Mem { String g(StringBuilder sb) { return Og24.this.new Gi<StringBuilder>().r(sb); } }
  class Gk extends Gi<String> { }
  public static String run() { return new Og24<String>().new Mem().g(new StringBuilder()) + new Og24<String>().new Gk().r("s"); }
}
`,
		"Gq24.java": `public class Gq24 extends Og24<String>.Gi<String> {
  Gq24(Og24<String> o) { o.super(); }
  static String run() { return new Gq24(new Og24<>()).r("s"); }
}
`,
		"Mid24.java": `public class Mid24<U> extends Outer24<U> { }
`,
		"Hm24.java": `public class Hm24 extends Mid24<String> {
  String go() { return new In("s").s + new In().put("s"); }
}
`,
		"H24.java": `@SuppressWarnings("unchecked")
public class H24 {
  public static <X extends String> Outer24<X> genS() { return new Outer24<>(); }
  public static <X extends String> Box24<X> boxS() { return new Box24<>(); }
  public static <X, Y extends Outer24<X>> Y genY() { return (Y) new Outer24<X>(); }
  public static <X, Y extends Box24<X>> Y genYB() { return (Y) new Box24<X>(); }
  public static <X> java.util.List<X> listOf() { return new java.util.ArrayList<>(); }
  @SuppressWarnings("rawtypes") public static Outer24.In rawIn() { return new Outer24<String>().new In(); }
  @SuppressWarnings("rawtypes") public static java.util.List rawL() { return new java.util.ArrayList(); }
  @SuppressWarnings("rawtypes") public static Outer24 rawOuter() { return new Outer24<String>(); }
  @SuppressWarnings("rawtypes") public static java.util.Map rawM() { return new java.util.HashMap(); }
  public static <X extends String> IBox24<X> iboxS() { return new IBox24<X>() { }; }
  public static <X extends IBox24<String>> X ib() { return (X) new IBox24<String>() { }; }
  public static Sub24 S = new Sub24();
  public static Og24<StringBuilder> F = new Og24<>();
}
`,
		"Lc24.java": `public class Lc24 {
  public static void main(String[] a) {
    class L extends Outer24<String> { String g() { return new In("s").s + new In().put("s"); } }
    System.out.println(new L().g() + new Outer24<String>() { String g() { return new In("s").s + new In().put("s"); } }.g());
  }
}
`,
		"Ai24.java": `public class Ai24 {
  static String go() { return new Outer24<String>() { String g() { return new In("s").s + new In().put("s"); } }.g(); }
}
`,
		"Use24.java": `public class Use24 {
  static class N24 extends Outer24<String> { }
  static N24 n = new N24();
  static Object o = new Outer24<String>();
  static Object b = new Box24<String>();
  static class G24<U> extends Outer24<String> {
    String g() { return new Object() { public String toString() { return G24.this.new In("s").s; } }.toString(); }
  }
  static String go() {
    Sub24 v = new Sub24();
    return v.new In("s").s + new Sub24().new In().put("s") + H24.<String>genS().new In().put("s")
      + H24.<String>genS().new In("s").s + H24.<String>boxS().put("s") + new Hm24().go()
      + H24.<String, Outer24<String>>genY().new In().put("s") + H24.S.new In("s").s + n.new In("s").s
      + H24.F.new Gi<StringBuilder>().r(new StringBuilder()) + Og24.run() + new G24<Integer>().g()
      + new Outer24<String>().mine() + Ai24.go() + Gq24.run() + ((Outer24<String>) o).new In("s").s
      + H24.<String, Box24<String>>genYB().put("s") + H24.<String>iboxS().put("s") + H24.<IBox24<String>>ib().put("s")
      + new Sub24().new In().self().put("s") + H24.<String>genS().new In().self().put("s")
      + W24.wrap(new Sub24().new In()).put("s") + Ap24.make().m(W24.al(new Sub24().new In()))
      + Ap24.make().m(W24.al(H24.rawIn())) + Ap24.make().m(H24.<String>genS().ls())
      + Ap24.make().mb(W24.two(new Sub24().new In(), H24.rawIn())).put("s") + W24.takeX(new Sub24().new In()).put("s")
      + new Der24().wrap(new Sub24().new In()).put("s") + new Gb24<String>().wrapD(new Sub24().new In()).put("s")
      + local() + ((Outer24<String>) o).box().put("s") + Outer24.make().wrapN(null).put("s") + ((Box24<String>) b).put("s")
      + Ap24.make().m(H24.rawOuter().ls())
      + new Cc24().wrapD(new Sub24().new In()).put("s") + W24.m2(new Sub24().new In()).put("s")
      + new Ct24().wrapD(new Sub24().new In()).put("s") + new Cj24().wrapD(new Sub24().new In()).put("s")
      + new Ca24().wrapD(new Sub24().new In()).put("s") + anon();
  }
  @SuppressWarnings({"rawtypes", "unchecked"}) static String anon() {
    return W24.wout(new Outer24() { }).put((Object) "s");
  }
  static String local() {
    Outer24<String> lo = new Outer24<>();
    Outer24<String>.In li = new Sub24().new In();
    return lo.box().put("s") + new Outer24<String>().box().put("s") + W24.wrap(li).put("s");
  }
  public static void main(String[] a) { System.out.println(go()); }
}
`,
	}
	classes, decompiled := decompileProgram(t, sources)
	text := decompiled["Use24"]
	wantText(t, text, `((Outer24) var0).new In((Object) "s")`, `((Outer24) new Sub24()).new In().put((Object) "s")`,
		`((Outer24) H24.genS()).new In().put((Object) "s")`, `((Outer24) H24.genS()).new In((Object) "s")`,
		`((Box24) H24.boxS()).put((Object) "s")`, `((Outer24) H24.genY()).new In().put((Object) "s")`,
		`((Outer24) H24.S).new In((Object) "s")`, `n.new In((Object) "s")`,
		`((Og24) H24.F).new Gi().r((Object) new StringBuilder())`, `G24.this.new In((Object) "s")`,
		`((Box24) H24.genYB()).put((Object) "s")`, `((IBox24) H24.iboxS()).put((Object) "s")`,
		`((IBox24) H24.ib()).put((Object) "s")`, `((Outer24) new Sub24()).new In().self().put((Object) "s")`,
		`((Outer24) H24.genS()).new In().self().put((Object) "s")`,
		`W24.wrap(((Outer24) new Sub24()).new In()).put((Object) "s")`,
		`.m((List<String>) (List) W24.al(((Outer24) new Sub24()).new In()))`, `.m((List) W24.al(H24.rawIn()))`,
		`.m((List<String>) (List) ((Outer24) H24.genS()).ls())`,
		`.mb((List) W24.two(((Outer24) new Sub24()).new In(), H24.rawIn())).put("s")`,
		`W24.takeX(((Outer24) new Sub24()).new In()).put((Object) "s")`,
		`new Der24().wrap(((Outer24) new Sub24()).new In()).put((Object) "s")`,
		`new Gb24().wrapD(((Outer24) new Sub24()).new In()).put((Object) "s")`,
		`((Outer24) o).box().put((Object) "s")`, `((Outer24) Outer24.make()).wrapN((Object) null).put((Object) "s")`,
		`((Box24) b).put((Object) "s")`, `.m((List) H24.rawOuter().ls())`,
		`new Cc24().wrapD(((Outer24) new Sub24()).new In()).put((Object) "s")`,
		`W24.m2(((Outer24) new Sub24()).new In()).put((Object) "s")`,
		`new Ct24().wrapD(((Outer24) new Sub24()).new In()).put((Object) "s")`, `}).put((Object) "s");`,
		`new Cj24().wrapD(((Outer24) new Sub24()).new In()).put((Object) "s")`,
		`new Ca24().wrapD(((Outer24) new Sub24()).new In()).put((Object) "s")`,
		`var0.box().put((Object) "s") + new Outer24().box().put((Object) "s") + W24.wrap(var1).put((Object) "s")`)
	// A constructor's `super(..)` takes no cast of the instance, nor does an
	// instance cast raw already.
	wantText(t, decompiled["Gq24"], "arg0.super();")
	wantNoText(t, decompiled["Og24"]+decompiled["Gq24"], ").super(")
	wantNoText(t, text, "(Outer24) (Outer24)")
	wantText(t, decompiled["Ai24"], `((Outer24) this).new In((Object) "s").s + ((Outer24) this).new In().put((Object) "s")`)
	wantText(t, decompiled["Outer24"],
		`new Outer24.In("s").s + ((Outer24) H24.S).new In((Object) "s").s + ((Outer24) H24.S).new In().put((Object) "s")`)
	expected := runJava(t, classes, "Use24")
	alone := filepath.Join(t.TempDir(), "alone")
	compileWithJavacOn(t, alone, "Use24", text, classes)
	if actual := runJava(t, alone+string(os.PathListSeparator)+classes, "Use24"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q\n%s", actual, expected, text)
	}
	whole := filepath.Join(t.TempDir(), "whole")
	if err := os.MkdirAll(whole, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range decompiled {
		if err := os.WriteFile(filepath.Join(whole, name+".java"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	compileDir(t, whole)
	if actual := runJava(t, whole, "Use24"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
	nested := filepath.Join(t.TempDir(), "nested")
	hidden := map[string]string{"Hm24": "Mid24", "Use24": "Sub24", "Pu24": "Bh24"}
	for _, name := range []string{"Lc24$1L", "Lc24$1", "Hm24", "Og24", "Use24", "Pu24", "Si24"} {
		at := filepath.Join(classes, name+".class")
		siblings := func(binaryName string) ([]byte, bool) {
			if binaryName == hidden[name] {
				return nil, false
			}
			return SiblingsBeside(at, name)(binaryName)
		}
		text, err := DecompileWith(readFile(t, at), siblings)
		if err != nil {
			t.Fatal(err)
		}
		// Beside a superclass the siblings do not read, which may declare
		// a member class of any name, the names are written qualified.
		want := []string{`this.new In((Object) "s").s + this.new In().put((Object) "s")`}
		switch name {
		case "Si24":
			want = []string{`}).put("s")`}
		case "Og24":
			want = []string{`((Og24) Og24.this).new Gi().r((Object) arg0)`}
		case "Use24":
			want = []string{`((Outer24) var0).new In((Object) "s")`, `((Outer24) new Sub24()).new In().put((Object) "s")`}
		case "Pu24":
			want = []string{`var1.new In("s").s + new Pv24.Ps().new In("s").s + W24.one(H24.listOf()).put("s")`,
				`var1.new Gi().r((Object) new StringBuilder())`, `((Outer24) H24.genS()).np().box().put("s")`,
				`W24.obj(((Outer24) new Sub24()).new In()).put("s")`, `W24.wild(((Outer24) new Sub24()).new In()).put("s")`,
				`new Gb24().bx().put("s") + new Gb24().bi().put("s") + W24.wo(H24.rawL()).put("s")`,
				`W24.pass(H24.rawIn(), W24.obj("o").put("s")) + W24.pass(H24.rawIn(), Outer24.make().box().put("s"))`,
				`var0.bb().put("s")`, `var1.new In("s").bs().put("s") + W24.wm(H24.rawM()).put("s")`,
				`new Ch24().wrapD(((Outer24) new Sub24()).new In()).put("s")`,
				`.getClass()).put("s") + W24.af(`, `.accessFlags()).put("s")`,
				`.put(new StringBuilder()) + var0.box().put("s") + W24.wout(var0).put("s")`, `}.box().put("s") + var1.box().put("s")`,
				`}).put("s") + W24.wout(var1).put("s")`}
		}
		wantText(t, strings.ReplaceAll(text, "java.lang.", ""), want...)
		compileWithJavacOn(t, nested, name, text, classes)
	}
	for _, main := range []string{"Lc24", "Use24", "Pu24"} {
		if actual, expected := runJava(t, nested+string(os.PathListSeparator)+classes, main), runJava(t, classes, main); actual != expected {
			t.Errorf("the classes decompiled on their own run differently: %q vs %q", actual, expected)
		}
	}
	// A class the table lists of a package the JDK has dropped is the
	// JDK's to takesTypeArguments, also a library's copy: JAXB's
	// XmlAdapter beside a class compiled for 17.
	lib, stub := t.TempDir(), filepath.Join(t.TempDir(), "XmlAdapter.java")
	if err := os.WriteFile(stub, []byte(`package javax.xml.bind.annotation.adapters;
public abstract class XmlAdapter<ValueType, BoundType> {
  protected XmlAdapter() { }
  public abstract BoundType unmarshal(ValueType v) throws Exception;
  public abstract ValueType marshal(BoundType v) throws Exception;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("javac", "--release", "17", "-d", lib, stub).CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, out)
	}
	jaxb, decompiledJaxb := decompileProgram(t, map[string]string{"Box17.java": `public class Box17<T> { public String put(T t) { return "T"; } public String put(CharSequence c) { return "C"; } }
`, "IB17.java": `public interface IB17 { default Box17<String> w(java.util.List<String> l) { return new Box17<>(); } }
`, "Ch17.java": `public class Ch17 extends javax.xml.bind.annotation.adapters.XmlAdapter<String, String> implements IB17 {
  public String unmarshal(String v) { return v; }
  public String marshal(String v) { return v; }
}
`, "Use17.java": `@SuppressWarnings({"rawtypes", "unchecked"}) public class Use17 {
  static String go(java.util.List l) { return new Ch17().w(l).put((Object) "s"); }
  public static void main(String[] a) { System.out.println(go(new java.util.ArrayList())); }
}
`}, "--release", "17", "-cp", lib)
	wantText(t, decompiledJaxb["Use17"], `new Ch17().w(arg0).put((Object) "s")`)
	path := jaxb + string(os.PathListSeparator) + lib
	again := filepath.Join(t.TempDir(), "again")
	compileWithJavacOn(t, again, "Use17", decompiledJaxb["Use17"], path)
	if actual, expected := runJava(t, again+string(os.PathListSeparator)+path, "Use17"), runJava(t, path, "Use17"); actual != expected {
		t.Errorf("Use17 decompiled on its own runs differently: %q vs %q", actual, expected)
	}
}

// A Signature that is not one gives the anonymous class's `new` no type
// arguments, and crashes nothing: a primitive as a type argument
// (`LGenC18<I>;`), or a class type that ends only past the end
// (`LGenC18<I>>LB<;`).
func TestDecompileTakesNoTypeArgumentOfABrokenSignature(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	classes, _ := decompileProgram(t, map[string]string{
		"GenC18.java": `public class GenC18<T> {
  public final String s;
  public GenC18(T t) { s = "C.t "; }
  public GenC18(CharSequence c) { s = "C.c "; }
}
`,
		"UseC18.java": `public class UseC18 {
  static String go(StringBuilder sb) { return new GenC18<StringBuilder>((CharSequence) sb) {}.s; }
}
`,
	})
	anonymous := filepath.Join(classes, "UseC18$1.class")
	original := readFile(t, anonymous)
	for _, broken := range []string{"\x00\x0bLGenC18<I>;", "\x00\x0fLGenC18<I>>LB<;"} {
		patched := bytes.Replace(original, []byte("\x00\x23LGenC18<Ljava/lang/StringBuilder;>;"), []byte(broken), 1)
		if bytes.Equal(patched, original) {
			t.Fatal("no Signature to break")
		}
		if err := os.WriteFile(anonymous, patched, 0o644); err != nil {
			t.Fatal(err)
		}
		at := filepath.Join(classes, "UseC18.class")
		text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "UseC18"))
		if err != nil {
			t.Log(err)
		}
		wantNoText(t, text, "(CharSequence)")
	}
}

// A package-private method of a class above the owner in another package is
// not the owner's (JLS 8.4.8), also where the caller may reach it, nor of the
// owner's superclass (Mid2's): javac takes I's m(T) as the called method,
// which takes a type variable, so that no overload is looked at, and the JVM
// then resolves it to Base's m(Object) as source did. A protected or public
// one is inherited from another package (Pb's k, n), and counts.
func TestDecompileCountsNoOverloadTheOwnerDoesNotInherit(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	sources := map[string]string{
		"Base.java": "package p;\npublic class Base { String m(Object o) { return \"B.obj \"; } }\n",
		"Mid.java":  "package p;\npublic class Mid extends Base {}\n",
		"I.java":    "package q;\npublic interface I<T> { default String m(T t) { return \"I.t \"; } }\n",
		"Own.java": `package q;
public class Own extends p.Mid implements I<StringBuilder> {
  public String m(CharSequence c) { return "O.cs "; }
}
`,
		"Mid2.java": "package p;\npublic class Mid2 { String m(Object o) { return \"M.obj \"; } }\n",
		"Own2.java": `package q;
public class Own2 extends p.Mid2 implements I<StringBuilder> {
  public String m(CharSequence c) { return "O2.cs "; }
}
`,
		"Pb.java": `package q;
public class Pb {
  protected String k(Object o) { return "B.prot.obj "; }
  public String n(Object o) { return "B.pub.obj "; }
}
`,
		"Ow.java": `package p;
public class Ow extends q.Pb {
  public String k(CharSequence c) { return "O.k.cs "; }
  public String n(CharSequence c) { return "O.n.cs "; }
}
`,
		"Use.java": `package p;
public class Use extends Ow {
  String go(StringBuilder sb) { return k((Object) sb) + k(sb) + n((Object) sb) + new Ow().n((Object) sb); }
  public static void main(String[] a) {
    System.out.println(new q.Own().m(new StringBuilder()) + new q.Own2().m(new StringBuilder()) + new Use().go(new StringBuilder()));
  }
}
`,
	}
	classes, _ := decompileProgram(t, sources)
	at := filepath.Join(classes, "p", "Use.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "p/Use"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "new Own().m(new StringBuilder()) + new Own2().m(new StringBuilder())",
		"this.k((Object) arg0) + this.k(arg0) + this.n((Object) arg0) + new Ow().n((Object) arg0)")
	again := filepath.Join(t.TempDir(), "again")
	compileWithJavacOn(t, again, "Use", text, classes)
	if actual, expected := runJava(t, again+string(os.PathListSeparator)+classes, "p.Use"), runJava(t, classes, "p.Use"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
}

// An overload counts where the receiver inherits it as much as where its
// class declares it: javac names the receiver's type as the owner, a class
// this file writes or one beside, and the overloads may be split between it
// and the classes above it, also an interface's default methods. Decompiled
// on its own against the classes beside it, the argument is cast and binds
// as source did; a call of a type variable's method is not, but the first
// class up the superclass chain that declares it tells which method is called
// (Ov14's put(Object) over Gen15's put(T)), and a class this file writes
// takes no type variable, as it is written erased. A constructor's overloads
// are its class's only; an anonymous class's `new` passes what source wrote
// on to its superclass's constructor, whose overloads count (Ctor15's beside,
// L's of this file), while what it captures is read back by name, and the
// enclosing instance is not passed on, which javac, for a release of 18 or
// later, hands it also where nothing reads it (inst()), also in another
// anonymous class. A member class named `In$1` is none, and its own
// `new In$1(..)` is no anonymous class's either.
func TestDecompileCastsAnArgumentWhereAnInheritedOverloadWouldTakeIt(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	sources := map[string]string{
		"Base14.java": `public class Base14 {
  public String m(Object o) { return "B.obj "; }
  public String m(String s) { return "B.str "; }
  public String k(Object o) { return "B.k "; }
}
`,
		"Sub14.java": "public class Sub14 extends Base14 {}\n",
		"Gen14.java": `public class Gen14<T> {
  public String put(T t) { return "G.t "; }
  public String put(CharSequence c) { return "G.c "; }
}
`,
		"Sb14.java": "public class Sb14 extends Gen14<StringBuilder> {}\n",
		"Gen15.java": `public class Gen15<T> {
  public String put(T t) { return "G15.t "; }
  public String put(String s) { return "G15.str "; }
}
`,
		"Ov14.java":   "public class Ov14 extends Gen15<Object> { public String put(Object o) { return \"Ov.obj \"; } }\n",
		"BaseW.java":  "public class BaseW { public String w(String s) { return \"BW.str \"; } }\n",
		"Up14.java":   "public class Up14 { public Up14() {} public Up14(String s) {} }\n",
		"Ctor14.java": "public class Ctor14 extends Up14 { public Ctor14(Object o) {} }\n",
		"Top$1.java":  "public class Top$1 { final String made; public Top$1(Object o) { made = \"T.obj \"; } public Top$1(String s) { made = \"T.str \"; } }\n",
		"Ctor15.java": `public class Ctor15 {
  final String made;
  public Ctor15(Object o) { made = "C.obj "; }
  public Ctor15(String s) { made = "C.str "; }
  public String m() { return made; }
}
`,
		"Outer15.java": `public class Outer15 {
  public static class In$1 {
    public final String made;
    public In$1(Object o) { made = "I.obj "; }
    public In$1(String s) { made = "I.str "; }
    public In$1(int k, String s) { this((Object) s); }
    public static String make() { return new In$1("m").made; }
  }
}
`,
		"Sub15.java": `public class Sub15 extends Outer15.In$1 {
  public Sub15() { super((Object) "s"); }
  public Sub15(int k) { super(k, "t"); }
}
`,
		"Def14.java": `public interface Def14 {
  default String d(Object o) { return "D.obj "; }
  default String d(String s) { return "D.str "; }
}
`,
		"Use14.java": `public class Use14 {
  static class N extends Base14 {}
  static class N2 extends Base14 { public String m(Object o) { return "N2.obj "; } }
  static class N3 extends Base14 { public String k(String s) { return "N3.k "; } }
  static class Im implements Def14 {}
  static class W<T> extends BaseW { public String w(T t) { return "W.t "; } }
  static class L { final String made; L(Object o) { made = "L.obj "; } L(String s) { made = "L.str "; } }
  String inst() {
    Ctor15 c = new Ctor15((Object) "z") { };
    Ctor15 n = new Ctor15((Object) "n") { public String m() { return new Ctor15((Object) "q") { }.made; } };
    return c.made + n.made + n.m();
  }
  @SuppressWarnings({"rawtypes", "unchecked"})
  public static void main(String[] a) {
    StringBuilder sb = new StringBuilder();
    System.out.println(new N().m((Object) "y") + new N2().m((Object) "z") + new Sub14().m((Object) "w")
        + new N3().k((Object) "v") + new Im().d((Object) "q") + new Sb14().put(sb)
        + new Sb14().put((CharSequence) sb) + new Ov14().put((Object) "s") + new W().w((Object) "x")
        + new Ctor14("c").getClass().getName());
    int k = a.length;
    Ctor15 c = new Ctor15((Object) "x") { public String m() { return made + k + " "; } };
    L l = new L((Object) "y") { };
    System.out.println(c.m() + l.made + new L((Object) "w").made + new Top$1((Object) "v").made);
    System.out.println(new Use14().inst() + new Sub15().made + new Sub15(1).made + Sub15.make());
  }
}
`,
	}
	classes, _ := decompileProgram(t, sources)
	at := filepath.Join(classes, "Use14.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Use14"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "new Use14.N().m((Object) ", "new Use14.N2().m((Object) ", "new Sub14().m((Object) ",
		"new Use14.N3().k((Object) ", "new Use14.Im().d((Object) ", "new Sb14().put((CharSequence) ",
		"new Ov14().put((Object) ", "new Use14.W().w((Object) ")
	wantText(t, text, "new Ctor15((Object) \"x\") {", "new Use14.L((Object) \"y\") {", "new Use14.L((Object) \"w\")",
		"new Top$1((Object) \"v\")")
	wantText(t, text, "new Ctor15((Object) \"z\") {", "new Ctor15((Object) \"n\") {", "new Ctor15((Object) \"q\") {")
	wantNoText(t, text, "new Ctor14((Object) ")
	again := filepath.Join(t.TempDir(), "again")
	compileWithJavacOn(t, again, "Use14", text, classes)
	// The member class's own `this(..)` and its subclass's `super(..)`, each
	// decompiled on its own against the classes beside it.
	for _, name := range []string{"Sub15", "Outer15$In$1"} {
		at := filepath.Join(classes, name+".class")
		one, err := DecompileWith(readFile(t, at), SiblingsBeside(at, name))
		if err != nil {
			t.Fatal(err)
		}
		wantText(t, one, "((Object) ")
		compileWithJavacOn(t, again, name, one, classes)
	}
	if actual, expected := runJava(t, again+string(os.PathListSeparator)+classes, "Use14"), runJava(t, classes, "Use14"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
}

// An anonymous class's `new` is cast for its superclass constructor's
// overloads also where its own `super(..)` does not pass on its parameters
// alone: before nestmates (release 11) javac calls a private constructor
// through one of its own that takes a null last, an enum constant's body
// among them, which is no argument, also where a type variable's argument is
// not its erasure (G8's), and what javac captures is none either (Outer's
// s). Nor is the outer instance javac passes on first where the superclass
// is an inner class (O's In of a P extends O, Base's BIn and CIn of a Sub
// extends Base), before nestmates with a null after the arguments where the
// constructor is private. A long before the argument takes two slots (B3's),
// and a file that lost its InnerClasses tells the class anonymous by its
// name (an intact one tells a local class named
// `In$1` from an anonymous one), and a member class
// whose name does not begin with its outer class's is named as it is,
// without crashing.
func TestDecompileCastsAnAnonymousNewAsItsSuperCallPassesOn(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	text := roundTripAll(t, "Outer", map[string]string{"Outer.java": `public class Outer {
  final String made;
  private Outer(Object o) { made = "O.obj "; }
  private Outer(String s) { made = "O.str "; }
  static class G8<T> {
    final String made;
    private G8(T t, CharSequence c) { made = "G.cs "; }
    private G8(T t, String c) { made = "G.str "; }
  }
  public static void main(String[] a) {
    System.out.print(new G8<StringBuilder>(new StringBuilder(), (CharSequence) "s") { }.made);
    String s = "c" + a.length;
    Outer o = new Outer((Object) "w") { public String toString() { return s; } };
    System.out.println(new Outer((Object) "x") { }.made + o.made + o + new B3(2L, (Object) 3) { }.made);
    for (E1 e : E1.values()) System.out.print(e + e.made + e.m() + " ");
  }
}
`, "E1.java": `public enum E1 {
  A((Object) "x") { String m() { return "A"; } },
  C("y") { String m() { return "C"; } },
  D((Object) "z");
  final String made;
  E1(Object o) { made = "e.obj"; }
  E1(String s) { made = "e.str"; }
  String m() { return "-"; }
}
`, "B3.java": `public class B3 {
  public final String made;
  public B3(Object o) { made = "B3.obj"; }
  public B3(long l, Object o) { made = "B3.lobj"; }
  public B3(long l, Integer o) { made = "B3.lint"; }
}
`}, "--release", "8")
	wantText(t, text["Outer"], `new Outer((Object) "x") {`, `new Outer((Object) "w") {`, `new B3(2L, (Object) `,
		`(CharSequence) "s") {`)
	wantText(t, text["E1"], `A((Object) "x") {`)
	inner := map[string]string{"O.java": `public class O {
  class In { String made; private In(Object o) { made = "in.obj "; } private In(String s) { made = "in.str "; } }
  static class P extends O { In f() { return new In((Object) "x") { }; } }
  static class Base {
    class BIn { String made; private BIn(Object o) { made = "b.obj "; } private BIn(String s) { made = "b.str "; } }
    class CIn { String made; CIn(Object o) { made = "c.obj "; } CIn(String s) { made = "c.str "; } }
  }
  static class Sub extends Base {
    BIn f(String c) { return new BIn((Object) "y") { public String toString() { return c; } }; }
    CIn g() { return new CIn((Object) "z") { }; }
  }
  public static void main(String[] a) { Sub s = new Sub(); System.out.println(new P().f().made + s.f("c").made + s.f("d") + s.g().made); }
}
`}
	for _, release := range []string{"8", "21"} {
		wantText(t, roundTripAll(t, "O", inner, "--release", release)["O"], `(Object) "x") {`, `(Object) "y") {`, `(Object) "z") {`)
	}
	classes, _ := decompileProgram(t, map[string]string{"B.java": `public class B {
  public final String made;
  public B(Object o) { made = "B.obj"; }
  public B(String s) { made = "B.str"; }
}
`, "Main.java": `public class Main {
  static class In { final String made; In(Object o) { made = "in.obj "; } In(String s) { made = "in.str "; } }
  static String local() {
    class In$1 { int k = 1; public String toString() { return "L" + k; } }
    return "" + new In$1();
  }
  public static void main(String[] a) { System.out.println(new B((Object) "x") { }.made + new In((Object) "y").made + local()); }
}
`})
	at := filepath.Join(classes, "Main.class")
	stripped := bytes.ReplaceAll(readFile(t, at), []byte("InnerClasses"), []byte("InnerClassez"))
	got, err := DecompileWith(stripped, SiblingsBeside(at, "Main"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, `new B((Object) "x") {`)
	if got, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "Main")); err != nil {
		t.Fatal(err)
	}
	wantText(t, got, "cappu:")
	wantNoText(t, got, "new Object(")
	// The constant pool's entry of the name, its length in front.
	renamed := bytes.Replace(readFile(t, at), []byte("\x00\x07Main$In"), []byte("\x00\x01Q"), 1)
	if bytes.Contains(renamed, []byte("Main$In")) {
		t.Fatal("Main$In not renamed")
	}
	if got, err = DecompileWith(renamed, SiblingsBeside(at, "Main")); err != nil {
		t.Fatal(err)
	}
	wantText(t, got, `new Q(`)
}

// What tells a raw value from one with type arguments, decompiled on its own
// against classes read beside: a member owner inherits (javac names the
// receiver's type as the owner), of a superclass before an interface's (O13's
// o()), not a private one above it (S13's F), and also an interface's field or
// default method, one with a generic `throws`, an instance field, a class of
// the JDK's or of the siblings without type parameters, a member of the class
// itself, also a private one. A member javac added has no Signature: a bridge
// that makes a method public is read for the method above it (Pub13's r()),
// and a captured variable is taken to have type arguments, also where Use13$1
// is decompiled on its own, declaring it raw: passed beside overloads, it is
// cast to the parameter's type. A null passed to an inner class of a static
// class, or of one of the JDK's without type parameters, is written beside a
// lambda, and a top-level class with a `$` in its name is named by it.
func TestDecompileTellsARawSourceFromOneWithTypeArguments(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	sources := map[string]string{
		"Bag13.java": `public class Bag13<T> {
  public String put(T t) { return "T"; }
  public String put(CharSequence c) { return "C"; }
}
`,
		"Api13.java": `import java.util.*;
public class Api13<T> {
  public Bag13<StringBuilder> m(List<String> l) { return new Bag13<>(); }
  public String m(T t) { return "t"; }
  public Bag13<StringBuilder> p(Map<Object, Object> m) { return new Bag13<>(); }
  public String p(T t) { return "t"; }
  public Bag13<StringBuilder> d(List<My$Item> l) { return new Bag13<>(); }
  public String d(T t) { return "t"; }
  public static Api13<Integer> make() { return new Api13<>(); }
}
`,
		"My$Item.java": "public class My$Item {}\n",
		"Top13.java":   "public class Top13 {}\n",
		"SS13.java":    "public class SS13 { public java.util.ArrayList<String> o() { return new java.util.ArrayList<>(); } }\n",
		"S13.java":     "public class S13 extends SS13 { @SuppressWarnings(\"rawtypes\") private static java.util.ArrayList F = new java.util.ArrayList(); }\n",
		"I13.java": `@SuppressWarnings("rawtypes")
public interface I13 {
  java.util.ArrayList o();
  java.util.ArrayList G = new java.util.ArrayList();
  java.util.ArrayList<String> F = new java.util.ArrayList<>();
  default java.util.ArrayList dm() { return new java.util.ArrayList(); }
}
`,
		"O13.java": "public class O13 extends S13 implements I13 {}\n",
		"Src13.java": `import java.util.*;
public class Src13 extends Top13 {
  @SuppressWarnings("rawtypes") public static ArrayList raw() { return new ArrayList(); }
  @SuppressWarnings("rawtypes") public static <X extends Exception> ArrayList rthr() throws X { return new ArrayList(); }
  @SuppressWarnings("rawtypes") public ArrayList field = new ArrayList();
  public static Properties props() { return new Properties(); }
  public static Longs13 longs() { return new Longs13(); }
  public static ArrayList<My$Item> items() { return new ArrayList<>(); }
}
`,
		"Sub13.java":   "public class Sub13 extends Src13 {}\n",
		"Longs13.java": "public class Longs13 extends java.util.ArrayList<String> {}\n",
		"Base13.java": `package v;
abstract class Base13 {
  public java.util.ArrayList<String> f() { return new java.util.ArrayList<>(); }
  @SuppressWarnings("rawtypes") public java.util.ArrayList r() { return new java.util.ArrayList(); }
}
`,
		"Pub13.java": "package v;\npublic class Pub13 extends Base13 {}\n",
		"Outer13.java": `public class Outer13<T> {
  public static class Mid { public class Inner { public String take(Object o) { return "o"; } public String take(String s) { return "s"; } } }
  public static Mid mid() { return new Mid(); }
}
`,
		"Use13.java": `import java.util.*;
public class Use13 {
  @SuppressWarnings("rawtypes") private static ArrayList own() { return new ArrayList(); }
  @SuppressWarnings("unchecked")
  public static void main(String[] a) throws Exception {
    List.of(1).forEach(x -> System.out.print(""));
    ArrayList<String> l = new ArrayList<>();
    StringBuilder sb = new StringBuilder();
    javax.swing.text.PlainDocument doc = new javax.swing.text.PlainDocument();
    String[] got = new String[1];
    new Runnable() { public void run() { got[0] = Api13.make().m(l).put(sb); } }.run();
    System.out.println(Api13.make().m(Src13.raw()).put(sb) + Api13.make().m(Sub13.raw()).put(sb)
        + Api13.make().m(Src13.rthr()).put(sb) + Api13.make().m(new Src13().field).put(sb)
        + Api13.make().p(Src13.props()).put(sb) + Api13.make().m(Src13.longs()).put(sb)
        + Api13.make().m(own()).put(sb) + got[0] + Api13.make().m(new v.Pub13().f()).put(sb)
        + Api13.make().d(Src13.items()).put(sb) + Api13.make().m(new v.Pub13().r()).put(sb)
        + Api13.make().m(new O13().o()).put(sb) + Api13.make().m(O13.F).put(sb) + Api13.make().m(O13.G).put(sb)
        + Api13.make().m(new O13().dm()).put(sb) + Outer13.mid().new Inner().take((Object) null)
        + doc.new LeafElement(null, null, 0, 0).equals(null));
  }
}
`,
	}
	classes, _ := decompileProgram(t, sources)
	var text string
	for _, name := range []string{"Use13", "Use13$1"} {
		at := filepath.Join(classes, name+".class")
		one, err := DecompileWith(readFile(t, at), SiblingsBeside(at, name))
		if err != nil {
			t.Fatal(err)
		}
		text += one
	}
	wantText(t, text, ".m((List) Sub13.raw())", ".m((List) Src13.rthr())", ".m((List) new Src13().field)",
		".p((Map<Object, Object>) (Map) Src13.props())", ".m((List<String>) (List) Src13.longs())",
		".m((List<String>) (List) new Pub13().f())", ".d((List<My$Item>) (List) Src13.items())",
		".m((List) new Pub13().r())", ".m((List<String>) (List) new O13().o())", ".m((List<String>) (List) O13.F)",
		".m((List) O13.G)", ".m((List) new O13().dm())", ".m((List) own())")
	wantNoText(t, text, "cappu:")
	at := filepath.Join(classes, "Use13.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Use13"))
	if err != nil {
		t.Fatal(err)
	}
	again := filepath.Join(t.TempDir(), "again")
	compileWithJavacOn(t, again, "Use13", text, classes)
	if actual, expected := runJava(t, again+string(os.PathListSeparator)+classes, "Use13"), runJava(t, classes, "Use13"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
	at = filepath.Join(classes, "Use13$1.class")
	if text, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "Use13$1")); err != nil {
		t.Fatal(err)
	}
	wantText(t, text, ".m((List<String>) (List) this.val$l)")
	nested := filepath.Join(t.TempDir(), "nested")
	compileWithJavacOn(t, nested, "Use13$1", text, classes)
	if actual, expected := runJava(t, nested+string(os.PathListSeparator)+classes, "Use13"), runJava(t, classes, "Use13"); actual != expected {
		t.Errorf("the class decompiled on its own runs differently: %q vs %q\n%s", actual, expected, text)
	}
}

// A member owner inherits is looked up as javac does: a class's method that
// is not abstract wins over an interface's, but an abstract one beside an
// interface's of type arguments does not (O16's o()), a sub-interface's
// overrides the one above (Od16's d(), Oe16's e()), as an abstract one does
// the class's above it (Ob16's o()), and what owner does not inherit is none:
// a package-private field of another package (Of16's F), an interface's
// static method (Os16's and Ou16's d()); a private member of a class this
// file nests is (Holder's F).
func TestDecompileTellsARawSourceAsJavaLooksItUp(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	raw, typed := "@SuppressWarnings(\"rawtypes\") java.util.ArrayList", "java.util.ArrayList<String>"
	sources := map[string]string{
		"Bag16.java": `public class Bag16<T> {
  public String put(T t) { return "T"; }
  public String put(CharSequence c) { return "C"; }
}
`,
		"Api16.java": `import java.util.*;
public class Api16<T> {
  public Bag16<StringBuilder> m(List<String> l) { return new Bag16<>(); }
  public String m(T t) { return "t"; }
  public static Api16<Integer> make() { return new Api16<>(); }
}
`,
		"SS16.java": "public abstract class SS16 { public abstract " + raw + " o(); }\n",
		"S16.java":  "public abstract class S16 extends SS16 {}\n",
		"I16.java":  "public interface I16 { default " + typed + " o() { return new java.util.ArrayList<>(); } }\n",
		"O16.java": `@SuppressWarnings("unchecked") public abstract class O16 extends S16 implements I16 {
  public static O16 make() { return new O16() { public java.util.ArrayList<String> o() { return new java.util.ArrayList<>(); } }; }
}
`,
		"Id16.java": "public interface Id16 { default " + raw + " d() { return new java.util.ArrayList(); } }\n",
		"Jd16.java": "public interface Jd16 extends Id16 { default " + typed + " d() { return new java.util.ArrayList<>(); } }\n",
		"Sd16.java": "public class Sd16 implements Jd16 {}\n",
		"Od16.java": "public class Od16 extends Sd16 implements Id16 {}\n",
		"Ie16.java": "public interface Ie16 { default " + typed + " e() { return new java.util.ArrayList<>(); } }\n",
		"Je16.java": "@SuppressWarnings(\"unchecked\") public interface Je16 extends Ie16 { default " + raw + " e() { return new java.util.ArrayList(); } }\n",
		"Se16.java": "public class Se16 implements Je16 {}\n",
		"Oe16.java": "public class Oe16 extends Se16 implements Ie16 {}\n",
		"Pp16.java": "package a;\npublic class Pp16 { static " + raw + " F = new java.util.ArrayList(); }\n",
		"Pq16.java": "package a;\npublic class Pq16 extends Pp16 {}\n",
		"If16.java": "public interface If16 { " + typed + " F = new java.util.ArrayList<>(); }\n",
		"Of16.java": "public class Of16 extends a.Pq16 implements If16 {}\n",
		"Is16.java": "public interface Is16 { static " + raw + " d() { return new java.util.ArrayList(); } }\n",
		"It16.java": "public interface It16 { default " + typed + " d() { return new java.util.ArrayList<>(); } }\n",
		"Os16.java": "public class Os16 implements Is16, It16 {}\n",
		"Iu16.java": "public interface Iu16 { static " + typed + " d() { return new java.util.ArrayList<>(); } }\n",
		"Iv16.java": "public interface Iv16 { default " + raw + " d() { return new java.util.ArrayList(); } }\n",
		"Ou16.java": "public class Ou16 implements Iu16, Iv16 {}\n",
		"Sa16.java": "public class Sa16 { public " + typed + " o() { return new java.util.ArrayList<>(); } }\n",
		"Sb16.java": "@SuppressWarnings(\"unchecked\") public abstract class Sb16 extends Sa16 { public abstract " + raw + " o(); }\n",
		"Ob16.java": `public abstract class Ob16 extends Sb16 {
  public static Ob16 make() { return new Ob16() { public java.util.ArrayList<String> o() { return new java.util.ArrayList<>(); } }; }
}
`,
		"Use16.java": `public class Use16 {
  static class Holder { @SuppressWarnings("rawtypes") private static java.util.ArrayList F = new java.util.ArrayList(); }
  @SuppressWarnings("unchecked")
  public static void main(String[] a) {
    StringBuilder sb = new StringBuilder();
    System.out.println(Api16.make().m(O16.make().o()).put(sb) + Api16.make().m(new Od16().d()).put(sb)
        + Api16.make().m(new Oe16().e()).put(sb) + Api16.make().m(Of16.F).put(sb)
        + Api16.make().m(new Os16().d()).put(sb) + Api16.make().m(Holder.F).put(sb)
        + Api16.make().m(new Ou16().d()).put(sb) + Api16.make().m(Ob16.make().o()).put(sb));
  }
}
`,
	}
	classes, _ := decompileProgram(t, sources)
	at := filepath.Join(classes, "Use16.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Use16"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, ".m((List<String>) (List) O16.make().o())", ".m((List<String>) (List) new Od16().d())",
		".m((List) new Oe16().e())", ".m((List<String>) (List) Of16.F)", ".m((List<String>) (List) new Os16().d())",
		"Holder.F)", ".m((List) new Ou16().d())", ".m((List) Ob16.make().o())")
	wantNoText(t, text, "(List<String>) (List) Use16.Holder.F", "(List<String>) (List) Holder.F")
	again := filepath.Join(t.TempDir(), "again")
	compileWithJavacOn(t, again, "Use16", text, classes)
	if actual, expected := runJava(t, again+string(os.PathListSeparator)+classes, "Use16"), runJava(t, classes, "Use16"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
}

// What javac reaches of a member owner inherits, from the class that calls
// it: an abstract method below one that is not abstract leaves the
// interfaces' out (O18's o()), a supertype named raw erases what it has
// (Or18's G18), and what one above it has (Oh18's H18), a chain is walked to
// its end however long (Ch18_0), a class the siblings do not read may declare
// it (U18, hidden), and above an abstract one leaves that one alone (Ov18's
// o()), and it reaches no package-private member a class below does not
// inherit (a.Oa18's) or of another package (b.Rb18's), nor a protected one of
// another package it is not below (b.Ob18's), but one of its own package
// (a.Pa18's from a.Usea18) and one it may be below through a class not read
// (c.Usek18, below c.Hc18, hidden), or is below (c.Usei18). A static member
// keeps its type through a raw supertype (Gs18's F), and so does one of a
// class without type parameters (Ah18's f()); a field of an interface beside
// a class not read is the interface's (Iq18's), javac's lookup of a field
// stops at the first class that declares one of the name (Sz18's private F,
// b.Oi18's Pi18 F, not static), and a class of the JDK's in the chain
// declares none (Oj18's Random). A member of an inner class of a generic
// class is erased through a raw class below it (Outn18's In through On18's
// B, two deep, and through Oni18's In named raw, In's In2 through Oo18), not
// one of a static nested class (Sn through Ons18's Bs) but of its own type
// parameters (Ong18's Bg); a raw value of an inner class below the
// parameter's is cast raw (Hn18's Sub2 and In3's Sub3 for Apn18's
// Outn18<String>.In), and a raw receiver of one erases its overloads (put(T)
// of `in`, beside put(CharSequence)); javac's lookup of a field stops also
// at one of another type (Sw18's int F) and does not go on to the interfaces
// of the class it stops at (X18's Jx18), a synthetic field (E18's $VALUES)
// and a method of another descriptor (Bk18's o(int)) stop nothing, and
// `super.o()` reaches the class above. A value only a raw type takes is
// passed where the member is raw.
func TestDecompileTellsARawSourceAsJavacReachesIt(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	raw, typed := "@SuppressWarnings(\"rawtypes\") java.util.ArrayList", "java.util.ArrayList<String>"
	nr, nt := "new java.util.ArrayList()", "new java.util.ArrayList<>()"
	impl := "new %s() { public java.util.ArrayList<String> o() { return new java.util.ArrayList<>(); } }"
	sources := map[string]string{
		"Bag18.java": `package z;
public class Bag18<T> {
  public String put(T t) { return "T"; }
  public String put(CharSequence c) { return "C"; }
}
`,
		"Api18.java": `package z;
import java.util.*;
public class Api18<T> {
  public Bag18<StringBuilder> m(List<String> l) { return new Bag18<>(); }
  public String m(T t) { return "t"; }
  public static Api18<Integer> make() { return new Api18<>(); }
}
`,
		"Sa18.java": "public class Sa18 { public " + typed + " o() { return " + nt + "; } }\n",
		"Sb18.java": "@SuppressWarnings(\"unchecked\") public abstract class Sb18 extends Sa18 { public abstract " + raw + " o(); }\n",
		"I18.java":  "public interface I18 { default " + typed + " o() { return " + nt + "; } }\n",
		"O18.java": "@SuppressWarnings(\"unchecked\") public abstract class O18 extends Sb18 implements I18 { public static O18 make() { return " +
			fmt.Sprintf(impl, "O18") + "; } }\n",
		"G18.java":  "public interface G18<T> { java.util.ArrayList<T> o(); }\n",
		"Sr18.java": "public abstract class Sr18 { public abstract " + raw + " o(); }\n",
		"Or18.java": "@SuppressWarnings({\"rawtypes\", \"unchecked\"}) public abstract class Or18 extends Sr18 implements G18 { public static Or18 make() { return " +
			fmt.Sprintf(impl, "Or18") + "; } }\n",
		"H18.java":  "public interface H18<T> { java.util.ArrayList<T> o(); }\n",
		"Gh18.java": "public interface Gh18<T> extends H18<T> {}\n",
		"Oh18.java": "@SuppressWarnings({\"rawtypes\", \"unchecked\"}) public abstract class Oh18 implements Gh18 { public static Oh18 make() { return " +
			fmt.Sprintf(impl, "Oh18") + "; } }\n",
		"U18.java":  "public class U18 { public " + typed + " d() { return " + nt + "; } }\n",
		"Sv18.java": "public abstract class Sv18 extends U18 { public abstract " + raw + " o(); }\n",
		"Ov18.java": "@SuppressWarnings(\"unchecked\") public abstract class Ov18 extends Sv18 { public static Ov18 make() { return " +
			fmt.Sprintf(impl, "Ov18") + "; } }\n",
		"Hc18.java":  "package c;\npublic class Hc18 extends a.Pa18 {}\n",
		"Gs18.java":  "public interface Gs18<T> { " + typed + " F = " + nt + "; }\n",
		"Os18.java":  "@SuppressWarnings(\"rawtypes\") public class Os18 implements Gs18 {}\n",
		"Ah18.java":  "public class Ah18 { public " + typed + " f() { return " + nt + "; } }\n",
		"Bh18.java":  "public class Bh18<T> extends Ah18 {}\n",
		"Obh18.java": "@SuppressWarnings(\"rawtypes\") public class Obh18 extends Bh18 {}\n",
		"Iq18.java":  "public interface Iq18 { " + raw + " F = " + nr + "; }\n",
		"Oq18.java":  "public class Oq18 extends U18 implements Iq18 {}\n",
		"Sy18.java":  "public class Sy18 { public static " + raw + " F = " + nr + "; }\n",
		"Sz18.java":  "public class Sz18 extends Sy18 { private static " + typed + " F = " + nt + "; }\n",
		"Iz18.java":  "public interface Iz18 { " + typed + " F = " + nt + "; }\n",
		"Oz18.java":  "public class Oz18 extends Sz18 implements Iz18 {}\n",
		"Oj18.java":  "public class Oj18 extends java.util.Random implements Iu18 {}\n",
		"Pi18.java":  "package a;\npublic class Pi18 extends Pa18 { protected " + raw + " F = " + nr + "; }\n",
		"Ii18.java":  "package b;\npublic interface Ii18 { " + typed + " F = " + nt + "; }\n",
		"Oi18.java":  "package b;\npublic class Oi18 extends a.Pi18 implements Ii18 {}\n",
		"Outn18.java": "public class Outn18<T> {\n  public class In { public " + typed + " f() { return " + nt + "; } public " + typed + " g = " + nt +
			"; public String put(T t) { return \"T\"; } public String put(CharSequence c) { return \"C\"; }\n" +
			"    public class In2 { public " + typed + " f() { return " + nt + "; } } }\n" +
			"  public class Mid extends In {}\n  public class B<U> extends Mid {}\n  public static class Sn { public " + typed + " f() { return " + nt +
			"; } }\n  public static class Bs<U> extends Sn {}\n  public static class Bg<U> { public " + typed + " f() { return " + nt + "; } }\n" +
			"  public class Sub2 extends In {}\n  public class In3 { public class Sub3 extends In {} }\n}\n",
		"Oo18.java":  "@SuppressWarnings(\"rawtypes\") public class Oo18 extends Outn18.In.In2 { public Oo18(Outn18.In i) { i.super(); } }\n",
		"Ong18.java": "@SuppressWarnings(\"rawtypes\") public class Ong18 extends Outn18.Bg {}\n",
		"Hn18.java": `@SuppressWarnings("rawtypes") public class Hn18 {
  public static Outn18.Sub2 make() { return new Outn18<String>().new Sub2(); }
  public static Outn18.Sub2 F = new Outn18<String>().new Sub2();
  public static Outn18.In3.Sub3 deep() { return new Outn18<String>().new In3().new Sub3(); }
}
`,
		"Apn18.java": `public class Apn18<T> {
  public z.Bag18<StringBuilder> m(Outn18<String>.In l) { return new z.Bag18<>(); }
  public String m(T t) { return "t"; }
  public static Apn18<Integer> make() { return new Apn18<>(); }
}
`,
		"Ons18.java": "@SuppressWarnings(\"rawtypes\") public class Ons18 extends Outn18.Bs {}\n",
		"Oni18.java": "@SuppressWarnings(\"rawtypes\") public class Oni18 extends Outn18.In { public Oni18(Outn18 o) { o.super(); } }\n",
		"On18.java":  "@SuppressWarnings(\"rawtypes\") public class On18 extends Outn18.B { public On18(Outn18 o) { o.super(); } }\n",
		"Sw18.java":  "public class Sw18 extends Sy18 { private static int F = 1; }\n",
		"Ow18.java":  "public class Ow18 extends Sw18 implements Iz18 {}\n",
		"Jx18.java":  "public interface Jx18 { " + typed + " F = " + nt + "; }\n",
		"X18.java":   "public class X18 implements Jx18 { private static " + typed + " F = " + nt + "; }\n",
		"Io18.java":  "public interface Io18 { " + raw + " F = " + nr + "; }\n",
		"Ox18.java":  "public class Ox18 extends X18 implements Io18 {}\n",
		"Iv18.java":  "public interface Iv18 { " + raw + " $VALUES = " + nr + "; }\n",
		"E18.java":   "public enum E18 implements Iv18 { A }\n",
		"Ak18.java":  "public class Ak18 { public " + raw + " o() { return " + nr + "; } }\n",
		"Bk18.java":  "public class Bk18 extends Ak18 { public String o(int x) { return \"\"; } }\n",
		"Ok18.java":  "public class Ok18 extends Bk18 {}\n",
		"Iu18.java":  "public interface Iu18 { default " + raw + " d() { return " + nr + "; } }\n",
		"Ou18.java":  "public class Ou18 extends U18 implements Iu18 {}\n",
		"Pa18.java":  "package a;\npublic class Pa18 { protected static " + raw + " F = " + nr + "; }\n",
		"Ib18.java":  "package b;\npublic interface Ib18 { " + typed + " F = " + nt + "; }\n",
		"Ob18.java":  "package b;\npublic class Ob18 extends a.Pa18 implements Ib18 {}\n",
		"Qb18.java":  "package b;\npublic class Qb18 { static " + raw + " G = " + nr + "; }\n",
		"Jb18.java":  "package b;\npublic interface Jb18 { " + typed + " G = " + nt + "; }\n",
		"Rb18.java":  "package b;\npublic class Rb18 extends Qb18 implements Jb18 {}\n",
		"Sx18.java":  "package a;\npublic class Sx18 { static " + raw + " F = " + nr + "; " + raw + " d() { return " + nr + "; } }\n",
		"Mb18.java":  "package b;\npublic class Mb18 extends a.Sx18 {}\n",
		"Ia18.java":  "package a;\npublic interface Ia18 { " + typed + " F = " + nt + "; default " + typed + " d() { return " + nt + "; } }\n",
		"Oa18.java":  "package a;\npublic class Oa18 extends b.Mb18 implements Ia18 {}\n",
		"Use18.java": `import z.*;
public class Use18 {
  @SuppressWarnings("unchecked")
  public static void main(String[] args) {
    Object o = Integer.valueOf(1);
    StringBuilder sb = new StringBuilder();
    System.out.println(Api18.make().m(O18.make().o()).put(o) + Api18.make().m(Or18.make().o()).put(o)
        + Api18.make().m(Oh18.make().o()).put(o) + Api18.make().m(Ov18.make().o()).put(o)
        + Api18.make().m(Ch18_0.F).put(o) + Api18.make().m(Ch18_0.d()).put(o) + Api18.make().m(new Ou18().d()).put(sb)
        + Api18.make().m(Os18.F).put(sb) + Api18.make().m(new Obh18().f()).put(sb) + Api18.make().m(Oq18.F).put(o)
        + Api18.make().m(Oz18.F).put(sb) + Api18.make().m(new Oj18().d()).put(o)
        + c.Usec18.go() + a.Usea18.go() + c.Usek18.go() + c.Usei18.go() + new Usen18().go());
  }
}
`,
		"Usen18.java": `import z.*;
public class Usen18 extends Ak18 {
  @SuppressWarnings("rawtypes") public java.util.ArrayList o() { return null; }
  @SuppressWarnings({"rawtypes", "unchecked"})
  String go() {
    Object o = Integer.valueOf(1);
    StringBuilder sb = new StringBuilder();
    On18 on = new On18(new Outn18<String>());
    Outn18.In in = new Outn18<String>().new In();
    return Api18.make().m(on.f()).put(o) + Api18.make().m(on.g).put(o) + Api18.make().m(Ow18.F).put(sb)
        + Api18.make().m(Ox18.F).put(o) + Api18.make().m(E18.$VALUES).put(o) + Api18.make().m(new Ok18().o()).put(o)
        + Api18.make().m(super.o()).put(o) + Api18.make().m(new Ons18().f()).put(sb)
        + Api18.make().m(new Oni18(new Outn18<String>()).f()).put(o)
        + Api18.make().m(new Oo18(new Outn18<String>().new In()).f()).put(o) + Api18.make().m(new Ong18().f()).put(o)
        + Apn18.make().m(Hn18.make()).put(o) + Apn18.make().m(Hn18.F).put(o) + Apn18.make().m(Hn18.deep()).put(o)
        + in.put(sb) + in.put((Object) sb);
  }
}
`,
		"Usec18.java": `package c;
import z.*;
public class Usec18 {
  public static String go() {
    StringBuilder sb = new StringBuilder();
    return Api18.make().m(b.Ob18.F).put(sb) + Api18.make().m(b.Rb18.G).put(sb);
  }
}
`,
		"Usek18.java": `package c;
import z.*;
public class Usek18 extends Hc18 {
  public static String go() {
    Object o = Integer.valueOf(1);
    return Api18.make().m(a.Pa18.F).put(o);
  }
}
`,
		"Usei18.java": `package c;
import z.*;
public class Usei18 extends a.Pi18 {
  public static String go() {
    Object o = Integer.valueOf(1);
    StringBuilder sb = new StringBuilder();
    return Api18.make().m(a.Pa18.F).put(o) + Api18.make().m(b.Oi18.F).put(sb);
  }
}
`,
		"Usea18.java": `package a;
import z.*;
public class Usea18 {
  public static String go() {
    Object o = Integer.valueOf(1);
    StringBuilder sb = new StringBuilder();
    return Api18.make().m(Oa18.F).put(sb) + Api18.make().m(new Oa18().d()).put(sb) + Api18.make().m(Pa18.F).put(o);
  }
}
`,
	}
	for i := range 70 {
		body, extends := "", fmt.Sprintf(" extends Ch18_%d", i+1)
		if i == 69 {
			body, extends = " public static "+raw+" F = "+nr+"; public static "+raw+" d() { return "+nr+"; }", ""
		}
		sources[fmt.Sprintf("Ch18_%d.java", i)] = fmt.Sprintf("public class Ch18_%d%s {%s }\n", i, extends, body)
	}
	classes, _ := decompileProgram(t, sources)
	again := filepath.Join(t.TempDir(), "again")
	for _, caller := range []struct{ binary, want string }{
		{"Use18", ".m((List) O18.make().o()).put(var1) + Api18.make().m((List) Or18.make().o()).put(var1)" +
			" + Api18.make().m((List) Oh18.make().o()).put(var1) + Api18.make().m((List) Ov18.make().o()).put(var1)" +
			" + Api18.make().m((List) Ch18_0.F).put(var1) + Api18.make().m((List) Ch18_0.d()).put(var1)" +
			" + Api18.make().m((List<String>) (List) new Ou18().d())"},
		{"c/Usec18", ".m((List<String>) (List) Ob18.F).put(var0) + Api18.make().m((List<String>) (List) Rb18.G)"},
		{"a/Usea18", ".m((List<String>) (List) Oa18.F).put(var1) + Api18.make().m((List<String>) (List) new Oa18().d())" +
			".put(var1) + Api18.make().m((List) Pa18.F).put(var0)"},
		{"c/Usek18", ".m((java.util.List) a.Pa18.F).put(var0)"},
		{"c/Usei18", ".m((List) Pa18.F).put(var0) + Api18.make().m((List<String>) (List) Oi18.F)"},
		{"Usen18", ".m((List) var3.f()).put(var1) + Api18.make().m((List) var3.g).put(var1)" +
			" + Api18.make().m((List<String>) (List) Ow18.F).put(var2) + Api18.make().m((List) Ox18.F).put(var1)" +
			" + Api18.make().m((List) E18.$VALUES).put(var1) + Api18.make().m((List) new Ok18().o()).put(var1)" +
			" + Api18.make().m((List) super.o()).put(var1) + Api18.make().m((List<String>) (List) new Ons18().f())" +
			".put(var2) + Api18.make().m((List) new Oni18(new Outn18()).f()).put(var1)" +
			" + Api18.make().m((List) new Oo18(new Outn18().new In()).f()).put(var1) + Api18.make().m((List) new Ong18().f())" +
			".put(var1) + Apn18.make().m((Outn18.In) Hn18.make()).put(var1) + Apn18.make().m((Outn18.In) Hn18.F).put(var1)" +
			" + Apn18.make().m((Outn18.In) Hn18.deep()).put(var1) + var4.put(var2) + var4.put((Object) var2)"},
	} {
		at := filepath.Join(classes, filepath.FromSlash(caller.binary)+".class")
		beside := SiblingsBeside(at, caller.binary)
		text, err := DecompileWith(readFile(t, at), func(name string) ([]byte, bool) {
			if name == "U18" || name == "c/Hc18" {
				return nil, false
			}
			return beside(name)
		})
		if err != nil {
			t.Fatal(err)
		}
		wantText(t, text, caller.want)
		compileWithJavacOn(t, again, caller.binary[strings.LastIndexByte(caller.binary, '/')+1:], text, classes)
	}
	if actual, expected := runJava(t, again+string(os.PathListSeparator)+classes, "Use18"), runJava(t, classes, "Use18"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
}

// Beside an overload of as many parameters, an argument javac compiled
// against a wider parameter binds the narrower one where nothing says its
// type: a literal, a call whose type javac infers, a value of a subclass, a
// variable of a guessed type, a call on a `new`. Cast to the parameter, it
// binds the same, also a constructor's. Where the overloads take the same
// type, none of the others could take the argument, or the other one is of a
// parameter above it (`coll(List)` beside `coll(Collection)`) and the
// argument is known to be below it, it is not cast.
func TestDecompileCastsAnArgumentWhereAnOverloadWouldTakeIt(t *testing.T) {
	for _, flags := range [][]string{nil, {"-g"}} {
		source := roundTripAll(t, "Ov", map[string]string{"Ov.java": `import java.util.*;
public class Ov {
  final String made;
  Ov() { this((Object) "k"); }
  Ov(Object o) { made = "O"; }
  Ov(String s) { made = "S"; }
  String pub(Object o) { return "o"; }
  String pub(String s) { return "s"; }
  String pub(CharSequence s) { return "c"; }
  String two(Object a, Object b) { return "oo"; }
  String two(Object a, String b) { return "os"; }
  String three(Object o) { return "3o"; }
  String three(Number n) { return "3n"; }
  String four(Object o) { return "4o"; }
  String four(Number n) { return "4n"; }
  static class Leaf {}
  String five(Object o) { return "5o"; }
  String five(Runnable r) { return "5r"; }
  static class Job implements Runnable { public void run() {} }
  String six(Object o) { return "6o"; }
  String six(Runnable r) { return "6r"; }
  String coll(java.util.Collection<?> c) { return "cc"; }
  String coll(java.util.List<?> l) { return "cl"; }
  String ser(Object o) { return "so"; }
  String ser(java.io.Serializable s) { return "ss"; }
  String arr(Object o) { return "ao"; }
  String arr(Cloneable c) { return "ac"; }
  String many(Object[] o) { return "mo"; }
  String many(String[] s) { return "ms"; }
  static class S {}
  static class T extends S { String t() { return "t"; } }
  static class U extends T {}
  static class V extends T {}
  String pick(S s) { return "ps"; }
  String pick(T t) { return "pt"; }
  String open(boolean f) {
    T x;
    if (f) x = new U(); else x = new V();
    String r = pick((S) x);
    return r + x.t();
  }
  static <T> T id(T t) { return t; }
  String run() {
    String s = "x";
    Object o = s;
    List<String> l = List.of("y");
    return pub((Object) "s") + pub("s") + pub((CharSequence) "s") + pub(o) + pub(s) + pub((Object) s)
        + pub((Object) id("z")) + pub(id("z")) + pub((Object) l.get(0)) + pub(l.get(0)) + pub((Object) this)
        + pub((CharSequence) new StringBuilder("q")) + two("a", (Object) "b") + three("t") + three((Object) 3) + four(new Leaf())
        + five((Object) new Job()) + arr((Object) new String[] {"a"}) + many((Object[]) java.util.Arrays.copyOf(new String[] {"b"}, 1))
        + open(true) + six(new Object()) + coll(new java.util.ArrayList<String>()) + ser((Object) new String[] {"s"})
        + five(new String[] {"x"}) + pub((Object) new java.util.ArrayList<String>(List.of("a")) {}.get(0)) + made + new Ov("n").made;
  }
  public static void main(String[] args) { System.out.println(new Ov().run()); }
}
`}, flags...)["Ov"]
		wantText(t, source, `pub((Object) "s")`, `pub((CharSequence) "s")`, `pub((Object) id("z"))`, `this((Object) "k")`,
			`two("a", (Object) "b")`, `three("t")`, `three((Object) Integer.valueOf(3))`, `five((Object) new `, `many((Object[]) Arrays.copyOf(`)
		wantNoText(t, source, "four((Object)", "six((Object)", "coll((List)", "five((Object) new String[]")
	}
}

func TestDecompileCastsANullArgumentOnlyWhereAnOverloadWouldTakeIt(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "NullArg", nullArgSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"return String.valueOf((Object) null);",
		// A raw receiver takes the cast (a checkcast makes one raw too); a
		// call's receiver has the real parameterized type, where it would not
		// compile.
		"return (String) arg0.orElse((Object) null);",
		"return new WeakReference((Object) null).get();",
		"return Stream.of((Object) null).count();",
		"return (String) ((Optional) arg0.get(\"k\")).orElse((Object) null);",
		"return use(foo(), String.valueOf((Object) null));",
		"return foo() + String.valueOf((Object) null);",
		"return new NullArg().bar((Object) null);",
		"return ((Optional) arg0.find(\"k\")).orElse((Object) null);",
		"return ((StringBuilder) arg0.append(foo())).append((Object) null).toString();",
		"return ((NullArg) make()).bar((Object) null);",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "cappu:") {
		t.Errorf("expected no refusal:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavacOn(t, again, "NullArg", source, dir)
	driver := `public class NullArgDriver {
  public static void main(String[] x) {
    System.out.println(NullArg.v() + " " + NullArg.o(java.util.Optional.empty()) + " " + NullArg.w() + " " + NullArg.s()
      + " " + NullArg.chained(java.util.Map.of("k", java.util.Optional.of("v"))) + " " + NullArg.underStatic() + " " + NullArg.underConcat()
      + " " + new NullArg().onNew() + " " + NullArg.direct(k -> java.util.Optional.empty()) + " " + NullArg.underAppend(new StringBuilder())
      + " " + new NullArg().onCall());
  }
}`
	compileWithJavacOn(t, dir, "NullArgDriver", driver, dir)
	expected := runJava(t, dir, "NullArgDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "NullArgDriver")
	if actual != expected || actual != "null null null 1 v fnull fnull O null fnull O\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// The pass that casts a call's result to its raw class is held to what a body
// written around a part is held to (writtenInPart), since the bodies it lets
// through bring every gap they hold into the text (#96): one that names a local
// class by its binary name keeps the refusal of its null argument.
func TestDecompileKeepsANullArgumentRefusedWhereTheRawPassNamesALocalClass(t *testing.T) {
	source := roundTrip(t, "RawBar", `import java.util.Optional;
public class RawBar {
  static Optional<String> find(String k) { return Optional.ofNullable(k); }
  static int counted(int n, String k) {
    class Count { int c; }
    Count[] cols = new Count[n];
    Object o = find(k).orElse(null);
    return cols.length + (o == null ? 0 : 1);
  }
  public static void main(String[] args) {
    System.out.println(args.length > 0 ? counted(2, null) : 0);
  }
}
`)
	wantText(t, source, "/* cappu: a null argument to a method of a call's result")
	wantNoText(t, source, "RawBar$1Count")
}

// A local class is never written inside the method it lives in, only in a
// file of its own, under its binary name: there the pass that casts a call's
// result to its raw class may name the class itself (#96).
func TestDecompileCastsALocalClassReceiverToItself(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	classes, decompiled := decompileProgram(t, map[string]string{"Loc.java": `public class Loc {
  static Object run() {
    class Local {
      Local self() { return this; }
      Object foo(Object o) { return o == null ? "null" : "x"; }
      Object bar() { return self().foo(null); }
    }
    return new Local().bar();
  }
  public static void main(String[] args) { System.out.println(run()); }
}
`})
	wantText(t, decompiled["Loc"], "cappu: a local class")
	local, err := DecompileWith(readClass(t, classes, "Loc$1Local"), siblingsIn(classes))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, local, "return ((Loc$1Local) this.self()).foo((Object) null);")
	wantNoText(t, local, "cappu:")
	again := t.TempDir()
	compileWithJavacOn(t, again, "Loc$1Local", local, classes)
	if got := runJava(t, again+string(os.PathListSeparator)+classes, "Loc"); got != "null\n" {
		t.Errorf("the decompiled local class runs differently: %q", got)
	}
}

// An assignment the stack still wants is the expression it is, in place: a
// long or double local (`dup2; lstore`), a field (`dup_x1; putfield`, `dup;
// putstatic`), an array element (`dup_x2; iastore`). And a receiver copied for
// a read-modify-write that cannot be written twice - `self().count += 5`,
// `arr[i()] ^= 3` - is written once, as the compound assignment it was; the
// narrowing conversion javac puts on a byte's is the assignment's own.
const rmwSource = `public class Rmw {
  int count; byte b; long l; String s; int[] arr = new int[4]; byte[] bs = new byte[3]; long[] la = new long[2];
  static long g; static int calls;
  Rmw self() { calls++; return this; }
  int idx() { calls++; return 1; }
  static long mk() { calls++; return 7L; }
  void f1() { self().count += 5; }
  void f2() { self().count -= 2 - 1; }
  void f3() { self().b += 1; }
  void f4() { self().l <<= 2; }
  void f5() { self().s += "x"; }
  void f6() { arr[idx()] ^= 3; }
  void f7() { self().arr[idx()] *= 4; }
  void f8() { bs[idx()] += 2; }
  int f9() { return self().count += 100; }
  int v1(int v) { int x = this.count = v; return x + count; }
  long v2() { long a; long m = a = mk(); return a + m; }
  static long v3() { long t = g = mk(); return t; }
  String v4(Rmw o) { return this.s = o.s = "q"; }
  int v5() { return arr[idx()] = 5; }
  long v6() { return la[idx() - 1] = 9L; }
  int v7() { return arr[idx()] += 7; }
}
`

func TestDecompileWritesCompoundAndValueAssignments(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Rmw", rmwSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"this.self().count += 5;", "this.self().count -= 1;", "this.self().b += 1;", "this.self().l <<= 2;",
		"this.self().s += \"x\";", "this.arr[this.idx()] ^= 3;", "this.self().arr[this.idx()] *= 4;",
		"this.bs[this.idx()] += 2;", "return this.self().count += 100;",
		"int var2 = this.count = arg0;", "long var3 = var1 = mk();", "long var0 = g = mk();",
		"return this.s = arg0.s = \"q\";", "return this.arr[this.idx()] = 5;",
		"return this.la[this.idx() - 1] = 9L;", "return this.arr[this.idx()] += 7;",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Rmw", source)
	driver := `public class RmwDriver {
  public static void main(String[] z) {
    Rmw c = new Rmw();
    c.f1(); c.f2(); c.f3(); c.f4(); c.f5(); c.f6(); c.f7(); c.f8();
    System.out.println(c.f9() + " " + c.count + " " + c.b + " " + c.l + " " + c.s + " " + c.arr[1] + " " + c.bs[1]
      + " " + c.v1(3) + " " + c.v2() + " " + Rmw.v3() + " " + c.v4(new Rmw()) + " " + c.v5() + " " + c.v6()
      + " " + c.v7() + " " + Rmw.calls);
  }
}`
	compileWithJavacOn(t, dir, "RmwDriver", driver, dir)
	expected := runJava(t, dir, "RmwDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "RmwDriver")
	if actual != expected || actual != "104 104 1 0 nullx 12 2 6 14 7 q 5 9 12 15\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A jump that leaves or continues an enclosing loop needs that loop named:
// `break label;` and `continue label;` name the nearest enclosing loop the jump
// fits, and the label goes on its header - written after the body, so it can
// still take it. Every loop form takes one.
const labeledSource = `public class Labeled {
  static int find(int[][] m, int v) { int r = -1; outer: for (int i = 0; i < m.length; i++) { for (int j = 0; j < m[i].length; j++) { if (m[i][j] == v) { r = i * 10 + j; break outer; } } } return r; }
  static int skip(int[][] m) { int s = 0; rows: for (int i = 0; i < m.length; i++) { for (int j = 0; j < m[i].length; j++) { if (m[i][j] < 0) continue rows; s += m[i][j]; } s += 100; } return s; }
  static int fromSwitch(int[] a) { int n = 0; loop: for (int x : a) { switch (x) { case 0: break loop; case 1: continue loop; default: n += x; } n++; } return n; }
  static int three(int[][][] c) { int n = 0; a: for (int[][] p : c) { b: for (int[] q : p) { for (int r : q) { if (r == 7) break a; if (r == 5) continue b; if (r == 3) continue a; n += r; } n += 1000; } n += 100000; } return n; }
  static int whileTrue(int[] a) { int i = 0, n = 0; outer: while (true) { while (i < a.length) { if (a[i] == 9) break outer; n += a[i++]; } break; } return n; }
  static int doo(int[] a) { int i = 0, n = 0; outer: do { i++; int j = 0; do { if (a[j] == 4) continue outer; n += a[j]; j++; } while (j < a.length); n += 50; } while (i < 2); return n; }
}
`

func TestDecompileNamesTheLoopALabeledJumpLeaves(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Labeled", labeledSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"label1: while (var3 < arg0.length) {", "break label1;", "continue label1;",
		"label1: for (; var2 < arg0.length; var2++) {", "label2: for (; var8 < var7; var8++) {",
		"continue label2;", "label1: do {",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Labeled", source)
	driver := `public class LabeledDriver {
  public static void main(String[] z) {
    int[][] m = {{1,2},{3,4}};
    System.out.println(Labeled.find(m, 4) + " " + Labeled.find(m, 9) + " " + Labeled.skip(new int[][]{{1,-1,5},{2,3}}) + " "
      + Labeled.fromSwitch(new int[]{2,1,3,0,5}) + " " + Labeled.three(new int[][][]{{{1,2},{5,9},{3,8}},{{7}}}) + " "
      + Labeled.whileTrue(new int[]{1,2,9,4}) + " " + Labeled.doo(new int[]{1,4,2}));
  }
}`
	compileWithJavacOn(t, dir, "LabeledDriver", driver, dir)
	expected := runJava(t, dir, "LabeledDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "LabeledDriver")
	if actual != expected || actual != "11 -1 106 7 1003 3 2\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A loop with several ways out has one end all the same. The `return`s and
// `throw`s go nowhere the loop comes back to, so what a test header leaves to
// is the end; `break`s out of an `if` or a `switch` in a `while (true)` meet at
// it; in a nested loop, the way out that stays in the outer body is it, and the
// others are `break outer`.
const returnsSource = `public class Returns {
  static int firstNeg(int[] a) { int i = 0; while (i < a.length) { if (a[i] == 0) { i++; continue; } if (a[i] < 0) return i; i++; } return -1; }
  static int thrower(int[] a) { for (int x : a) { if (x == 0) continue; if (x < 0) throw new IllegalArgumentException("neg"); if (x > 100) return x; } return 0; }
  static int ifs(int[] a) { int i = 0, n = 0; while (true) { int c = a[i++]; if (c == 0) { n += 5; break; } if (c == 1) { if (a[i] == 7) n = -1; break; } n += c; } return n * 10 + i; }
  static int mixed(int[] a) { int i = 0, n = 0; while (true) { int c = a[i++]; if (c == 0) { n += 5; break; } if (c == 1) { if (a[i] == 7) return -1; break; } if (c == 2) throw new IllegalStateException("two"); n += c; } return n * 10 + i; }
  static int sw(int[] a) { int i = 0, n = 0; while (true) { int c = a[i++]; switch (c) { case 0: case 1: break; case 2: if (a[i] == 9) break; n += 100; break; default: n += c; continue; } break; } return n * 10 + i; }
  static int nest(int[] a) { int i = 0, n = 0; outer: while (i < a.length) { while (true) { int c = a[i++]; if (c == 0) break; if (c == 9) break outer; n += c; } n += 1000; } return n * 10 + i; }
  static int nestReturn(int[] a) { int i = 0, n = 0; outer: while (i < a.length) { while (true) { int c = a[i++]; if (c == 0) return n; if (c == 9) break outer; n += c; } } return n * 10 + i; }
  static int preInc(int[] a, int from) { int i = from; while (++i < a.length) { if (a[i] != 0) { a[i] = 0; return i - from; } } return -1; }
}
`

func TestDecompileEndsALoopWhoseOtherExitsReturn(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Returns", returnsSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Returns", source)
	driver := `public class ReturnsDriver {
  public static void main(String[] z) {
    System.out.println(Returns.firstNeg(new int[]{0, 3, -1}) + " " + Returns.firstNeg(new int[]{0}) + " " + Returns.thrower(new int[]{0, 5, 200}));
    try { Returns.thrower(new int[]{-1}); } catch (IllegalArgumentException e) { System.out.println(e.getMessage()); }
    System.out.println(Returns.ifs(new int[]{3, 0}) + " " + Returns.ifs(new int[]{1, 7}) + " " + Returns.ifs(new int[]{4, 1, 2}) + " "
      + Returns.mixed(new int[]{3, 0}) + " " + Returns.mixed(new int[]{1, 7}) + " " + Returns.mixed(new int[]{4, 1, 2}) + " "
      + Returns.sw(new int[]{3, 4, 0}) + " " + Returns.sw(new int[]{2, 9}) + " " + Returns.sw(new int[]{2, 5, 1}) + " "
      + Returns.nest(new int[]{1, 0, 2, 9, 5}) + " " + Returns.nest(new int[]{1, 0, 2, 0}) + " " + Returns.nestReturn(new int[]{1, 2, 9}) + " " + Returns.nestReturn(new int[]{1, 0}) + " "
      + Returns.preInc(new int[]{0, 0, 4}, 0) + " " + Returns.preInc(new int[]{0, 0}, 0));
    try { Returns.mixed(new int[]{2}); } catch (IllegalStateException e) { System.out.println(e.getMessage()); }
  }
}`
	compileWithJavacOn(t, dir, "ReturnsDriver", driver, dir)
	expected := runJava(t, dir, "ReturnsDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "ReturnsDriver")
	if actual != expected || actual != "2 -1 200\nneg\n82 -9 42 82 -1 42 73 1 1001 10034 20034 33 1 2 -1\ntwo\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A char where an int is asked for widens without an instruction, so the
// bytecode looks the same as `c` itself would - but source binds `c` to the
// char overload and prints it as a character. The `(int)` is written back on
// call arguments and concatenation parts; nowhere else does it change anything
// (and an int local a char was stored in is, without a debug table, a char).
const charIntSource = `public class CharInt {
  char c = 'b';
  static String f(int i) { return "i" + i; }
  static String f(char c) { return "c" + c; }
  String all(char p) { int i = c; long l = c; return f((int) c) + f(c) + f((int) p) + f(p) + " " + (int) c + c + (int) p + p + String.valueOf((int) c) + String.valueOf(c) + i + l + (char) (c + 1); }
  public static void main(String[] z) { System.out.println(new CharInt().all('q')); }
}
`

func TestDecompileCastsACharPassedAsAnInt(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "CharInt", charIntSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"f((int) this.c) + f(this.c) + f((int) arg0) + f(arg0)", "+ (int) this.c + this.c + (int) arg0 + arg0",
		"String.valueOf((int) this.c)", "String.valueOf(this.c)",
		"char var2 = this.c;", "long var3 = (long) this.c;", "+ (int) var2 + var3 +",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "CharInt", source)
	expected := runJava(t, dir, "CharInt")
	actual := runJava(t, again, "CharInt")
	if actual != expected || actual != "i98cbi113cq 98b113q98b9898c\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// An `if` whose last `else` returns, breaks or continues has no post-dominator
// - that arm never reaches the merge - while the other arms still come back
// together after it. The first block both arms reach is the end of the
// statement; walking there stops at the edges of every loop around it, so a
// `break outer` is not mistaken for a merge.
const elseExitsSource = `public class ElseExits {
  int m; int size = 5;
  int g1(int a, int b) { if (a > 0) { m += a; } else if (b > 0) { m += b; } else { return -1; } m += 100; return m; }
  int g3(int a, int b) { if (a > 0) { m += a; } else if (b > 0) { m += b; } else { throw new IllegalStateException(); } m += 100; return m; }
  void g4() { while (size > 1) { int n = size - 2; if (n > 0) { m += n; } else if (n == 0) { m += 7; } else { return; } size = size - 1; } }
  void g5() { while (size > 1) { int n = size - 2; if (n > 0) { m += n; } else if (n == 0) { m += 7; } else { break; } size = size - 1; } }
  void g6() { while (size > 1) { int n = size - 2; if (n > 0) { m += n; } else if (n == 0) { m += 7; } else { size--; continue; } size = size - 1; } }
  static int nested(int[][] c) { int n = 0; outer: for (int[] p : c) { for (int r : p) { if (r == 7) break outer; if (r == 5) continue outer; n += r; } n += 1000; } return n; }
  static boolean armsAsInts(boolean inarc, int a, int b) { boolean inside = a * b >= 0; return inarc ? !inside : inside; }
  public static void main(String[] z) {
    ElseExits t = new ElseExits();
    System.out.print(t.g1(1, 0) + " " + t.g1(0, 1) + " " + t.g1(0, 0) + " " + t.g3(0, 1));
    t.g4(); System.out.print(" " + t.m + t.size); t = new ElseExits(); t.g5(); System.out.print(" " + t.m + t.size); t = new ElseExits(); t.g6(); System.out.print(" " + t.m + t.size);
    System.out.println(" " + nested(new int[][]{{1, 2}, {5, 9}, {3, 7}, {4}}) + " " + armsAsInts(true, 1, 2));
  }
}
`

func TestDecompileEndsAnIfWhoseLastElseLeaves(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "ElseExits", elseExitsSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"return -1;\n}\n}\nthis.m = this.m + 100;",
		"break;\n}\n}\nthis.size = this.size - 1;",
		"break label1;", "continue label1;", "var1 += 1000;",
		// The one method that still bails, and why: the arms of the returned
		// conditional were written as the ints javac materialized.
		"/* cappu: a conditional with number arms where a boolean belongs",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if count := strings.Count(source, "/* cappu:"); count != 1 {
		t.Errorf("expected one bail, got %d:\n%s", count, source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "ElseExits", source)
	expected := runJava(t, dir, "ElseExits")
	if expected != "101 202 -1 303 3161 131 131 1006 false\n" {
		t.Fatalf("unexpected reference output %q", expected)
	}
	// armsAsInts bails, so the driver is run up to the line before it.
	source = strings.Replace(source, `+ " " + armsAsInts(true, 1, 2)`, "", 1)
	compileWithJavac(t, again, "ElseExits", source)
	actual := runJava(t, again, "ElseExits")
	if actual != strings.TrimSuffix(expected, " false\n")+"\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// javac compiles a `switch` over an enum from another compilation unit into a
// lookup in a `$SwitchMap$` array it keeps in a class of its own beside this
// one; that class's initializer says which constant each key stands for, so
// with the sibling classes to hand the `case CONSTANT:` form comes back.
const paintingSource = `public class Painting {
  static int n(Colour c) { switch (c) { case RED: return 1; case GREEN: return 2; default: return 0; } }
  static String s(Colour c) { switch (c) { case RED: return "a"; case GREEN: case BLUE: return "b"; } return "-"; }
  static int fall(Colour c) { int r = 0; switch (c) { case BLUE: r += 4; case RED: r += 1; break; case GREEN: r += 2; } return r; }
  public static void main(String[] z) {
    System.out.println(n(Colour.RED) + n(Colour.BLUE) + " " + s(Colour.GREEN) + s(Colour.RED) + " " + fall(Colour.BLUE) + fall(Colour.RED) + fall(Colour.GREEN));
  }
}
`

// siblingsIn reads the classes javac wrote into one directory.
func siblingsIn(dir string) Siblings {
	return func(binaryName string) ([]byte, bool) {
		if slash := strings.LastIndex(binaryName, "/"); slash >= 0 {
			binaryName = binaryName[slash+1:]
		}
		b, err := os.ReadFile(filepath.Join(dir, binaryName+".class"))
		return b, err == nil
	}
}

func TestDecompileReadsAnEnumSwitchFromItsMapClass(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	compileWithJavac(t, dir, "Colour", enumSource)
	classFile := compileWithJavacOn(t, dir, "Painting", paintingSource, dir)
	siblings := func(binaryName string) ([]byte, bool) {
		if slash := strings.LastIndex(binaryName, "/"); slash >= 0 {
			binaryName = binaryName[slash+1:]
		}
		b, err := os.ReadFile(filepath.Join(dir, binaryName+".class"))
		return b, err == nil
	}
	source, err := DecompileWith(readFile(t, classFile), siblings)
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{"case RED:", "case GREEN:", "case BLUE:", "switch (arg0) {"} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	// Without the map class there is no way to name the keys, and it says so.
	blind, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Count(blind, "cappu: an enum switch") != 3 {
		t.Errorf("expected three enum-switch bails without the siblings:\n%s", blind)
	}
	again := filepath.Join(dir, "again")
	compileWithJavacOn(t, again, "Painting", source, dir)
	expected := runJava(t, dir, "Painting")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "Painting")
	if actual != expected || actual != "1 ba 512\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// `new Iface() { .. }` is a class of its own to javac, named for the method it
// sits in; with that class beside this one the body comes back where source
// wrote it. A captured value arrives in a synthetic field whose name source
// never wrote, so those still say so.
const anonymousSource = `interface Greeter { String greet(String who); }
class Base { final String tag; Base(String tag) { this.tag = tag; } String show() { return tag; } }
public class Anon {
  int field = 7;
  static Greeter plain() { return new Greeter() { public String greet(String who) { return "hi " + who; } }; }
  static Runnable runner() { return new Runnable() { int n; public void run() { n++; System.out.print("run" + n); } }; }
  static Object obj() { return new Object() { public String toString() { return "anon"; } }; }
  static Greeter captures(String prefix) { return new Greeter() { public String greet(String who) { return prefix + who; } }; }
  static Runnable held(long big) { return new Runnable() { public void run() { System.out.print("w" + big); } }; }
  Runnable outer() { return new Runnable() { public void run() { System.out.print("f" + field); } }; }
  static Base sub(String t, int n) { return new Base(t) { String show() { return super.show() + n; } }; }
  // A generic supertype is written with its type arguments, which are in the
  // anonymous class's signature - without them its method overrides nothing.
  static java.util.function.Function<String, Integer> len() { return new java.util.function.Function<String, Integer>() { public Integer apply(String s) { return s.length(); } }; }
  // A field initializer and an instance block both live in the constructor
  // javac wrote; Java writes them back as one instance initializer.
  static Runnable fielded(String s) { return new Runnable() { int n = 3; String cache = s + "!"; public void run() { n++; System.out.print(cache + n); } }; }
  // A field initialized to this is a store of a load, like a capture store, and
  // dropping it would silently change what the body does.
  static Runnable holdsThis() { return new Runnable() { Object self = this; public void run() { System.out.print(self == this ? "same" : "other"); } }; }
  public static void main(String[] z) {
    Runnable r = runner();
    r.run();
    r.run();
    new Anon().outer().run();
    held(9L).run();
    System.out.print(sub("s", 4).show());
    System.out.print(len().apply("abc"));
    fielded("f").run();
    holdsThis().run();
    System.out.println(" " + plain().greet("you") + " " + obj());
  }
}
`

func TestDecompileWritesAnAnonymousClassWhereItWasWritten(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Anon", anonymousSource)
	siblings := func(binaryName string) ([]byte, bool) {
		if slash := strings.LastIndex(binaryName, "/"); slash >= 0 {
			binaryName = binaryName[slash+1:]
		}
		b, err := os.ReadFile(filepath.Join(dir, binaryName+".class"))
		return b, err == nil
	}
	source, err := DecompileWith(readFile(t, classFile), siblings)
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"return new Greeter() {\n\npublic String greet(String arg0) {",
		"return new Runnable() {\nint n;", "new Object() {",
		// A captured value is the variable the `new` was handed, and the
		// enclosing instance is `Outer.this`; what is left over belongs to the
		// superclass constructor.
		"System.out.print(\"w\" + arg0);", "System.out.print(\"f\" + Anon.this.field);",
		"return new Base(arg0) {", "return super.show() + arg1;",
		"new Function<String, Integer>() {",
		"int n;", "{\nthis.n = 3;\nthis.cache = arg0 + \"!\";\n}",
		"{\nthis.self = this;\n}",
		// The capture keeps the name the `new` was handed; the body's own
		// parameter, which this phase named, takes another.
		"public String greet(String arg0_2) {\nreturn arg0 + arg0_2;",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	// Without the classes beside it there is no body to write.
	blind, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Count(blind, "cappu: an anonymous class") != 10 {
		t.Errorf("expected ten bails without the siblings:\n%s", blind)
	}
	again := filepath.Join(dir, "again")
	compileWithJavacOn(t, again, "Anon", strings.ReplaceAll(source, "static Greeter captures", "static Greeter unused"), dir)
	expected := runJava(t, dir, "Anon")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "Anon")
	if actual != expected || actual != "run1run2f7w9s43f!4same hi you anon\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// An enum's constants are built in its `<clinit>`: one `new` per constant,
// with the name and the ordinal javac adds in front of what source wrote, and
// a store into the constant's field. Source writes them as the constant list,
// so that is where the arguments go back - and the array javac keeps them in
// is its own.
const enumArgumentsSource = `public enum Shade {
  RED(1, "r"), GREEN(2, "g"), BLUE(3, "b");
  private final int code;
  private final String tag;
  Shade(int code, String tag) { this.code = code; this.tag = tag; }
  public String show() { return code + tag; }
  public static void main(String[] z) {
    for (Shade s : values()) System.out.print(s.show());
    System.out.println(" " + valueOf("RED").show());
  }
}
`

func TestDecompileWritesAnEnumConstantsArguments(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Shade", enumArgumentsSource)
	source, err := DecompileWith(readFile(t, classFile), siblingsIn(dir))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{`RED(1, "r")`, `GREEN(2, "g")`, `BLUE(3, "b")`} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	// The array javac keeps the constants in is not source's, and neither is
	// the static initializer left holding nothing else.
	if strings.Contains(source, "$VALUES") || strings.Contains(source, "static {") {
		t.Errorf("expected no generated static initializer:\n%s", source)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Shade", source)
	expected := runJava(t, dir, "Shade")
	actual := runJava(t, again, "Shade")
	if actual != expected || actual != "1r2g3b 1r\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
	// An enum constructor is handed the constant's name and ordinal in front of
	// what source wrote, and neither is declared here: a `this(..)` chain that
	// passed them on would name variables this file does not have.
	chained := `public enum Chained {
  A(1, "a"), B(2);
  final int n; final String tag;
  Chained(int n, String tag) { this.n = n; this.tag = tag; }
  Chained(int n) { this(n, "?"); }
  public String show() { return n + tag; }
  public static void main(String[] z) {
    for (Chained c : values()) System.out.print(c.show());
    System.out.println();
  }
}
`
	chainDir := t.TempDir()
	chainClass := compileWithJavac(t, chainDir, "Chained", chained)
	chainSource, err := DecompileWith(readFile(t, chainClass), siblingsIn(chainDir))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(chainSource, `this(arg2, "?");`) {
		t.Errorf("expected the chain to pass only source's arguments:\n%s", chainSource)
	}
	chainAgain := filepath.Join(chainDir, "again")
	compileWithJavac(t, chainAgain, "Chained", chainSource)
	if actual, expected := runJava(t, chainAgain, "Chained"), runJava(t, chainDir, "Chained"); actual != expected {
		t.Errorf("the decompiled enum runs differently: %q vs %q", actual, expected)
	}

	// A constant with a body of its own is built as a subclass javac wrote;
	// source writes that body after the arguments.
	withBody := strings.Replace(enumArgumentsSource, `BLUE(3, "b");`,
		`BLUE(3, "b") { public String show() { return "blue"; } };`, 1)
	bodyDir := t.TempDir()
	bodyClass := compileWithJavac(t, bodyDir, "Shade", withBody)
	bodySource, err := DecompileWith(readFile(t, bodyClass), siblingsIn(bodyDir))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(bodySource, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", bodySource)
	}
	if !strings.Contains(bodySource, `BLUE(3, "b") {`) || !strings.Contains(bodySource, `return "blue";`) {
		t.Errorf("expected the constant's body after its arguments:\n%s", bodySource)
	}
	bodyAgain := filepath.Join(bodyDir, "again")
	compileWithJavac(t, bodyAgain, "Shade", bodySource)
	if actual, expected := runJava(t, bodyAgain, "Shade"), "1r2gblue 1r\n"; actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
	// Without the siblings the subclass cannot be read, and the constant list
	// is not something to guess at.
	blind, err := Decompile(readFile(t, bodyClass))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(blind, "cappu: an anonymous class") {
		t.Errorf("expected the bail without the siblings:\n%s", blind)
	}
}

// javac compiles an `assert` into a test of a flag field it generates, so the
// statement has to come back as an assert - what is left otherwise does not
// even name a field this file declares.
const assertSource = `public class Asserts {
  static int positive(int v) { assert v > 0; return v; }
  static int message(int v) { assert v > 0 : "v was " + v; return v; }
  static String two(String s, int n) { assert s != null && n > 0 : s; assert !s.isEmpty(); return s + n; }
  static int following(int v) { assert v != 3; if (v > 1) { return v; } else { return -v; } }
  // More than two terms nest to the left, so the flag javac tests is the
  // leftmost leaf of the conjunction, not its left operand.
  static int three(String s, int n) { assert s != null || n > 0; return n; }
  static void never() { assert false : "unreachable"; }
  public static void main(String[] z) {
    System.out.print(positive(2));
    System.out.print(message(3));
    System.out.print(two("a", 1));
    System.out.print(following(5));
    System.out.print(three("a", 1));
    try { never(); } catch (AssertionError e) { System.out.print(e.getMessage()); }
  }
}
`

func TestDecompileWritesTheAssertSourceWrote(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Asserts", assertSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "$assertionsDisabled") {
		t.Errorf("the generated flag is not source's:\n%s", source)
	}
	for _, want := range []string{
		"assert arg0 > 0;",
		`assert arg0 > 0 : "v was " + arg0;`,
		"assert arg0 != null && arg1 > 0 : arg0;",
		"assert !arg0.isEmpty();",
		"assert arg0 != 3;",
		"assert arg0 != null || arg1 > 0;",
		`assert false : "unreachable";`,
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	// A field source wrote under javac's name is source's: reading it is not an
	// assert, and rewriting it into one changes what the body does.
	userFlag := `class OwnFlag { static boolean $assertionsDisabled = false; }
public class UserFlag {
  static int h(int x) { if (!OwnFlag.$assertionsDisabled && x < 0) throw new AssertionError("real"); return x; }
}
`
	flagDir := t.TempDir()
	flagClass := compileWithJavac(t, flagDir, "UserFlag", userFlag)
	flagSource, err := Decompile(readFile(t, flagClass))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(flagSource, "assert ") || strings.Contains(flagSource, "/* cappu:") {
		t.Errorf("a field of source's own is not javac's flag:\n%s", flagSource)
	}
	if !strings.Contains(flagSource, "OwnFlag.$assertionsDisabled") {
		t.Errorf("expected the field read to survive:\n%s", flagSource)
	}

	// An assert whose condition has a side effect: the assignment is a term of
	// javac's condition after the flag, and runs only where the assert does.
	sideEffect := `public class SideAssert {
  static int n = 3;
  static void step() { assert --n == 0 : "n=" + n; }
  public static void main(String[] z) {
    try { step(); } catch (AssertionError e) { System.out.print(e.getMessage() + " "); }
    System.out.println(n);
  }
}
`
	effectDir := t.TempDir()
	effectClass := compileWithJavac(t, effectDir, "SideAssert", sideEffect)
	effectSource, err := Decompile(readFile(t, effectClass))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(effectSource, `assert (n = n - 1) == 0 : "n=" + n;`) {
		t.Errorf("expected the assert:\n%s", effectSource)
	}
	if strings.Contains(effectSource, "$assertionsDisabled") || strings.Contains(effectSource, "/* cappu:") {
		t.Errorf("expected the assert and nothing of javac's:\n%s", effectSource)
	}
	effectAgain := filepath.Join(effectDir, "again")
	compileWithJavac(t, effectAgain, "SideAssert", effectSource)
	for _, flags := range [][]string{{"-ea"}, nil} {
		if actual, expected := runJavaWith(t, effectAgain, "SideAssert", flags...), runJavaWith(t, effectDir, "SideAssert", flags...); actual != expected {
			t.Errorf("the decompiled assert runs differently with %v: %q vs %q", flags, actual, expected)
		}
	}

	// The assert runs: javac's flag is off unless -ea is given, so the class
	// has to behave the same with assertions enabled.
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Asserts", source)
	expected := runJavaWith(t, dir, "Asserts", "-ea")
	if actual := runJavaWith(t, again, "Asserts", "-ea"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A serializable lambda goes through `altMetafactory`, whose flags say only
// what the interface asked for; an intersection cast names the marker in
// source, and the marker on its own is not a functional interface.
const serializableLambdaSource = `import java.io.Serializable;
import java.util.Comparator;
public class SerLambda {
  static Comparator<String> byLen() {
    return (Comparator<String> & Serializable) (a, b) -> a.length() - b.length();
  }
  public static void main(String[] z) {
    System.out.print(byLen().compare("ab", "c"));
    System.out.print(byLen() instanceof Serializable);
  }
}
`

func TestDecompileWritesASerializableLambda(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "SerLambda", serializableLambdaSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	if !strings.Contains(source, "Comparator & Serializable) (") {
		t.Errorf("expected the intersection cast:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "SerLambda", source)
	expected := runJava(t, dir, "SerLambda")
	if actual := runJava(t, again, "SerLambda"); actual != expected || expected != "1true" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A supertype whose type arguments name a type variable of the enclosing
// method cannot be written as it was - the variable has no name this phase
// keeps - but with what the variable erases to it still compiles and the body
// still overrides what it came from.
func TestDecompileErasesASupertypeItCannotName(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	source := `import java.util.*;
import java.util.function.*;
public class Erased {
  static <E> Iterator<E> one(E e) {
    return new Iterator<E>() {
      boolean done;
      public boolean hasNext() { return !done; }
      public E next() { if (done) throw new NoSuchElementException(); done = true; return e; }
    };
  }
  static Function<String, Integer> len() {
    return new Function<String, Integer>() { public Integer apply(String s) { return s.length(); } };
  }
  public static void main(String[] z) {
    Iterator<String> i = one("q");
    System.out.print(i.next() + "" + i.hasNext() + len().apply("abcd"));
    System.out.println();
  }
}
`
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Erased", source)
	decompiled, err := DecompileWith(readFile(t, classFile), siblingsIn(dir))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(decompiled, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", decompiled)
	}
	// The type variable is written as what it erases to, the type arguments
	// this phase can name stay.
	if !strings.Contains(decompiled, "new Iterator<Object>() {") {
		t.Errorf("expected the erased supertype:\n%s", decompiled)
	}
	if !strings.Contains(decompiled, "new Function<String, Integer>() {") {
		t.Errorf("expected the named type arguments to stay:\n%s", decompiled)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Erased", decompiled)
	if actual, expected := runJava(t, again, "Erased"), runJava(t, dir, "Erased"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A switch expression whose arm does something before the value is a block
// with a `yield` in source, whatever the switch is over.
func TestDecompileWritesABlockArmOfASwitchExpression(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	source := `public class Yielded {
  static int f(int k) {
    return switch (k) {
      case 1 -> { System.out.print("one"); yield 10; }
      case 2 -> { System.out.print("two"); yield 20; }
      default -> 0;
    };
  }
  public static void main(String[] z) { System.out.println("" + f(1) + f(2) + f(9)); }
}
`
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Yielded", source)
	decompiled, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(decompiled, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", decompiled)
	}
	if !strings.Contains(decompiled, "yield 10;") || !strings.Contains(decompiled, "case 2 -> {") {
		t.Errorf("expected the block arms:\n%s", decompiled)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Yielded", decompiled)
	if actual, expected := runJava(t, again, "Yielded"), runJava(t, dir, "Yielded"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// An anonymous class inside another one is handed what the outer one
// captured, which at that point still reads as the outer's own field. The
// pass that finishes the outer body rewrites it, so the inner class is not a
// refusal.
func TestDecompileWritesACapturePassedOn(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	source := `public class PassedOn {
  static Runnable outer(String a) {
    return new Runnable() {
      public void run() {
        Runnable inner = new Runnable() { public void run() { System.out.print(a + "!"); } };
        inner.run();
        System.out.print(a);
      }
    };
  }
  public static void main(String[] z) { outer("v").run(); System.out.println(); }
}
`
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "PassedOn", source)
	decompiled, err := DecompileWith(readFile(t, classFile), siblingsIn(dir))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(decompiled, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", decompiled)
	}
	// Both levels read the capture by the name the outermost `new` was handed,
	// and no field javac wrote is left in the text.
	if strings.Count(decompiled, "arg0") < 2 || strings.Contains(decompiled, "val$") {
		t.Errorf("expected the capture resolved at both levels:\n%s", decompiled)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "PassedOn", decompiled)
	if actual, expected := runJava(t, again, "PassedOn"), runJava(t, dir, "PassedOn"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A captured value is read in the body by the name the `new` was handed, and
// the names this phase gives a body's own locals are its own invention: where
// the two collide, the local is the one that moves.
func TestDecompileRenamesALocalThatTakesACapturedName(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	source := `interface Go { String go(int n); }
public class Taken {
  static Go make(String p) { return new Go() { public String go(int n) { return p + n; } }; }
  public static void main(String[] z) { System.out.println(make("v").go(2)); }
}
`
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Taken", source)
	decompiled, err := DecompileWith(readFile(t, classFile), siblingsIn(dir))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(decompiled, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", decompiled)
	}
	// The capture keeps the name the `new` was handed; the body's parameter,
	// which this phase named, takes another.
	if !strings.Contains(decompiled, "go(int arg0_2)") || !strings.Contains(decompiled, "return arg0 + arg0_2;") {
		t.Errorf("expected the local to move, not the capture:\n%s", decompiled)
	}
	// `Go` lives beside it, so the round-trip compiles against the original.
	again := filepath.Join(dir, "again")
	compileWithJavacOn(t, again, "Taken", decompiled, dir)
	if actual, expected := runJava(t, again+string(os.PathListSeparator)+dir, "Taken"), runJava(t, dir, "Taken"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A body that asserts gets a synthetic static flag and the `<clinit>` that sets
// it. Neither is a capture nor a static initializer source wrote, and an
// anonymous class carrying them is still an anonymous class.
func TestDecompileWritesAnAnonymousClassThatAsserts(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	source := `public class Asserting {
  static Runnable make(String p) {
    return new Runnable() {
      public void run() {
        assert p.length() > 0 : "e";
        System.out.print(p + "!");
      }
    };
  }
  public static void main(String[] z) { make("v").run(); System.out.println(); }
}
`
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Asserting", source)
	decompiled, err := DecompileWith(readFile(t, classFile), siblingsIn(dir))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(decompiled, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", decompiled)
	}
	for _, want := range []string{`assert arg0.length() > 0 : "e";`, "new Runnable() {"} {
		if !strings.Contains(decompiled, want) {
			t.Errorf("expected %q:\n%s", want, decompiled)
		}
	}
	if strings.Contains(decompiled, "$assertionsDisabled") || strings.Contains(decompiled, "static {") {
		t.Errorf("the flag and its initializer are javac's:\n%s", decompiled)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Asserting", decompiled)
	if actual, expected := runJavaWith(t, again, "Asserting", "-ea"), runJavaWith(t, dir, "Asserting", "-ea"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A pattern-matching switch is a `SwitchBootstraps.typeSwitch` answering with
// the index of the case that matched, then a table over that index. The types
// are the bootstrap's arguments, one per index, and each case binds a variable
// of its own.
const patternSwitchSource = `public class Patterns {
  static void order(Object o) {
    switch (o) {
      case Integer i -> System.out.print("I" + i);
      case Number n -> System.out.print("N" + n);
      default -> System.out.print("?");
    }
  }
  static void nulls(Object o) {
    switch (o) {
      case null -> System.out.print("0");
      case String s -> System.out.print("S" + s.length());
      default -> System.out.print("D");
    }
  }
  static void twice(Object a, Object b) {
    switch (a) { case Integer i -> System.out.print("a"); default -> {} }
    switch (b) { case String s -> System.out.print("b"); default -> {} }
  }
  // A null-and-default label lands both on one block: a pattern switch
  // without the null label throws where this ran the default arm.
  static void nullOrDefault(Object o) {
    switch (o) {
      case String s -> System.out.print("S");
      case null, default -> System.out.print("N");
    }
  }
  // The expression form: each arm leaves the value the switch takes.
  static String kind(Object o) {
    return switch (o) {
      case Integer i -> "i" + i;
      case String s -> "s" + s.length();
      default -> "d";
    };
  }
  static void guarded(Object o) {
    switch (o) {
      case String s when s.length() > 2 -> System.out.print("L");
      case String s -> System.out.print("s");
      default -> System.out.print("x");
    }
  }
  public static void main(String[] z) {
    order(1); order(1.5); order("x");
    nulls(null); nulls("yz"); nulls(3);
    twice(1, "s"); twice("s", 1);
    nullOrDefault("x"); nullOrDefault(null); nullOrDefault(1);
    System.out.print(kind(2) + kind("ab") + kind(1.5));
    System.out.println();
  }
}
`

func TestDecompileWritesAPatternSwitch(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Patterns", patternSwitchSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		// the order the indy answers in is the order source wrote, so the
		// subtype keeps its own arm in front of the supertype's
		"case Integer p",
		"case Number p",
		"case null:",
		// the label a shared null-and-default block keeps
		"case null:\ndefault:",
		// the arms of the expression form, with the binding the label makes
		`case Integer p`,
		// a switch that covers every value has to say so, even where source
		// wrote nothing in the default
		"default:",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	// A guard re-enters the switch at the case after the one that failed, and
	// reading the selector straight loses which case that is.
	if !strings.Contains(source, "cappu: a pattern-matching switch with a guard") {
		t.Errorf("expected the guarded switch to refuse:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Patterns", source)
	expected := runJava(t, dir, "Patterns")
	if actual := runJava(t, again, "Patterns"); actual != expected || expected != "I1N1.5?0S2DabSNNi2s2d\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// With a debug table every read of a variable is looked up by its row, and
// the one a case label binds has a row too, beginning after javac's store:
// without it the arm's first read found no variable at all. The label takes
// the name source gave it.
func TestDecompileWritesAPatternSwitchWithADebugTable(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	source := `public class DebugPatterns {
  static void n(Object p) {
    switch (p) {
      case String s -> { if (s.isEmpty()) return; System.out.print(s); }
      case Integer i -> System.out.print(i + 1);
      default -> System.out.print("d");
    }
  }
  public static void main(String[] z) { n(""); n("x"); n(2); n(1.5); System.out.println(); }
}
`
	dir := t.TempDir()
	classFile := compileWithJavacFlags(t, dir, "DebugPatterns", source, "", true)
	decompiled, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(decompiled, "/* cappu:") ||
		!strings.Contains(decompiled, "case String s") || !strings.Contains(decompiled, "case Integer i") {
		t.Errorf("expected the arms with the names source gave:\n%s", decompiled)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "DebugPatterns", decompiled)
	if actual, expected := runJava(t, again, "DebugPatterns"), runJava(t, dir, "DebugPatterns"); actual != expected || actual != "x3d\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// An exhaustive switch over a sealed type keeps neither javac's arm nor the
// `permits` clause by accident: the clause is what makes the rest exhaustive,
// so this compiles and runs the reconstruction.
func TestDecompileWritesAnExhaustiveSealedSwitch(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	// An exhaustive switch over a sealed type has no default of its own: javac
	// adds one that throws MatchException and lays it out first, where a
	// pattern label after it would be dominated by it. The `permits` clause is
	// what makes the rest exhaustive again.
	source := `sealed interface Pat permits PatA, PatB {}
record PatA() implements Pat {}
record PatB() implements Pat {}
public class Patterned {
  static void which(Pat p) {
    switch (p) {
      case PatA a -> System.out.print("A");
      case PatB b -> System.out.print("B");
    }
  }
  public static void main(String[] z) { which(new PatA()); which(new PatB()); System.out.println(); }
}
`
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Patterned", source)
	decompiled, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, unwanted := range []string{"/* cappu:", "MatchException", "default:"} {
		if strings.Contains(decompiled, unwanted) {
			t.Errorf("did not expect %q:\n%s", unwanted, decompiled)
		}
	}
	sealedFile := filepath.Join(dir, "Pat.class")
	sealedSource, err := Decompile(readFile(t, sealedFile))
	if err != nil {
		t.Fatalf("decompile the sealed type: %v", err)
	}
	if !strings.Contains(sealedSource, "sealed interface Pat permits PatA, PatB {") {
		t.Errorf("expected the permits clause:\n%s", sealedSource)
	}
	// Every class of the hierarchy goes back together: the switch is only
	// exhaustive because the sealed type says what it permits.
	again := filepath.Join(dir, "again")
	if err := os.MkdirAll(again, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Pat", "PatA", "PatB", "Patterned"} {
		one, err := Decompile(readFile(t, filepath.Join(dir, name+".class")))
		if err != nil {
			t.Fatalf("decompile %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(again, name+".java"), []byte(one), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	compileDir(t, again)
	if actual, expected := runJava(t, again, "Patterned"), runJava(t, dir, "Patterned"); actual != expected || expected != "AB\n" {
		t.Errorf("the decompiled hierarchy runs differently: %q vs %q", actual, expected)
	}
}

// `invokeExact` and `invoke` are signature-polymorphic: the JVM links them
// against the descriptor at the call site, and source wrote the cast that
// descriptor encodes. Without it the value does not even typecheck.
const polymorphicSource = `import java.lang.invoke.*;
public class Poly {
  static final MethodHandle LEN;
  static final MethodHandle UP;
  static {
    try {
      LEN = MethodHandles.lookup().findVirtual(String.class, "length", MethodType.methodType(int.class));
      UP = MethodHandles.lookup().findVirtual(String.class, "toUpperCase", MethodType.methodType(String.class));
    } catch (ReflectiveOperationException e) { throw new ExceptionInInitializerError(e); }
  }
  static int len(String s) throws Throwable { return (int) LEN.invokeExact(s); }
  static String up(String s) throws Throwable { return (String) UP.invokeExact(s); }
  static void dropped(String s) throws Throwable { LEN.invoke(s); }
  public static void main(String[] z) throws Throwable {
    System.out.print(len("abcd"));
    System.out.print(up("hi"));
    dropped("x");
  }
}
`

func TestDecompileCastsASignaturePolymorphicCall(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Poly", polymorphicSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"return (int) LEN.invokeExact(arg0);",
		"return (String) UP.invokeExact(arg0);",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	// A call whose value is dropped is a statement, and casting a statement is
	// not Java.
	if strings.Contains(source, "(Object) LEN.invoke(") {
		t.Errorf("a dropped value needs no cast:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Poly", source)
	if actual, expected := runJava(t, again, "Poly"), runJava(t, dir, "Poly"); actual != expected {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// MethodHandle's linkTo methods are signature-polymorphic too (JVMS 2.9.3: of
// MethodHandle, native, variable arity over one Object[]), though only
// java.lang.invoke may call them; without the cast javac takes the call for
// one that returns Object.
func TestDecompileCastsALinkToCall(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	compile := func(dir, source string) string {
		t.Helper()
		at := filepath.Join(dir, "src", "java", "lang", "invoke")
		if err := os.MkdirAll(at, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(at, "Linker.java"), []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "classes")
		args := []string{"--patch-module", "java.base=" + filepath.Join(dir, "src"), "-d", out, filepath.Join(at, "Linker.java")}
		if text, err := exec.Command("javac", args...).CombinedOutput(); err != nil {
			t.Fatalf("javac: %v\n%s\n%s", err, text, source)
		}
		return filepath.Join(out, "java", "lang", "invoke", "Linker.class")
	}
	dir := t.TempDir()
	classFile := compile(filepath.Join(dir, "first"), `package java.lang.invoke;
final class Linker {
  static boolean linked(Object a, MemberName m) throws Throwable {
    return (boolean) MethodHandle.linkToStatic(a, m);
  }
  static long virtual(Object a, int i, MemberName m) throws Throwable {
    return (long) MethodHandle.linkToVirtual(a, i, m);
  }
}
`)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	wantText(t, source, "return (boolean) MethodHandle.linkToStatic(", "return (long) MethodHandle.linkToVirtual(")
	compile(filepath.Join(dir, "again"), source)
}

// A parameter is defined on entry, on every path: reassigned in a branch and
// read after it, the read is as unambiguous as any other, and not "written in
// more than one branch".
const paramsSource = `public class Params {
  static int clamp(int v, int lo) { if (v < lo) v = lo; return v * 2; }
  static String norm(String s) { if (s == null) s = ""; else s = s.trim(); return s + "!"; }
  static long both(long a, boolean c) { if (c) { a += 5; } else { a -= 1; } return a; }
  static int loop(int n) { while (n > 10) n /= 2; return n; }
}
`

func TestDecompileReadsAReassignedParameterAfterABranch(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Params", paramsSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{"arg0 = arg1;", "return arg0 * 2;", "arg0 = \"\";", "arg0 = arg0.trim();", "return arg0 + \"!\";"} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Params", source)
	driver := `public class ParamsDriver {
  public static void main(String[] z) {
    System.out.println(Params.clamp(3, 5) + " " + Params.norm(null) + Params.norm(" x ") + " " + Params.both(10L, true) + " " + Params.loop(100));
  }
}`
	compileWithJavacOn(t, dir, "ParamsDriver", driver, dir)
	expected := runJava(t, dir, "ParamsDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "ParamsDriver")
	if actual != expected || actual != "10 !x! 15 6\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// javac erases a boolean, char, byte or short to an int, so `c = 'a'` in one
// arm and `c = s.charAt(0)` in the other store an int literal and a char into
// one slot. Without a debug table that split the variable in two. A literal
// that fits the typed variable is one of its values, and a variable that has
// only held such literals, and was never read, takes the type of the first
// value that knows its own - whichever arm comes first. That type is a guess:
// `int i = s.charAt(0)` stores the same way. An `iinc`, or an int stored
// without javac's narrowing, says the variable was an int all along, and the
// variable widens back; passed or concatenated as an int, a char is cast, so
// the guess cannot change what runs.
const erasedSource = `public class Erased {
  static boolean flag() { return true; }
  static char ch(boolean x, String s) { char c; if (x) c = 'a'; else c = s.charAt(0); return c; }
  static char ch2(boolean x, String s) { char c; if (x) c = s.charAt(0); else c = 'q'; return c; }
  static boolean bo(boolean x) { boolean b; if (x) b = true; else b = flag(); return b; }
  static byte by(boolean x, byte[] a) { byte b; if (x) b = 5; else b = a[0]; return b; }
  static short sh(boolean x, short[] a) { short s; if (x) s = a[0]; else s = -300; return s; }
  static int inc(String s) { int i = s.charAt(0); i++; return i; }
  static int widened(String s) { int i = s.charAt(0); i = i + 1; return i; }  // two variables read the same
  static int mix(byte[] b) { int i = b[0]; i += 200; return i; }
  static String asInt(boolean x, String s) { int i; if (x) i = 65; else i = s.charAt(0); return String.valueOf(i) + i; }
  static String use(char c) { return "c"; }
  static String use(int i) { return "i"; }
  static String overload(byte[] b, String s) { char c = s.charAt(0); int i = b[0]; return use(c) + use((int) c) + use(i); }
}
`

func TestDecompileMergesAnErasedVariableAcrossBranches(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Erased", erasedSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"char var2;", "var2 = 'a';", "var2 = arg1.charAt(0);", "var2 = 'q';",
		"boolean var1;", "var1 = true;", "var1 = flag();",
		"byte var2;", "var2 = 5;", "short var2;", "var2 = -300;",
		"int var1 = arg0.charAt(0);\nvar1++;", "char var1 = arg0.charAt(0);\nint var1_2 = var1 + 1;", "int var1 = arg0[0];\nvar1 += 200;",
		"return String.valueOf((int) var2) + (int) var2;", "return use(var2) + use((int) var2) + use((int) var3);",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") || strings.Contains(source, "var2_2") {
		t.Errorf("expected one variable per method and no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Erased", source)
	driver := `public class ErasedDriver {
  public static void main(String[] z) {
    System.out.println(Erased.ch(true, "z") + "" + Erased.ch(false, "z") + Erased.ch2(true, "z") + Erased.ch2(false, "z") + " "
      + Erased.bo(true) + Erased.bo(false) + " " + Erased.by(true, new byte[]{9}) + Erased.by(false, new byte[]{9}) + " "
      + Erased.sh(true, new short[]{3}) + Erased.sh(false, new short[]{3}) + " " + Erased.inc("\uffff") + " " + Erased.widened("\uffff")
      + " " + Erased.mix(new byte[]{100}) + " " + Erased.asInt(false, "q") + " " + Erased.overload(new byte[]{1}, "z"));
  }
}`
	compileWithJavacOn(t, dir, "ErasedDriver", driver, dir)
	expected := runJava(t, dir, "ErasedDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "ErasedDriver")
	if actual != expected || actual != "azzq truetrue 59 3-300 65536 65536 300 113113 cii\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// Two arms of one `if` that store differently-typed values into one slot are
// one variable when the types allow: `Object` is every reference type's bound,
// so a variable that holds one and takes another is an Object, and one typed by
// one arm's value becomes an Object once the other arm stores one (if nothing
// read it as the narrower type yet); `null` fits whatever the other arm stored.
// Two stores are one variable when they flow to one read of the slot - which is
// what definite assignment guarantees for a variable read after the arms join,
// and what two arm-local variables in one slot (`Object o` in one `else if`
// arm, `Node c` in the next) never do.
const boundSource = `import java.util.*;
public class Bound {
  static Object first(boolean c, Map<String, Object> m) { Object x; if (c) x = m.get("k"); else x = new ArrayList<String>(); return x; }
  static Object second(boolean c, Map<String, Object> m) { Object x; if (c) x = new StringBuilder("s"); else x = m.get("k"); return x; }
  static int[] arr(boolean c, Object o) { Object x; if (c) x = o; else x = new int[2]; return x instanceof int[] ? (int[]) x : new int[0]; }
  static String arms(boolean c, String a) { String s; if (c) s = a.trim(); else s = null; return s == null ? "-" : s; }
  static String arms2(boolean c, String a) { String s; if (c) s = null; else s = a.trim(); return s == null ? "-" : s; }
  static void use(Object o) { System.out.print(o); }
  static void armLocal(int k, Map<String, Object> m, java.util.List<String> l) { if (k == 1) { Object o = m.get("a"); use(o); } else if (k == 2) { java.util.List<String> c = l; use(c.size()); } }
  static Object joined(int k, Map<String, Object> m) { Object x; if (k == 1) { x = m.get("a"); } else { x = new ArrayList<>(); use(x); } return x; }
}
`

func TestDecompileBoundsAVariableTwoArmsAssign(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Bound", boundSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"Object var2;", "var2 = arg1.get(\"k\");", "var2 = new ArrayList();",
		"var2 = new StringBuilder(\"s\");", "var2 = new int[2];",
		"String var2;", "var2 = arg1.trim();", "var2 = null;",
		// Two arm-local variables keep their slot apart, one joined variable does not.
		"Object var3;", "List var3_2;", "var3 = arg1.get(\"a\");", "var3_2 = arg2;",
		"Object var2;", "var2 = new ArrayList();", "use(var2);",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") || strings.Contains(source, "var2_2") {
		t.Errorf("expected one variable per method and no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Bound", source)
	driver := `public class BoundDriver {
  public static void main(String[] z) {
    java.util.Map<String, Object> m = new java.util.HashMap<>(); m.put("k", 5);
    System.out.println(Bound.first(true, m) + " " + Bound.first(false, m) + " " + Bound.second(true, m) + " " + Bound.second(false, m)
      + " " + Bound.arr(false, null).length + " " + Bound.arms(true, " x ") + Bound.arms(false, "y") + Bound.arms2(true, "x") + Bound.arms2(false, " y "));
    Bound.armLocal(1, m, null); Bound.armLocal(2, m, java.util.List.of("q"));
    System.out.println(" " + Bound.joined(1, m) + Bound.joined(2, m));
  }
}`
	compileWithJavacOn(t, dir, "BoundDriver", driver, dir)
	expected := runJava(t, dir, "BoundDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "BoundDriver")
	if actual != expected || actual != "5 [] s 5 2 x--y\nnull1[] null[]\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// Two arms that store values of different reference types into one variable
// - `new ArrayList<>()` and `new LinkedList<>()` - declared a bound this has no
// class hierarchy to compute. The variable's type stays open, an Object, until
// the first use asks for one: the class a method called on it belongs to (its
// static type, as javac wrote it), the field read from it, the parameter it is
// passed as, or the type it is returned as. One no use asks of is an Object.
// A checkcast on a value says what the value is, not the variable; a variable
// assigned an open one is typed by its own uses, and the two have to agree.
const openSource = `import java.util.*;
public class Open {
  static int size(boolean c) { List<String> l; if (c) l = new ArrayList<>(); else l = new LinkedList<>(); l.add("x"); return l.size(); }
  static Object ret(boolean c) { Collection<String> l; if (c) l = new ArrayList<>(); else l = new HashSet<>(); return l; }
  static int arg(boolean c) { Map<String, Integer> m; if (c) m = new HashMap<>(); else m = new TreeMap<>(); return count(m); }
  static int count(Map<String, Integer> m) { return m.size(); }
  static int field(boolean c) { java.awt.Point p; if (c) p = new java.awt.Point(1, 2); else p = new OpenPoint(); return p.x; }
  static String twoUses(boolean c) { CharSequence s; if (c) s = "abc"; else s = new StringBuilder("de"); return s.length() + "" + s.charAt(0); }
  // An argument takes a supertype too: addAll(Collection) before keep(Set) are two answers, the member call one.
  static int conflict(boolean c) { Set<String> s; if (c) s = Collections.emptySet(); else s = new HashSet<>(); Collections.addAll(s, "a"); return keep(s); }
  static int keep(Set<String> s) { return s.size(); }
  static int exact(boolean c) { Set<String> s; if (c) s = Collections.emptySet(); else s = new HashSet<>(); Collections.addAll(s, "a"); s.add("b"); return keep(s); }
  static Object arm(boolean c, Object o) { Collection<String> l; if (c) l = new ArrayList<>(); else l = new HashSet<>(); return c ? l : o; }
  static CharSequence armTyped(boolean c, CharSequence o) { CharSequence s; if (c) s = "a"; else s = new StringBuilder("b"); return c ? s : o; }
  static CharSequence cast(boolean c, Object o) { CharSequence s; if (c) s = (CharSequence) o; else s = new StringBuilder("x"); return s; }
  static int castLies(boolean c, Object o) { CharSequence s; if (c) s = (String) o; else s = new StringBuilder("x"); return s.length(); }
  static int unresolved(boolean c) { Collection<String> l; if (c) l = new ArrayList<>(); else l = new HashSet<>(); synchronized (l) { return 1; } }
  static Number linked(boolean c, int e) { Number d; if (c) d = Long.valueOf(e); else d = java.math.BigInteger.valueOf(e); Number n = d; if (d instanceof Long) { n = Long.valueOf(((Long) d).longValue() + 1); } return n; }
  static String useN(Object o) { return "O"; }
  static String useN(Number n) { return "N"; }
  static String linkedUses(boolean c, int e) { Number d; if (c) d = Long.valueOf(e); else d = java.math.BigInteger.valueOf(e); Object n = d; d.intValue(); return useN(n); }
  static String linkedOther(boolean c, int e) { Number d; if (c) d = Long.valueOf(e); else d = java.math.BigInteger.valueOf(e); Object n = d; n.hashCode(); return useN(d); }
  static int linkedNarrower(boolean c, int e) { Object d; if (c) d = Long.valueOf(e); else d = java.math.BigInteger.valueOf(e); Number n = (Number) d; d.hashCode(); return n.intValue(); }
  // Held only null, then a cast: the cast's type is tried first, and when a
  // use asks for a supertype instead, the type every value has is the one.
  static Exception merge(Exception a, Exception b) { return a == null ? b : a; }
  static String thrown(boolean c) throws java.io.IOException { java.io.IOException e = null; if (c) e = (java.io.IOException) merge(e, new java.io.IOException("io")); if (e != null) throw e; return "-"; }
  static String nulled(boolean c) { String s = null; if (c) s = "v"; StringBuilder b = new StringBuilder(); b.append((CharSequence) s); return b.append(s).toString(); }  // the upcast is lost: append(String) does the same
  // A variable that held a subclass first and widens later widens what was
  // typed by it: previous = ancestor took the narrower type as it was then.
  // Two variables assigned one another, each with its own use: which type is
  // the wider one is not in the class file, and neither is a refusal away.
  static CharSequence root(String s) { CharSequence ancestor = s; CharSequence previous; do { previous = ancestor; ancestor = ancestor.length() > 2 ? new StringBuilder(ancestor.subSequence(1, ancestor.length())) : null; } while (ancestor != null); return previous; }
  static String keyed(int id, int code, java.util.Hashtable<Object, Object> h) { String ks2 = null; String ks; if (id == 0) { ks = "k" + code; } else { if (code > 1) { ks2 = "k" + (code - 1); } ks = "k" + code; } Object o = null; if (ks2 != null) { o = h.get(ks2); if (o != null) ks = ks2; } if (o == null) o = h.get(ks); return o + ":" + ks; }
}
class OpenPoint extends java.awt.Point { OpenPoint() { super(3, 4); } }
`

func TestDecompileTypesAMergedVariableByItsFirstUse(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Open", openSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"List var1;", "var1 = new ArrayList();", "var1 = new LinkedList();", "var1.add(\"x\");",
		"Object var1;", "return var1;",
		"Map var1;", "return count(var1);",
		"Point var1;", "return var1.x;",
		"CharSequence var1;",
		"Set var1;", "var1.add(\"b\");",
		"Object var2;", "return arg0 ? var2 : arg1;",
		"CharSequence var2;", "var2 = (CharSequence) arg1;",
		"var2 = (String) arg1;", "return var2.length();",
		"cappu: a variable whose uses ask for different types",
		"Object var1;", "synchronized (var1) {",
		"Number var2;", "Number var3 = var2;",
		"Object var3 = var2;", "return useN((Object) var3);", "return useN(var2);",
		"Number var3 = (Number) var2;",
		"IOException var1 = null;", "throw var1;",
		// nulled: `append((CharSequence) s)` and `append(s)` ask for two types
		// no hierarchy here can order; root: two linked variables, the same.
		"cappu: a variable whose uses ask for different types",
		"cappu: a variable assigned one whose type differs",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Count(source, "/* cappu:") != 3 || strings.Contains(source, "var1_2") {
		t.Errorf("expected one variable per method and three bails:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavacOn(t, again, "Open", source, dir)
	driver := `public class OpenDriver {
  public static void main(String[] z) throws Exception {
    System.out.println(Open.size(true) + " " + Open.size(false) + " " + Open.ret(false).getClass().getSimpleName() + " " + Open.arg(true)
      + " " + Open.field(false) + " " + Open.twoUses(true) + Open.twoUses(false) + " " + Open.exact(false)
      + " " + Open.arm(true, "o") + Open.arm(false, "o") + " " + Open.armTyped(true, "z") + Open.armTyped(false, "z") + " " + Open.cast(true, "q") + Open.cast(false, null)
      + " " + Open.linked(true, 4) + Open.linked(false, 4) + " " + Open.castLies(false, "q") + Open.unresolved(true)
      + " " + Open.linkedUses(true, 1) + Open.linkedOther(false, 1) + Open.linkedNarrower(true, 7) + " " + Open.thrown(false)
      + " " + Open.keyed(1, 3, new java.util.Hashtable<>(java.util.Map.of("k2", "v"))));
    try { Open.thrown(true); } catch (java.io.IOException e) { System.out.println(e.getMessage()); }
  }
}`
	compileWithJavacOn(t, dir, "OpenDriver", driver, dir)
	expected := runJava(t, dir, "OpenDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "OpenDriver")
	if actual != expected || actual != "1 1 HashSet 0 3 3a2d 2 []o az qx 54 11 ON7 - v:k2\nio\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// `super.m()` names, in the bytecode, the class that declares `m` - which may
// be further up than the direct superclass (`super.clone()` is `Object`'s) - and
// an interface's default method is `Iface.super.m()`. The JVM allows an
// invokespecial on `this` nothing else, so the reference kind decides.
const superySource = `interface SuperyGreeter { default String greet() { return "hi"; } }
class SuperyBase { public String toString() { return "base"; } }
class SuperyMid extends SuperyBase {}
public class Supery extends SuperyMid implements SuperyGreeter, Cloneable {
  public String greet() { return SuperyGreeter.super.greet() + "!"; }
  public String toString() { return super.toString() + "-s"; }
  public Supery copy() { try { return (Supery) super.clone(); } catch (CloneNotSupportedException e) { throw new AssertionError(e); } }
}
`

func TestDecompileWritesSuperCallsToAnyAncestor(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Supery", superySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{"return SuperyGreeter.super.greet() + \"!\";", "return super.toString() + \"-s\";", "return (Supery) super.clone();"} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavacOn(t, again, "Supery", source, dir)
	driver := `public class SuperyDriver {
  public static void main(String[] z) { Supery s = new Supery(); System.out.println(s.greet() + " " + s + " " + (s.copy() != s)); }
}`
	compileWithJavacOn(t, dir, "SuperyDriver", driver, dir)
	expected := runJava(t, dir, "SuperyDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "SuperyDriver")
	if actual != expected || actual != "hi! base-s true\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A switch whose every case leaves one value where they come back together - or
// throws - is a switch expression, and the code after the merge picks the value
// up. The value's type is the arms' common one, as for a conditional.
const switchExprSource = `public class SwitchExpr {
  static String name(int k) { return switch (k) { case 0 -> "zero"; case 1, 2 -> "small"; default -> throw new IllegalArgumentException("k=" + k); }; }
  static int val(int k) { int v = switch (k) { case 0 -> 10; case 1 -> 20; default -> k * 2; }; return v + 1; }
  static Object mixed(int k) { return switch (k) { case 0 -> "s"; case 1 -> Integer.valueOf(7); default -> null; }; }
  static long wide(int k) { return switch (k) { case 0 -> 1; default -> 5L; }; }
  static int stmt(int k) { int r = 0; switch (k) { case 0: r = 1; break; case 1: r = 2; default: r += 10; } return r; }
  static boolean t(int k) { return true; }
  static boolean mix(int k, boolean f) { return switch (k) { case 5 -> false; case 4 -> true; case 6 -> f; default -> t(k); }; }
  static int len(int k) { return (switch (k) { case 0 -> "a"; default -> "bb"; }).length(); }
  static int neg(int k) { return -switch (k) { case 0 -> 1; default -> 2; } + 5; }
  // A value already on the stack under the selector: the receiver of a field
  // store, an argument in front of it, an operand to its left.
  String f;
  static SwitchExpr store(int k) { SwitchExpr s = new SwitchExpr(); s.f = switch (k) { case 0 -> "x"; default -> throw new IllegalStateException(); }; return s; }
  static String arg(int k) { return String.valueOf(k).concat(switch (k) { case 0 -> "a"; default -> "b"; }); }
  // Inside an if, with an arm that throws, the end of the statement is the
  // if's - the value still lands where the other arms meet.
  static SwitchExpr nested(int k, boolean b) { SwitchExpr s = new SwitchExpr(); if (b) s.f = switch (k) { case 0 -> "x"; case 1 -> "y"; default -> throw new IllegalStateException(); }; else s.f = "n"; return s; }
  // A switch expression as the value of an arm: of another one, over an int
  // and over a String, and of a conditional.
  static String nest(int a, int b) { return switch (a) { case 1 -> switch (b) { case 1 -> "11"; default -> throw new IllegalStateException(); }; case 2 -> "2"; default -> "d"; }; }
  static String nestS(String a, int b) { return switch (b) { case 1 -> switch (a) { case "x" -> "1x"; default -> "1?"; }; default -> "d"; }; }
  static String cond(boolean c, int k) { return c ? switch (k) { case 0 -> "z"; default -> "nz"; } : "f"; }
  static int sum(int k) { return k * 3 + switch (k) { case 1 -> { System.out.print("one "); yield k + 1; } default -> 0; }; }
}
`

func TestDecompileWritesASwitchExpression(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "SwitchExpr", switchExprSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"return switch (arg0) { case 0 -> \"zero\"; case 1, 2 -> \"small\"; default -> throw new IllegalArgumentException(\"k=\" + arg0); };",
		"int var1 = switch (arg0) { case 0 -> 10; case 1 -> 20; default -> arg0 * 2; };",
		"return switch (arg0) { case 0 -> \"s\"; case 1 -> Integer.valueOf(7); default -> null; };",
		"return switch (arg0) { case 0 -> 1L; default -> 5L; };",
		// The statement form stays one: its cases fall through and store.
		"case 1:", "var1 += 10;",
		// A boolean arm makes the others' 1/0 true/false.
		"return switch (arg0) { case 5 -> false; case 4 -> true; case 6 -> arg1; default -> t(arg0); };",
		// It binds like a cast: parenthesized under a member access, bare as an operand.
		"return (switch (arg0) { case 0 -> \"a\"; default -> \"bb\"; }).length();",
		"return -(switch (arg0) { case 0 -> 1; default -> 2; }) + 5;",
		"var1.f = switch (arg0) { case 0 -> \"x\"; default -> throw new IllegalStateException(); };",
		".concat(switch (arg0) { case 0 -> \"a\"; default -> \"b\"; });",
		"var2.f = switch (arg0) { case 0 -> \"x\"; case 1 -> \"y\"; default -> throw new IllegalStateException(); };",
		"return switch (arg0) { case 1 -> switch (arg1) { case 1 -> \"11\"; default -> throw new IllegalStateException(); }; case 2 -> \"2\"; default -> \"d\"; };",
		"return switch (arg1) { case 1 -> switch (arg0) { case \"x\" -> \"1x\"; default -> \"1?\"; }; default -> \"d\"; };",
		"return arg0 ? switch (arg1) { case 0 -> \"z\"; default -> \"nz\"; } : \"f\";",
		"return arg0 * 3 + switch (arg0) { case 1 -> { System.out.print(\"one \"); yield arg0 + 1; } default -> 0; };",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "SwitchExpr", source)
	driver := `public class SwitchExprDriver {
  public static void main(String[] z) {
    System.out.println(SwitchExpr.name(0) + SwitchExpr.name(2) + " " + SwitchExpr.val(1) + SwitchExpr.val(9) + " " + SwitchExpr.mixed(1) + SwitchExpr.mixed(5) + " " + SwitchExpr.wide(0) + SwitchExpr.wide(2) + " " + SwitchExpr.stmt(1) + SwitchExpr.stmt(0) + " " + SwitchExpr.mix(5, true) + SwitchExpr.mix(6, true) + " " + SwitchExpr.len(1) + SwitchExpr.neg(1) + " " + SwitchExpr.store(0).f + SwitchExpr.arg(0) + SwitchExpr.arg(4) + SwitchExpr.sum(1) + SwitchExpr.sum(2) + SwitchExpr.nested(1, true).f + SwitchExpr.nested(5, false).f + " " + SwitchExpr.nest(1, 1) + SwitchExpr.nest(2, 0) + SwitchExpr.nestS("x", 1) + SwitchExpr.nestS("y", 1) + SwitchExpr.nestS("x", 3) + SwitchExpr.cond(true, 0) + SwitchExpr.cond(true, 4) + SwitchExpr.cond(false, 0));
    try { SwitchExpr.name(7); } catch (IllegalArgumentException e) { System.out.println(e.getMessage()); }
  }
}`
	compileWithJavacOn(t, dir, "SwitchExprDriver", driver, dir)
	expected := runJava(t, dir, "SwitchExprDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "SwitchExprDriver")
	if actual != expected || actual != "one zerosmall 2119 7null 15 121 falsetrue 23 x0a4b56yn 1121x1?dznzf\nk=7\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// An anonymous class whose supertype names a type variable of the method
// around it is written with what that variable erases to: the method's own
// types are written erased, and the body's methods take exactly the erasure -
// a bound that is a class, a bound that is another variable, or Object.
const typeVariableAnonSource = `import java.util.*;
import java.util.function.*;
public class TypeVarAnon<C extends CharSequence> {
  static <T> Function<T, String> show() { return new Function<T, String>() { public String apply(T t) { return "<" + t + ">"; } }; }
  static <M extends Number, N extends M> Function<N, Integer> num() { return new Function<N, Integer>() { public Integer apply(N n) { return n.intValue() + 1; } }; }
  static <T> List<T> wrap(T t) { return new AbstractList<T>() { public T get(int i) { return t; } public int size() { return 2; } }; }
  Function<C, Integer> len() { return new Function<C, Integer>() { public Integer apply(C c) { return c.length(); } }; }
  public static void main(String[] z) { System.out.println(TypeVarAnon.<Integer>show().apply(3) + TypeVarAnon.<Number, Double>num().apply(2.5) + wrap("x") + new TypeVarAnon<String>().len().apply("abcd")); }
}
`

func TestDecompileErasesATypeVariableOfAnAnonymousSupertype(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "TypeVarAnon", typeVariableAnonSource)
	siblings := func(binaryName string) ([]byte, bool) {
		b, err := os.ReadFile(filepath.Join(dir, binaryName+".class"))
		return b, err == nil
	}
	decompiled, err := DecompileWith(readFile(t, classFile), siblings)
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"new Function<Object, String>() {",
		"new Function<Number, Integer>() {",
		"new AbstractList<Object>() {",
		"new Function<CharSequence, Integer>() {",
	} {
		if !strings.Contains(decompiled, want) {
			t.Errorf("expected %q:\n%s", want, decompiled)
		}
	}
	if strings.Contains(decompiled, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", decompiled)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "TypeVarAnon", decompiled)
	if actual, expected := runJava(t, again, "TypeVarAnon"), runJava(t, dir, "TypeVarAnon"); actual != expected || actual != "<3>3[x, x]4\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// An anonymous class with a field initializer keeps an instance block, and
// javac's store of the enclosing instance is no statement of it: its reads
// become the outer class's own this, which source can never assign.
func TestDecompileDropsTheEnclosingStoreFromAnInitializer(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	source := `public class Outerly {
  int k = 3;
  Runnable f() { return new Runnable() { private boolean done = false; public void run() { done = !done; System.out.println(k + " " + done); } }; }
  public static void main(String[] z) { new Outerly().f().run(); }
}
`
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Outerly", source)
	siblings := func(binaryName string) ([]byte, bool) {
		b, err := os.ReadFile(filepath.Join(dir, binaryName+".class"))
		return b, err == nil
	}
	decompiled, err := DecompileWith(readFile(t, classFile), siblings)
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(decompiled, "Outerly.this = ") || !strings.Contains(decompiled, "this.done = false;") {
		t.Errorf("expected the initializer without the enclosing store:\n%s", decompiled)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Outerly", decompiled)
	if actual, expected := runJava(t, again, "Outerly"), runJava(t, dir, "Outerly"); actual != expected || actual != "3 true\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A local declared inside a loop or a branch and captured by a lambda is
// declared there again, at its one store: hoisted to the top of the body, a
// variable written once per turn is written in every turn, and a lambda cannot
// capture it. One read outside that block keeps it where it was.
const capturedSource = `import java.util.*;
import java.util.function.*;
public class Captured {
  static List<IntSupplier> loop(int n) { List<IntSupplier> r = new ArrayList<>(); for (int i = 0; i < n; i++) { int x = i * 2; r.add(() -> x); } return r; }
  static Supplier<String> branch(boolean b) { if (b) { String s = "a" + b; return () -> s; } return null; }
  static int after(String v) { final int x; try { x = Integer.parseInt(v); } catch (NumberFormatException e) { throw new IllegalStateException(e); } IntSupplier f = () -> x; return f.getAsInt() + x; }
}
`

func TestDecompileDeclaresACapturedLocalAtItsStore(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Captured", capturedSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{"int var3 = var2 * 2;", "String var1 = \"a\" + arg0;"} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	// after reads x past the try, so its declaration cannot move into it,
	// and hoisted it is no variable a lambda can capture.
	if strings.Contains(source, "int var1 = Integer.parseInt(arg0);") ||
		!strings.Contains(source, "cappu: a captured variable that is not final") {
		t.Errorf("expected the declaration of after's local to stay put:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Captured", source)
	driver := `public class CapturedDriver {
  public static void main(String[] z) {
    StringBuilder out = new StringBuilder();
    for (java.util.function.IntSupplier f : Captured.loop(3)) out.append(f.getAsInt());
    out.append(" ").append(Captured.branch(true).get()).append(Captured.branch(false));
    System.out.println(out);
  }
}`
	compileWithJavacOn(t, dir, "CapturedDriver", driver, dir)
	expected := runJava(t, dir, "CapturedDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "CapturedDriver")
	if actual != expected || actual != "024 atruenull\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// javac lowers a `switch` over a String to two: one over the hash that stores
// the matching label's index, one over that index with the bodies. Written
// back it is the one source wrote, over the String and with its labels -
// two of them sharing a case, two sharing a hash ("Aa" and "BB").
const stringSwitchSource = `public class StringSwitch {
  static int stmt(String s) {
    int r = 0;
    switch (s) { case "one": r = 1; break; case "two": case "deux": r = 2; case "Aa": r += 10; break; case "BB": r = 20; break; default: r = -1; }
    return r;
  }
  static String expr(String s) { return switch (s) { case "a", "b" -> "ab"; case "Aa" -> "Aa"; case "BB" -> "BB"; default -> "?"; }; }
  static void noDefault(String s) { switch (s) { case "x": System.out.print("x"); } }
  String f;
  static StringSwitch store(String s) { StringSwitch t = new StringSwitch(); t.f = switch (s) { case "k" -> "K"; default -> throw new IllegalStateException(s); }; return t; }
}
`

func TestDecompileWritesASwitchOverAString(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "StringSwitch", stringSwitchSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"switch (arg0) {", "case \"two\":", "case \"deux\":", "case \"Aa\":",
		"return switch (arg0) { case \"a\", \"b\" -> \"ab\"; case \"Aa\" -> \"Aa\"; case \"BB\" -> \"BB\"; default -> \"?\"; };",
		"var1.f = switch (arg0) { case \"k\" -> \"K\"; default -> throw new IllegalStateException(arg0); };",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	for _, unwanted := range []string{"/* cappu:", "hashCode()", ".equals("} {
		if strings.Contains(source, unwanted) {
			t.Errorf("expected no %q:\n%s", unwanted, source)
		}
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "StringSwitch", source)
	driver := `public class StringSwitchDriver {
  public static void main(String[] z) {
    for (String s : new String[] {"one", "two", "deux", "Aa", "BB", "zz"}) System.out.print(StringSwitch.stmt(s) + " ");
    for (String s : new String[] {"a", "b", "Aa", "BB", "C#"}) System.out.print(StringSwitch.expr(s) + " ");
    StringSwitch.noDefault("x"); StringSwitch.noDefault("y");
    System.out.print(" " + StringSwitch.store("k").f);
    try { StringSwitch.store("q"); } catch (IllegalStateException e) { System.out.print(" " + e.getMessage()); }
    try { StringSwitch.expr(null); } catch (NullPointerException e) { System.out.print(" npe"); }
    System.out.println();
  }
}`
	compileWithJavacOn(t, dir, "StringSwitchDriver", driver, dir)
	expected := runJava(t, dir, "StringSwitchDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "StringSwitchDriver")
	if actual != expected || actual != "1 12 12 10 20 -1 ab ab Aa BB ? x K q npe\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A loop whose test assigns - `(item = p.item) == null` - and whose body ends
// in `if (c) break;` leaves through a lone goto to where the test leaves to:
// that is the end of the loop, not the start of a way out of its own. A
// labeled continue from inside it restarts the loop around it.
func TestDecompileEndsALoopWhereItsTestLeavesTo(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	source := `public class Assigning {
  static class Node { Object item; Node next, prev; Node(Object i, Node n) { item = i; next = n; } }
  static Object last(Node p) { Object item; while ((item = p.item) == null) { p = p.next; if (p == null) break; } return item; }
  static Object peek(Node head) {
    restart: for (;;) {
      Object item;
      Node first = head, p = first;
      while ((item = p.item) == null) {
        if (p == (p = p.next)) continue restart;
        if (p == null) break;
      }
      if (first.prev != null) continue restart;
      return item;
    }
  }
  public static void main(String[] z) {
    Node n = new Node(null, new Node(null, new Node("x", null)));
    System.out.println(last(n) + " " + last(new Node(null, null)) + " " + peek(n));
  }
}
`
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Assigning", source)
	decompiled, err := DecompileWith(readFile(t, classFile), siblingsIn(dir))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(decompiled, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", decompiled)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Assigning", decompiled)
	if actual, expected := runJava(t, again, "Assigning"), runJava(t, dir, "Assigning"); actual != expected || actual != "x null x\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A `while (true)` whose every way out returns has no end of its own: it is
// left only by leaving the method, from more than one place.
func TestDecompileWritesALoopLeftOnlyByReturns(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	source := `public class Returning {
  Object cache; int gen = 2; int tries;
  Object make(int g) { tries++; return tries < 3 ? null : "v" + g; }
  Object data() {
    while (true) {
      Object d = cache;
      if (d != null && tries > 5) return d;
      Object n = make(gen);
      if (n != null) return n;
    }
  }
  public static void main(String[] z) { Returning r = new Returning(); System.out.println(r.data() + " " + r.tries); }
}
`
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Returning", source)
	decompiled, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(decompiled, "/* cappu:") || !strings.Contains(decompiled, "while (true) {") {
		t.Errorf("expected the endless loop:\n%s", decompiled)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Returning", decompiled)
	if actual, expected := runJava(t, again, "Returning"), runJava(t, dir, "Returning"); actual != expected || actual != "v2 3\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// Three arms of a conditional that are more than one block that pushes: a
// conditional nested in an operand, a field post-increment, and the variable a
// type pattern in the condition binds.
const ternaryArmsSource = `public class TernaryArms {
  byte[] buf = {7, 8, 9}; int pos, len = 3;
  static Object nested(String x, boolean b) { return x == null ? null : new StringBuilder(b ? "A" : "B"); }
  int next() { return pos < len ? buf[pos++] & 0xff : -1; }
  static int bound(Object o) { return o instanceof String s ? s.length() : -1; }
  public static void main(String[] z) {
    TernaryArms t = new TernaryArms();
    System.out.println(nested(null, true) + " " + nested("", false) + " " + t.next() + t.next() + t.next() + t.next() + " " + bound("abc") + bound(4));
  }
}
`

func TestDecompileWritesConditionalArmsOfMoreThanOneBlock(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	for _, debug := range []bool{false, true} {
		dir := t.TempDir()
		classFile := compileWithJavacFlags(t, dir, "TernaryArms", ternaryArmsSource, "", debug)
		source, err := Decompile(readFile(t, classFile))
		if err != nil {
			t.Fatalf("decompile: %v", err)
		}
		for _, want := range []string{
			"? null : new StringBuilder(",
			"this.buf[this.pos++] & 255 : -1;",
			"instanceof String ",
		} {
			if !strings.Contains(source, want) {
				t.Errorf("expected %q:\n%s", want, source)
			}
		}
		if strings.Contains(source, "/* cappu:") {
			t.Errorf("expected no bail:\n%s", source)
		}
		again := filepath.Join(dir, "again")
		compileWithJavac(t, again, "TernaryArms", source)
		if actual, expected := runJava(t, again, "TernaryArms"), runJava(t, dir, "TernaryArms"); actual != expected || actual != "null B 789-1 3-1\n" {
			t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
		}
	}
}

// An arm of a switch expression that declares a local is a block in source,
// and the store goes into it in front of the yield. The block becomes text, so
// only a variable whose type the debug table gives is written there; one this
// phase only guessed could still be retyped, and is refused.
const yieldLocalSource = `public class YieldLocal {
  static String b(Object o) { return switch (o) { case Integer i -> { int j = i + 1; yield "i" + j; } default -> "d"; }; }
  static int c(int k) { return switch (k) { case 1 -> { String s = "ab" + k; int n = s.length(); n++; yield n * 2; } case 2 -> { long w = k; yield (int) (w << 3); } default -> 0; }; }
  // Two arms declaring one name in one slot: two variables, each in its block.
  static int d(int k) { return switch (k) { case 1 -> { int t = k * 2; yield t; } case 2 -> { int t = k * 3; yield t + 1; } default -> 0; }; }
  public static void main(String[] z) { System.out.println(b(4) + b("x") + c(1) + c(2) + c(3) + d(1) + d(2)); }
}
`

func TestDecompileWritesALocalInAnArmOfASwitchExpression(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavacFlags(t, dir, "YieldLocal", yieldLocalSource, "", true)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"case Integer i -> { int j = i.intValue() + 1; yield \"i\" + j; }",
		"case 1 -> { String s = \"ab\" + k; int n = s.length(); n++; yield n * 2; }",
		"case 2 -> { long w = (long) k; yield (int) (w << 3); }",
		// The second is another variable; its name stays taken by the first,
		// so a variable hoisted past the switch cannot be declared over it.
		"case 1 -> { int t = k * 2; yield t; } case 2 -> { int t_2 = k * 3; yield t_2 + 1; }",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "YieldLocal", source)
	if actual, expected := runJava(t, again, "YieldLocal"), runJava(t, dir, "YieldLocal"); actual != expected || actual != "i5d816027\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
	// Without the table the type is a guess, and the arm is refused.
	bare := filepath.Join(dir, "bare")
	guessed, err := Decompile(readFile(t, compileWithJavac(t, bare, "YieldLocal", yieldLocalSource)))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(guessed, "/* cappu:") {
		t.Errorf("expected the guessed arms to be refused:\n%s", guessed)
	}
}

// A `return` inside a loop is a statement, not the loop's end - but where the
// test carries a call the header is not a pure test, so the follow has to come
// from somewhere else. A single unconditional latch says the test is still the
// header, and what it leaves to is the end.
const loopRetSource = `import java.util.*;
public class LoopRet {
  static int log;
  static int size(List<Object> l) { log++; return l.size(); }
  static int idx(List<Object> l, Object x) {
    for (int i = 0; i < size(l); i++) { if (l.get(i) == x) return i; } return -1; }
  static int two(List<Object> l, Object x, Object y) {
    for (int i = 0; i < size(l); i++) {
      if (l.get(i) == x) return i; if (l.get(i) == y) return -i - 1; } return -99; }
  static int doBrk(List<Object> l) {
    int i = 0, s = 0; do { if (size(l) == 0) break; s += i; i++; } while (i < 3); return s; }
  static int forever(List<Object> l) {
    int s = 0, i = 0;
    while (true) { int n = size(l); if (i >= n) break; s += i; i++; } return s; }
}`

// log counts the test, so a loop whose condition moved prints differently.
const loopRetDriverSource = `import java.util.*;
public class LoopRetDriver {
  public static void main(String[] args) {
    List<Object> l = new ArrayList<>(List.of("a", "b", "c"));
    for (Object t : new Object[] { "a", "c", "zz" }) {
      LoopRet.log = 0;
      System.out.println(LoopRet.idx(l, t) + " " + LoopRet.two(l, t, "b")
        + " " + LoopRet.doBrk(l) + " " + LoopRet.forever(l) + " " + LoopRet.log);
    }
  }
}`

func TestDecompileReconstructsALoopAReturnLeavesWhoseTestCarriesACall(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "LoopRet", loopRetSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "LoopRet", source)
	compileWithJavacOn(t, dir, "LoopRetDriver", loopRetDriverSource, dir)
	expected := runJava(t, dir, "LoopRetDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "LoopRetDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

// An inner class assigns the enclosing instance to its synthetic field before
// the `super()`, which source cannot write. `Object`'s constructor does nothing,
// so the assignment stands where it is and the `super()` is dropped as usual.
func TestDecompileReconstructsAConstructorThatAssignsAFieldBeforeSuper(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	compileWithJavac(t, dir, "Ctory", `public class Ctory { int base = 3;
  class In { int k; In(int k) { this.k = k; } int get() { return k + base; } }
}`)
	source, err := Decompile(readFile(t, filepath.Join(dir, "Ctory$In.class")))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("the constructor bailed:\n%s", source)
	}
	for _, want := range []string{"this.this$0 = arg0;", "this.k = arg1;"} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	// The `super()` javac wrote is still implicit.
	if strings.Contains(source, "super(") {
		t.Errorf("the implicit super() came back:\n%s", source)
	}
}

// A local first stored inside a branch is declared at the top of the method -
// but in a constructor that chains, nothing may come before the
// `super(...)`/`this(...)` call, so the declarations follow it instead. Before
// Java 25 the other order does not compile.
func TestDecompileDeclaresAHoistedLocalAfterTheConstructorCall(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	compileWithJavac(t, dir, "HoistBase", `public class HoistBase { int b; HoistBase(int b) { this.b = b; } }`)
	classFile := compileWithJavacOn(t, dir, "Hoisty", `public class Hoisty extends HoistBase {
  int f;
  Hoisty(int a) { super(a); int x; if (a > 0) { x = 1; } else { x = 2; } f = x; }
  Hoisty(int a, int z) { this(a); int y; if (a > 0) { y = 1; } else { y = 2; } f += y + z; }
}`, dir)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a constructor bailed:\n%s", source)
	}
	for _, want := range []string{"super(arg0);\nint var2;", "this(arg0);\nint var3;"} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q in order:\n%s", want, source)
		}
	}
	// The proof is javac accepting it under --release 21.
	compileWithJavacOn(t, filepath.Join(dir, "again"), "Hoisty", source, dir)
	// A variable the call's own arguments assign is the exception: only Java 25
	// can write that, and it has to be written the way that source was.
	got := withHoisted([]string{"int x;", "int y;"}, []string{"super(x = a);", "y = 1;"}, "super(x = a);")
	want := []string{"int x;", "super(x = a);", "int y;", "y = 1;"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("withHoisted = %v, want %v", got, want)
	}
}

// A superclass that is not `Object` runs code the order is observable through,
// so the statements in front of its call still say so.
func TestDecompileSaysWhenAFieldIsAssignedBeforeASuperclassConstructorThatRuns(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	compileWithJavac(t, dir, "Ctors", `public class Ctors { int base = 3;
  static class Base { Base() { System.out.print(""); } }
  class In extends Base { int k; In(int k) { this.k = k; } int get() { return k + base; } }
}`)
	source, err := Decompile(readFile(t, filepath.Join(dir, "Ctors$In.class")))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(source, "cappu: constructor call is not first") {
		t.Errorf("expected the bail:\n%s", source)
	}
}

// A boolean javac erased to `1`/`0` is still a boolean where it is written back,
// so an array index needs the ternary again - `a[b]` is not Java.
func TestDecompileWritesAMaterializedBooleanArrayIndexAsTheTernary(t *testing.T) {
	source, err := Decompile(emitClassBytesNoDebug(t, "BoolIndex",
		`public class BoolIndex { int[][] t; int[] k;`+
			` void f(boolean d) { this.k = this.t[d ? 1 : 0]; } }`))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(source, "this.t[arg0 ? 1 : 0]") {
		t.Errorf("expected the ternary index:\n%s", source)
	}
}

// A `char`, `byte` or `short` post-increment is an `iload`/`iadd`/`i2c`/`istore`,
// not an `iinc`: the store is a statement, so writing it in front of the value
// already on the stack would make that value read the incremented one. The
// load on top of the stack is what `x++` leaves, as for an `iinc` (#75).
func TestDecompileWritesANarrowPostIncrementUsedAsAValue(t *testing.T) {
	source, err := Decompile(emitClassBytesNoDebug(t, "Narrow",
		`public class Narrow { static int f(char c) { return g(c++, c); }`+
			` static int g(int a, int b) { return a - b; } }`))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	wantText(t, source, "return g((int) arg0++, (int) arg0);")
	source = roundTrip(t, "Narrows", `public class Narrows {
  static int g(int a, int b) { return a * 1000 + b; }
  static String cache(short start, int n) {
    Short[] c = new Short[n];
    short value = start;
    for (int i = 0; i < n; i++) c[i] = Short.valueOf(value++);
    return java.util.Arrays.toString(c) + value;
  }
  static int chars(char c) { return g(c++, c) + g(c--, c); }
  static int bytes(byte b) { int r = g(b--, b); r += g(b++, b); return r + b; }
  public static void main(String[] args) {
    System.out.println(cache((short) -2, 4) + " " + chars('a') + " " + bytes((byte) -128));
  }
}
`)
	wantText(t, source, "Short.valueOf(var3++)", "g((int) arg0++, (int) arg0) + g((int) arg0--, (int) arg0)",
		"g((int) arg0--, (int) arg0)", "g((int) arg0++, (int) arg0)")
	wantNoText(t, source, "cappu:")
}

// A `long`, `float` or `double` post-increment used as a value is a load, a
// `dup2` (`dup`), a constant one, an add or a subtract and a store: the copy
// left on the stack is what `x++` leaves (#75).
func TestDecompileWritesAWidePostIncrementUsedAsAValue(t *testing.T) {
	source := roundTrip(t, "Wides", `public class Wides {
  static double g(double a, double b) { return a * 1000 + b; }
  static String cache(long start, int n) {
    Long[] c = new Long[n];
    long value = start;
    for (int i = 0; i < n; i++) c[i] = Long.valueOf(value++);
    return java.util.Arrays.toString(c) + value;
  }
  static double floats(float f) { return g(f++, f) + g(f--, f); }
  static double doubles(double d) { double r = g(d--, d); r += g(d++, d); return r + d; }
  public static void main(String[] args) {
    System.out.println(cache(Long.MAX_VALUE - 1, 3) + " " + floats(1.5f) + " " + doubles(-0.5));
  }
}
`)
	wantText(t, source, "Long.valueOf(var4++)",
		"g((double) arg0++, (double) arg0) + g((double) arg0--, (double) arg0)",
		"g(arg0--, arg0)", "g(arg0++, arg0)")
	wantNoText(t, source, "cappu:")
}

// A pre-increment used as a value is an `iinc` and a load of the variable
// behind it. Where the variable was read before, into a value still on the
// stack, the increment is no statement of its own: that read is written to
// its left and still reads the old value (#75).
func TestDecompileWritesAPreIncrementUsedAsAValue(t *testing.T) {
	source := roundTrip(t, "Pre", `public class Pre {
  static int hash(byte[] val) {
    int h = 0;
    int i = val.length;
    while (i > 0) h += i * val[--i];
    return h;
  }
  static int up(int[] a) {
    int i = 0;
    int s = 0;
    while (i < a.length - 1) s += i * a[++i];
    return s;
  }
  public static void main(String[] args) {
    System.out.println(hash(new byte[] {1, 2, 3, 4}) + " " + up(new int[] {5, 6, 7, 8}));
  }
}
`)
	wantText(t, source, "var1 = var1 + var2 * arg0[--var2];", "var2 = var2 + var1 * arg0[++var1];")
	wantNoText(t, source, "cappu:")
}

// The increment goes into the load after it only where that load reads the
// variable it increments (#96). javac writes no other shape, so the test
// makes one: the load after `iinc 2 -1` is turned into one of h or of k,
// which `--i` in its place would no longer read.
func TestDecompileKeepsAnIncrementOutOfALoadOfAnotherVariable(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir, _ := decompileProgram(t, map[string]string{"Pre.java": `public class Pre {
  static int hash(byte[] val) {
    int h = 0;
    int i = val.length;
    int k = i * 31;
    while (i > 0) h += i * val[--i];
    return h + k;
  }
}
`})
	incrementAndLoad := []byte{0x84, 2, 0xff, 0x1c} // iinc 2 -1, iload_2
	for _, load := range []byte{0x1b, 0x1d} {       // iload_1, iload_3
		b := readClass(t, dir, "Pre")
		at := bytes.Index(b, incrementAndLoad)
		if at < 0 || bytes.Count(b, incrementAndLoad) != 1 {
			t.Fatalf("not one `iinc 2 -1; iload_2` in the class")
		}
		b[at+3] = load
		got, err := DecompileWith(b, siblingsIn(dir))
		if err != nil {
			t.Fatal(err)
		}
		wantText(t, got, "an increment of a variable that is already on the stack")
		wantNoText(t, got, "--var")
	}
}

// A pre-increment used as a value is written by the load right after it; an
// instruction stepped before that load refuses, where it would drop the
// increment (#96). javac writes the two side by side, so the test steps one.
func TestDecompileRefusesAnIncrementItsLoadDoesNotFollow(t *testing.T) {
	d := &bodyDecompiler{classFile: &ClassFile{}, prefixedAt: 8, prefixed: "--var2"}
	err := d.step(Instruction{Mnemonic: "nop", Pc: 9}, 10, nil, nil)
	var reason *notDecompilable
	if !errors.As(err, &reason) || reason.reason != "an increment whose load does not follow it" {
		t.Errorf("step = %v, want the increment refused", err)
	}
}

// An increment is not a value that may be written twice or moved - and it is
// not: an array element or a field assigned while the stack still wants the
// value is written as the assignment it is, in place, and a receiver copied for
// a compound assignment is written once.
const incyBailsSource = `public class IncyBails {
  static int n;
  static int g(int a, int b) { n += a * 100 + b; return a - b; }
  static int nested(int[] a, int i) { a[a[i++]] += 1; return a[0]; }
  static int before(int[] a, int i) { return g(i++ + 1, a[i] = 5); }
  static int field(int i) { return g(i++ + 1, n = i); }
  static int local(int i) { int x = -1; int r = g(i++, x = i); return r + x; }
}`

func TestDecompileKeepsAnIncrementInPlaceBesideAnAssignment(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "IncyBails", incyBailsSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"arg0[arg0[arg1++]] += 1;", "return g(arg1++ + 1, arg0[arg1] = 5);",
		"return g(arg0++ + 1, n = arg0);", "int var2 = g(arg0++, var1 = arg0);",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "IncyBails", source)
	driver := `public class IncyBailsDriver {
  public static void main(String[] z) {
    int[] a = {1, 0, 2};
    System.out.println(IncyBails.nested(a, 0) + " " + a[1] + " " + IncyBails.before(a, 1) + " " + a[2] + " "
      + IncyBails.field(3) + " " + IncyBails.local(4) + " " + IncyBails.n);
  }
}`
	compileWithJavacOn(t, dir, "IncyBailsDriver", driver, dir)
	expected := runJava(t, dir, "IncyBailsDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "IncyBailsDriver")
	if actual != expected || actual != "1 1 -3 5 0 4 813\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// javac pushes the old value and increments behind it, so `i++` is the value on
// top of the stack at the increment. Every shape source can write it in has to
// come back running the same way.
const incySource = `public class Incy {
  static int n;
  static int g(int a, int b) { n += a * 10 + b; return a - b; }
  static int arg(int i) { return g(i++, i); }
  static int index(int[] a, int i) { a[i++] = 7; a[i++] = 8; return i; }
  static String concat(int i) { return "x" + i++ + i; }
  static int self(int i) { i = i++; return i; }
  static int second(int i) { return g(i, i++); }
  static int down(int i) { return g(i--, i); }
  static int twice(int[] a, int i) { return a[i++] + a[i++]; }
}`

const incyDriverSource = `public class IncyDriver {
  public static void main(String[] args) {
    int[] a = new int[6];
    for (int x = 0; x < 4; x++) {
      System.out.println(Incy.arg(x) + " " + Incy.index(a, x) + " " + Incy.concat(x)
        + " " + Incy.self(x) + " " + Incy.second(x) + " " + Incy.down(x)
        + " " + Incy.twice(a, 0) + " " + Incy.n + " " + java.util.Arrays.toString(a));
    }
  }
}`

func TestDecompileWritesTheIncrementTheWaySourceDid(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Incy", incySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	for _, want := range []string{
		"return g(arg0++, arg0);", "return g(arg0, arg0++);", "return g(arg0--, arg0);",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Incy", source)
	compileWithJavacOn(t, dir, "IncyDriver", incyDriverSource, dir)
	expected := runJava(t, dir, "IncyDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "IncyDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

func TestDecompileReconstructsControlFlowFixture(t *testing.T) {
	source := decompileBaseline(t, "ControlFlow")
	// Every shape comes back as the statement it was written as.
	for _, want := range []string{
		"if (arg0 < 0) {",
		"return arg0 >= arg1 && arg0 <= arg2;",
		"while (var2 < arg0) {", // the `for`, whose update is at the bottom
		"while (arg0 > 0) {",
		"} while (var1 < arg0);",
		"System.out.println(sum(5));",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("missing %q in:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("a method still bails:\n%s", source)
	}
}

// The two arms store to the same slot with the same opcode but differently typed
// values - a String and an array, which no open type covers - and the read after
// them wants one variable: the store says so, rather than split it in two and
// leave the read on one arm's.
const ambiguousSlotSource = "class Amb { static Object f(boolean c, String s, int[] a) {" +
	" Object o; if (c) { o = s; } else { o = a; } return o; } }"

func TestDecompileSaysWhenASlotComesFromEitherBranch(t *testing.T) {
	source, err := Decompile(emitClassBytesNoDebug(t, "Amb", ambiguousSlotSource))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(source, "cappu: a variable that holds values of different types") {
		t.Errorf("expected the ambiguity to be reported in:\n%s", source)
	}
}

func TestDecompileReadsOneVariableWhenTheDebugTableScopesItPerBranch(t *testing.T) {
	// javac (and our emitter with -g) writes a LocalVariableTable row per scope
	// range, so one variable can appear once per arm; name and type say it is one.
	source, err := Decompile(emitClassBytes(t, "Amb", ambiguousSlotSource))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{"Object o;", "o = s;", "o = a;", "return o;"} {
		if !strings.Contains(source, want) {
			t.Errorf("missing %q in:\n%s", want, source)
		}
	}
	if strings.Contains(source, "o_2") {
		t.Errorf("the variable was split in two:\n%s", source)
	}
	if diagnostics := diagnosticsOf("Amb", source); len(diagnostics) > 0 {
		t.Errorf("diagnostics: %v\n%s", diagnostics, source)
	}
}

// javac lays branches out its own way - our emitter is not the oracle here, the
// real compiler is: decompiled and recompiled, the bytecode has to come back
// identical, instruction for instruction.
const branchySource = `public class Branchy {
  static int clamp(int v, int lo, int hi) { if (v < lo) return lo; if (v > hi) return hi; return v; }
  static boolean between(int v, int lo, int hi) { return v >= lo && v <= hi; }
  static boolean either(int a, int b) { return a > 0 || b > 0; }
  static int max3(int a, int b, int c) { int m = a > b ? a : b; return m > c ? m : c; }
  static int sign(long v) { return v < 0L ? -1 : (v > 0L ? 1 : 0); }
  static int check(int a, RuntimeException e) { if (a < 0) throw e; return a; }
  static int both(boolean c) { int x; if (c) { x = 1; } else { x = 2; } return x; }
  static boolean nested(int a, int b, int c) { return (a > 0 && b > 0) || c > 0; }
  static double pick(boolean c, int a, double b) { return c ? a : b; }
  static boolean isNull(Object o) { return o == null; }
  static int index(boolean c, int[] a) { a[c ? 0 : 1] = 7; return a[0]; }
  static boolean staleCondition(int a) { boolean b = true; if (b) { return a > 0; } return b; }
  static int numeric(int a) { int x = a > 0 ? 1 : 0; return x + 1; }
  static int counted(boolean q, int[] xs) { return xs[q ? 2 : 0] + (q ? 1 : 0); }
  static int andOr(int a, int b, int c) { if ((a > 0 && b > 0) || c > 0) { return 11; } else { return 22; } }
  static int orAnd(int a, int b, int c) { if (a > 0 || (b > 0 && c > 0)) { return 11; } else { return 22; } }
  static int andGroup(int a, int b, int c) { if (a > 0 && (b > 0 || c > 0)) { return 11; } else { return 22; } }
}`

func TestDecompileRecompilesJavacBranchesToTheSameBytecode(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Branchy", branchySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "Branchy", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s\n--- from ---\n%s",
			javapText(t, roundTripped), javapText(t, classFile))
	}
}

// Every loop shape javac writes. These reconstruct to source it compiles back to
// the same bytecode from, which is the only oracle that can see an inverted test
// or an arm on the wrong side - our own emitter lays branches out differently.
const loopySource = `public class Loopy {
  static int sum(int n) { int s = 0; for (int i = 0; i < n; i++) { s = s + i; } return s; }
  static int down(int n) { int c = 0; while (n > 0) { c = c + n; n = n - 1; } return c; }
  static int atLeastOnce(int n) { int i = 0; do { i = i + 3; } while (i < n); return i; }
  static int breaks(int[] xs, int stop) { int t = 0; for (int i = 0; i < xs.length; i++) { if (xs[i] == stop) { break; } t = t + xs[i]; } return t; }
  static int forever(int n) { int i = 0; while (true) { i = i + 2; if (i > n) { return i; } } }
  static int both(int a, int b) { int t = 0; while (a > 0 && b > 0) { t = t + 1; a = a - 1; b = b - 2; } return t; }
  static int either(int a, int b) { int t = 0; while (a > 0 || b > 0) { t = t + 1; a = a - 1; b = b - 1; } return t; }
  static int ifInside(int n) { int t = 0; for (int i = 0; i < n; i++) { if (i % 2 == 0) { t = t + i; } else { t = t - i; } } return t; }
  static int untilNull(Object o, int n) { int i = 0; while (o == null && i < n) { i = i + 1; } return i; }
  static long longLoop(long n) { long s = 0L; while (s < n) { s = s + 3L; } return s; }
  static int arms(int a, int b) { int t = a; int i = 0; do { i = i + 1; if (i <= a) { t = t * i; if (a >= b) { continue; } } t = t * t; } while (i < b); return t; }
  static int tail(int a, int b) { int u = b; int i = 0; do { i = i + 1; if (i > a) { u = u * u; } else { u = u - a; } u = u * (u + 1); } while (i < a); return u; }
}`

// Every `try` shape javac writes, and the reconstruction has to recompile to the
// same bytecode: clause order, which arm is the body, and where the statement
// ends are all invisible to a text baseline.
const catchySource = `public class Catchy {
  static int one(int a) { try { return 10 / a; } catch (ArithmeticException e) { return -1; } }
  static int two(int[] xs, int i) { int r = 0; try { r = xs[i]; } catch (ArrayIndexOutOfBoundsException e) { r = -1; } catch (NullPointerException e2) { r = -2; } return r; }
  static int multi(int[] xs, int i) { try { return xs[i] / i; } catch (ArithmeticException | ArrayIndexOutOfBoundsException e) { return e.hashCode(); } }
  static int loopy(int[] xs) { int s = 0; for (int i = 0; i < 10; i++) { try { s = s + xs[i]; } catch (RuntimeException e) { break; } } return s; }
  static int continues(int[] xs) { int s = 0; int i = 0; while (i < xs.length) { try { s = s + 10 / xs[i]; } catch (ArithmeticException e) { i = i + 1; continue; } i = i + 1; } return s; }
  static int nested(int[] xs) { try { try { return xs[0]; } catch (NullPointerException e) { return 1; } } catch (RuntimeException e) { return 2; } }
  static void unused(int a) { try { System.out.println(a); } catch (RuntimeException e) { } }
  static int rethrow(int[] xs) { try { return xs[0]; } catch (RuntimeException e) { throw e; } }
  static int afterCatch(int[] xs) { int r = 0; try { return xs[0]; } catch (RuntimeException e) { r = 5; } return r + 1; }
  static int twice(int[] xs) { int r = 0; try { r = xs[0]; } catch (RuntimeException e) { r = 1; } try { r = r + xs[1]; } catch (RuntimeException e2) { r = 2; } return r; }
  static int inIf(boolean c, int[] xs) { if (c) { try { return xs[0]; } catch (RuntimeException e) { return -1; } } return 0; }
  static int throwsInside(int a) { try { if (a < 0) { throw new IllegalStateException(); } return a; } catch (IllegalStateException e) { return -1; } }
  static int alwaysThrows(int a) { try { throw new IllegalStateException(); } catch (IllegalStateException e) { return a; } }
  static int doWhile(int a) { int d = 0; do { try { check(a); } catch (IllegalStateException e) { return -1; } d = d + 1; } while (d < 3); return d; }
  static int handlerBranch(int a) { try { check(a); return 1; } catch (IllegalStateException e) { return a > 0 ? 5 : 6; } }
  static int slotAfter(int a) { int r = 0; try { r = 100 / a; } catch (ArithmeticException e) { r = -1; } int q = r * 2; return q; }
  static int fallsBack(int n) { int s = 0; for (int i = 0; i < n; i++) { try { check(i); s = s + i; } catch (IllegalStateException e) { s = s + 100; } } return s; }
  static int earlyReturn(int n) { try { if (n == 1) { return 1; } check(n); } catch (IllegalStateException e) { return 8; } return 9; }
  static int breakInTry(int n) { int s = 0; for (int i = 0; i < n; i++) { try { if (i == 2) { break; } s = s + i; } catch (IllegalStateException e) { s = -1; } } return s; }
  static int endExit(boolean c, int n) { try { if (c) { check(n); } else { return 0; } } catch (IllegalStateException e) { return 2; } return 3; }
  static void check(int n) { if (n < 0) { throw new IllegalStateException(); } }
}`

func TestDecompileRecompilesJavacTryCatchToTheSameBytecode(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Catchy", catchySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "Catchy", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s\n--- from ---\n%s",
			javapText(t, roundTripped), javapText(t, classFile))
	}
}

func TestDecompileRecompilesJavacLoopsToTheSameBytecode(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Loopy", loopySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "Loopy", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s\n--- from ---\n%s",
			javapText(t, roundTripped), javapText(t, classFile))
	}
}

// A local first written inside a loop is declared at the top of the method, so
// the recompiled slots do not line up with javac's - the bytecode is not
// identical, but what it computes has to be. These run instead.
const loopyRunSource = `public class LoopyRun {
  static int nested(int n, int m) { int t = 0; for (int i = 0; i < n; i++) { for (int j = 0; j < m; j++) { t = t + i * j; } } return t; }
  static int continues(int[] xs) { int t = 0; int i = 0; while (i < xs.length) { int v = xs[i]; i = i + 1; if (v < 0) { continue; } t = t + v; } return t; }
  static int windows(int n) { int t = 0; int i = 0; while (i < n) { int step = i % 3 + 1; i = i + step; t = t + step * i; } return t; }
  static int triangle(int n) { int t = 0; int i = 0; do { int row = 0; for (int j = 0; j <= i; j++) { row = row + j; } t = t + row; i = i + 1; } while (i < n); return t; }
  static int breakOut(int a, int b) { int u = b; int i = 0; do { i = i + 1; u = a * 4; if (a == u) { break; } for (int j = 0; j < i; j++) { if (a != u) { u = a + b; } } } while (i < a); return u; }
}`

// The caller stays javac's, so only the class under test is swapped for the
// decompiled one - `main` itself is full of calls, which is a later phase.
const loopyDriverSource = `public class LoopyDriver {
  public static void main(String[] args) {
    int[] xs = { 3, -1, 4, -1, 5, 9, -2, 6 };
    for (int n = -1; n < 6; n++) {
      System.out.println(LoopyRun.nested(n, n + 1) + " " + LoopyRun.continues(xs)
        + " " + LoopyRun.windows(n) + " " + LoopyRun.triangle(n)
        + " " + LoopyRun.breakOut(n, n + 2));
    }
  }
}`

func TestDecompileRunsLikeJavacLoops(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "LoopyRun", loopyRunSource)
	compileWithJavacOn(t, dir, "LoopyDriver", loopyDriverSource, dir)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "LoopyRun", source)
	expected := runJava(t, dir, "LoopyDriver")
	// `again` first, so the decompiled class is the one that runs.
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "LoopyDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Error("the driver printed nothing")
	}
}

// runJava reports what the class's `main` printed.
func runJava(t *testing.T, classPath, name string) string {
	t.Helper()
	return runJavaWith(t, classPath, name)
}

// runJavaWith runs the class under extra JVM flags - `-ea` for a class whose
// asserts have to run.
func runJavaWith(t *testing.T, classPath, name string, flags ...string) string {
	t.Helper()
	// A reconstruction that loops where the original ends would otherwise
	// hold the whole run until go test gives up, and leave the JVM behind.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "java", append(append(flags, "-cp", classPath), name)...).Output()
	if err != nil {
		t.Fatalf("java: %v", err)
	}
	return string(out)
}

// Every call shape javac writes: static, virtual, interface, private and
// `super`, a `new`, a chain, a call whose value is dropped, and one inside a
// loop. Raw `java.util.List` on purpose - the decompiler works off descriptors,
// so a type argument would come back erased and only the signature would differ.
const callsySource = `public class Callsy {
  private int seed;
  public Callsy(int seed) { this.seed = seed; }
  private int twice(int v) { return v * 2; }
  static int stat(int v) { return v + 1; }
  int use(int v) { return this.twice(v) + stat(v); }
  int chain(String s) { return s.trim().length(); }
  static int iface(java.util.List xs) { return xs.size(); }
  static Object make(int v) { return new Callsy(v); }
  static int viaNew(int v) { return new Callsy(v).seed; }
  static void discard(java.util.List xs) { xs.remove(0); }
  static int nested(int v) { return stat(stat(stat(v))); }
  static String str(Object o) { return o.toString(); }
  static int cmp(String a, String b) { return a.compareTo(b); }
  int loopCall(int n) { int t = 0; for (int i = 0; i < n; i++) { t = t + this.twice(i); } return t; }
  static boolean eq(Object a, Object b) { return a.equals(b); }
  static int len(String s) { if (s == null) { return 0; } return s.length(); }
  int superHash() { return super.hashCode(); }
  static long widen(int v) { return Math.abs((long) v); }
  static int both(int a, String s) { if (a > 0 && s.length() > 3) { return 1; } return 0; }
  static int either(String s, int a) { if (s == null || a > 0) { return 1; } return 0; }
  static int untilLen(String s) { int t = 0; while (t < s.length()) { t = t + 2; } return t; }
  static int pick(boolean c, int a) { return c ? stat(a) : stat(-a); }
  static String name(Object o) { return o == null ? "null" : o.toString(); }
  static int callTail(int n) { int t = 0; int i = 0; do { if (i > 1) { t = t + stat(i); } else { t = t - stat(i); } t = t + stat(t); i = i + 1; } while (stat(i) < n); return t; }
}`

func TestDecompileRecompilesJavacCallsToTheSameBytecode(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Callsy", callsySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "Callsy", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s\n--- from ---\n%s",
			javapText(t, roundTripped), javapText(t, classFile))
	}
}

// Every array-initializer shape javac writes: the `new T[]{...}` form and the
// `{...}` shorthand, primitives of every width, a nested one, an element that is
// a call, a varargs pack, and the sized form that is *not* an initializer.
const arraylySource = `public class Arrayly {
  static int[] ints() { return new int[]{1, 2, 3}; }
  static int[] shorthand() { int[] a = {4, 5}; return a; }
  static int[] empty() { return new int[]{}; }
  static long[] longs() { return new long[]{1L, 2L}; }
  static double[] doubles() { return new double[]{1.5, 2.5}; }
  static boolean[] flags() { return new boolean[]{true, false}; }
  static char[] chars() { return new char[]{'a', 'b'}; }
  static byte[] bytes() { return new byte[]{1, 2}; }
  static short[] shorts() { return new short[]{1, 2}; }
  static float[] floats() { return new float[]{1.5f}; }
  static String[] strings() { return new String[]{"a", "b"}; }
  static Object[] objects() { return new Object[]{null, null}; }
  static int[][] nested() { return new int[][]{{1, 2}, {3}}; }
  static String[][] nestedRefs() { return new String[][]{{null}}; }
  static int sum(int[] a) { return a[0] + a[1]; }
  static int call() { return sum(new int[]{7, 8}); }
  static int[] fromCalls(int n) { return new int[]{sum(new int[]{n, n}), n}; }
  static int[] sized(int n) { int[] a = new int[n]; a[0] = 1; return a; }
  static int[] sizedConst() { int[] a = new int[2]; a[1] = 1; return a; }
  static int[] branchy(boolean c) { return new int[]{c ? 1 : 2, 3}; }
  static String fmt(int a) { return String.format("%d", new Object[]{Integer.valueOf(a)}); }
  static int[][] multi(int n) { return new int[n][2]; }
}`

func TestDecompileRecompilesJavacArrayInitializersToTheSameBytecode(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Arrayly", arraylySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "Arrayly", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s\n--- from ---\n%s",
			javapText(t, roundTripped), javapText(t, classFile))
	}
}

// Every string concatenation javac writes. The recipe is what says where the
// literal parts sit, and only a recompile can see a misplaced one - so this runs
// the reconstruction back through javac and compares the bytecode.
const concattySource = `public class Concatty {
  static String si(String s, int i) { return s + i; }
  static String is(int i, String s) { return i + s; }
  static String around(String s, int i) { return "x=" + s + ", i=" + i + "!"; }
  static String plain(String s) { return s + ""; }
  static String twoInts(int i, int j) { return "" + i + j; }
  static String objects(Object a, Object b) { return "" + a + b; }
  static String tag(String s) { return "tag\u0001here" + s; }
  static String tags(String s) { return "a\u0002b" + s + "c\u0001d"; }
  static String charConst(String s) { return s + '\n' + "q"; }
  static String nullPart(String s) { return s + null; }
  static String escapes(String s) { return "\"q\"\\\t" + s + "\n"; }
  static String grouped(int i) { return "a" + (i + 1) + "b"; }
  static String append(String s, int n) { s += n; return s; }
  static String types(String s, long l, double d, float f, boolean b, char c, byte y, short h) { return s + l + d + f + b + c + y + h; }
  static String call(String s) { return s + s.length(); }
  static String objectNull(Object o) { return "v" + (Object) null + o; }
  static String stringNull(String s) { return "v" + (String) null + s; }
  static String nested(String a, String b, String c) { return a + b.trim() + c; }
  static int used(String a, int i) { return (a + i).length(); }
  static boolean cond(String a, String b) { return (a + b).isEmpty(); }
  static String loop(int n) { String s = ""; for (int i = 0; i < n; i++) { s = s + i; } return s; }
  static String ternary(boolean c, String a, int i) { return c ? a + i : a + "no"; }
  static String upper(String s) { return ("A" + s).toUpperCase(); }
  static void print(int i) { System.out.println("v" + i); }
}`

func TestDecompileRecompilesJavacStringConcatenationsToTheSameBytecode(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Concatty", concattySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "Concatty", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s\n--- from ---\n%s",
			javapText(t, roundTripped), javapText(t, classFile))
	}
}

// Every switch shape javac lays out. Only a recompile can see a case written in
// the wrong place, so this runs the reconstruction back through javac and
// compares the bytecode.
const switchySource = `public class Switchy {
  static int dense(int x) { switch (x) { case 1: return 10; case 2: return 20; case 3: return 30; default: return -1; } }
  static int breaks(int x) { int r = 0; switch (x) { case 0: r = 1; break; case 1: r = 2; break; default: r = 9; } return r + 1; }
  static int fall(int x) { int r = 0; switch (x) { case 1: case 2: r += 1; case 3: r += 2; break; case 7: r += 4; break; } return r; }
  static int sparse(int x) { switch (x) { case 100: return 1; case 5000: return 2; case -7: return 3; } return 0; }
  static int noDefault(int x) { int r = 0; switch (x) { case 1: r = 5; break; case 2: r = 6; break; } return r; }
  static int emptyCase(int x) { int r = 3; switch (x) { case 1: break; case 2: r = 7; break; default: r = 8; } return r; }
  static int mixedExit(int x) { int r = 0; switch (x) { case 1: return 100; case 2: r = 2; break; default: r = 3; } return r; }
  static int defaultFirst(int x) { int r = 0; switch (x) { default: r += 1; case 5: r += 2; break; case 9: r += 4; } return r; }
  static int nested(int x, int y) { int r = 0; switch (x) { case 1: switch (y) { case 1: r = 11; break; default: r = 12; } break; case 2: r = 20; break; default: r = 99; } return r; }
  static int withIf(int x, boolean b) { int r = 0; switch (x) { case 1: if (b) { r = 1; } else { r = 2; } break; case 2: if (b) { return -1; } r = 3; break; } return r; }
  static int inWhile(int n) { int r = 0; int i = 0; while (i < n) { switch (i % 2) { case 0: r += 1; break; default: r += 2; } i = i + 1; } return r; }
  static int continues(int n) { int r = 0; int i = 0; while (i < n) { i = i + 1; switch (i % 3) { case 0: continue; case 1: r += 1; break; default: r += 2; } r *= 2; } return r; }
  static int charSwitch(char c) { switch (c) { case 'a': return 1; case 'z': return 26; default: return 0; } }
  static int inTry(int x) { int r = 0; try { switch (x) { case 1: r = 1; break; default: r = 2; } } catch (RuntimeException e) { r = -1; } return r; }
  static int doWhile(int n) { int r = 0; int i = 0; do { switch (i % 3) { case 0: r += 1; break; case 1: r += 2; break; default: r += 3; } r *= 2; i = i + 1; } while (i < n); return r; }
  static int doWhileTail(int n) { int r = 0; int i = 0; do { switch (i % 3) { case 0: r += 1; break; default: r += 3; } i = i + 1; } while (i < n); return r; }
  static int loopTail(int n, int x) { int r = 0; int i = 0; while (i < n) { i = i + 1; switch (x) { case 2: r += 1; break; case 3: r += 1; r += 4; break; default: r += 1; break; case 4: r += 1; } } return r; }
  static int sharedExit(int a, int b) { int r = 0; switch (a) { case 1: switch (b) { case 0: r += 2; case 1: r += 1; break; case 3: return r; } case 4: r += 9; return r; } return r; }
  static String str(String s) { switch (s) { case "a": return "A"; case "b": return "B"; default: return "?"; } }
}`

// javac compiles a lambda into a synthetic method plus an invokedynamic that
// `LambdaMetafactory` turns into the interface; a method reference points the
// same call site straight at the method. The body comes back inlined, so javac
// generates the same method from it again.
const lammySource = `import java.util.*;
import java.util.function.*;
public class Lammy {
  int base = 5;
  static int stat = 7;
  Runnable noCapture() { return () -> System.out.print("x"); }
  Runnable capture(int n) { return () -> System.out.print(n); }
  Supplier<Integer> field() { return () -> base; }
  IntUnaryOperator math(int k) { return x -> x * k + base; }
  Function<String, Integer> unboundRef() { return String::length; }
  Supplier<String> boundRef(String s) { return s::trim; }
  Supplier<Object> ctorRef() { return Object::new; }
  static Runnable staticRef() { return Lammy::helper; }
  static void helper() {}
  BiFunction<Integer, Integer, Integer> two(int k) { return (a, b) -> a + b + k; }
  int localCapture(int n) { int k = n * 2; Supplier<Integer> s = () -> k + base; return s.get(); }
  Supplier<Integer> block(int n) { return () -> { int t = n; t = t * 3; return t + base; }; }
  Function<Integer, Supplier<Integer>> nested(int n) { return a -> () -> a + n; }
  int stream(List<String> xs) { return xs.stream().map(String::length).reduce(0, Integer::sum); }
  Comparator<String> comparator() { return (a, b) -> a.length() - b.length(); }
  Runnable staticField() { return () -> stat++; }
  Runnable throwing() { return () -> { throw new RuntimeException("x"); }; }
  Runnable declaring() { return () -> { int q = 3; System.out.print(q); }; }
  String receiver() { return ((Supplier<String>) () -> "sup").get(); }
  Object arm(boolean c) { return c ? (Runnable) () -> System.out.print("1") : (Runnable) () -> System.out.print("2"); }
}`

const lammyDriverSource = `import java.util.*;
public class LammyDriver {
  public static void main(String[] args) {
    List<String> xs = Arrays.asList("a", "bb", "", "cccc");
    for (int n = 0; n < 4; n++) {
      Lammy l = new Lammy();
      l.noCapture().run();
      l.capture(n).run();
      l.staticRef().run();
      l.staticField().run();
      System.out.println(" " + l.field().get() + " " + l.math(n).applyAsInt(3)
        + " " + l.unboundRef().apply("abcd") + " " + l.boundRef(" q ").get()
        + " " + l.ctorRef().get().getClass() + " " + l.two(n).apply(1, 2)
        + " " + l.localCapture(n) + " " + l.block(n).get()
        + " " + l.nested(n).apply(3).get() + " " + l.stream(xs)
        + " " + l.comparator().compare("aa", "b"));
    }
  }
}`

func TestDecompileReconstructsJavacLambdas(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Lammy", lammySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	// A reference where source wrote one, a lambda where the body is inlined,
	// and nothing left of the synthetic method javac generated.
	if !strings.Contains(source, "Object::new") || !strings.Contains(source, "Lammy::helper") ||
		!strings.Contains(source, "() -> System.out.print(arg0)") ||
		strings.Contains(source, "lambda$") {
		t.Fatalf("the lambdas did not come back:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Lammy", source)
	compileWithJavacOn(t, dir, "LammyDriver", lammyDriverSource, dir)
	expected := runJava(t, dir, "LammyDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "LammyDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

// A lambda that captures a variable stored once in a loop body takes it from
// there: hoisted to the top of the method it would be written in every turn
// and not effectively final, so the declaration is the store, as source wrote.
const hoistedCaptureSource = `import java.util.function.*;
public class Hoisted {
  static int f(int n) { int t = 0; for (int i = 0; i < n; i++) { int j = i; Supplier<Integer> s = () -> j * 2; t += s.get(); } return t; }
}`

func TestDecompileDeclaresALoopCaptureInTheLoop(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Hoisted", hoistedCaptureSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") || !strings.Contains(source, "int var3 = var2;") {
		t.Errorf("expected the capture declared at its store, got:\n%s", source)
	}
	compileWithJavac(t, filepath.Join(dir, "again"), "Hoisted", source)
}

// A `while (true)` opens with the block a `continue` jumps to, and a
// `synchronized` inside one keeps the `return` javac writes in it: neither is
// where the loop ends.
const foreverSource = `public class Forever {
  static final Object L = new Object();
  static int broke(int n) { int r = 0; while (true) { r += n; if (r > 100) { break; } n++; } return r; }
  static int held(int p) { int n = p; while (true) { synchronized (L) { if (n > 3) { return n; } n = n + 1; } } }
  static int leaves(int p) { int n = p; for (;;) { synchronized (L) { if (n > 3) { break; } } n = n + 1; } return n; }
  static int inside(int p) { int n = p; synchronized (L) { while (n < 4) { n = n + 1; } n = n * 2; } return n; }
}`

const foreverDriverSource = `public class ForeverDriver {
  public static void main(String[] args) {
    for (int p = 0; p < 7; p++) {
      System.out.println(Forever.broke(p) + " " + Forever.held(p) + " " + Forever.leaves(p)
        + " " + Forever.inside(p));
    }
  }
}`

func TestDecompileReconstructsForeverLoops(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Forever", foreverSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	if !strings.Contains(source, "while (true) {") {
		t.Errorf("the loop did not come back:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Forever", source)
	compileWithJavacOn(t, dir, "ForeverDriver", foreverDriverSource, dir)
	expected := runJava(t, dir, "ForeverDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "ForeverDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

// The guards a reconstruction rests on, each of which said nothing when it was
// removed: a `Serializable` lambda is `altMetafactory` and writes back as the
// lambda the interface implies; one statement that is a *declaration* still
// needs the braces; a captured field is read again every time the lambda runs,
// where javac read it once; and a loop over a `try` over a `synchronized` needs
// the handler's edge to be reducible at all.
const guardSource = `import java.io.Serializable;
import java.util.function.*;
public class Guard {
  static final Object L = new Object();
  String name = "one";
  interface SRun extends Runnable, Serializable {}
  static SRun serial() { return (SRun) () -> System.out.print("s"); }
  static Runnable declaring() { return () -> { int q = 3; }; }
  Supplier<String> boundField() { return name::toUpperCase; }
  static int hooks(int n) { int r = 0; for (int i = 0; i < n; i++) { synchronized (L) { if (i == 2) { return r; } r += i; } } return r; }
  static final int[] taken = { 1, 0, 3 };
  static int runHooks() { int r = 0; for (int i = 0; i < taken.length; i++) { try { int hook; synchronized (L) { hook = taken[i]; } if (hook != 0) { r += 10 / hook; } } catch (RuntimeException t) { r -= 1; } } return r; }
}`

func TestDecompileKeepsTheLambdaAndMonitorGuards(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Guard", guardSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		// the Serializable lambda: a plain lambda, which javac compiles back
		// into the altMetafactory call it came from
		"return () -> System.out.print(\"s\");",
		"cappu: a lambda that captures more than a variable",
		"() -> {",
		"synchronized (L) {",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("missing %q in:\n%s", want, source)
		}
	}
	if strings.Contains(source, "cappu: irreducible control flow") {
		t.Errorf("the monitor handler's edge is missing:\n%s", source)
	}
}

// javac writes `synchronized` as a monitor held in a synthetic local, guarded by
// a catch-all that releases it and rethrows - and splits the range around every
// `return`, `break` and `continue` that leaves the statement.
const syncySource = `public class Syncy {
  private final Object lock = new Object();
  int n;
  int simple() { synchronized (lock) { n = n + 1; } return n; }
  int early(int x) { synchronized (lock) { if (x > 0) { return 1; } n = n + 2; } return n; }
  int onThis() { synchronized (this) { n = n + 3; } return n; }
  int nested(Object other) { synchronized (lock) { synchronized (other) { n = n + 4; } } return n; }
  int allReturn() { synchronized (lock) { return n; } }
  int throwing() { synchronized (lock) { if (n == 0) { throw new IllegalStateException("x"); } return n; } }
  int withTry() { synchronized (lock) { try { return Integer.parseInt("7"); } catch (NumberFormatException e) { return -1; } } }
  int inTry() { try { synchronized (lock) { n = n + 1; } } catch (RuntimeException e) { return -1; } return n; }
  static int stat(Object o) { synchronized (o) { return o.hashCode(); } }
  int twice() { synchronized (lock) { n = n + 1; } synchronized (lock) { n = n + 2; } return n; }
  int reused(Object o) { synchronized (o) { n = n + 1; } String s = "hello"; return s.length() + n; }
  int shared(Object o) { String before = "a"; synchronized (o) { n = before.length(); } String after = "bb"; return n + after.length(); }
  int breakOut(int k) { int r = 0; for (int i = 0; i < k; i++) { synchronized (lock) { if (i == 2) { break; } r = r + i; } } return r; }
  int continueOut(int k) { int r = 0; for (int i = 0; i < k; i++) { synchronized (lock) { if (i == 2) { continue; } r = r + i; } r = r * 2; } return r; }
  synchronized int flagged() { return n; }
}`

func TestDecompileRecompilesJavacSynchronizedToTheSameBytecode(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Syncy", syncySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	if !strings.Contains(source, "synchronized (this.lock) {") || strings.Contains(source, "monitorexit") {
		t.Errorf("the monitor is not written as a statement:\n%s", source)
	}
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "Syncy", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s\n--- from ---\n%s",
			javapText(t, roundTripped), javapText(t, classFile))
	}
}

// A hand-written accessor or canonical constructor may be *smaller* than the one
// javac generates, so only their shape tells them apart: reading another
// component, or storing in another order, is the source's and stays.
const recordKeptSource = `public class Kept {
  public record Accessor(int x, int y) { public int x() { return y; } }
  public record Swapped(int x, int y) { public Swapped(int x, int y) { this.x = y; this.y = x; } }
  public record Negated(int x) { public Negated(int x) { this.x = -x; } }
  public record Wide(long a, String b, double c) { public int extra() { return 1; } }
}`

func TestDecompileKeepsARecordMemberThatOnlyLooksGenerated(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	compileWithJavac(t, dir, "Kept", recordKeptSource)
	for _, one := range []struct{ name, want string }{
		{"Kept$Accessor", "return this.y;"},
		{"Kept$Swapped", "this.x = y;"},
		{"Kept$Negated", "this.x = -x;"},
	} {
		source, err := Decompile(readFile(t, filepath.Join(dir, one.name+".class")))
		if err != nil {
			t.Fatalf("decompile %s: %v", one.name, err)
		}
		if !strings.Contains(source, one.want) {
			t.Errorf("%s dropped a member that is the source's:\n%s", one.name, source)
		}
	}
	// The generated members of a record whose components are wide are still
	// recognised - the slots they load from are two apart.
	wide, err := Decompile(readFile(t, filepath.Join(dir, "Kept$Wide.class")))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(wide, "record Kept$Wide(long a, String b, double c)") ||
		strings.Contains(wide, "public long a()") {
		t.Errorf("the wide record did not come back as a header:\n%s", wide)
	}
}

// An assignment written out as a statement runs in front of everything the stack
// already holds, and a value that reads a field or an array element may be the
// one being written - under this name or another. So one the stack still wants
// is not written out: it stays the expression it is, where source put it.
const aliasSource = `public class Aliased {
  static int[] a = { 0, 0, 0 };
  int x;
  static int reads;
  static int rd() { reads++; return a[0]; }
  static int aliasArray() { int[] b = a; a[0] = 1; return a[0] + (b[0] = 5); }
  static int sameIndex() { int i = 0, j = 0; a[1] = 1; return a[i] + (a[j] = 7); }
  int sameObject(Aliased that) { this.x = 1; return this.x + (that.x = 9); }
  static int throughCall() { return rd() + (a[0] = 7); }
  static int chained() { int p, q; p = q = 5; return p + q; }
}`

func TestDecompileKeepsAnAssignmentWhereTheStackWantsIt(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Aliased", aliasSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"return a[0] + (var0[0] = 5);", "return a[var0] + (a[var1] = 7);",
		"return this.x + (arg0.x = 9);", "return rd() + (a[0] = 7);", "int var0 = var1 = 5;",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Aliased", source)
	driver := `public class AliasedDriver {
  public static void main(String[] z) {
    System.out.println(Aliased.aliasArray() + " " + Aliased.sameIndex() + " " + new Aliased().sameObject(new Aliased())
      + " " + Aliased.throughCall() + " " + Aliased.chained() + " " + Aliased.reads);
  }
}`
	compileWithJavacOn(t, dir, "AliasedDriver", driver, dir)
	expected := runJava(t, dir, "AliasedDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "AliasedDriver")
	if actual != expected || actual != "6 12 10 14 10 1\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A record declares its state in the header, and javac writes the accessors, the
// canonical constructor and `equals`/`hashCode`/`toString` (through the
// `ObjectMethods` bootstrap) from it. Those come back as the header; anything the
// source added stays.
const recordSource = `public record Recordy(int x, String name, long[] data) {
  static int made;
  public Recordy {
    if (x < 0) { throw new IllegalArgumentException("x"); }
  }
  public int twice() { return x * 2; }
  public static Recordy of(int x) { made++; return new Recordy(x, "n", new long[] { 1L }); }
}`

const recordyDriverSource = `public class RecordyDriver {
  public static void main(String[] args) {
    for (int i = 0; i < 3; i++) {
      Recordy r = Recordy.of(i);
      System.out.println(r + " " + r.x() + " " + r.name() + " " + r.twice()
        + " " + r.hashCode() + " " + r.equals(Recordy.of(i)) + " " + Recordy.made);
    }
    try { new Recordy(-1, "n", null); } catch (RuntimeException e) {
      System.out.println("caught " + e.getMessage());
    }
  }
}`

func TestDecompileReconstructsARecord(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Recordy", recordSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	if !strings.Contains(source, "public record Recordy(int x, String name, long[] data) {") {
		t.Fatalf("the header did not come back:\n%s", source)
	}
	// The three `ObjectMethods` members and the accessors are the header, and a
	// component may not be declared as a field on top of it.
	if strings.Contains(source, "hashCode()") || strings.Contains(source, "private final int x;") {
		t.Errorf("a generated member is still written:\n%s", source)
	}
	// The canonical constructor did more than store, so it stays - named after
	// the components, which Java checks.
	if !strings.Contains(source, "public Recordy(int x, String name, long[] data) {") {
		t.Errorf("the canonical constructor is missing or unnamed:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Recordy", source)
	compileWithJavacOn(t, dir, "RecordyDriver", recordyDriverSource, dir)
	expected := runJava(t, dir, "RecordyDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "RecordyDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

// javac writes a compound assignment by *copying* the target on the stack -
// `dup2` for an array element, `dup` for a field - and reads it back through the
// copy. The long form is what comes back, which is the same thing as long as the
// array and the index are read the same way twice.
const compoundSource = `public class Compound {
  static int[] a = { 1, 2, 3 };
  static long[] longs = { 1L };
  int n;
  static int s;
  static void arrPlus(int i, int x) { a[i] += x; }
  static void arrInc(int i) { a[i]++; }
  static void arrPre(int i) { ++a[i]; }
  static void arrShift(int i) { a[i] <<= 2; }
  static void longPlus(int i, long x) { longs[i] += x; }
  void fieldPlus(int x) { n += x; }
  void fieldInc() { n++; }
  static void statPlus(int x) { s += x; }
  static void statInc() { s++; }
}`

const compoundDriverSource = `public class CompoundDriver {
  public static void main(String[] args) {
    for (int i = 0; i < 3; i++) {
      Compound c = new Compound();
      Compound.arrPlus(i, 5); Compound.arrInc(i); Compound.arrPre(i);
      Compound.arrShift(i); Compound.longPlus(0, 7L);
      c.fieldPlus(3); c.fieldInc(); Compound.statPlus(2); Compound.statInc();
      System.out.println(Compound.a[0] + " " + Compound.a[1] + " " + Compound.a[2]
        + " " + c.n + " " + Compound.s + " " + Compound.longs[0]);
    }
  }
}`

// The *value* of a post-increment is the old one, and the long form reads the new
// one: a field's comes back as the `n++` it was; an array element's would need
// the assignment to stay an expression, which it does not.
const compoundBailsSource = `public class Both {
  static int[] a = { 1, 2, 3 };
  int n;
  static int arrValue(int i) { return a[i]++; }
  int fieldValue() { return n++; }
}`

func TestDecompileReconstructsCompoundAssignment(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Compound", compoundSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	if !strings.Contains(source, "a[arg0] = a[arg0] + arg1;") {
		t.Errorf("the compound assignment did not come back:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Compound", source)
	compileWithJavacOn(t, dir, "CompoundDriver", compoundDriverSource, dir)
	expected := runJava(t, dir, "CompoundDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "CompoundDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

func TestDecompileSaysWhenAPostIncrementValueIsUsed(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Both", compoundBailsSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if count := strings.Count(source, "an assignment with a value that could see it on the stack"); count != 1 {
		t.Errorf("expected one guarded method, got %d:\n%s", count, source)
	}
	if !strings.Contains(source, "return this.n++;") {
		t.Errorf("expected the field's post-increment:\n%s", source)
	}
}

// javac writes the body of a `finally` twice - once on the way out of the
// protected range, once in the catch-all that rethrows - and a `return` inside
// the body is one more copy. One way out is what this reads back; the rest say so.
const finallySource = `public class Finallies {
  static int n;
  static int simple(int x) { int r = 0; try { r = 10 / x; } finally { n += 1; } return r; }
  static int several(int x) { int r = 0; try { r = 10 / x; n += 2; } finally { System.out.print(""); } return r; }
  static int inLoop(int x) { int r = 0; for (int i = 0; i < x; i++) { try { r += 10 / (x - i); } finally { n += 5; } } return r; }
  static int returning(int a) { try { return a * 2; } finally { n += 6; } }
  static String returningRef(String s) { try { return s.trim(); } finally { n += 7; } }
}`

const finalliesDriverSource = `public class FinalliesDriver {
  public static void main(String[] args) {
    for (int x = -2; x < 4; x++) {
      String line;
      try {
        line = Finallies.simple(x) + " " + Finallies.several(x)
          + " " + Finallies.inLoop(x) + " " + Finallies.returning(x)
          + " " + Finallies.returningRef(" q ");
      } catch (RuntimeException e) { line = "ex"; }
      System.out.println(line + " " + Finallies.n);
    }
  }
}`

func TestDecompileReconstructsAFinallyWithOneWayOut(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Finallies", finallySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	if !strings.Contains(source, "} finally {") {
		t.Fatalf("the statement did not come back:\n%s", source)
	}
	// The copy javac wrote on the way out is not a statement of its own.
	if strings.Count(source, "n = n + 1;") != 1 {
		t.Errorf("the copy on the way out is still there:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Finallies", source)
	compileWithJavacOn(t, dir, "FinalliesDriver", finalliesDriverSource, dir)
	expected := runJava(t, dir, "FinalliesDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "FinalliesDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

// javac writes the body of a `finally` once more on every way out of the
// protected range - before each `return`, `break` and `continue` - and splits
// the range around those copies. Every copy is dropped; what it was written in
// front of is the statement, and it stays inside the `try`.
const finallyWaysSource = `import java.util.concurrent.locks.*;
public class Ways {
  static int n; static StringBuilder log = new StringBuilder();
  static final ReentrantLock lock = new ReentrantLock();
  static int one(int a) { try { n += a; return n; } finally { log.append("f"); } }
  static int two(int a) { try { if (a < 0) return -1; n += a; if (a > 100) return 100; return n; } finally { log.append("g"); } }
  static void three(int a) { try { if (a == 0) return; n += a; } finally { log.append("h"); } }
  static int brk(int[] xs) { int s = 0; for (int x : xs) { try { if (x < 0) break; s += x; } finally { log.append("i"); } } return s; }
  static int cont(int[] xs) { int s = 0; for (int x : xs) { try { if (x == 0) continue; s += x; } finally { log.append("j"); } } return s; }
  static int whl(int[] xs) { int s = 0, i = 0; while (i < xs.length) { try { if (xs[i] < 0) break; s += xs[i]; } finally { i++; } } return s; }
  static int locked(int a) { lock.lock(); try { if (a == 1) return 1; n += a; return n; } finally { lock.unlock(); } }
  static int vals(int a) { try { return a * 2; } finally { log.append("v"); } }
  static int ifRet(int x) { try { if (x > 0) return 1; } finally { n += 5; } return 0; }
  // A catch beside the finally is guarded by it too - both get a copy, and
  // both jump to the same place - as is a catch that rethrows, which needs
  // none; a finally inside another is written from the outside in.
  static int caught(int x) { int r = 0; try { r = 10 / x; } catch (ArithmeticException e) { r = -1; } finally { n += 2; } return r; }
  static int nested(int x) { int r = 0; try { try { r = 10 / x; } finally { n += 3; } } finally { n += 4; } return r; }
  static int rethrow(int x) { try { return 10 / x; } catch (ArithmeticException e) { n = -1; throw e; } finally { n += 7; } }
  // The loop around a finally is the statement over it: the cleanup runs once
  // per turn, and every way out of the body is a break or a continue.
  static int wt(int x) { while (true) { try { x++; if (x > 3) break; } finally { log.append("W"); } } return x; }
  static int wc(int[] xs) { int s = 0; for (int x : xs) { try { if (x == 0) continue; if (x < 0) break; s += x; } finally { log.append("C"); } } return s; }
  static int wr(int[] xs) { int s = 0; for (int x : xs) { try { if (x < 0) return -s; s += x; } finally { log.append("R"); } } return s; }
  public static void main(String[] z) {
    System.out.println(one(1) + " " + two(-1) + two(5) + two(200) + " " + brk(new int[]{1, 2, -1, 5}) + " " + cont(new int[]{1, 0, 2}) + " " + whl(new int[]{1, 2, -1, 5}) + " " + locked(1) + locked(3) + " " + vals(4) + " " + ifRet(1) + ifRet(0));
    three(0); three(2); System.out.println(log + " " + n);
    System.out.println(caught(2) + " " + caught(0) + " " + nested(5) + " " + n + " " + wt(0) + " " + wc(new int[]{1, 0, 2, -1, 5}) + " " + wr(new int[]{1, 2, -3, 4}) + wr(new int[]{1, 2}));
    try { nested(0); } catch (ArithmeticException e) { System.out.println("ae " + n); }
    try { rethrow(0); } catch (ArithmeticException e) { System.out.println("re " + n); }
    System.out.println(rethrow(5) + " " + n);
  }
}
`

// A try-with-resources is a catch-all this phase does not read as a `finally`:
// javac writes the close twice and the suppressed-exception dance around the
// second one. What is left is `catch (Throwable t) { ..; throw t; }`, which
// catches the same things and runs the same code - the close on the way out
// stays where javac put it, because that is what the bytecode does.
const resourceSource = `import java.io.*;
public class Resources {
  static int one(String n) throws IOException { try (StringReader r = new StringReader(n)) { return r.read(); } }
  static int two(String a, String b) throws IOException {
    try (StringReader x = new StringReader(a); StringReader y = new StringReader(b)) { return x.read() + y.read(); }
  }
  static String boom() {
    try (StringReader r = new StringReader("z")) { throw new IllegalStateException("x"); }
    catch (IllegalStateException e) { return "c" + e.getMessage(); }
  }
  // The close really ran: a reader that is closed throws on the next read.
  static String closed() throws IOException {
    StringReader kept;
    try (StringReader r = new StringReader("ab")) { kept = r; }
    try { kept.read(); return "open"; } catch (IOException e) { return "closed"; }
  }
  public static void main(String[] z) throws Exception {
    System.out.println(one("ab") + " " + two("c", "de") + " " + boom() + " " + closed());
  }
}
`

func TestDecompileReadsATryWithResourcesAsACatchAll(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Resources", resourceSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	if !strings.Contains(source, "catch (Throwable") || !strings.Contains(source, ".addSuppressed(") {
		t.Errorf("expected the catch-all written back:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Resources", source)
	expected := runJava(t, dir, "Resources")
	actual := runJava(t, again, "Resources")
	if actual != expected || actual != "97 199 cx closed\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A type pattern binds its variable where the test it belongs to is true, and
// javac writes the binding as a cast and a store at the head of the block the
// test guards - which is in the middle of the condition when the pattern is
// one term of a short-circuit.
const patternSource = `public class Patterns {
  int f;
  Patterns(int f) { this.f = f; }
  public boolean equals(Object o) { return o == this || (o instanceof Patterns p && this.f == p.f); }
  public int hashCode() { return this.f; }
  static String kind(Object o) {
    if (o instanceof String s && s.length() > 2) return "s" + s;
    if (o instanceof int[] a && a.length > 1) return "a" + a[1];
    return "?";
  }
  static boolean both(Object a, Object b) { return a instanceof String x && b instanceof String y && x.length() == y.length(); }
  static String negated(Object o) { if (!(o instanceof String s) || s.isEmpty()) return "no"; return s; }
  // The identity check in front is a statement of its own, so the pattern is
  // the head of the chain, not a term folded into one already written.
  static boolean same(Object a, Object b) { if (a == b) return true; return b instanceof String s && s.equals(a); }
  // A cast and a store right after a test that throws is not a pattern - the
  // test does not guard a condition, it guards a statement - and the variable
  // still has to be declared where it is written.
  static String guarded(Object k, Object p) {
    if (!(k instanceof Integer)) throw new IllegalArgumentException("x");
    Integer n = (Integer) k;
    if (p != null) return "p" + n;
    return "n" + n.intValue();
  }
  public static void main(String[] z) {
    System.out.println(new Patterns(1).equals(new Patterns(1)) + " " + new Patterns(1).equals("x")
      + " " + kind("abc") + kind("a") + kind(new int[]{7, 8}) + kind(1)
      + " " + both("ab", "cd") + both("ab", "c") + both("ab", 1)
      + " " + negated("hi") + negated("") + negated(1)
      + " " + same("a", "a") + same("a", "b") + same("a", 1)
      + " " + guarded(1, null) + guarded(2, "q"));
  }
}
`

func TestDecompileReconstructsATypePattern(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Patterns", patternSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	// The pattern declares the variable, so nothing else may.
	for _, want := range []string{"instanceof Patterns ", "instanceof String "} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Patterns", source)
	expected := runJava(t, dir, "Patterns")
	actual := runJava(t, again, "Patterns")
	if actual != expected || expected == "" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// A `finally` whose body branches: javac writes the branch into every copy
// too, with the targets moved - the copy on the way out is the same code at
// another place, and reading one back means matching it where the jumps differ.
const finallyBranchingSource = `public class Branching {
  static StringBuilder log = new StringBuilder();
  static int n;
  static int guarded(String s) { try { n += 1; return s.length(); } finally { if (s != null) log.append("g"); } }
  static int either(int a) { try { n += a; return n; } finally { if (a > 0) log.append("+"); else log.append("-"); } }
  static int leaving(int a) { try { if (a == 0) return -1; n += a; } finally { if (a != 0) log.append("l"); } return n; }
  public static void main(String[] z) {
    System.out.println(guarded("ab") + " " + either(2) + either(-1) + " " + leaving(0) + leaving(3) + " " + log + " " + n);
  }
}
`

func TestDecompileReconstructsAFinallyThatBranches(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Branching", finallyBranchingSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	// Three statements, each body written once - the copies on the way out are
	// javac's, and a branch in one is no reason to write it twice.
	if strings.Count(source, "finally {") != 3 || strings.Count(source, `log.append("g")`) != 1 ||
		strings.Count(source, `log.append("+")`) != 1 || strings.Count(source, `log.append("l")`) != 1 {
		t.Errorf("expected each finally body once:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Branching", source)
	expected := runJava(t, dir, "Branching")
	actual := runJava(t, again, "Branching")
	if actual != expected || actual != "2 32 -15 g+-l 5\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

func TestDecompileReconstructsAFinallyWithSeveralWaysOut(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Ways", finallyWaysSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	for _, want := range []string{
		"if (arg0 < 0) {\nvar1 = -1;\nreturn var1;", "} finally {\nlog.append(\"g\");",
		"if (var5 < 0) {\nbreak;", "if (var5 != 0) {\nvar1 = var1 + var5;\n}\n} finally {", "} finally {\nvar2++;", "} finally {\nlock.unlock();",
		"try {\ntry {\nvar1 = 10 / arg0;\n} catch (ArithmeticException e) {\nvar1 = -1;\n}\n} finally {\nn = n + 2;",
		"try {\ntry {\nvar1 = 10 / arg0;\n} finally {\nn = n + 3;\n}\n} finally {\nn = n + 4;",
		"throw e;\n}\nreturn var1;\n} finally {\nn = n + 7;",
		"while (true) {\ntry {\narg0++;", "break;\n}\n} finally {\nlog.append(\"W\");\n}\n}\nreturn arg0;",
		"continue;\n}\nif (var5 < 0) {\nbreak;", "var6 = -var1;\nreturn var6;\n} else {\nvar1 = var1 + var5;\n}\n} finally {\nlog.append(\"R\");",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	// One `finally` per method (two in nested), and its body written once each.
	if strings.Count(source, "finally {") != 16 || strings.Count(source, `log.append("g")`) != 1 || strings.Count(source, `log.append("i")`) != 1 {
		t.Errorf("expected each finally body once:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "Ways", source)
	expected := runJava(t, dir, "Ways")
	actual := runJava(t, again, "Ways")
	if actual != expected || actual != "1 -16100 3 3 3 1209 8 10\nfgggiiijjjvhh 221\n5 -1 2 232 4 3 -33\nae 239\nre 6\n2 13\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// javac lays a `for` out with the test at the top and the update at the bottom,
// and a `continue` jumps to that update - which only the `for` form can say.
const forrySource = `public class Forry {
  static int simple(int n) { int r = 0; for (int i = 0; i < n; i++) { if (i % 3 == 1) { r += 5; continue; } r += 1; r *= 2; } return r; }
  static int inSwitch(int n) { int r = 0; for (int i = 0; i < n; i++) { switch (i % 3) { case 0: r += 1; break; case 1: continue; default: r += 3; } r *= 2; } return r; }
  static int inSwitchTry(int n) { int r = 0; for (int i = 0; i < n; i++) { switch (i % 2) { case 0: continue; default: r += 3; } } return r; }
  static int whileForm(int n) { int r = 0; int i = 0; while (i < n) { if (i % 2 == 0) { r += 1; } else { r += 2; } i++; } return r; }
  static int switchExits(int n, int x) { int r = 0; for (int i = 0; i < n; i++) { switch (x) { case 1: continue; case 2: r += 1; break; case 3: return -1; default: r += 3; } r *= 2; } return r; }
}`

func TestDecompileRecompilesJavacForLoopsToTheSameBytecode(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Forry", forrySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	if !strings.Contains(source, "for (; var2 < arg0; var2++) {") {
		t.Errorf("expected the `for` form, got:\n%s", source)
	}
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "Forry", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s\n--- from ---\n%s",
			javapText(t, roundTripped), javapText(t, classFile))
	}
}

// The update of a `for` is a list of expressions. When the block at the bottom of
// the body is not that - an allocation whose value is dropped, or an assignment a
// later retype still has to reach - it is not an update clause, and the
// statements belong at the end of the body, where the `while` form puts them.
const notAnUpdateSource = `public class NotAnUpdate {
  static int dropped(int n, StringBuilder out) { int r = 0; int i = 0; while (i < n) { if (i % 2 == 0) { r += 1; } else { r += 2; } new StringBuilder("x").append(i).toString(); out.append(i); i++; } return r; }
  static boolean retyped(int n) { boolean b = false; int i = 0; while (i < n) { if (i % 2 == 0) { i += 1; } else { i += 3; } b = true; i++; } return b; }
}`

func TestDecompileKeepsALoopTailThatIsNotAnUpdateClause(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "NotAnUpdate", notAnUpdateSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	// The dropped allocation is a statement of the body, not an update.
	if !strings.Contains(source, ".toString();") || !strings.Contains(source, "var1 = true;") {
		t.Errorf("the loop tail is missing:\n%s", source)
	}
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "NotAnUpdate", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s\n--- from ---\n%s",
			javapText(t, roundTripped), javapText(t, classFile))
	}
}

// A `continue` whose arm is the whole `if` comes back as the inverted test that
// runs the rest - the same thing, other bytecode - and a nested loop's variable
// is hoisted, so these can only be judged by running them.
const forryRunSource = `public class ForryRun {
  static int twoUpdates(int n) { int r = 0; for (int i = 0, j = n; i < j; i++, j--) { if (i == 2) { continue; } r += i * j; } return r; }
  static int twoContinues(int n) { int r = 0; for (int i = 0; i < n; i++) { if (i == 1) { continue; } if (i == 3) { r += 7; continue; } r += 1; } return r; }
  static int nested(int n) { int r = 0; for (int i = 0; i < n; i++) { for (int j = 0; j < n; j++) { if (j == 1) { continue; } r += i + j; } r += 1; } return r; }
  static int inWhile(int n) { int r = 0; int i = 0; while (i < n) { i = i + 1; if (i == 2) { continue; } r += i; } return r; }
  static int search(int[] a, int key) { int low = 0; int high = a.length - 1; while (low <= high) { int mid = (low + high) >>> 1; if (a[mid] < key) { low = mid + 1; } else if (a[mid] > key) { high = mid - 1; } else { return mid; } } return -(low + 1); }
}`

const forryDriverSource = `public class ForryDriver {
  public static void main(String[] args) {
    for (int n = 0; n < 8; n++) {
      System.out.println(n + " " + ForryRun.twoUpdates(n) + " " + ForryRun.twoContinues(n)
        + " " + ForryRun.nested(n) + " " + ForryRun.inWhile(n)
        + " " + ForryRun.search(new int[] { 0, 2, 4, 6, 8 }, n));
    }
  }
}`

func TestDecompileRunsLikeJavacForLoops(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "ForryRun", forryRunSource)
	compileWithJavacOn(t, dir, "ForryDriver", forryDriverSource, dir)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "ForryRun", source)
	expected := runJava(t, dir, "ForryDriver")
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "ForryDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

// The same trap one level out from `i++`: `arr[idx++]` where `idx` is a *field*
// is a getstatic/dup/putstatic (a getfield under a dup_x1 for an instance
// field), and writing the assignment out first would make the read take the
// new value. The copy the dup left is the old value, so it is the `idx++`; a
// byte, short or char field's carries javac's narrowing, and one whose value
// is the *new* one stays the assignment it is. Anything else on the stack
// still keeps the store from becoming a statement.
const fieldPostIncrementSource = `public class FieldPost {
  static int[] arr = { 5, 6, 7 };
  static int idx = 0;
  int pos; byte b; char c = 'a'; long n; short sh;
  static int f() { int v = arr[idx++]; return v * 100 + idx; }
  int read() { return arr()[pos++] & 0xff; }
  int[] arr() { return arr; }
  int dec() { return arr[--pos + 1] + pos--; }
  int old() { return pos + pos++; }
  int fresh() { return pos + (pos += 1); }
  int both() { return pos++ + pos++; }
  byte bb() { return b++; }
  char cc() { return c++; }
  short ss() { return ss(sh--); }
  short ss(short v) { return v; }
  long ll() { return n++ + n--; }
  int other(FieldPost q) { return q.pos++ + q.arr()[q.pos % 3]; }
  int stays() { int k = pos; pos = pos + 2; return k + pos; }
  public static void main(String[] z) {
    FieldPost p = new FieldPost();
    System.out.println(f() + " " + p.read() + " " + p.read() + " " + p.dec() + " " + p.old() + " " + p.fresh() + " " + p.both()
      + " " + p.bb() + " " + p.cc() + " " + p.ss() + " " + p.ll() + " " + p.other(p) + " " + p.stays()
      + " " + idx + " " + p.pos + " " + p.b + " " + p.c + " " + p.sh + " " + p.n);
  }
}`

func TestDecompileWritesAFieldPostIncrementAsItsValue(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "FieldPost", fieldPostIncrementSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	for _, want := range []string{
		"arr[idx++]", "this.arr()[this.pos++] & 255", "this.pos + this.pos++", "this.pos + (this.pos = this.pos + 1)",
		"this.pos++ + this.pos++", "return this.b++;", "return this.c++;", "this.ss(this.sh--)",
		"this.n++ + this.n--", "arg0.pos++ + arg0.arr()[arg0.pos % 3]", "this.pos = this.pos + 2;",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("expected %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "/* cappu:") {
		t.Errorf("expected no bail:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "FieldPost", source)
	expected := runJava(t, dir, "FieldPost")
	actual := runJava(t, again, "FieldPost")
	if actual != expected || actual != "501 5 6 8 0 3 5 0 a 0 1 11 12 1 7 1 b -1 0\n" {
		t.Errorf("the decompiled class runs differently: %q vs %q", actual, expected)
	}
}

// javac puts the tail of a `do` body in the same block as the test, and the jump
// that leaves the inner `switch` lands there: `continue;` would skip the tail, so
// this says so instead of writing one.
const doTailSource = `public class DoTail {
  static int f(int n) { int r = 0; int i = 0; do { switch (i % 2) { case 0: switch (r % 3) { case 0: r += 1; break; case 1: return -1; default: r += 4; break; } break; default: r += 100; } i++; } while (i < n); return r; }
}`

func TestDecompileSaysWhenAJumpLandsInTheTailOfADoWhile(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "DoTail", doTailSource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(source, "cappu: a jump into the tail of a do-while") {
		t.Errorf("expected the bail, got:\n%s", source)
	}
}

// javac writes a `switch` over an enum as a lookup through a synthetic
// `$SwitchMap$` array, held by a class no source can name. Without that class
// to read, which key stands for which constant is not in this file.
const enumSource = "public enum Colour { RED, GREEN, BLUE }\n"

const enumSwitchSource = `public class Painter {
  static int f(Colour c) { switch (c) { case RED: return 1; case GREEN: return 2; default: return 0; } }
}`

func TestDecompileSaysWhenASwitchReadsTheEnumLookupTable(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	compileWithJavac(t, dir, "Colour", enumSource)
	classFile := compileWithJavacOn(t, dir, "Painter", enumSwitchSource, dir)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(source, "cappu: an enum switch") {
		t.Errorf("expected the bail, got:\n%s", source)
	}
}

func TestDecompileRecompilesJavacSwitchesToTheSameBytecode(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "Switchy", switchySource)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	roundTripped := compileWithJavac(t, filepath.Join(dir, "again"), "Switchy", source)
	if javapText(t, roundTripped) != javapText(t, classFile) {
		t.Errorf("recompiled bytecode differs:\n%s\n--- from ---\n%s",
			javapText(t, roundTripped), javapText(t, classFile))
	}
}

// A loop inside a `case` declares its variable there, which the reconstruction
// hoists to the top of the method - the slots shift, so only running it can say
// the two are the same.
const switchyRunSource = `public class SwitchyRun {
  static int loopInside(int x, int n) { int r = 0; switch (x) { case 1: for (int i = 0; i < n; i++) { if (i == 3) { break; } r += i; } break; default: r = -1; } return r; }
  static int doInside(int x, int n) { int r = 0; switch (x) { case 1: { int i = 0; do { r += i; i = i + 1; } while (i < n); break; } default: r = 7; } return r; }
  static int tryInside(int x) { switch (x) { case 1: try { return Integer.parseInt("nope"); } catch (NumberFormatException e) { return -1; } default: return 0; } }
}`

const switchyDriverSource = `public class SwitchyDriver {
  public static void main(String[] args) {
    for (int x = -1; x < 4; x++) {
      for (int n = 0; n < 5; n++) {
        System.out.println(SwitchyRun.loopInside(x, n) + " " + SwitchyRun.doInside(x, n)
          + " " + SwitchyRun.tryInside(x));
      }
    }
  }
}`

func TestDecompileRunsLikeJavacSwitches(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	dir := t.TempDir()
	classFile := compileWithJavac(t, dir, "SwitchyRun", switchyRunSource)
	compileWithJavacOn(t, dir, "SwitchyDriver", switchyDriverSource, dir)
	source, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if strings.Contains(source, "/* cappu:") {
		t.Fatalf("a method bailed:\n%s", source)
	}
	again := filepath.Join(dir, "again")
	compileWithJavac(t, again, "SwitchyRun", source)
	expected := runJava(t, dir, "SwitchyDriver")
	// `again` first, so the decompiled class is the one that runs.
	actual := runJava(t, again+string(os.PathListSeparator)+dir, "SwitchyDriver")
	if actual != expected {
		t.Errorf("the decompiled class runs differently:\n%s\n--- from ---\n%s", actual, expected)
	}
	if expected == "" {
		t.Fatal("the driver printed nothing")
	}
}

// A static nested class is `new Outer.Inner(...)`; a true inner one is only
// writable as `outer.new Inner(...)`, which needs the enclosing file. The
// InnerClasses attribute of *this* file is what tells them apart - the first
// constructor parameter cannot, since a static one may take the outer type too.
func TestDecompileTellsAStaticNestedClassFromAnInnerOne(t *testing.T) {
	program := NewProgram()
	LoadJdkStub(program)
	uri := URI("file:///Nested.java")
	program.SetOpenDocument(uri, "public class Nested {"+
		" static class St { int v; St(Nested n, int v) { this.v = v; } }"+
		" class In { int v; In(int v) { this.v = v; } }"+
		" static int useStatic(Nested n) { return new St(n, 3).v; }"+
		" int useInner() { return new In(4).v; } }", 1)
	classes := EmitSourceFile(program.GetSourceFile(uri), program, NewChecker(program), false)
	for _, c := range classes {
		if c.Name != "Nested" {
			continue
		}
		source, err := Decompile(c.Bytes)
		if err != nil {
			t.Fatalf("decompile: %v", err)
		}
		// The emitter passes an inner class no enclosing instance, so its `new`
		// reads the same as a static one's, and the argument stays an argument.
		for _, want := range []string{"new Nested.St(arg0, 3)", "new Nested.In(4)"} {
			if !strings.Contains(source, want) {
				t.Errorf("missing %q in:\n%s", want, source)
			}
		}
		return
	}
	t.Fatal("class Nested was not emitted")
}

func TestDecompileWritesNestedTypeReferencesWithADot(t *testing.T) {
	source, err := Decompile(emitClassBytesNoDebug(t, "Outer",
		"class Outer { static class Inner {} static Inner get() { return null; } }"))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(source, "Outer.Inner get()") {
		t.Errorf("nested reference kept its binary name:\n%s", source)
	}
}

func TestDecompileChainsToTheSuperConstructor(t *testing.T) {
	program := NewProgram()
	LoadJdkStub(program)
	uri := URI("file:///Base.java")
	program.SetOpenDocument(uri, "class Base { int v; Base(int v) { this.v = v; } }"+
		" class Sub extends Base { Sub(int x) { super(x); } }", 1)
	classes := EmitSourceFile(program.GetSourceFile(uri), program, NewChecker(program), false)
	for _, c := range classes {
		if !strings.HasSuffix(c.Name, "Sub") {
			continue
		}
		source, err := Decompile(c.Bytes)
		if err != nil {
			t.Fatalf("decompile: %v", err)
		}
		if !strings.Contains(source, "super(arg0);") {
			t.Errorf("missing the chain call:\n%s", source)
		}
		return
	}
	t.Fatal("class Sub was not emitted")
}

// --- the JDK as a corpus -------------------------------------------------------------

// A prologue statement that can throw is not movable across the `super()`:
// `Object`'s constructor is where an object is registered for finalization, so
// one that throws in front of it leaves an object that never was, and behind it
// one that is. Newer javacs than this one null-check the enclosing instance
// there, so the trigger has to come from the JDK on PATH.
func TestDecompileDropsTheNullCheckBeforeAnInnerClassSuper(t *testing.T) {
	jmod := jmodOf("java.desktop")
	if jmod == "" {
		t.Skip("no JDK with jmods/")
	}
	var bytes []byte
	for _, entry := range readJmodEntries(jmod) {
		if entry.Name == "classes/javax/swing/text/StringContent$StickyPosition.class" {
			bytes = entry.Read()
		}
	}
	if bytes == nil {
		t.Skip("the class is not in this image")
	}
	// Only this javac's layout is the point; one that does not null-check there
	// has nothing to say.
	text, err := Disassemble(bytes)
	if err != nil || !strings.Contains(text, "requireNonNull") {
		t.Skip("this javac does not null-check the enclosing instance")
	}
	source, err := Decompile(bytes)
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	// The `dup; requireNonNull; pop` is no statement of source's: dropped, the
	// prologue is movable across the `super()`.
	if strings.Contains(source, "/* cappu:") || strings.Contains(source, "requireNonNull") ||
		!strings.Contains(source, "this$0.marks.addElement(this.rec);") {
		t.Errorf("expected the null check dropped and the body reconstructed:\n%s", source)
	}
}

// A `ConstantValue` on an *instance* field is ignored by the JVM: javac assigns
// the value in the constructor instead, so writing both is the assignment twice
// - and on a `final` field the second one does not compile.
func TestDecompileDoesNotWriteAConstantValueOnAnInstanceField(t *testing.T) {
	source, err := Decompile(emitClassBytesNoDebug(t, "Cvi",
		`public class Cvi { final int M = 10; static final int S = 20; }`))
	if err != nil {
		t.Fatalf("decompile: %v", err)
	}
	if !strings.Contains(source, "static final int S = 20;") {
		t.Errorf("the static ConstantValue is missing:\n%s", source)
	}
	if strings.Contains(source, "int M = 10;") {
		t.Errorf("the instance ConstantValue came back:\n%s", source)
	}
}

// jmodOf is a module of the JDK on PATH (or JAVA_HOME), when it ships the jmods/
// a class corpus needs.
func jmodOf(module string) string {
	home := javaHome()
	if home == "" {
		return ""
	}
	jmod := filepath.Join(home, "jmods", module+".jmod")
	if _, err := os.Stat(jmod); err != nil {
		return ""
	}
	return jmod
}

// java.base is built with `-XDstringConcat=inline` - it holds StringConcatFactory
// itself - so it contains almost no concatenation invokedynamic. java.desktop is
// the module that covers that phase.
var corpusModules = []string{"java.base", "java.desktop"}

// Real classes from a real compiler: every shape javac emits, including the ones
// no fixture here covers. The bar is not a full reconstruction - most of these
// bail - but that what comes out is always Java the parser accepts.
func TestDecompileEveryClassInTheJdkCorpus(t *testing.T) {
	for _, module := range corpusModules {
		t.Run(module, func(t *testing.T) { decompileEveryClassIn(t, module) })
	}
}

func decompileEveryClassIn(t *testing.T, module string) {
	t.Helper()
	jmod := jmodOf(module)
	if jmod == "" {
		t.Skip("no JDK with jmods/")
	}
	entries := readJmodEntries(jmod)
	classes := 0
	var failures []string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name, "classes/") || !strings.HasSuffix(entry.Name, ".class") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(entry.Name, "classes/"), ".class")
		if name == "module-info" {
			continue
		}
		classes++
		source, err := Decompile(entry.Read())
		if err != nil {
			failures = append(failures, name+": "+err.Error())
			continue
		}
		if diagnostics := ParseSourceFile(name+".java", source).AsSourceFile().ParseDiagnostics; len(diagnostics) > 0 {
			failures = append(failures, name+": "+diagnostics[0].MessageText)
		}
	}
	if classes < 1000 {
		t.Fatalf("only %d classes read from %s", classes, jmod)
	}
	if len(failures) > 0 {
		t.Errorf("%d of %d classes did not come back as parseable Java: %v",
			len(failures), classes, failures[:min(10, len(failures))])
	}
}

// The oracle the bail contract rests on and the suite did not have: what this
// phase writes has to be Java. Every class of a program is decompiled, the
// whole set is handed back to javac, and the program is run again - a
// reconstruction that does not compile, or that behaves differently, fails
// here. Comparing text against a baseline cannot see either.
var compilesAndRuns = map[string]string{
	// A nested class is declared by the file that names it, and names itself
	// the way source does - a node whose own field is of its own type is the
	// shape that showed the binary name leaking through.
	"Nested": `public class Nested {
  static class Node { int v; Node next; Node(int v) { this.v = v; } int sum() { return v + (next == null ? 0 : next.sum()); } }
  interface Named { String name(); }
  enum Kind { ONE, TWO }
  record Pair(int a, int b) { int total() { return a + b; } }
  static Node chain() { Node head = new Node(1); head.next = new Node(2); return head; }
  public static void main(String[] z) {
    Named named = () -> "n";
    System.out.println(chain().sum() + named.name() + Kind.TWO + new Pair(3, 4).total());
  }
}
`,
	// An inner class is handed the instance it was created against: the field
	// that holds it, the parameter that fills it and the store in front of the
	// `super(..)` are all javac's where the file declares the class, and a
	// field source wrote under that name is not.
	"Holding": `public class Holding {
  int base = 7;
  class Inner {
    Holding this$0;
    int k;
    Inner(int k) { this.k = k; }
    Inner() { this(1); }
    int read() { return this.this$0 == null ? -1 : this.this$0.base; }
    int mine() { return base + k; }
  }
  class Sub extends Inner { Sub(int k) { super(k); } int twice() { return mine() * 2; } }
  public static void main(String[] z) {
    Holding a = new Holding();
    System.out.println(a.new Inner(2).mine() + "" + a.new Inner().mine() + a.new Inner(1).read() + a.new Sub(3).twice());
  }
}
`,
	// An inner class that builds another of its own kind: javac hands the
	// enclosing instance over as the first argument, and source wrote it as
	// the qualifier in front of `new` - or wrote nothing, where a `this(..)`
	// passes the instance the constructor already has.
	"Chained": `public class Chained {
  final int base;
  Chained(int base) { this.base = base; }
  class Step {
    final int n;
    Step(int n) { this.n = n; }
    Step() { this(1); }
    Step next() { return new Step(n + 1); }
    Step first() { return new Chained(base + 10).new Step(n); }
    int total() { return base + n; }
  }
  public static void main(String[] z) {
    Chained c = new Chained(100);
    Step s = c.new Step().next();
    System.out.println(s.total() + "" + s.first().total() + c.new Step(5).total());
  }
}
`,
	// Anonymous classes: a capture, an enclosing instance, one inside another.
	"Anon": `public class Anon {
  int field = 5;
  static Runnable captures(String s) { return () -> System.out.print(s); }
  Runnable outer() { return new Runnable() { public void run() { System.out.print(field); } }; }
  static Runnable nestedAnon(String a) {
    return new Runnable() { public void run() {
      Runnable inner = new Runnable() { public void run() { System.out.print(a); } };
      inner.run(); System.out.print(a);
    } };
  }
  public static void main(String[] z) {
    captures("c").run(); new Anon().outer().run(); nestedAnon("n").run();
    System.out.println();
  }
}
`,
	// The shapes earlier commits reconstructed: an assert, an enum with
	// arguments and a constant body, a pattern switch.
	"Shapes": `enum Op { PLUS("+") { int apply(int a, int b) { return a + b; } }, TIMES("*") { int apply(int a, int b) { return a * b; } };
  final String sym; Op(String sym) { this.sym = sym; } abstract int apply(int a, int b); }
public class Shapes {
  static int checked(int v) { assert v > 0 : "v=" + v; return v; }
  static String kind(Object o) {
    switch (o) { case Integer i -> { return "i" + i; } case String s -> { return "s" + s.length(); } default -> { return "d"; } }
  }
  public static void main(String[] z) {
    System.out.println(Op.PLUS.apply(1, 2) + Op.TIMES.sym + checked(4) + kind(1) + kind("ab") + kind(1.5));
  }
}
`,
}

func TestDecompiledSourceCompilesAndRuns(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	for name, source := range compilesAndRuns {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			classes := filepath.Join(dir, "classes")
			compileWithJavac(t, classes, name, source)
			written, err := filepath.Glob(filepath.Join(classes, "*.class"))
			if err != nil || len(written) == 0 {
				t.Fatalf("javac wrote no classes: %v", err)
			}
			// Every class of the program, the way the CLI reads a directory.
			again := filepath.Join(dir, "again")
			if err := os.MkdirAll(again, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, one := range written {
				// A class javac named for the place it was written - an
				// anonymous class, an enum constant's body - is read back
				// where it was written, and the file of its own is only
				// what is left for a reader who has nothing else. Compiling
				// both would declare the same thing twice.
				if strings.Contains(filepath.Base(one), "$") {
					continue
				}
				text, err := DecompileWith(readFile(t, one), siblingsIn(classes))
				if err != nil {
					t.Fatalf("decompile %s: %v", filepath.Base(one), err)
				}
				at := filepath.Join(again, strings.TrimSuffix(filepath.Base(one), ".class")+".java")
				if err := os.WriteFile(at, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			compileDir(t, again)
			if actual, expected := runJava(t, again, name), runJava(t, classes, name); actual != expected {
				t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
			}
		})
	}
}

// What the reviews of the switch-expression, pattern and erasure work found,
// each compiled with and without a debug table, decompiled with its nested
// classes, compiled again and run. Every one has to compile; one marked
// whole has to come back without a bail and print what the original does.
func TestDecompileWhatTheReviewFound(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	cases := []struct {
		name, source string
		whole        bool
		// tableWhole is whole only with a debug table, which is what says
		// where the variable a switch expression's arm writes lives.
		tableWhole bool
	}{
		// A statement switch is first tried as an expression; a case that
		// declares a local a lambda captures must leave nothing behind when
		// that attempt fails - it once crashed the run.
		{"Rollback", `import java.util.function.*;
public class Rollback {
  static void run(IntSupplier s) { System.out.print(s.getAsInt()); }
  static void f(boolean c, int k) {
    if (c) {
      switch (k) {
        case 1: System.out.print("a"); System.out.print("b"); int x = k * 2; run(() -> x); break;
        default: System.out.print("o");
      }
    }
  }
  public static void main(String[] z) { f(true, 1); f(true, 2); System.out.println(); }
}`, true, false},
		// An arm's local inside a loop is hoisted by its store; declared back in
		// the arm it is effectively final again, two arms' of one name too.
		{"ArmInLoop", `import java.util.*; import java.util.function.*;
public class ArmInLoop {
  static List<Supplier<String>> f(int[] ks) {
    List<Supplier<String>> out = new ArrayList<>();
    for (int k : ks) {
      Supplier<String> s = switch (k) {
        case 1 -> { int j = k * 3; yield () -> "a" + j; }
        case 2 -> { int j = k * 5; yield () -> "b" + j; }
        default -> () -> "c";
      };
      out.add(s);
    }
    return out;
  }
  public static void main(String[] z) { for (Supplier<String> s : f(new int[] {1, 2, 3})) System.out.print(s.get()); System.out.println(); }
}`, false, false},
		// The arm's name stays taken: a variable after the switch hoisted to
		// the top of the body would otherwise be declared over it.
		{"ArmName", `public class ArmName {
  static int f(int k, boolean c) {
    int r = switch (k) { case 1 -> { int j = k + 1; yield j * 2; } case 2 -> { int j = k * 7; yield j - 1; } default -> 0; };
    int j; if (c) j = 1; else j = 2;
    return r + j;
  }
  public static void main(String[] z) { System.out.println(f(1, true) + " " + f(2, false) + " " + f(3, true)); }
}`, false, false},
		// A pattern's variable lives only where its test holds; a later local
		// of the same name in the same slot is another variable.
		{"PatternScope", `public class PatternScope {
  static int g(Object p) { int q = p instanceof String s ? s.length() * 2 : 1; String s = "zz"; return q + s.length(); }
  static int h(Object o) { int q = switch (o) { case String s -> s.length(); default -> 0; }; long x = 7; String s = "zzz"; return q + (int) x + s.length(); }
  static String twice(Object o) {
    StringBuilder sb = new StringBuilder();
    switch (o) { case String s -> sb.append(s); case Integer i -> sb.append(i + 1); default -> sb.append("?"); }
    switch (o) { case String s -> sb.append(" again ").append(s); default -> sb.append(" no"); }
    return sb.toString();
  }
  static int loopArm(Object o) { int n = 0; switch (o) { case String s -> { while (n < s.length()) n++; } default -> n = -1; } return n; }
  public static void main(String[] z) { System.out.println(g("abc") + " " + g(1) + " " + h("abc") + " " + h(1) + " " + twice("x") + twice(4) + " " + loopArm("abc") + loopArm(1)); }
}`, false, false},
		// Only javac's own lowering is a String switch: a hash that is not the
		// label's is a hand-written switch, and a lone surrogate keeps its escape.
		{"Hashes", `public class Hashes {
  static int wrongHash(String s) { String t = s; int i = -1; switch (t.hashCode()) { case 1: if (t.equals("a")) i = 0; break; } switch (i) { case 0: return 10; default: return -5; } }
  static int surrogate(String s) { switch (s) { case "\uD800": return 1; case "\u0000": return 2; default: return 0; } }
  public static void main(String[] z) { System.out.println(wrongHash("a") + " " + surrogate("\uD800") + surrogate("\u0000") + surrogate("?")); }
}`, true, false},
		// A type variable erases to its bound: an inner class of a generic one,
		// through the method's own variable shadowing the class's, and not at
		// all where the bound is a variable these signatures do not declare.
		{"Erasures", `import java.util.function.*;
public class Erasures<X extends Number, U extends Number, T extends U> {
  static class Outer<Y> { class Inner { String v = "inner"; } }
  static <T extends Outer<String>.Inner> Function<T, String> inner() { return new Function<T, String>() { public String apply(T t) { return "got " + t.v; } }; }
  <U extends CharSequence> Function<T, String> shadowed() { return new Function<T, String>() { public String apply(T t) { return "n" + t.intValue(); } }; }
  class Deep { <S extends X> Function<S, String> f() { return new Function<S, String>() { public String apply(S s) { return "v" + s.intValue(); } }; } }
  public static void main(String[] z) {
    Outer<String> o = new Outer<>();
    Erasures<Integer, Integer, Integer> e = new Erasures<>();
    System.out.println(Erasures.<Outer<String>.Inner>inner().apply(o.new Inner()) + " " + e.<String>shadowed().apply(4) + " " + e.new Deep().<Integer>f().apply(7));
  }
}`, false, false},
		// Read by its source name: a lambda parameter cast to a nested class,
		// the instance an inner class's constructor is created against, and
		// the one an anonymous class in a nested class reads.
		{"Names", `import java.util.*;
public class Names {
  static String entries(Map<String, Integer> m) { StringBuilder sb = new StringBuilder(); m.entrySet().forEach(e -> sb.append(e.getKey()).append(e.getValue())); return sb.toString(); }
  int base = 5;
  class Inner { int v; Inner() { v = base + 1; } }
  class Nested { int k = 2; Runnable r() { return new Runnable() { public void run() { System.out.print(k * 3); } }; } }
  public static void main(String[] z) {
    Names n = new Names();
    System.out.print(entries(new TreeMap<>(Map.of("a", 1))) + " " + n.new Inner().v + " ");
    n.new Nested().r().run();
    System.out.println();
  }
}`, true, false},
		// From the review of those fixes. A superclass that is an inner class
		// of the same outer takes the instance implicitly only when it is the
		// constructor's own; another one is source's `other.super()`.
		{"OtherSuper", `public class OtherSuper {
  String name;
  OtherSuper(String n) { name = n; }
  class A { String tag; A() { tag = name; } }
  class B extends A { B(OtherSuper other) { other.super(); System.out.println("B " + tag + " " + name); } }
  public static void main(String[] z) { new OtherSuper("m").new B(new OtherSuper("other")); }
}`, true, false},
		// A pattern's variable that flow scoping keeps past its test, or that
		// its arm assigns, is still that variable: a store to it is not the
		// next variable in the slot.
		{"PatternAssigned", `public class PatternAssigned {
  static int f4(Object o, boolean cond) { if (!(o instanceof Integer n) || n < 0) return -1; if (cond) n = n + 1; return n; }
  static String f5(Object o, int k) { if (!(o instanceof String s) || s.isEmpty()) return "-"; for (int i = 0; i < k; i++) s = s + i; return s; }
  static String f6(Object o) { if (!(o instanceof String s) || s.isEmpty()) return "-"; while (s.length() < 5) s = s + "+"; return s; }
  static String f7(Object o) { if (!(o instanceof String s) || s.isEmpty()) return "-"; String r = ""; for (int i = 0; i < 3; i++) { r += s; s = "x"; } return r; }
  static String f8(Object o) { switch (o) { case String s -> { String r = ""; while (r.length() < 6) { r += s; s = "x"; } return r; } default -> { return "d"; } } }
  public static void main(String[] z) {
    System.out.println(f4(3, true) + " " + f4(3, false) + " " + f4("x", true) + " " + f5("a", 3) + f5("b", 0) + f5(1, 1) + " " + f6("ab") + f6(2) + " " + f7("ab") + " " + f8("ab") + f8(1));
  }
}`, true, false},
		// A variable an arm writes but declared outside it is read after the
		// switch: its declaration stays where it is.
		{"ArmWritesOuter", `public class ArmWritesOuter {
  static int g(int[] ks) {
    int s = 0;
    for (int k : ks) {
      int y;
      int x = switch (k) { case 1 -> { y = 5; yield 1; } case 2 -> { y = 7; yield 2; } default -> throw new IllegalStateException(); };
      s += y * x;
    }
    return s;
  }
  public static void main(String[] z) { System.out.println(g(new int[] {1, 2, 1})); }
}`, false, true},
		// From the review of those. Without a debug table, a store under the
		// test that binds a pattern is the pattern's variable only when it
		// shares a read with it: after a try the test sits in, javac reuses
		// the slot. A finally's cleanup, written from the copy that rethrows,
		// reads nothing after its store, and there being under the binding is
		// what counts. A case label's variable assigned on one branch of its
		// arm is still one variable.
		{"PatternSlot", `public class PatternSlot {
  static void p(Object x) { System.out.print("O" + x); }
  static void p(String x) { System.out.print("S" + x); }
  static String inFinally(Object o, int k) {
    if (!(o instanceof String s) || s.isEmpty()) return "-";
    while (s.length() < k) { try { p(s); } finally { s = s + "!"; } }
    return "done";
  }
  static String onABranch(Object o, boolean c) { switch (o) { case String s -> { if (c) s = s + "!"; return s; } default -> { return "d"; } } }
  public static void main(String[] z) {
    System.out.println(inFinally("x", 3) + inFinally("", 1) + " " + onABranch("a", true) + onABranch("b", false) + onABranch(1, true));
  }
}`, true, false},
		// A store under the test with no read in common is the next variable in
		// the slot - after a try or an if the test sat in - or the pattern's own
		// replacing its value. Written as a variable of its own both run the
		// same, unless a later store is the pattern's own: that one would be
		// taken for the new variable's, and is refused.
		{"PatternSlotAfterTry", `public class PatternSlotAfterTry {
  static void afterTry(Object o) {
    try { if (!(o instanceof String s) || s.isEmpty()) return; System.out.print(s); } catch (RuntimeException e) { return; }
    String t = "after";
    System.out.print(t);
  }
  public static void main(String[] z) { afterTry("x"); System.out.println(); }
}`, true, false},
		{"PatternSlotAfterIf", `public class PatternSlotAfterIf {
  static void afterIf(Object o, boolean flag) {
    if (flag) { if (!(o instanceof String s) || s.isEmpty()) return; System.out.print(s); } else { return; }
    String t = "after";
    Runnable r = () -> System.out.print(t);
    r.run();
  }
  public static void main(String[] z) { afterIf("y", true); System.out.println(); }
}`, true, false},
		{"PatternSlotJoined", `public class PatternSlotJoined {
  static void log(Object o) { System.out.print(o + " "); }
  static void f(Object o, int k) {
    if (o instanceof String s && !s.isEmpty()) { for (int i = 0; i < 3; i++) { log(s); if (k > 0) s = "dead"; s = "a" + i; } }
  }
  public static void main(String[] z) { f("q", 1); f("q", 0); System.out.println(); }
}`, false, false},
		// An arm's own variable inside a loop is hoisted by its first store;
		// a later variable of the same name in the slot is another one.
		{"ArmOwnInLoop", `public class ArmOwnInLoop {
  static int e(int[] ks) {
    int s = 0;
    for (int k : ks) {
      int x = switch (k) { case 1 -> { int y = k * 2; yield y + 1; } default -> 0; };
      int y = x * 3;
      Runnable r = () -> System.out.print("y" + y);
      r.run();
      s += y;
    }
    return s;
  }
  public static void main(String[] z) { System.out.println(" " + e(new int[] {1, 2, 1})); }
}`, false, true},
		// From the review of those. A pattern's variable assigned in a try is
		// read by the catch, the finally or the code after the try, through
		// the way out an exception takes - and the read is shared all the
		// same. A finally that assigns it a value of another type still
		// assigns it.
		{"PatternThroughExceptions", `public class PatternThroughExceptions {
  static void boom() { throw new IllegalStateException(); }
  static void boomOn(String s) { if (s.length() > 1) throw new IllegalStateException(); }
  static void inCatch(Object o) { if (!(o instanceof String s) || s.isEmpty()) return; try { s = s + "!"; boom(); } catch (RuntimeException e) { System.out.print(s); } }
  static void inFinally(Object o) { if (!(o instanceof String s) || s.isEmpty()) return; try { s = s + "!"; boomOn(s); } finally { System.out.print(s); } }
  static void afterTry(Object o) { if (!(o instanceof String s) || s.isEmpty()) return; try { s = s + "!"; boom(); } catch (RuntimeException e) { } System.out.print(s); }
  static int toNull(Object o) { if (!(o instanceof String s) || s.isEmpty()) return -1; int n = 0; while (s != null) { try { n++; } finally { s = null; } } return n; }
  static int wider(Object o) { if (!(o instanceof CharSequence s) || s.isEmpty()) return -1; int n = 0; while (s.length() < 4) { try { n++; } finally { s = s + "!"; } } return n; }
  public static void main(String[] z) {
    inCatch("x"); inCatch(1);
    try { inFinally("y"); } catch (RuntimeException e) { System.out.print("E"); }
    afterTry("z");
    System.out.println(" " + toNull("x") + toNull(1) + " " + wider("x") + wider(1));
  }
}`, true, false},
		// A variable declared before the switch is in scope where the arms
		// meet - by a row the last arm's store opened and that runs through
		// the merge - while an arm's own one is not, even with a later
		// variable of its name.
		{"ArmScopes", `public class ArmScopes {
  static int both(int[] ks) { int s = 0; for (int k : ks) { int y; int x = switch (k) { case 1 -> { y = 5; yield 1; } default -> { y = 7; yield 2; } }; s += y * x; } return s; }
  static int last(int[] ks) { int s = 0; for (int k : ks) { int y; int x = switch (k) { case 1 -> { y = 5; yield 1; } default -> y = 7; }; s += y * x; } return s; }
  static int later(int[] ks) {
    int s = 0;
    for (int k : ks) {
      int x = switch (k) { case 1 -> { int y = k * 2; yield y + 1; } default -> 0; };
      int y;
      if (x >= 0) { y = x * 3; } else { throw new IllegalStateException(); }
      Runnable r = () -> System.out.print("y" + y);
      r.run();
      s += y;
    }
    return s;
  }
  public static void main(String[] z) { int[] ks = {1, 2, 1}; System.out.println(" " + both(ks) + " " + last(ks) + " " + later(ks)); }
}`, false, true},
		// From the review of those. A finally's cleanup is decided by the copy
		// of it on the way off the range: a variable there that reuses an
		// ended pattern's slot is another one. A store into the pattern's
		// variable followed by another store in the same block still reaches
		// the handler with its value, and a catch's handler is guarded by the
		// finally around it too.
		{"FinallyCopies", `public class FinallyCopies {
  static void log(CharSequence c) { System.out.print("CS:" + c + " "); }
  static void boomOn(String s) { if (s.length() > 1) throw new IllegalStateException(); }
  static void twice(Object o) { if (!(o instanceof String s) || s.isEmpty()) return; try { s = s + "!"; boomOn(s); s = s + "?"; } catch (RuntimeException e) { System.out.print(s); } }
  static void catchInFinally(Object o) {
    if (!(o instanceof String s) || s.isEmpty()) return;
    try { boomOn(s); } catch (IllegalStateException e) { s = s + "!"; throw new RuntimeException(s); } finally { System.out.print("[" + s + "]"); }
  }
  // A finally's cleanup stores on the way off the range too, where it is
  // not written: a read after the statement is reached through that store.
  static String plain(String a) { String s; try { log(a); } finally { s = a + "!"; } return s; }
  public static void main(String[] z) {
    System.out.print(plain("q") + " ");
    twice("x"); twice(1);
    catchInFinally("x");
    try { catchInFinally("yy"); } catch (RuntimeException e) { System.out.print(e.getMessage()); }
    System.out.println();
  }
}`, true, false},
		// Under the test that binds a pattern, with no read in common, a store
		// of another type is the pattern's variable or the next one in its
		// slot - which decides an overload: what the bytecode does not say is
		// refused, not guessed. Each on its own, so one written back has to
		// run as the original does.
		{"UndecidedOther", `public class UndecidedOther {
  static void log(CharSequence c) { System.out.print("CS:" + c + " "); }
  static void log(StringBuilder c) { System.out.print("SB:" + c + " "); }
  static void boomOn(String s) { if (s.length() > 1) throw new IllegalStateException(); }
  static void foo() { }
  static int other(Object o) {
    int r = 0;
    { if (!(o instanceof CharSequence s) || s.isEmpty()) return -1; r = s.length(); }
    StringBuilder v;
    try { r++; } finally { v = new StringBuilder("n" + r); log(v); }
    return r;
  }
  public static void main(String[] z) { System.out.println(other("abc") + " " + other(1)); }
}`, false, false},
		{"UndecidedReassigned", `public class UndecidedReassigned {
  static void log(CharSequence c) { System.out.print("CS:" + c + " "); }
  static void log(StringBuilder c) { System.out.print("SB:" + c + " "); }
  static void boomOn(String s) { if (s.length() > 1) throw new IllegalStateException(); }
  static void foo() { }
  static void reassigned(Object o) {
    if (!(o instanceof CharSequence s) || s.isEmpty()) return;
    try { foo(); } finally { s = new StringBuilder("x").append(s); }
    log(s);
  }
  public static void main(String[] z) { reassigned("a"); System.out.println(); }
}`, false, false},
		{"UndecidedBranching", `public class UndecidedBranching {
  static void log(CharSequence c) { System.out.print("CS:" + c + " "); }
  static void log(StringBuilder c) { System.out.print("SB:" + c + " "); }
  static void boomOn(String s) { if (s.length() > 1) throw new IllegalStateException(); }
  static void foo() { }
  static String branching(Object o, int k) {
    if (o instanceof String s && !s.isEmpty()) { try { boomOn(s); } finally { if (k > 0) s = s + "?"; } return s; }
    return "-";
  }
  public static void main(String[] z) { System.out.println(branching("y", 1) + branching("z", 0)); }
}`, false, false},
		// From the review of those. A finally's cleanup that branches is one
		// block in each copy on the ways off its range, which hides whether a
		// store in it runs; read from the instructions themselves, its copies
		// say where the value goes - for a pattern's variable and any other.
		// A catch beside the one that assigns a pattern's variable reads the
		// old value, through the way out the exception takes.
		{"BranchingCleanups", `public class BranchingCleanups {
  static void log(Object o) { System.out.print("O:" + o + " "); }
  static void foo() { }
  static void inLoop(Object o, int k) {
    if (o instanceof String s && !s.isEmpty()) { for (int i = 0; i < 3; i++) { log(s); try { foo(); } finally { if (k > 0) s = "a" + i; } } }
  }
  static void plain(int k) {
    CharSequence v = "init";
    for (int i = 0; i < 3; i++) { try { foo(); } finally { if (k > 0) v = "a"; } log(v); v = new StringBuilder("sb" + i); }
  }
  static void before(int k) {
    CharSequence v = "init";
    try { foo(); } finally { if (k > 0) foo(); v = "a"; }
    int i = 0;
    while (true) { log(v); if (++i >= 3) break; v = new StringBuilder("sb" + i); }
  }
  public static void main(String[] z) { inLoop("q", 1); inLoop("q", 0); plain(0); plain(1); before(0); before(1); System.out.println(); }
}`, true, false},
		{"SiblingCatch", `public class SiblingCatch {
  static void boom(int k) { if (k > 0) throw new IllegalStateException("ise"); if (k < 0) throw new RuntimeException("re"); }
  static void f(Object o, int k) {
    if (o instanceof String s && !s.isEmpty()) {
      try { boom(k); } catch (IllegalStateException e) { s = "x"; System.out.print("A " + s); } catch (RuntimeException e) { System.out.print("B " + s); }
    }
  }
  public static void main(String[] z) { f("q", 1); f("q", -1); f("q", 0); f(1, 1); System.out.println(); }
}`, false, false},
		// From the review of those. Two finallys that begin at one place both
		// end where the outer cleanup's copy goes on: the outer one is the one
		// whose range holds the inner one's handler. A parameter reassigned in
		// a try still holds its value in the handler. A pattern's variable
		// reassigned in a straight line, or bound again on the next turn, is
		// renamed safely; only a later store that is the pattern's own - in
		// the code or in a finally's copies - refuses it.
		{"NestedFinallys", `public class NestedFinallys {
  static void log(Object o) { System.out.print(o + " "); }
  static void f(int k) {
    try { try { log("body"); if (k > 0) throw new IllegalStateException(); } catch (IllegalStateException e) { log("catch"); } finally { log("inner"); } } finally { log("outer"); }
  }
  static int parse(String s) { try { s = s.trim(); return Integer.parseInt(s); } catch (NumberFormatException e) { log("bad:" + s); return -1; } }
  static String twice(Object o) { if (!(o instanceof String s) || s.isEmpty()) return "-"; s = s.trim(); s = s.toUpperCase(); return s; }
  static void again(Object[] os) { for (Object o : os) { if (o instanceof String s && !s.isEmpty()) { log(s); s = s + "!"; log(s); } } }
  public static void main(String[] z) {
    f(0); f(1);
    System.out.println(parse(" 7 ") + " " + parse("x") + " " + twice(" ab ") + twice(""));
    again(new Object[] {"a", "", "b"});
    System.out.println();
  }
}`, true, false},
		{"FinallyStoreJoined", `public class FinallyStoreJoined {
  static void log(Object o) { System.out.print(o + " "); }
  static void boom(int k) { if (k > 9) throw new IllegalStateException(); }
  static void f(Object o, int k) {
    if (o instanceof String s && !s.isEmpty()) { for (int i = 0; i < 3; i++) { log(s); try { boom(k); } finally { if (k > 0) s = "dead"; } s = "a" + i; } }
  }
  public static void main(String[] z) { f("q", 1); f("q", 0); System.out.println(); }
}`, false, false},
		// Without a debug table a variable is declared as what was stored in
		// it, which can be narrower than what source declared: passed to an
		// overloaded method it is written as the type the call was compiled
		// against, so javac binds the same overload.
		{"GuessedArguments", `public class GuessedArguments {
  static void log(Object o) { System.out.print("O:" + o + " "); }
  static void log(CharSequence o) { System.out.print("CS:" + o + " "); }
  static CharSequence mk() { return "m"; }
  static void f() { CharSequence s = mk(); Object x = s; log(x); log(s); }
  static class Base { Base(Object o) { System.out.print("BO "); } Base(CharSequence o) { System.out.print("BC "); } void hi() { } }
  static void g() { Object x = mk(), y = mk(); Base b = new Base(x) { void hi() { System.out.print("hi " + y + " "); } }; b.hi(); }
  public static void main(String[] z) { f(); g(); System.out.println(); }
}`, true, false},
		// From the review of those. A library method keeps its type arguments,
		// so a guessed variable passed to one is not cast to the erased type
		// the call was compiled against. A finally whose ways out go to a
		// loop's end and on to the rest of the body ends where the latter
		// copy goes on - the rest of the body is not the try's.
		{"LibraryArguments", `import java.util.*;
public class LibraryArguments {
  enum Color { RED, GREEN }
  static int cmp(Color a, Color b) { Color x = a; return x.compareTo(b); }
  static String joined(String a, String b) { String x = a; return String.join(",", List.of(x, b)); }
  static String orElse(String a, String def) { String d = def; return Optional.ofNullable(a).orElse(d); }
  public static void main(String[] z) { System.out.println(cmp(Color.RED, Color.GREEN) + " " + joined("a", "b") + " " + orElse(null, "d")); }
}`, true, false},
		{"FinallyBreakInLoop", `public class FinallyBreakInLoop {
  static String s = "init";
  static void f(int k) {
    for (int i = 0; i < 2; i++) { try { if (k == 0) break; } finally { s = "fin" + k; } System.out.print(s + " "); }
  }
  public static void main(String[] z) { for (int k = 0; k < 3; k++) f(k); System.out.println(); }
}`, true, false},
		// From the review of those. A method this file declares is cast to
		// also where the call names a subclass or implementation that
		// inherits it. A try with a catch and a finally as the last
		// statement of a loop ends at the copy that goes on, not past it.
		{"InheritedArguments", `public class InheritedArguments {
  static class Base { void log(Object o) { System.out.print("O:" + o + " "); } void log(CharSequence o) { System.out.print("C:" + o + " "); } }
  static class Sub extends Base { void g(CharSequence s) { Object x = s; log(x); } }
  interface I { default void m(Object o) { System.out.print("IO:" + o + " "); } default void m(CharSequence o) { System.out.print("IC:" + o + " "); } }
  static class C implements I { }
  static void h(CharSequence s) { Object x = s; new C().m(x); }
  public static void main(String[] z) { new Sub().g("s"); h("t"); System.out.println(); }
}`, true, false},
		{"TryCatchFinallyEndsLoop", `public class TryCatchFinallyEndsLoop {
  static void work(int i) { if (i == 3) throw new IllegalStateException(); System.out.print("w" + i + " "); }
  public static void main(String[] z) {
    int i = 0;
    while (i < 5) { i++; try { work(i); } catch (IllegalStateException e) { System.out.print("caught "); break; } finally { System.out.print("f" + i + " "); } }
    System.out.println();
  }
}`, true, false},
		{"TryInLoopInFinallyBody", `public class TryInLoopInFinallyBody {
  static void work(int i, int j) { if ((i + j) % 3 == 0) throw new IllegalStateException(); System.out.print("w" + i + j + " "); }
  public static void main(String[] z) {
    int i = 0;
    while (i < 4) {
      i++;
      try {
        int j = 0;
        while (j < 3) { j++; if (j == 2) continue; try { work(i, j); } catch (IllegalStateException e) { System.out.print("c" + j + " "); } }
        if (i == 3) break;
      } finally { System.out.print("f" + i + " "); }
    }
    System.out.println();
  }
}`, true, false},
		// An anonymous class inside another reads what the outer one
		// captured, and the fields of the class around both, through the
		// outer one's instance - which javac 21 does for a capture too.
		{"ThroughEnclosingAnonymous", `public class ThroughEnclosingAnonymous {
  String name = "M";
  Runnable outer(String a, int n) {
    return new Runnable() {
      public void run() {
        Runnable mid = new Runnable() {
          public void run() {
            Runnable in = new Runnable() { public void run() { System.out.print(name + a + n + "!"); } };
            in.run();
            System.out.print(a);
          }
        };
        mid.run();
      }
    };
  }
  public static void main(String[] z) { new ThroughEnclosingAnonymous().outer("v", 3).run(); System.out.println(); }
}`, true, false},
	}
	for _, c := range cases {
		for _, debug := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/debug=%v", c.name, debug), func(t *testing.T) {
				dir := t.TempDir()
				classFile := compileWithJavacFlags(t, dir, c.name, c.source, "", debug)
				source, err := DecompileWith(readFile(t, classFile), siblingsIn(dir))
				if err != nil {
					t.Fatalf("decompile: %v", err)
				}
				if (c.whole || c.tableWhole && debug) && strings.Contains(source, "/* cappu:") {
					t.Errorf("expected no bail:\n%s", source)
				}
				again := filepath.Join(dir, "again")
				compileWithJavac(t, again, c.name, source)
				if strings.Contains(source, "/* cappu:") {
					return
				}
				if actual, expected := runJava(t, again, c.name), runJava(t, dir, c.name); actual != expected {
					t.Errorf("the decompiled class runs differently: %q vs %q\n%s", actual, expected, source)
				}
			})
		}
	}
}

// A signature-polymorphic call is linked against the descriptor its call
// site writes, which javac takes from the static type of each argument and
// from the cast around the call: an argument passed as a supertype keeps that
// type, as does a call returning its class's type variable and a conditional,
// a lambda the interface it was cast to, one cast to an intersection the type
// it erases to, and a value cast first to Object and then to its type keeps
// the Object. Lost, the program still compiles, but invokeExact and an exact
// VarHandle throw WrongMethodTypeException. An anonymous class is passed as
// it is: its type has no name; a top-level class with a `$` in its name has
// one, and so does an anonymous class's own `this` though its file knows it
// by one. With and without the debug table: without it a local declared
// Object is declared as what was stored in it, which a lambda capturing it
// sees too, for the descriptor and for the overload a call binds - and an int
// stored a char is declared a char, which it prints as. A captured primitive
// whose type is the one javac declared is as sure as it was.
func TestDecompileKeepsTheDescriptorOfASignaturePolymorphicCall(t *testing.T) {
	const made = `public class Made$1 {}
`
	const source = `import java.lang.invoke.*;
public class Exact {
  interface Thrower { String get() throws Throwable; }
  static class Sub extends Made$1 {}
  static String take(Made$1 m) { return "m"; }
  static String ser(java.io.Serializable s) { return "s"; }
  static String str() { return "t"; }
  static String log(Object o) { return "lo" + o; }
  static String log(CharSequence c) { return "lc" + c; }
  static Object field;
  static String id(Object o) { return "o" + o; }
  static String cs(CharSequence c) { return "c" + c; }
  static Object obj() { return "x"; }
  static String run(Runnable r) { r.run(); return "r"; }
  public static void main(String[] args) throws Throwable {
    MethodHandles.Lookup l = MethodHandles.lookup();
    MethodHandle id = l.findStatic(Exact.class, "id", MethodType.methodType(String.class, Object.class));
    MethodHandle cs = l.findStatic(Exact.class, "cs", MethodType.methodType(String.class, CharSequence.class));
    MethodHandle obj = l.findStatic(Exact.class, "obj", MethodType.methodType(Object.class));
    MethodHandle run = l.findStatic(Exact.class, "run", MethodType.methodType(String.class, Runnable.class));
    VarHandle f = l.findStaticVarHandle(Exact.class, "field", Object.class).withInvokeExactBehavior();
    String s = "a";
    Object x = "b";
    System.out.println((String) id.invokeExact((Object) s));
    System.out.println((String) id.invokeExact(x));
    System.out.println((String) cs.invokeExact((CharSequence) s));
    System.out.println((String) (Object) obj.invokeExact());
    System.out.println((String) run.invokeExact((Runnable) () -> {}));
    f.set((Object) s);
    System.out.println(f.compareAndSet((Object) s, (Object) "c") + " " + field);
    boolean flag = args.length == 0;
    CharSequence c1 = "c1", c2 = "c2";
    System.out.println((String) id.invokeExact((Object) java.util.List.of("g").get(0)));
    System.out.println((String) cs.invokeExact((CharSequence) (flag ? c1 : c2)));
    System.out.println((String) cs.invokeExact((CharSequence) ((CharSequence) obj() == null ? "a" : "b")));
    System.out.println((String) id.invoke(new Object() { public String toString() { return "anon"; } }));
    MethodHandle take = l.findStatic(Exact.class, "take", MethodType.methodType(String.class, Made$1.class));
    System.out.println((String) take.invokeExact((Made$1) new Sub()));
    MethodHandle ser = l.findStatic(Exact.class, "ser", MethodType.methodType(String.class, java.io.Serializable.class));
    System.out.println((String) ser.invokeExact((java.io.Serializable & Runnable) () -> {}));
    MethodHandle str = l.findStatic(Exact.class, "str", MethodType.methodType(String.class));
    MethodHandle ss = l.findStatic(Exact.class, "id", MethodType.methodType(String.class, Object.class)).asType(MethodType.methodType(String.class, String.class));
    System.out.println((String) ss.invokeExact((String) str.invokeExact()));
    Thrower captured = () -> (String) id.invokeExact(x);
    System.out.println(captured.get());
    java.util.function.Supplier<String> bound = () -> log(x);
    System.out.println(bound.get());
    System.out.println(new Object() {
      volatile int n;
      public String toString() {
        try {
          VarHandle vh = MethodHandles.lookup().findVarHandle(getClass(), "n", int.class);
          return "n" + vh.compareAndSet(this, 0, 5);
        } catch (ReflectiveOperationException e) { return "f"; }
      }
    });
    int i = s.charAt(0);
    Runnable printed = () -> System.out.println(i);
    printed.run();
    int n = args.length;
    int big = args.length + 4;
    java.util.function.BooleanSupplier compared = () -> n == (big > 3 ? 1 : 0);
    System.out.println(compared.getAsBoolean());
  }
}
`
	for _, flags := range [][]string{nil, {"-g"}} {
		sources := roundTripWithFlags(t, "Exact", map[string]string{"Made$1.java": made, "Exact.java": source}, flags, "Made$1")
		wantNoText(t, sources["Exact"], "(String) (String)")
	}
}
