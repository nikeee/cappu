package compiler

// Port of src/compiler/decompile.ts.
//
// `cappu decompile`, phases 1.3 to 1.10 (nikeee/cappu#43): reconstruct Java
// source from bytecode. A symbolic stack interpreter walks a method's basic
// blocks and turns them back into expressions and statements, with the control
// flow structured into `if`/`else`, `&&`/`||`, `?:`, the loop forms, method
// calls, `try`/`catch`, array initializers, string concatenation and `switch`;
// anything that needs a `finally` or an invokedynamic that is not a
// concatenation (later phases) renders as its disassembly plus a
// `throw new UnsupportedOperationException(...)`, so the output is always
// compilable Java.
//
// The text is deliberately rough - callers run it through the formatter
// (internal/cli/decompile.go), which is why this file stays free of a
// dependency on internal/format.
//
// Only the class shape is reconstructed, not the declaration forms that carry
// generated members: an enum keeps its keyword but loses its constants (they
// live in <clinit>) and an obfuscated or non-javac class file can still produce
// something javac would reject. Those are later phases; the bail-out body keeps
// the *method* level honest, not the type level.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// notDecompilable is reported per method when the body is beyond this phase; it
// never escapes DecompileClass. cut is the innermost statement it came out of,
// which the body can be written again without (statementAt).
type notDecompilable struct {
	reason string
	cut    *regionCut
}

func (e *notDecompilable) Error() string { return e.reason }

func bail(format string, a ...any) error { return &notDecompilable{reason: fmt.Sprintf(format, a...)} }

// --- expressions ---------------------------------------------------------------------

// Java operator precedence, high binds tighter. Only the levels straight-line
// code can produce are listed.
const (
	precTernary = 2
	// precAssign: an assignment used as a value binds looser than everything else.
	precAssign  = 1
	precLor     = 3
	precLand    = 4
	precOr      = 5
	precXor     = 6
	precAnd     = 7
	precEq      = 8
	precRel     = 9
	precShift   = 10
	precAdd     = 11
	precMul     = 12
	precUnary   = 14
	precPrimary = 15
)

// logicKind names the structured form of a boolean expression, kept alongside
// its text so negate can flip the operator instead of wrapping everything in a
// `!`: the bytecode branches on the *inverse* of what the source said, so every
// condition is negated exactly once on the way back.
type logicKind int

const (
	logicCompare logicKind = iota
	logicAnd
	logicOr
	logicNot
)

type logicNode struct {
	Kind  logicKind
	Left  *expr
	Right *expr
	Op    string
	// Unordered marks a comparison of floats or doubles, which is false when
	// an operand is NaN whichever way round it is written: negating an
	// ordering wraps it in a `!`, as `!(x < y)` is not `x >= y`.
	Unordered bool
}

// patternTest is an `instanceof` as a type pattern may begin: the type it
// tests, how the value under test reads, and the whole test as it was written -
// which is what the binding is added to once it is found.
type patternTest struct {
	Type    string
	Operand string
	Term    string
}

// comparedPair are the operands of an lcmp/fcmp/dcmp, which has no source form
// of its own: the comparison it feeds is what source wrote.
type comparedPair struct {
	Left  expr
	Right expr
	// OnNaN is what the fcmp/dcmp yields when an operand is NaN: -1 for the
	// `l` form, 1 for the `g` one. lcmp has no NaN, and 0.
	OnNaN int
}

// expr is a reconstructed value: its source text, how tightly it binds, and its
// Java type (used to declare locals).
type expr struct {
	Text  string
	Prec  int
	Type  string
	Logic *logicNode
	// AsInt is the int form of a value javac materialized as `1`/`0`: written
	// back as the condition itself, which is a boolean, so a use that wants a
	// number has to get the ternary again (`array[c ? 1 : 0]`).
	AsInt    string
	Compared *comparedPair
	// Pattern is set on an `instanceof`, which is where a type pattern begins:
	// `o instanceof X x` tests and binds, and javac writes the binding as a
	// cast and a store in the block the test guards.
	Pattern *patternTest
	// AssertionFlag is set on a read of the synthetic field javac tests an
	// `assert` against, which is the only read that writes one back.
	AssertionFlag bool
	// Lambda is set on a lambda: it has no type of its own, so it needs the
	// interface named wherever the context does not say it (a return type the
	// interface erased to `Object`, for one).
	Lambda bool
	// Effects marks a value that does something when it runs - a call. Dropping
	// it has to keep it as a statement, and nothing may write it twice.
	Effects bool
	// Allocated is set on a `new` of a class: it is of the class it names, not
	// of what a generic method's call returns.
	Allocated bool
	// Qualified is set on a `new` through an instance (`o.new In()`), which is
	// of that instance's type: Raw tells whether the text names it raw.
	Qualified bool
	// Raw is set on a call or a field read whose declaration, as the text
	// reads it, names a class with type parameters without type arguments,
	// also on a call whose type arguments javac infers from nothing in
	// the text (rawSource), on the read of a `this$0` or a `val$x` a class
	// decompiled on its own declares raw (rawSynthetic), on a `new` through
	// an instance the text names raw (construct), and on a call that returns
	// a class with type parameters of a method a class with type parameters
	// declares, through a receiver the text names raw (namedRaw), or of
	// any method, taking an argument by unchecked conversion: javac erases
	// the members of what it reads.
	Raw bool
	// Unchecked is Raw of the declaration as source read it, not as the text
	// declares a member of a class this file writes, erased, nor where the
	// text names the receiver or an argument raw and source did not: passed
	// where a parameter has type arguments, source passed it by unchecked
	// conversion, and javac erased what that call returns, which a cast with
	// type arguments would not.
	Unchecked bool
	// CastRaw is set on a Raw call that returns its method's own type
	// variable, or a type whose type arguments name it, which no parameter
	// does (inferredFromNothing): a whole program writes the method's
	// class erased, and the call returns raw, but beside the original class
	// files javac infers the variable's bound. As a receiver it is cast
	// to its class, raw, which source reached members through, so may this
	// class; as an outer instance where this class may name it (rawInText).
	CastRaw bool
	// Anonymous is the class javac wrote for a `new Iface() { .. }`, which
	// source reads its members off: the expression is of it, Type names the
	// type it extends or implements.
	Anonymous string
	// Pending is the id of the object `new` left on the stack, which is not a
	// value until its constructor has run. Every copy carries the same id, so
	// the call can put `new C(...)` in all of their places at once. Zero means
	// the value is not one.
	Pending int
	// Shared marks the copies a `dup` made of a receiver (or of an array and
	// its index) that cannot be written twice: only the read-modify-write of
	// a compound assignment may consume them, where the text is written once.
	Shared int
	// ReadOf is the Shared id of the receiver a field or element read came from.
	ReadOf int
	// Bin is the operation a binary expression was built from, kept for a
	// compound assignment to recognise `x op rhs`.
	Bin *binaryNode
	// Inner is the value a narrowing conversion wraps.
	Inner *expr
	// Cast is set on a checkcast and on the cast a signature-polymorphic
	// call's descriptor puts around it: stored into a variable that has held
	// only null, the cast's type is what to try first - a use may still say
	// better - and passed to such a call, its type is sure.
	Cast bool
	// Polymorphic is set on a signature-polymorphic call declared to return
	// Object. Cast as it is, it would be linked as returning the cast's type,
	// so the cast keeps an `(Object)` between: `(String) (Object) mh.invoke()`.
	Polymorphic bool
	// Dup marks the two copies a `dup` (`dup_x1` under a receiver) made of a
	// field's value: the one stored back plus or minus one, and the one left
	// on the stack, which is then the old value `f++` yields.
	Dup int
	// Arms are a conditional's two values: a variable with an open type read
	// in one is typed by what the conditional is asked for.
	Arms *[2]expr
	// Choice is the condition of a conditional, kept to render it again when a
	// local in it retypes. A boolean one is negated in its arms: `!(c ? a : b)`
	// is `c ? !a : !b`.
	Choice *expr
	// Untyped is set on a conditional whose reference arms are of different
	// types: the type is their least upper bound, which needs a class hierarchy
	// this has not got. Where the value is target-typed (a return, an argument,
	// a typed variable) that does not matter; a variable typed from it cannot be.
	Untyped bool
	// Init is the array creation javac may still be filling in: `{1, 2, 3}` is a
	// `new int[3]` that is duplicated once per element and written through.
	// Every copy carries the same id, and the elements written so far are what
	// the literal gets rendered from once it is full.
	Init *arrayInit
}

type arrayInit struct {
	ID int
	// Prefix is `new int[]` for an `int[3]`, so the literal is Prefix + `{...}`.
	Prefix   string
	Element  string
	Length   int
	Elements []string
}

func primary(text, typ string) expr { return expr{Text: text, Prec: precPrimary, Type: typ} }

// at renders e parenthesized when it binds looser than the context needs.
func at(e expr, minimum int) string {
	if e.Prec < minimum {
		return "(" + e.Text + ")"
	}
	return e.Text
}

type binaryNode struct {
	Left, Right expr
	Op          string
}

func binaryExpr(left expr, operator string, right expr, prec int, typ string) expr {
	// Every operator here is left-associative, so the right operand needs one
	// more level to keep `a - (b - c)` from losing its parentheses.
	return expr{
		Text: at(left, prec) + " " + operator + " " + at(right, prec+1), Prec: prec, Type: typ,
		Bin: &binaryNode{Left: left, Right: right, Op: operator},
	}
}

// comparePrec reports where an operator binds: `==` and `!=` sit one level
// below the relational operators.
func comparePrec(op string) int {
	if op == "==" || op == "!=" {
		return precEq
	}
	return precRel
}

// foldComparison evaluates two integer literals compared, which only a constant
// condition produces.
func foldComparison(left expr, op string, right expr) (bool, bool) {
	a, err := strconv.Atoi(left.Text)
	if err != nil {
		return false, false
	}
	b, err := strconv.Atoi(right.Text)
	if err != nil {
		return false, false
	}
	switch op {
	case "==":
		return a == b, true
	case "!=":
		return a != b, true
	case "<":
		return a < b, true
	case "<=":
		return a <= b, true
	case ">":
		return a > b, true
	default:
		return a >= b, true
	}
}

func compareExpr(left expr, op string, right expr) expr {
	// `while (true)` is a test against a constant to a compiler that does not
	// fold it, and `1 != 0` is not what anyone wrote.
	if folded, ok := foldComparison(left, op, right); ok {
		if folded {
			return primary("true", "boolean")
		}
		return primary("false", "boolean")
	}
	prec := comparePrec(op)
	return expr{
		Text:  at(left, prec+1) + " " + op + " " + at(right, prec+1),
		Prec:  prec,
		Type:  "boolean",
		Logic: &logicNode{Kind: logicCompare, Left: &left, Right: &right, Op: op},
	}
}

// unorderedCompare is compareExpr for floats or doubles (logicNode.Unordered).
func unorderedCompare(left expr, op string, right expr) expr {
	compared := compareExpr(left, op, right)
	if compared.Logic != nil {
		compared.Logic.Unordered = true
	}
	return compared
}

func logicalExpr(kind logicKind, left, right expr) expr {
	prec, operator := precLor, "||"
	if kind == logicAnd {
		prec, operator = precLand, "&&"
	}
	return expr{
		Text:  at(left, prec) + " " + operator + " " + at(right, prec+1),
		Prec:  prec,
		Type:  "boolean",
		Logic: &logicNode{Kind: kind, Left: &left, Right: &right},
	}
}

func notExpr(value expr) expr {
	if value.Text == "true" {
		return primary("false", "boolean")
	}
	if value.Text == "false" {
		return primary("true", "boolean")
	}
	return expr{
		Text:  "!" + at(value, precUnary),
		Prec:  precUnary,
		Type:  "boolean",
		Logic: &logicNode{Kind: logicNot, Left: &value},
	}
}

var flippedComparison = map[string]string{
	"==": "!=", "!=": "==", "<": ">=", ">=": "<", ">": "<=", "<=": ">",
}

// negate renders `!e` the way source would have: a comparison flips its
// operator and a `&&`/`||` goes through De Morgan, because the bytecode always
// carries the negated form of what was written.
func negate(e expr) expr {
	if e.Choice != nil && e.Arms != nil && e.Type == "boolean" {
		if flipped, ok := ternaryExpr(*e.Choice, negate(e.Arms[0]), negate(e.Arms[1])); ok && flipped.Arms != nil {
			flipped.Choice = e.Choice
			return flipped
		}
	}
	if e.Logic == nil {
		return notExpr(e)
	}
	switch e.Logic.Kind {
	case logicCompare:
		if e.Logic.Unordered && e.Logic.Op != "==" && e.Logic.Op != "!=" {
			return notExpr(e)
		}
		return compareExpr(*e.Logic.Left, flippedComparison[e.Logic.Op], *e.Logic.Right)
	case logicAnd:
		return logicalExpr(logicOr, negate(*e.Logic.Left), negate(*e.Logic.Right))
	case logicOr:
		return logicalExpr(logicAnd, negate(*e.Logic.Left), negate(*e.Logic.Right))
	default:
		return *e.Logic.Left
	}
}

// numericWidth orders the types binary numeric promotion picks between.
var numericWidth = []string{"int", "long", "float", "double"}

func widthOf(typ string) int {
	for i, name := range numericWidth {
		if name == typ {
			return i
		}
	}
	return -1
}

// numeric renders a value in a position that wants a number. A condition javac
// materialized as `1`/`0` reads as a boolean everywhere the type is known (a
// store, a return), but arithmetic and comparisons splice the text in as it
// stands, so it has to become the ternary again.
func numeric(e expr) expr {
	if e.AsInt == "" {
		return e
	}
	return expr{Text: e.AsInt, Prec: precTernary, Type: "int"}
}

// asBoolean rewrites `1` and `0` in a position where the other arm proves a
// boolean was meant.
func asBoolean(e expr) expr {
	if e.Text == "1" {
		return primary("true", "boolean")
	}
	if e.Text == "0" {
		return primary("false", "boolean")
	}
	return e
}

// booleanOperands returns both operands as booleans, when the operation is one:
// a boolean on either side makes the other one a boolean too - `1` and `0` are
// `true` and `false` there. An int that is not one of those (a variable, a `2`)
// makes it an int operation instead, and a boolean javac materialized as `1`/`0`
// on the other side is then a number, which numeric writes.
func booleanOperands(left, right expr) (expr, expr, bool) {
	if left.Type != "boolean" && right.Type != "boolean" {
		return expr{}, expr{}, false
	}
	l, r := asBoolean(left), asBoolean(right)
	if l.Type != "boolean" || r.Type != "boolean" {
		return expr{}, expr{}, false
	}
	return l, r, true
}

// erasedBoolean reports whether a value is the `1`/`0` a boolean was erased to,
// in either form.
func erasedBoolean(e expr) bool {
	return e.AsInt != "" || e.Text == "1" || e.Text == "0"
}

// withoutLiterals is a value's text with its string and character literals
// removed, so a name or an operator inside one is not read as code.
func withoutLiterals(text string) string {
	return literalText.ReplaceAllString(text, "")
}

// embedsAssignment reports whether a value has an assignment inside it - the
// one operator this writes with a lone `=`, which no comparison or compound
// assignment does.
func embedsAssignment(text string) bool {
	return strings.Contains(withoutLiterals(text), " = ")
}

// increments reports whether a value carries an increment. `Effects` says the
// same for a call, but it is a property of the value, and an operand keeps none
// of it when it is nested into a larger expression - the text does.
func increments(text string) bool {
	stripped := withoutLiterals(text)
	return strings.Contains(stripped, "++") || strings.Contains(stripped, "--")
}

// cannotThrow reports whether a statement can be moved across a `super()` -
// which only one that cannot throw can be. A field of `this` assigned a local,
// `this` or a literal is the shape javac writes an inner class's captured values
// in; anything that calls, indexes or reads through another reference can throw,
// and where it lands relative to the `super()` is then observable.
func cannotThrow(statement stmt) bool {
	if statement.Nested != nil {
		return false
	}
	match := plainFieldAssignment.FindStringSubmatch(statement.Text)
	return match != nil && !strings.ContainsAny(match[1], ".([")
}

var plainFieldAssignment = regexp.MustCompile(`^this\.[A-Za-z_$][\w$]* = ([^;]+);$`)

// observesWrites reports whether a value already on the stack could *see* a
// write to a field or an array element - which decides whether the write may be
// written out as a statement in front of it. A local cannot be aliased and a
// literal is a value, so only a field, an array element or a call can. A value
// that increments is the other way round: the write would run before an
// increment that has already happened.
func observesWrites(value expr, locals map[string]bool) bool {
	if value.Effects || increments(value.Text) {
		return true
	}
	withoutLiterals := literalText.ReplaceAllString(value.Text, "")
	// A field access or an array element can be the one being written, under this
	// name or another.
	if strings.ContainsAny(withoutLiterals, ".[") {
		return true
	}
	// A bare name that is not a local is a field of this class, which the store
	// may be to. `this` and the primitive type names of a cast are neither.
	for _, name := range identifierText.FindAllString(withoutLiterals, -1) {
		if !locals[name] && !notAName[name] {
			return true
		}
	}
	return false
}

var (
	literalText    = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'`)
	identifierText = regexp.MustCompile(`[A-Za-z_$][\w$]*`)
	notAName       = map[string]bool{
		"this": true, "true": true, "false": true, "null": true,
		"boolean": true, "byte": true, "char": true, "short": true,
		"int": true, "long": true, "float": true, "double": true,
	}
)

// isConstantText reports whether a value's text is the same every time it is read.
func isConstantText(text string) bool {
	switch text {
	case "null", "true", "false":
		return true
	}
	return numericText.MatchString(text) || stringText.MatchString(text) || charText.MatchString(text)
}

var (
	numericText = regexp.MustCompile(`^-?\d[\w.]*$`)
	stringText  = regexp.MustCompile(`^"(?:[^"\\]|\\.)*"$`)
	charText    = regexp.MustCompile(`^'(?:[^'\\]|\\.)*'$`)
)

// namedLambda is a lambda with its interface named, for a place that does not
// say it.
func namedLambda(value expr) expr {
	if !value.Lambda {
		return value
	}
	return expr{Text: "(" + value.Type + ") " + value.Text, Prec: 0, Type: value.Type}
}

func ternaryExpr(condition, thenValue, elseValue expr) (expr, bool) {
	// A lambda has no type of its own, and a conditional gives it none: the arm
	// has to name the interface, which is what source wrote.
	whenTrue, whenFalse := namedLambda(thenValue), namedLambda(elseValue)
	if (whenTrue.Type == "boolean") != (whenFalse.Type == "boolean") {
		// One arm is a boolean and the other an int: either that int is the
		// `1`/`0` a boolean was erased to, or the boolean is a condition javac
		// materialized and the value really is a number, which AsInt is for.
		boolArm, other := whenTrue, whenFalse
		if whenFalse.Type == "boolean" {
			boolArm, other = whenFalse, whenTrue
		}
		asBool := asBoolean(other)
		var replacement expr
		replacesOther := true
		found := false
		if asBool.Text != other.Text {
			replacement, found = asBool, true
		} else if boolArm.AsInt != "" {
			replacement = expr{Text: boolArm.AsInt, Prec: precTernary, Type: "int"}
			replacesOther, found = false, true
		}
		if !found {
			return expr{}, false // a mix nothing can write
		}
		if (whenTrue.Type == "boolean") == replacesOther {
			whenFalse = replacement
		} else {
			whenTrue = replacement
		}
	}
	// `c ? true : x` and `c ? x : false` are how a short-circuit reads once its
	// value is materialized; writing them back as `||`/`&&` is both shorter and
	// what the source said. Where both arms are booleans javac erased, the int
	// form is the conditional itself, the way it is for any two such arms below.
	shortCircuit := func(value expr) expr {
		if erasedBoolean(thenValue) && erasedBoolean(elseValue) {
			value.AsInt = conditionalOverInts(condition, thenValue, elseValue)
		}
		return value
	}
	switch {
	case whenTrue.Text == "true":
		return shortCircuit(logicalExpr(logicOr, condition, whenFalse)), true
	case whenFalse.Text == "false":
		return shortCircuit(logicalExpr(logicAnd, condition, whenTrue)), true
	case whenTrue.Text == "false":
		return shortCircuit(logicalExpr(logicAnd, negate(condition), whenFalse)), true
	case whenFalse.Text == "true":
		return shortCircuit(logicalExpr(logicOr, negate(condition), whenTrue)), true
	}
	typ := whenTrue.Type
	// An arm that is a conditional of differing arms has no type of its own,
	// and neither has the whole then.
	untyped := whenTrue.Untyped || whenFalse.Untyped
	if whenTrue.Type != whenFalse.Type {
		left, right := widthOf(whenTrue.Type), widthOf(whenFalse.Type)
		switch {
		case left >= 0 && right >= 0 && right > left:
			typ = whenFalse.Type
		case whenTrue.Text == "null":
			// `null` is of the other arm's type.
			typ = whenFalse.Type
		case whenFalse.Text == "null":
		case whenTrue.Type == "java.lang.Object" || whenFalse.Type == "java.lang.Object":
			// An Object arm is the bound, whatever the other is.
			typ = "java.lang.Object"
			untyped = false
		case !primitiveTypeNames[whenTrue.Type] && !primitiveTypeNames[whenFalse.Type]:
			untyped = true
		}
	}
	out := expr{
		Text: at(condition, precTernary+1) + " ? " + at(whenTrue, precTernary) +
			" : " + at(whenFalse, precTernary),
		Prec:      precTernary,
		Type:      typ,
		Untyped:   untyped,
		Arms:      &[2]expr{whenTrue, whenFalse},
		Anonymous: anonymousOf(whenTrue, whenFalse),
	}
	// Two arms that are each a boolean javac erased make a value that is one
	// too, and the int form is the conditional over their int forms - which is
	// what source wrote where the result is a number.
	if erasedBoolean(whenTrue) && erasedBoolean(whenFalse) {
		out.AsInt = conditionalOverInts(condition, whenTrue, whenFalse)
	}
	return out, true
}

// conditionalOverInts is the conditional over the int forms of two erased
// booleans.
func conditionalOverInts(condition, whenTrue, whenFalse expr) string {
	return at(condition, precTernary+1) + " ? " + at(numeric(whenTrue), precTernary) +
		" : " + at(numeric(whenFalse), precTernary)
}

// materializedBoolean is the value of a branch whose arms are `1` and `0`: that
// is a boolean, and value is how the condition reads as one - but the int form
// has to keep the *branch's* own arms (`c ? 0 : 1`, not `!c ? 1 : 0`), which is
// the form source wrote and the one that recompiles to the same branch.
func materializedBoolean(value, condition expr, whenTrue string) expr {
	whenFalse := "0"
	if whenTrue == "0" {
		whenFalse = "1"
	}
	out := value
	out.AsInt = at(condition, precTernary+1) + " ? " + whenTrue + " : " + whenFalse
	return out
}

// comparisons are the source operators a branch tests, keyed by the mnemonic's
// suffix.
var comparisons = map[string]string{
	"eq": "==", "ne": "!=", "lt": "<", "ge": ">=", "gt": ">", "le": "<=",
}

type binaryOp struct {
	operator string
	prec     int
}

var binaryOps = map[string]binaryOp{
	"add":  {"+", precAdd},
	"sub":  {"-", precAdd},
	"mul":  {"*", precMul},
	"div":  {"/", precMul},
	"rem":  {"%", precMul},
	"shl":  {"<<", precShift},
	"shr":  {">>", precShift},
	"ushr": {">>>", precShift},
	"and":  {"&", precAnd},
	"or":   {"|", precOr},
	"xor":  {"^", precXor},
}

var primitiveOfPrefix = map[byte]string{
	'i': "int", 'l': "long", 'f': "float", 'd': "double",
	'a': "java.lang.Object", 'b': "byte", 'c': "char", 's': "short",
}

var conversions = map[string]string{
	"i2l": "long", "i2f": "float", "i2d": "double",
	"l2i": "int", "l2f": "float", "l2d": "double",
	"f2i": "int", "f2l": "long", "f2d": "double",
	"d2i": "int", "d2l": "long", "d2f": "float",
	"i2b": "byte", "i2c": "char", "i2s": "short",
}

// --- constants -----------------------------------------------------------------------

// sourceTypeText renders a binary type name as a source *reference*:
// `java.util.Map$Entry` is written `java.util.Map.Entry`, because `Map$Entry`
// resolves to nothing. It stops at the first `$` segment that starts with a
// digit - an anonymous or local class has no source name at all, so its binary
// one is the only thing left to print.
//
// self is the class being declared. This file declares it under its binary name
// (restoring the nesting needs the enclosing file, a later phase), so references
// to it keep the `$` and still resolve. Which `$` stands before a member class
// is typeScope.member's to say: any other is part of a top-level class's name,
// and so is every `$` of a class that says it is top-level itself - also one
// before a digit or another `$` (`Top$1.X`, `A$.B`, #96).
func sourceTypeText(text string, self typeScope) string {
	out, _ := sourceTypeName(text, self)
	return out
}

// sourceTypeName is sourceTypeText, and whether the type has a name source can
// write: not one of an anonymous or local class, or of a class nested in one.
func sourceTypeName(text string, self typeScope) (string, bool) {
	// Only the class itself keeps the binary name - a *sibling* nested class is
	// a different type, and `Outer$Other` resolves to nothing.
	if !strings.Contains(text, "$") || (self.name != "" && strings.ReplaceAll(text, "[]", "") == self.name) {
		return text, true
	}
	name := strings.TrimRight(text, "[]")
	if self.topLevel(name) {
		return text, true
	}
	parts := strings.Split(name, "$")
	out, binary, unnamed := parts[0], parts[0], false
	for _, part := range parts[1:] {
		binary += "$" + part
		unnamed = unnamed || ((part == "" || (part[0] >= '0' && part[0] <= '9')) && !self.topLevel(binary))
		if unnamed || !self.member(binary) {
			out += "$" + part
		} else {
			out += "." + part
		}
	}
	return out + text[len(name):], !unnamed
}

// typeScope is the class whose text a type is written into: its name as a
// reference to itself spells it (selfOf), the classes its InnerClasses lists,
// nil when it has none, and the class itself, whose siblings read the classes
// it names.
type typeScope struct {
	name   string
	nested map[string]bool
	from   *ClassFile
}

// member reports whether the `$` that ends binary, a binary name with `.`
// between the packages, stands before the simple name of a member class: `$`
// is a legal character of a top-level class's name as well. What the scope's
// InnerClasses lists is a member. Of a class it does not list, the class's
// own file says it (nestedClass) - javac writes no InnerClasses into a class
// that names no nested class, and the spec asks for the entries of the classes
// the class constants name only (#96). A class nothing says anything of is a
// member if the scope has no InnerClasses at all: there is nothing else to go
// by but the `$`. binary need not be a class: `dl.A$B` of a top-level
// `dl.A$B$Ex` is none, which topLevel asks of the whole name first.
func (s typeScope) member(binary string) bool {
	if s.nested[binary] {
		return true
	}
	if nested, known := s.from.nestedClass(binary); known {
		return nested
	}
	return s.nested == nil
}

// topLevel reports whether the class with that binary name says it is a
// top-level one, its `$` and all: the scope's InnerClasses does not list it,
// and its own file lists no entry for itself.
func (s typeScope) topLevel(binary string) bool {
	if s.nested[binary] {
		return false
	}
	nested, known := s.from.nestedClass(binary)
	return known && !nested
}

// nestedClass reports whether the class with that binary name (`.` between the
// packages) is a nested one - a member, a local or an anonymous class - and
// whether that is known: a nested class lists itself in its own InnerClasses,
// read through the siblings, and a member class of the JDK's is in its table
// among the names of its outer class.
func (classFile *ClassFile) nestedClass(binary string) (nested, known bool) {
	if classFile == nil {
		return false, false
	}
	if answer, ok := classFile.nestedClasses[binary]; ok {
		return answer[0], answer[1]
	}
	internal := strings.ReplaceAll(binary, ".", "/")
	if read, ok := SiblingClass(classFile.Siblings, internal); ok {
		// Only a local or an anonymous class has an EnclosingMethod (JVMS
		// 4.7.7), which a file stripped of its InnerClasses may still keep.
		_, nested = InnerClassFlags(read)[internal]
		if !nested {
			_, nested = FindAttribute(read.Attributes, "EnclosingMethod")
		}
		known = true
	} else if cut := strings.LastIndexByte(internal, '$'); cut > 0 {
		if _, ok := jdkNames()[internal]; ok {
			nested = slices.Contains(jdkNames()[internal[:cut]].names, internal[cut+1:])
			known = nested
		}
	}
	if classFile.nestedClasses == nil {
		classFile.nestedClasses = map[string][2]bool{}
	}
	classFile.nestedClasses[binary] = [2]bool{nested, known}
	return nested, known
}

// scopeOf is the typeScope of classFile.
func scopeOf(classFile *ClassFile) typeScope {
	scope := nestingScope(classFile)
	scope.name = selfOf(classFile)
	return scope
}

// nestingScope is scopeOf without the name of the class itself, which
// selfOf writes with it.
func nestingScope(classFile *ClassFile) typeScope {
	scope := typeScope{from: classFile}
	if _, ok := FindAttribute(classFile.Attributes, "InnerClasses"); !ok {
		return scope
	}
	if classFile.nested == nil {
		classFile.nested = map[string]bool{}
		for inner := range InnerClassFlags(classFile) {
			classFile.nested[strings.ReplaceAll(inner, "/", ".")] = true
		}
	}
	scope.nested = classFile.nested
	return scope
}

// with is the scope with what other's InnerClasses lists as well, for the
// names other's own constant pool holds: the supertypes of an anonymous class
// are listed in its InnerClasses, not in the one of the class creating it.
// With one of the two without InnerClasses, a `$` nothing else says anything
// of splits (member).
func (s typeScope) with(other *ClassFile) typeScope {
	more := scopeOf(other).nested
	if s.nested == nil || more == nil {
		s.nested = nil
		return s
	}
	both := maps.Clone(s.nested)
	maps.Copy(both, more)
	s.nested = both
	return s
}

// typeName renders a `Foo$Bar` binary name as a source type reference.
func typeName(internal string, self typeScope) string {
	text := strings.ReplaceAll(internal, "/", ".")
	if strings.HasPrefix(internal, "[") {
		text, _ = DescriptorType(internal, 0)
	}
	return sourceTypeText(text, self)
}

// classSignatureTypes reads a class's generic signature (JVMS 4.7.9) and
// renders the types it extends and implements as source writes them, type
// arguments and all. It reports false for a signature this does not cover -
// a class with type parameters of its own, for one, which an anonymous class
// never has.
// classTypeParameters renders the type parameters a class declares - the
// `<T, U>` a signature opens with - as source wrote them, and the bound of
// each where writing it cannot stop a file from compiling that compiled
// without it. The members are the erased ones either way, and what a bound
// erases to is what they are typed by, so a bound only says what a use may
// write - and the uses are still written the erased way: a class extends its
// supertypes raw, a type variable is written as its erasure. A bound those
// uses stay within is a single one without type arguments, `T extends Number`
// or `U extends T`. One that has them is not: `T extends Comparable<T>` takes
// no class that implements a raw Comparable. And of several bounds Java asks
// that their members agree, which the erased ones written here need not.
//
// alone says the class is a nested one written on its own, outside the class
// whose private types its bounds may name.
func classTypeParameters(signature string, self typeScope, alone bool) (string, bool) {
	formals, ok := formalParameters(signature)
	if !ok {
		return "", false
	}
	boundedBy := map[string]string{}
	for _, one := range formals {
		if len(one.bounds) == 1 && strings.HasPrefix(one.bounds[0], "T") {
			boundedBy[one.name] = strings.TrimSuffix(one.bounds[0][1:], ";")
		} else {
			boundedBy[one.name] = ""
		}
	}
	written := make([]string, len(formals))
	for i, one := range formals {
		written[i] = one.name
		if alone || len(one.bounds) != 1 || one.bounds[0] == "Ljava/lang/Object;" || !sourceName(one.name) {
			continue
		}
		switch bound := one.bounds[0]; bound[0] {
		case 'T':
			// Another variable of the class, and no way round to this one.
			by := boundedBy[one.name]
			declared := sourceName(by)
			for at, steps := by, 0; declared && at != ""; steps++ {
				at, declared = boundedBy[at]
				declared = declared && steps < len(formals)
			}
			if declared {
				written[i] += " extends " + by
			}
		case 'L':
			internal := bound[1 : len(bound)-1]
			writable := !strings.ContainsAny(internal, "<.") && writableTypeName(internal)
			for _, word := range strings.Split(strings.ReplaceAll(internal, "$", "/"), "/") {
				writable = writable && sourceName(word)
			}
			if writable {
				written[i] += " extends " + typeName(internal, self)
			}
		}
	}
	return "<" + strings.Join(written, ", ") + ">", true
}

// formalParameter is one type parameter a signature declares, with the
// signatures of its bounds.
type formalParameter struct {
	name   string
	bounds []string
}

// formalParameters reads the type parameters a signature opens with, and
// reports false for one that declares none.
func formalParameters(signature string) ([]formalParameter, bool) {
	if !strings.HasPrefix(signature, "<") {
		return nil, false
	}
	var formals []formalParameter
	at := 1
	for at < len(signature) && signature[at] != '>' {
		colon := strings.IndexByte(signature[at:], ':')
		if colon <= 0 {
			return nil, false
		}
		one := formalParameter{name: signature[at : at+colon]}
		at += colon
		for at < len(signature) && signature[at] == ':' {
			at++
			if at < len(signature) && signature[at] == ':' {
				continue // no class bound
			}
			end, ok := skipFieldType(signature, at)
			if !ok {
				return nil, false
			}
			one.bounds = append(one.bounds, signature[at:end])
			at = end
		}
		formals = append(formals, one)
	}
	return formals, at < len(signature) && len(formals) > 0
}

// typeErasures maps each type variable the class and method signatures
// declare to the internal name of the class it erases to: its class bound,
// else its first interface bound - followed through a bound that is another
// type variable. The class's are resolved among themselves, the method's
// against their own first and the class's after, which they shadow. A
// variable bounded by one neither declares - an enclosing class's, seen from
// an inner class - is left out: its erasure is not in these signatures. So is
// one with several bounds: it erases to the first, which is not within the
// others, and so is no type argument for a parameter bounded by one of them.
func typeErasures(classSignature, methodSignature string) map[string]string {
	classBounds, ok := formalBounds(classSignature)
	if !ok {
		return nil
	}
	methodBounds, ok := formalBounds(methodSignature)
	if !ok {
		return nil
	}
	erasures := eraseBounds(classBounds, nil)
	maps.Copy(erasures, eraseBounds(methodBounds, erasures))
	return erasures
}

// formalBounds reads the bound of each type parameter a signature declares,
// empty for one that declares several.
func formalBounds(signature string) (map[string]string, bool) {
	bounds := map[string]string{}
	if !strings.HasPrefix(signature, "<") {
		return bounds, true
	}
	at := 1
	for at < len(signature) && signature[at] != '>' {
		colon := strings.IndexByte(signature[at:], ':')
		if colon <= 0 {
			return nil, false
		}
		name := signature[at : at+colon]
		at += colon
		bound, count := "", 0
		for at < len(signature) && signature[at] == ':' {
			at++
			if at < len(signature) && signature[at] == ':' {
				continue // no class bound
			}
			end, ok := skipFieldType(signature, at)
			if !ok {
				return nil, false
			}
			bound, count = signature[at:end], count+1
			at = end
		}
		if count > 1 {
			bound = ""
		}
		bounds[name] = bound
	}
	return bounds, true
}

// eraseBounds erases each variable of one scope, looking a variable its
// bounds name up in the scope first and in outer, already erased, after.
func eraseBounds(bounds map[string]string, outer map[string]string) map[string]string {
	erasures := map[string]string{}
	for name := range bounds {
		bound, seen := bounds[name], map[string]bool{name: true}
		erased, known := "", true
		for known && erased == "" {
			switch {
			case strings.HasPrefix(bound, "T"):
				next := strings.TrimSuffix(bound[1:], ";")
				if inner, ok := bounds[next]; ok && !seen[next] {
					seen[next] = true
					bound = inner
				} else if outerErasure, ok := outer[next]; ok && !seen[next] {
					erased = outerErasure
				} else {
					known = false
				}
			case strings.HasPrefix(bound, "L"):
				erased, known = classSignatureErasure(bound)
			default:
				known = false
			}
		}
		if known {
			erasures[name] = erased
		}
	}
	return erasures
}

// classSignatureErasure is the internal name of a class type signature with
// its type arguments dropped: `LOuter<TT;>.Inner;` is `Outer$Inner`.
func classSignatureErasure(signature string) (string, bool) {
	var name strings.Builder
	depth := 0
	for _, c := range signature[1:] {
		switch {
		case c == '<':
			depth++
		case c == '>':
			depth--
		case depth > 0:
		case c == '.':
			name.WriteByte('$')
		case c == ';':
			return name.String(), name.Len() > 0
		default:
			name.WriteRune(c)
		}
	}
	return "", false
}

// skipFieldType reports where the field type signature at at ends.
func skipFieldType(signature string, at int) (int, bool) {
	if at >= len(signature) {
		return 0, false
	}
	switch signature[at] {
	case '[':
		return skipFieldType(signature, at+1)
	case 'T':
		end := strings.IndexByte(signature[at:], ';')
		if end < 0 {
			return 0, false
		}
		return at + end + 1, true
	case 'L':
		depth := 0
		for i := at + 1; i < len(signature); i++ {
			switch signature[i] {
			case '<':
				depth++
			case '>':
				depth--
			case ';':
				if depth == 0 {
					return i + 1, true
				}
			}
		}
		return 0, false
	}
	if strings.ContainsRune("BCDFIJSZ", rune(signature[at])) {
		return at + 1, true
	}
	return 0, false
}

// withTypeVariablesErased rewrites every type variable a class signature uses
// into the class it erases to, and reports whether there was one to rewrite
// and every one was known.
func withTypeVariablesErased(signature string, erasures map[string]string) (string, bool) {
	if strings.HasPrefix(signature, "<") {
		return "", false
	}
	var out strings.Builder
	rewrote := false
	// A type variable starts where a field type may: after `<`, `;` closing
	// an argument, a wildcard's `+`/`-`, or an array's `[`. Inside a class
	// name a `T` is only a letter, and a class name runs from `L` or `.`.
	inName := false
	for at := 0; at < len(signature); at++ {
		c := signature[at]
		switch {
		case inName:
			if c == '<' || c == ';' {
				inName = false
			}
			out.WriteByte(c)
		case c == 'L' || c == '.':
			inName = true
			out.WriteByte(c)
		case c == 'T':
			end := strings.IndexByte(signature[at:], ';')
			if end < 0 {
				return "", false
			}
			erased, ok := erasures[signature[at+1:at+end]]
			if !ok {
				return "", false
			}
			out.WriteString("L" + erased + ";")
			at += end
			rewrote = true
		default:
			out.WriteByte(c)
		}
	}
	return out.String(), rewrote
}

func classSignatureTypes(signature string, self typeScope) (string, []string, bool) {
	if signature == "" || strings.HasPrefix(signature, "<") {
		return "", nil, false
	}
	super, at, ok := classTypeSignature(signature, 0, self)
	if !ok {
		return "", nil, false
	}
	var interfaces []string
	for at < len(signature) {
		one, next, ok := classTypeSignature(signature, at, self)
		if !ok {
			return "", nil, false
		}
		interfaces = append(interfaces, one)
		at = next
	}
	return super, interfaces, true
}

// classTypeSignature renders one `Lpkg/Outer<Args>.Inner<Args>;` from at, and
// reports where it ends.
func classTypeSignature(signature string, at int, self typeScope) (string, int, bool) {
	if at >= len(signature) || signature[at] != 'L' {
		return "", 0, false
	}
	at++
	text := ""
	for {
		start := at
		for at < len(signature) && !strings.ContainsRune("<;.", rune(signature[at])) {
			at++
		}
		if at >= len(signature) {
			return "", 0, false
		}
		name := signature[start:at]
		if text == "" {
			text = sourceTypeText(strings.ReplaceAll(name, "/", "."), self)
		} else {
			text += "." + name
		}
		if signature[at] == '<' {
			arguments, next, ok := typeArguments(signature, at, self)
			if !ok {
				return "", 0, false
			}
			text += arguments
			at = next
		}
		if at >= len(signature) {
			return "", 0, false
		}
		if signature[at] == '.' {
			at++
			continue
		}
		break
	}
	if signature[at] != ';' {
		return "", 0, false
	}
	return text, at + 1, true
}

// typeArguments renders `<A, B>` from the `<` at at, and reports where it ends.
func typeArguments(signature string, at int, self typeScope) (string, int, bool) {
	at++ // the `<`
	var written []string
	for at < len(signature) && signature[at] != '>' {
		one, next, ok := typeArgument(signature, at, self)
		if !ok {
			return "", 0, false
		}
		written = append(written, one)
		at = next
	}
	if at >= len(signature) || len(written) == 0 {
		return "", 0, false
	}
	return "<" + strings.Join(written, ", ") + ">", at + 1, true
}

// typeArgument renders one argument of a type: a type, a wildcard, or a
// wildcard with a bound.
func typeArgument(signature string, at int, self typeScope) (string, int, bool) {
	switch signature[at] {
	case '*':
		return "?", at + 1, true
	case '+', '-':
		keyword := " extends "
		if signature[at] == '-' {
			keyword = " super "
		}
		bound, next, ok := fieldTypeSignature(signature, at+1, self)
		if !ok {
			return "", 0, false
		}
		return "?" + keyword + bound, next, true
	default:
		return fieldTypeSignature(signature, at, self)
	}
}

// fieldTypeSignature renders a class type, an array of one, or a type variable.
func fieldTypeSignature(signature string, at int, self typeScope) (string, int, bool) {
	if at >= len(signature) {
		return "", 0, false
	}
	switch signature[at] {
	case 'L':
		return classTypeSignature(signature, at, self)
	case 'T':
		// A type variable is declared by the class or the method around it, and
		// the standalone rendering writes neither's parameters: naming one here
		// would not compile.
		return "", 0, false
	case '[':
		element, next, ok := fieldTypeSignature(signature, at+1, self)
		if !ok {
			return "", 0, false
		}
		return element + "[]", next, true
	default:
		if !strings.ContainsRune("BCDFIJSZ", rune(signature[at])) {
			return "", 0, false
		}
		text, size := DescriptorType(signature[at:], 0)
		if size == 0 {
			return "", 0, false
		}
		return text, at + size, true
	}
}

// descriptorSourceType renders a descriptor as a source type reference.
func descriptorSourceType(descriptor string, self typeScope) string {
	text, _ := DescriptorType(descriptor, 0)
	return sourceTypeText(text, self)
}

// selfOf is the class being decompiled, as its own references have to spell it.
func selfOf(classFile *ClassFile) string {
	self, _ := selfName(classFile)
	return self
}

// selfName is selfOf, and whether source can write that name: a class nested
// in a local or an anonymous one has none, and its binary one does not
// compile in the file it is written in (writtenInPart).
func selfName(classFile *ClassFile) (string, bool) {
	name := strings.ReplaceAll(classFile.ThisClass, "/", ".")
	if classFile.DeclaredNested {
		// The file declares it under the name source wrote, so a reference to
		// itself is converted like any other - `Outer$Inner` resolves to
		// nothing where the declaration says `Inner` - and so is its outer
		// class's name, whose `$` may be its own (`Lib$Gen.X`, #96).
		return sourceTypeName(name, nestingScope(classFile))
	}
	return name, true
}

func intLiteral(value int) expr {
	// A negative literal is a unary minus, not part of the token.
	prec := precPrimary
	if value < 0 {
		prec = precUnary
	}
	return expr{Text: strconv.Itoa(value), Prec: prec, Type: "int"}
}

// nonFinite maps NaN and the infinities to the wrapper constants javac inlined
// them from: Java has no literal for them, and javap's `NaNf`/`Infinity` is not
// source.
func nonFinite(value float64, wrapper string) (string, bool) {
	switch {
	case math.IsNaN(value):
		return wrapper + ".NaN", true
	case math.IsInf(value, 1):
		return wrapper + ".POSITIVE_INFINITY", true
	case math.IsInf(value, -1):
		return wrapper + ".NEGATIVE_INFINITY", true
	}
	return "", false
}

func negatablePrec(text string) int {
	if strings.HasPrefix(text, "-") {
		return precUnary
	}
	return precPrimary
}

func constantExpr(pool []*Constant, index uint16, self typeScope) (expr, error) {
	entry := PoolAt(pool, index)
	if entry == nil {
		return expr{}, bail("a constant #%d the pool does not hold", index)
	}
	switch entry.Tag {
	case TagInt:
		return intLiteral(int(entry.Int)), nil
	case TagLong:
		text := fmt.Sprintf("%dL", entry.Long)
		return expr{Text: text, Prec: negatablePrec(text), Type: "long"}, nil
	case TagFloat:
		if wrapper, ok := nonFinite(float64(entry.Float), "java.lang.Float"); ok {
			return primary(wrapper, "float"), nil
		}
		text := JavaFloatText(entry.Float) + "f"
		return expr{Text: text, Prec: negatablePrec(text), Type: "float"}, nil
	case TagDouble:
		if wrapper, ok := nonFinite(entry.Double, "java.lang.Double"); ok {
			return primary(wrapper, "double"), nil
		}
		text := JavaDoubleText(entry.Double)
		return expr{Text: text, Prec: negatablePrec(text), Type: "double"}, nil
	case TagString:
		return primary(`"`+javaStringText(PoolUtf8(pool, entry.Index))+`"`, "java.lang.String"), nil
	case TagClass:
		return primary(typeName(PoolUtf8(pool, entry.Index), self)+".class", "java.lang.Class"), nil
	}
	// A method handle/type or a dynamic constant: only reachable through the
	// features later phases add.
	return expr{}, bail("unsupported constant #%d", index)
}

func isIntegerText(text string) bool {
	rest := strings.TrimPrefix(text, "-")
	if rest == "" {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

// coerce renders e as it must be written to land in a target-typed slot. javac
// erases boolean and char to int constants, so the literal has to be written back.
func coerce(e expr, target string) string {
	// A condition javac materialized as `1`/`0` reads as a boolean everywhere
	// but where a number is what belongs - and a conditional is no constant, so
	// the narrower targets need the cast an int would.
	narrow := target == "byte" || target == "short" || target == "char"
	if e.AsInt != "" && target != "boolean" {
		if narrow {
			return "(" + target + ") (" + e.AsInt + ")"
		}
		return e.AsInt
	}
	if e.Type != "int" || !isIntegerText(e.Text) {
		// An int expression javac let into a narrower slot was a constant one
		// (`f ? 'a' : 'b'` with the arms erased); written back, it needs the cast.
		if narrow && e.Type == "int" && e.Prec < precPrimary {
			return "(" + target + ") (" + e.Text + ")"
		}
		return e.Text
	}
	value, err := strconv.Atoi(e.Text)
	if err != nil {
		return e.Text
	}
	if target == "boolean" && (value == 0 || value == 1) {
		if value == 1 {
			return "true"
		}
		return "false"
	}
	if target == "char" {
		if value >= 0x20 && value < 0x7f {
			return "'" + escapeString(string(rune(value))) + "'"
		}
		return "(char) " + e.Text
	}
	return e.Text
}

// --- locals --------------------------------------------------------------------------

type localEntry struct {
	StartPc int
	EndPc   int
	Slot    int
	Name    string
	Type    string
}

// readLocalVariables decodes the LocalVariableTable (JVMS 4.7.13), present only
// for classes built with -g.
func readLocalVariables(code *Code, pool []*Constant) []localEntry {
	attribute, ok := FindAttribute(code.Attributes, "LocalVariableTable")
	if !ok || len(attribute.Bytes) < 2 {
		return nil
	}
	b := attribute.Bytes
	count := int(binary.BigEndian.Uint16(b))
	out := make([]localEntry, 0, count)
	for i := 0; i < count; i++ {
		start := 2 + i*10
		if start+10 > len(b) {
			break
		}
		startPc := int(binary.BigEndian.Uint16(b[start:]))
		descriptor := PoolUtf8(pool, binary.BigEndian.Uint16(b[start+6:]))
		typ := ""
		if descriptor != "" {
			typ, _ = DescriptorType(descriptor, 0)
		}
		out = append(out, localEntry{
			StartPc: startPc,
			EndPc:   startPc + int(binary.BigEndian.Uint16(b[start+2:])),
			Name:    PoolUtf8(pool, binary.BigEndian.Uint16(b[start+4:])),
			Slot:    int(binary.BigEndian.Uint16(b[start+8:])),
			Type:    typ,
		})
	}
	return out
}

// erasedToInt are the types javac erases to int in the bytecode, leaving only
// the use to say so.
var erasedToInt = map[string]bool{"boolean": true, "char": true, "byte": true, "short": true}

// numericTargets are the targets only a number can be coerced into.
var numericTargets = map[string]bool{
	"int": true, "long": true, "float": true, "double": true, "char": true, "byte": true, "short": true,
}

// stmt is a statement, or the body of a nested block. The tree is flattened
// only once the method is done, so a retype can still reach a statement that
// has already been placed inside an `if`.
type stmt struct {
	Text   string
	Nested *[]stmt
	// Pc is one more than the pc of the instruction the statement was written
	// at - its last, mostly - and zero for one no instruction wrote.
	Pc int
	// Upto is one more than the pc of the last test of the condition the
	// statement holds, where that runs past Pc: javac lays a condition out as
	// a branch per test, and the statement is written at the first.
	Upto int
}

// withHoisted puts the hoisted declarations in front of the body - except in a
// constructor that chains, where nothing may come before the
// `super(...)`/`this(...)` call (chained, as construct wrote it; a qualified
// `outer.super(...)` can open with anything), so they follow it. That call is
// always the first statement when it is there.
func withHoisted(hoisted, statements []string, chained string) []string {
	if len(statements) == 0 || chained == "" || statements[0] != chained {
		return append(append([]string{}, hoisted...), statements...)
	}
	// One the call's own arguments assign has to be declared before it - which
	// only Java 25 accepts, and is then exactly what that source wrote.
	first := statements[0]
	var before, after []string
	for _, one := range hoisted {
		name := one[strings.LastIndex(one, " ")+1 : len(one)-1]
		if reads(withoutLiterals(first), name) {
			before = append(before, one)
		} else {
			after = append(after, one)
		}
	}
	out := make([]string, 0, len(hoisted)+len(statements))
	out = append(out, before...)
	out = append(out, first)
	out = append(out, after...)
	return append(out, statements[1:]...)
}

func flattenStatements(statements []stmt) []string {
	out := []string{}
	for _, statement := range statements {
		if statement.Nested != nil {
			out = append(out, flattenStatements(*statement.Nested)...)
			continue
		}
		out = append(out, statement.Text)
	}
	return out
}

type localWrite struct {
	List  *[]stmt
	Index int
	Value expr
	// InValue: the assignment is inside an expression, not a statement of its
	// own - it counts as a write, but there is no line at Index to rewrite.
	InValue bool
	// Frozen: the line went into the text of a switch expression's arm. It
	// counts as a write, and there is no line at Index any more either.
	Frozen bool
}

// localDeclaration is where a local was declared; Inline when it carries the
// first value.
type localDeclaration struct {
	List   *[]stmt
	Index  int
	Inline bool
}

type local struct {
	Name     string
	Type     string
	Declared bool
	// FromPattern: a type pattern declared it, so it lives only where the test
	// that binds it holds. javac reuses the slot after that, and a store from
	// outside is another variable - one that still needs a declaration.
	FromPattern bool
	// Binding is the block a pattern's variable is bound at the head of.
	Binding int
	// Origin is the debug-table row this name came from, when there is one.
	Origin *localEntry
	// Authoritative is set when the type came from a parameter descriptor or the
	// debug table, so a store of a differently-typed value is an assignment to
	// *this* variable (`boolean b` taking `iconst_0`), not a second variable in
	// the same slot.
	Authoritative bool
	// Numeric: the variable was used where only a number can be - incremented,
	// ordered, an index - so a later use that would make it a boolean is a slot
	// reused for another variable, not this one changing its mind.
	Numeric bool
	// Proven: the variable was stored a value that is a boolean and nothing
	// else - a call that returns one, a parameter, a field - so where it stands
	// beside an int-typed variable in `&`, `|`, `^` or `==`, that one is a
	// boolean too.
	Proven bool
	// Writes records where every assignment landed, so a retype can rewrite them.
	Writes []localWrite
	// Declaration is where the declaration landed.
	Declaration *localDeclaration
	// StoreBlocks are the blocks that store to it, which is what says whether a
	// read is unambiguous.
	StoreBlocks map[int]bool
	// Parameter: it holds a value before the first instruction runs.
	Parameter bool
	// CopyStores are the stores to it in the copies of a branching finally's
	// cleanup, which are not written and may be skipped: where its value may
	// come from, not blocks every path through stores.
	CopyStores []int
	// Reads counts the loads of it: a read rendered against the type it had
	// then is text, and a later narrowing cannot reach it.
	Reads int
	// Open says the type is not known yet - two arms stored values of
	// different reference types, whose bound this cannot compute - and the
	// first use that asks for one gives it: an argument, a return, a field, or
	// the class a method called on it belongs to. Until then it is an Object.
	Open bool
	// Tentative says the type came from an argument or a return, which take a
	// supertype too: the class a method or field is reached through is the
	// exact one and replaces it, another argument asking for something else
	// is a conflict this cannot resolve.
	Tentative bool
	// AskedObject says a use asked for an `Object`, which is a ceiling, not a
	// type: where no use asked for anything narrower, the variable was declared
	// one. Pinned says a use needs the type it has - indexing an array.
	AskedObject, Pinned bool
	// Asked is the first reference type a use asked of the variable while its
	// type was a value's, and Owner the class of the first member called on
	// it: what to fall back on should a later value make the type open.
	Asked, Owner string
	// Guessed says a char, byte or short came from a value of that type and
	// nothing else: `int i = s.charAt(0)` stores the same way, so an int
	// stored later, or an increment, widens the variable back to int. A use
	// that asks for the narrow type makes it certain.
	Guessed bool
	// From are the open variables this one was assigned the value of while
	// its own type was open. Each is typed by its own uses; one no use typed
	// takes the other's type at the end, and the two have to agree.
	From []*local
}

type paramSlot struct {
	Slot int
	Type string
}

// parameterSlots reports the slot each declared parameter occupies; long and
// double take two.
func parameterSlots(descriptor string, isStatic bool) []paramSlot {
	var out []paramSlot
	slot := 1
	if isStatic {
		slot = 0
	}
	index := 1 // past '('
	for index < len(descriptor) && descriptor[index] != ')' {
		text, next := DescriptorType(descriptor, index)
		out = append(out, paramSlot{Slot: slot, Type: text})
		if text == "long" || text == "double" {
			slot += 2
		} else {
			slot++
		}
		index = next
	}
	return out
}

// enclosingChain is an enclosing instance read through javac's fields of
// them, `this.this$1.this$0`.
var enclosingChain = regexp.MustCompile(`^this(\.this\$\d+)+$`)

// lambdaOverloaded names JDK methods with overloads that take one of two
// functional interfaces a lambda fits alike: `doPrivileged` takes a
// PrivilegedAction and a PrivilegedExceptionAction, both `T run()`, and so do
// Subject's `doAs` and Executors' `callable`. Source named the interface,
// which javac compiles to nothing; a bare lambda passed to one is ambiguous.
var lambdaOverloaded = map[string]bool{
	"java/security/AccessController.doPrivileged":             true,
	"java/security/AccessController.doPrivilegedWithCombiner": true,
	"javax/security/auth/Subject.doAs":                        true,
	"javax/security/auth/Subject.doAsPrivileged":              true,
	"java/util/concurrent/Executors.callable":                 true,
}

// signaturePolymorphic names the methods the JVM links against the descriptor
// written at the call site rather than the one the method declares (JVMS
// 2.9.3): what source wrote is the descriptor, so the arguments need the
// types it names and, where the method is declared to return Object (true),
// the value it hands back needs the cast that goes with it.
var signaturePolymorphic = map[string]bool{
	"java/lang/invoke/MethodHandle.invoke":                 true,
	"java/lang/invoke/MethodHandle.invokeExact":            true,
	"java/lang/invoke/MethodHandle.invokeBasic":            true,
	"java/lang/invoke/MethodHandle.linkToInterface":        true,
	"java/lang/invoke/MethodHandle.linkToNative":           true,
	"java/lang/invoke/MethodHandle.linkToSpecial":          true,
	"java/lang/invoke/MethodHandle.linkToStatic":           true,
	"java/lang/invoke/MethodHandle.linkToVirtual":          true,
	"java/lang/invoke/VarHandle.compareAndExchange":        true,
	"java/lang/invoke/VarHandle.compareAndExchangeAcquire": true,
	"java/lang/invoke/VarHandle.compareAndExchangeRelease": true,
	"java/lang/invoke/VarHandle.compareAndSet":             false,
	"java/lang/invoke/VarHandle.get":                       true,
	"java/lang/invoke/VarHandle.getAcquire":                true,
	"java/lang/invoke/VarHandle.getAndAdd":                 true,
	"java/lang/invoke/VarHandle.getAndAddAcquire":          true,
	"java/lang/invoke/VarHandle.getAndAddRelease":          true,
	"java/lang/invoke/VarHandle.getAndBitwiseAnd":          true,
	"java/lang/invoke/VarHandle.getAndBitwiseAndAcquire":   true,
	"java/lang/invoke/VarHandle.getAndBitwiseAndRelease":   true,
	"java/lang/invoke/VarHandle.getAndBitwiseOr":           true,
	"java/lang/invoke/VarHandle.getAndBitwiseOrAcquire":    true,
	"java/lang/invoke/VarHandle.getAndBitwiseOrRelease":    true,
	"java/lang/invoke/VarHandle.getAndBitwiseXor":          true,
	"java/lang/invoke/VarHandle.getAndBitwiseXorAcquire":   true,
	"java/lang/invoke/VarHandle.getAndBitwiseXorRelease":   true,
	"java/lang/invoke/VarHandle.getAndSet":                 true,
	"java/lang/invoke/VarHandle.getAndSetAcquire":          true,
	"java/lang/invoke/VarHandle.getAndSetRelease":          true,
	"java/lang/invoke/VarHandle.getOpaque":                 true,
	"java/lang/invoke/VarHandle.getVolatile":               true,
	"java/lang/invoke/VarHandle.set":                       false,
	"java/lang/invoke/VarHandle.setOpaque":                 false,
	"java/lang/invoke/VarHandle.setRelease":                false,
	"java/lang/invoke/VarHandle.setVolatile":               false,
	"java/lang/invoke/VarHandle.weakCompareAndSet":         false,
	"java/lang/invoke/VarHandle.weakCompareAndSetAcquire":  false,
	"java/lang/invoke/VarHandle.weakCompareAndSetPlain":    false,
	"java/lang/invoke/VarHandle.weakCompareAndSetRelease":  false,
}

func methodReturnType(descriptor string) string {
	text, _ := DescriptorType(descriptor, strings.LastIndex(descriptor, ")")+1)
	return text
}

// --- the method body -----------------------------------------------------------------

// bodyDecompiler turns one method's straight-line bytecode into Java statements.
// --- the control-flow graph ----------------------------------------------------------

// A back edge is a loop, so pc order is not a topological order and the
// dominator analyses below are fixpoints rather than a single pass.

// exitBlock is the virtual block every `return`/`athrow` falls into, so a merge
// always exists.
const exitBlock = -1

var conditionalBranches = map[string]bool{
	"ifeq": true, "ifne": true, "iflt": true, "ifge": true, "ifgt": true, "ifle": true,
	"if_icmpeq": true, "if_icmpne": true, "if_icmplt": true,
	"if_icmpge": true, "if_icmpgt": true, "if_icmple": true,
	"if_acmpeq": true, "if_acmpne": true, "ifnull": true, "ifnonnull": true,
}

var subroutineOpcodes = map[string]bool{"jsr": true, "jsr_w": true, "ret": true, "ret_w": true}

// dups are the stack-copying opcodes, which is how javac writes a compound
// assignment.
var dups = map[string]bool{
	"dup": true, "dup_x1": true, "dup_x2": true,
	"dup2": true, "dup2_x1": true, "dup2_x2": true,
}

var invokes = map[string]bool{
	"invokestatic": true, "invokevirtual": true, "invokeinterface": true, "invokespecial": true,
}

func isGotoMnemonic(mnemonic string) bool {
	return mnemonic == "goto" || mnemonic == "goto_w"
}

func isSwitchMnemonic(mnemonic string) bool {
	return mnemonic == "tableswitch" || mnemonic == "lookupswitch"
}

func isBlockEndMnemonic(mnemonic string) bool {
	if mnemonic == "athrow" || mnemonic == "return" {
		return true
	}
	return len(mnemonic) == len("ireturn") && strings.HasSuffix(mnemonic, "return") &&
		strings.IndexByte("ilfda", mnemonic[0]) >= 0
}

type blockKind int

const (
	blockFall blockKind = iota
	blockConditional
	blockGoto
	blockSwitch
	blockEnd
)

type block struct {
	Start        int
	Instructions []Instruction
	Kind         blockKind
	// Successors of a conditional are [fallthrough, target], in that order.
	Successors []int
}

func buildBlocks(instructions []Instruction, exceptions []ExceptionEntry, splits []int, atomic [][2]int) (map[int]*block, error) {
	entry := 0
	if len(instructions) > 0 {
		entry = instructions[0].Pc
	}
	leaders := map[int]bool{entry: true}
	// Where a `finally`'s copy begins, which nothing else would split at.
	for _, split := range splits {
		leaders[split] = true
	}
	// A copy of a `finally` that branches is one run: the jumps in it are
	// javac's own, written again at every way out of the protected range, and
	// splitting there would read the copy as a statement. The whole run is
	// dropped together, and what is left of the block is the way out.
	within := func(pc int) bool {
		for _, one := range atomic {
			if pc > one[0] && pc <= one[1] {
				return true
			}
		}
		return false
	}
	// A protected range and a handler both begin a statement of their own, and
	// neither is a branch target, so nothing else would split the block there.
	for _, entry := range exceptions {
		leaders[int(entry.StartPc)] = true
		leaders[int(entry.HandlerPc)] = true
	}
	for i, instruction := range instructions {
		mnemonic := instruction.Mnemonic
		// The subroutine opcodes: gone since Java 6, and their control flow is
		// not expressible as a branch.
		if subroutineOpcodes[mnemonic] {
			return nil, bail("a subroutine instruction %s", mnemonic)
		}
		branch := conditionalBranches[mnemonic] || isGotoMnemonic(mnemonic)
		if (branch || isSwitchMnemonic(mnemonic)) && within(instruction.Pc) {
			continue
		}
		if branch {
			leaders[instruction.Arg] = true
		}
		if isSwitchMnemonic(mnemonic) {
			// Arg is the default target, and every case target begins a statement.
			leaders[instruction.Arg] = true
			for _, entry := range instruction.SwitchCases {
				leaders[entry.Target] = true
			}
		}
		if branch || isSwitchMnemonic(mnemonic) || isBlockEndMnemonic(mnemonic) {
			if i+1 < len(instructions) {
				leaders[instructions[i+1].Pc] = true
			}
		}
	}
	// Where a `catch` range ends inside a run of code, the rest of the run is
	// not covered by its handlers - the close javac writes after the body of a
	// try-with-resources - and a block holding both would carry it into the
	// `try`. javac's own jump or `return` out of the body cannot throw and is
	// body in source: it stays. The catch-alls of a `finally` or a
	// `synchronized` are cut where their copies begin, by the analyses that
	// read them.
	for _, entry := range exceptions {
		end := int(entry.EndPc)
		if entry.CatchType == "" || leaders[end] || within(end) {
			continue
		}
		var rest []Instruction
		for _, instruction := range instructions {
			if instruction.Pc < end {
				continue
			}
			if instruction.Pc > end && leaders[instruction.Pc] {
				break
			}
			rest = append(rest, instruction)
			mnemonic := instruction.Mnemonic
			if conditionalBranches[mnemonic] || isGotoMnemonic(mnemonic) || isSwitchMnemonic(mnemonic) ||
				isBlockEndMnemonic(mnemonic) {
				break
			}
		}
		if !instructionsCannotThrow(rest) {
			leaders[end] = true
		}
	}
	blocks := map[int]*block{}
	var current []Instruction
	start := entry
	flush := func(next int, hasNext bool) error {
		if len(current) == 0 {
			return nil
		}
		last := current[len(current)-1]
		kind := blockFall
		var successors []int
		if hasNext {
			successors = []int{next}
		}
		switch {
		case conditionalBranches[last.Mnemonic]:
			if !hasNext {
				return bail("a branch runs off the end")
			}
			kind = blockConditional
			successors = []int{next, last.Arg}
		case isGotoMnemonic(last.Mnemonic):
			kind = blockGoto
			successors = []int{last.Arg}
		case isSwitchMnemonic(last.Mnemonic):
			kind = blockSwitch
			// The default first, then each distinct case target once: the
			// analyses below walk this list, and a repeated edge would be
			// walked twice.
			successors = []int{last.Arg}
			seen := map[int]bool{last.Arg: true}
			for _, entry := range last.SwitchCases {
				if !seen[entry.Target] {
					seen[entry.Target] = true
					successors = append(successors, entry.Target)
				}
			}
		case isBlockEndMnemonic(last.Mnemonic):
			kind = blockEnd
			successors = nil
		case !hasNext:
			return bail("the code runs off the end of the method")
		}
		blocks[start] = &block{Start: start, Instructions: current, Kind: kind, Successors: successors}
		return nil
	}
	for _, instruction := range instructions {
		if leaders[instruction.Pc] && len(current) > 0 {
			if err := flush(instruction.Pc, true); err != nil {
				return nil, err
			}
			current = nil
			start = instruction.Pc
		}
		current = append(current, instruction)
	}
	if err := flush(0, false); err != nil {
		return nil, err
	}
	for _, b := range blocks {
		for _, successor := range b.Successors {
			if blocks[successor] == nil {
				return nil, bail("a branch lands mid-instruction")
			}
		}
	}
	return blocks, nil
}

func containsRange(values [][2]int, wanted [2]int) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

// clause is one `catch`: the types that reach the handler, as written and as
// internal names, and where it begins.
type clause struct {
	Types     []string
	Classes   []string
	HandlerPc int
}

// monitorRegion is one `synchronized` statement: javac holds the monitor in a
// synthetic local and guards the body with a catch-all that releases it and
// rethrows.
type monitorRegion struct {
	StartPc int
	// EndPc is the end of the last range the handler guards, where the body leaves.
	EndPc     int
	HandlerPc int
	// Slot is the synthetic local the monitor was copied into.
	Slot int
}

// finallyRegion is one `finally`: javac writes the body twice - once on the way
// out, once in a catch-all that rethrows - and the copies are what says where it
// is.
type finallyRegion struct {
	StartPc   int
	EndPc     int
	HandlerPc int
	// Body is the handler's copy, without the store and the rethrow, and
	// BodyEnd where the handler's blocks end.
	Body    []Instruction
	BodyEnd int
	// Ranges are the pieces of the protected range, split around the copies.
	Ranges [][2]int
	// Targets are the copies that go on, when they do not agree on where: which
	// one the statement ends at - the rest leaving a loop around it, as a
	// `break` or a `continue` - only the loops say.
	Targets []int
	// Copies are the blocks that begin with a copy of the body on a way out of
	// the protected range - one per `return` or `break` inside it, and the
	// last one, at EndPc, the way off its end.
	Copies []int
	// RethrowPc is where the handler's `aload e; athrow` begins, for a body
	// that branches - zero for one that does not, which is written from its
	// instructions alone.
	RethrowPc int
}

// finallyBody is the body of a `finally`, when the handler at start is the
// catch-all that rethrows: `astore e; <body>; aload e; athrow`, with the same
// slot at both ends. The range around a `catch` that rethrows ends one
// instruction into the handler, which splits it after the store: the blocks
// that fall into one another are read as one. Also reports where it ends.
func finallyBody(blocks map[int]*block, start int) ([]Instruction, int, bool) {
	b := blocks[start]
	if b == nil {
		return nil, 0, false
	}
	kept := append([]Instruction(nil), b.Instructions...)
	for b.Kind == blockFall && len(b.Successors) == 1 && blocks[b.Successors[0]] != nil {
		b = blocks[b.Successors[0]]
		kept = append(kept, b.Instructions...)
	}
	if len(kept) < 4 || b.Kind != blockEnd {
		return nil, 0, false
	}
	store, reload, throwing := kept[0], kept[len(kept)-2], kept[len(kept)-1]
	if !strings.HasPrefix(store.Mnemonic, "astore") || !strings.HasPrefix(reload.Mnemonic, "aload") ||
		throwing.Mnemonic != "athrow" || slotOf(store) != slotOf(reload) {
		return nil, 0, false
	}
	return kept[1 : len(kept)-2], endOf(b), true
}

// branchingFinallyBody is the body of a `finally` that branches: the handler is
// still `astore e; <body>; aload e; athrow`, but the body in between jumps
// around - `finally { if (x != null) x.close(); }` - so its blocks no longer
// fall into one another and finallyBody cannot read it. The run is taken off
// the instructions instead, and every jump in it has to land inside it or on
// the rethrow it ends at: one that leaves belongs to some other statement.
// Reports the body, where the handler ends, and where the rethrow begins.
func branchingFinallyBody(instructions []Instruction, start int) ([]Instruction, int, int, bool) {
	at := -1
	for i := range instructions {
		if instructions[i].Pc == start {
			at = i
			break
		}
	}
	if at < 0 || !strings.HasPrefix(instructions[at].Mnemonic, "astore") {
		return nil, 0, 0, false
	}
	slot, end := slotOf(instructions[at]), -1
	for i := at + 2; i < len(instructions) && end < 0; i++ {
		switch {
		case instructions[i].Mnemonic == "athrow" && strings.HasPrefix(instructions[i-1].Mnemonic, "aload") &&
			slotOf(instructions[i-1]) == slot:
			end = i
		case isBlockEndMnemonic(instructions[i].Mnemonic), isSwitchMnemonic(instructions[i].Mnemonic):
			// A `return` or a second `throw` in there is a way out of the
			// cleanup, which the copies on the way out do not have.
			return nil, 0, 0, false
		}
	}
	if end < 0 || end-1 <= at+1 {
		return nil, 0, 0, false
	}
	body, rethrow, branches := instructions[at+1:end-1], instructions[end-1].Pc, false
	for _, one := range body {
		if !conditionalBranches[one.Mnemonic] && !isGotoMnemonic(one.Mnemonic) {
			continue
		}
		branches = true
		if one.Arg <= start || one.Arg > rethrow {
			return nil, 0, 0, false
		}
	}
	last := body[len(body)-1]
	if !branches || conditionalBranches[last.Mnemonic] || isGotoMnemonic(last.Mnemonic) {
		// A body that ends by jumping - a loop in the cleanup - is written
		// again the same way, and the copy's own last instruction is then the
		// one the block it sits in would end at: there is no way out left to
		// read it as.
		return nil, 0, 0, false
	}
	return body, instructions[end].Pc, rethrow, true
}

// sameCopy reports whether run is a copy of body: the same code at another
// place, so a jump inside it points the same number of instructions along, and
// one out of it goes where the run goes when it is done. end is where each run
// leaves - the rethrow for the body, the way out for a copy - which javac
// writes as the jump's own target or as the place the jump after the run
// reaches.
func sameCopy(body []Instruction, bodyEnd int, run []Instruction, runEnd int, after func(int) int) bool {
	if len(body) != len(run) || len(body) == 0 {
		return false
	}
	inside := func(instructions []Instruction, pc int) bool {
		return pc >= instructions[0].Pc && pc <= instructions[len(instructions)-1].Pc
	}
	for i, one := range body {
		other := run[i]
		if one.Mnemonic != other.Mnemonic || one.Arg2 != other.Arg2 {
			return false
		}
		if !conditionalBranches[one.Mnemonic] && !isGotoMnemonic(one.Mnemonic) {
			if one.Arg != other.Arg {
				return false
			}
			continue
		}
		switch {
		case inside(body, one.Arg) && inside(run, other.Arg):
			if one.Arg-body[0].Pc != other.Arg-run[0].Pc {
				return false
			}
		case one.Arg == bodyEnd && (other.Arg == runEnd || other.Arg == after(runEnd)):
			// The way out: the rethrow in the handler, and in a copy either
			// the instruction after it or where that one jumps - javac writes
			// the shorter of the two.
		default:
			return false
		}
	}
	return true
}

// finallyCopies are the runs javac wrote the body of a branching `finally` as
// on every way out of its protected range. They are found on the instructions,
// before the blocks are built, because a run has to stay inside one block: the
// jumps in it are the cleanup's own, and a block boundary there would read the
// copy as a statement of its own. Each run is reported as the pc it begins at
// and the pc of its last instruction.
func finallyCopies(instructions []Instruction, exceptions []ExceptionEntry) [][2]int {
	indexOf := map[int]int{}
	for i, one := range instructions {
		indexOf[one.Pc] = i
	}
	// Where a run goes when it is done: javac writes a jump out of a copy as
	// the instruction after it, or as where that one jumps.
	after := func(pc int) int {
		if i, ok := indexOf[pc]; ok && isGotoMnemonic(instructions[i].Mnemonic) {
			return instructions[i].Arg
		}
		return pc
	}
	byHandler := map[int][]ExceptionEntry{}
	var order []int
	for _, entry := range exceptions {
		if entry.CatchType != "" || int(entry.StartPc) == int(entry.HandlerPc) {
			continue
		}
		handlerPc := int(entry.HandlerPc)
		if _, seen := byHandler[handlerPc]; !seen {
			order = append(order, handlerPc)
		}
		byHandler[handlerPc] = append(byHandler[handlerPc], entry)
	}
	var runs [][2]int
	for _, handlerPc := range order {
		body, _, rethrow, ok := branchingFinallyBody(instructions, handlerPc)
		if !ok {
			continue
		}
		pieces := byHandler[handlerPc]
		inRange := func(pc int) bool {
			for _, piece := range pieces {
				if pc >= int(piece.StartPc) && pc < int(piece.EndPc) {
					return true
				}
			}
			return false
		}
		// A copy sits where the range leaves: off the end of a piece, and
		// wherever a jump inside one lands.
		var candidates []int
		for _, piece := range pieces {
			candidates = append(candidates, int(piece.EndPc))
		}
		for _, one := range instructions {
			if !inRange(one.Pc) {
				continue
			}
			var targets []int
			switch {
			case conditionalBranches[one.Mnemonic], isGotoMnemonic(one.Mnemonic):
				targets = []int{one.Arg}
			case isSwitchMnemonic(one.Mnemonic):
				targets = append(targets, one.Arg)
				for _, entry := range one.SwitchCases {
					targets = append(targets, entry.Target)
				}
			}
			for _, target := range targets {
				if !inRange(target) {
					candidates = append(candidates, target)
				}
			}
		}
		for _, start := range candidates {
			at, ok := indexOf[start]
			if !ok || at+len(body) > len(instructions) || start >= handlerPc {
				continue
			}
			run := instructions[at : at+len(body)]
			runEnd := instructions[at+len(body)].Pc
			if !sameCopy(body, rethrow, run, runEnd, after) {
				continue
			}
			runs = append(runs, [2]int{start, run[len(run)-1].Pc})
		}
	}
	return runs
}

// sameInstructions reports whether two runs are the same code, which a copy has
// to be.
func sameInstructions(left, right []Instruction) bool {
	if len(left) != len(right) {
		return false
	}
	for i, one := range left {
		if one.Mnemonic != right[i].Mnemonic || one.Arg != right[i].Arg || one.Arg2 != right[i].Arg2 {
			return false
		}
	}
	return true
}

// isMonitorHandler reports the monitor slot when b is the release-and-rethrow a
// `synchronized` is guarded by.
func isMonitorHandler(b *block) (int, bool) {
	if b == nil || len(b.Instructions) != 5 {
		return 0, false
	}
	store, load, exit := b.Instructions[0], b.Instructions[1], b.Instructions[2]
	reload, throwing := b.Instructions[3], b.Instructions[4]
	if !strings.HasPrefix(store.Mnemonic, "astore") || !strings.HasPrefix(load.Mnemonic, "aload") ||
		exit.Mnemonic != "monitorexit" || !strings.HasPrefix(reload.Mnemonic, "aload") ||
		throwing.Mnemonic != "athrow" || slotOf(store) != slotOf(reload) {
		return 0, false
	}
	return slotOf(load), true
}

// monitorRegions returns the `synchronized` statements among the catch-all
// ranges, and the exception entries left for tryRegions. A `finally` and a
// try-with-resources are catch-alls too, and those javac writes as duplicated
// code: not this phase.
func monitorRegions(exceptions []ExceptionEntry, blocks map[int]*block, instructions []Instruction) ([]monitorRegion, []finallyRegion, []ExceptionEntry, error) {
	enters := map[int]bool{}
	for _, one := range instructions {
		if one.Mnemonic == "monitorenter" {
			enters[one.Pc+1] = true
		}
	}
	var rest []ExceptionEntry
	byHandler := map[int][]ExceptionEntry{}
	var order []int
	for _, entry := range exceptions {
		if entry.CatchType != "" {
			rest = append(rest, entry)
			continue
		}
		handlerPc := int(entry.HandlerPc)
		if _, seen := byHandler[handlerPc]; !seen {
			order = append(order, handlerPc)
		}
		byHandler[handlerPc] = append(byHandler[handlerPc], entry)
	}
	var monitors []monitorRegion
	var finallys []finallyRegion
	for _, handlerPc := range order {
		slot, ok := isMonitorHandler(blocks[handlerPc])
		// The handler guards itself as well, so a throw out of the release runs
		// it again; that entry says nothing about where the statement is.
		start, end, ranges := 0, 0, 0
		for _, entry := range byHandler[handlerPc] {
			if int(entry.StartPc) == handlerPc {
				continue
			}
			if ranges == 0 || int(entry.StartPc) < start {
				start = int(entry.StartPc)
			}
			if int(entry.EndPc) > end {
				end = int(entry.EndPc)
			}
			ranges++
		}
		if ok && ranges > 0 && enters[start] {
			monitors = append(monitors, monitorRegion{StartPc: start, EndPc: end, HandlerPc: handlerPc, Slot: slot})
			continue
		}
		// A `finally` javac wrote once per way out: the range is split around
		// each `return` or `break` inside the body, and a copy of the finally
		// sits in every gap and after the last piece, followed by what the body
		// was doing when it left - the jump over the handler, or the `return`
		// javac protected the *value* of.
		body, bodyEnd, isFinally := finallyBody(blocks, handlerPc)
		rethrow := 0
		if !isFinally {
			body, bodyEnd, rethrow, isFinally = branchingFinallyBody(instructions, handlerPc)
		}
		if !isFinally || ranges == 0 || len(body) == 0 {
			if entry, ok := asCatchAll(byHandler[handlerPc], blocks[handlerPc], ranges); ok {
				rest = append(rest, entry)
				continue
			}
			return nil, nil, nil, bail("a finally or synchronized block")
		}
		var pieces []ExceptionEntry
		for _, entry := range byHandler[handlerPc] {
			if int(entry.StartPc) == handlerPc {
				continue
			}
			// The range around a `catch` that rethrows runs one instruction
			// into this handler - over its own store - and ends at the throw.
			if int(entry.EndPc) > handlerPc && int(entry.StartPc) < handlerPc {
				entry.EndPc = uint16(handlerPc)
			}
			pieces = append(pieces, entry)
		}
		sort.Slice(pieces, func(i, j int) bool { return pieces[i].StartPc < pieces[j].StartPc })
		end = 0
		for _, piece := range pieces {
			end = max(end, int(piece.EndPc))
		}
		// Where a copy goes when it is done, for a body that branches: the
		// instruction after the run, or where that one jumps.
		after := func(pc int) int {
			for _, one := range instructions {
				if one.Pc == pc && isGotoMnemonic(one.Mnemonic) {
					return one.Arg
				}
			}
			return pc
		}
		// A copy block: the body, then what the range was doing when it left.
		// A body that branches is written again with its jumps moved, which is
		// the same code at another place, not the same instructions.
		isCopyBlock := func(b *block) bool {
			if b == nil || len(b.Instructions) <= len(body) ||
				(!isGotoMnemonic(b.Instructions[len(b.Instructions)-1].Mnemonic) && b.Kind != blockEnd) {
				return false
			}
			if rethrow == 0 {
				return sameInstructions(body, b.Instructions[:len(body)])
			}
			return sameCopy(body, rethrow, b.Instructions[:len(body)], b.Instructions[len(body)].Pc, after)
		}
		var copies []int
		wellFormed := true
		for i, piece := range pieces {
			// A piece that ends in a `throw` - a `catch` that rethrows - needs
			// no copy: the throw runs the handler.
			if thrown := lastInstructionBefore(instructions, int(piece.EndPc)); thrown != nil && thrown.Mnemonic == "athrow" {
				continue
			}
			copyBlock := blocks[int(piece.EndPc)]
			if !isCopyBlock(copyBlock) {
				wellFormed = false
				break
			}
			// A gap is the copy and nothing else: the next piece begins where
			// the copy's block ends.
			if i+1 < len(pieces) {
				last := copyBlock.Instructions[len(copyBlock.Instructions)-1]
				if last.Pc >= int(pieces[i+1].StartPc) || nextBlockStart(blocks, copyBlock.Start) != int(pieces[i+1].StartPc) {
					wellFormed = false
					break
				}
			}
			copies = append(copies, copyBlock.Start)
		}
		inRange := func(pc int) bool {
			for _, piece := range pieces {
				if pc >= int(piece.StartPc) && pc < int(piece.EndPc) {
					return true
				}
			}
			return false
		}
		// Nothing may leave the range other than into a copy - javac wrote one
		// on any such path, and structuring the range would pull it in as a
		// statement on top of the `finally` this writes - and a jump out of
		// the range lands on one that is not at a piece's end: a `return`
		// inside an `if`, say.
		for _, b := range blocks {
			if !inRange(b.Start) {
				continue
			}
			for _, target := range b.Successors {
				if inRange(target) || containsInt(copies, target) {
					continue
				}
				if !isCopyBlock(blocks[target]) {
					wellFormed = false
					continue
				}
				copies = append(copies, target)
			}
		}
		// Everything that reaches a copy has to come out of the protected
		// range: a jump into one from elsewhere would lose the body this drops.
		for _, b := range blocks {
			if inRange(b.Start) {
				continue
			}
			for _, target := range b.Successors {
				if containsInt(copies, target) {
					wellFormed = false
				}
			}
		}
		if !wellFormed {
			if entry, ok := asCatchAll(byHandler[handlerPc], blocks[handlerPc], ranges); ok {
				rest = append(rest, entry)
				continue
			}
			return nil, nil, nil, bail("a finally whose copies do not line up with its range")
		}
		sort.Ints(copies)
		// The statement goes on after the copy that jumps over the handler; a
		// copy that returns is the end only when no copy goes on. Several that
		// go on - the `try` and the `catch` beside it a `finally` guards both
		// of - meet where they all jump to, and the statement goes on there.
		var goesOn, targets []int
		for _, copyStart := range copies {
			if blocks[copyStart].Kind != blockEnd {
				goesOn = append(goesOn, copyStart)
			}
		}
		switch {
		case len(goesOn) == 0:
			// Every way out returns or throws: nothing runs after the statement,
			// and the body is structured up to the handler it never reaches.
			end = handlerPc
		case len(goesOn) == 1:
			end = goesOn[0]
		case len(goesOn) > 1:
			// Ones that jump to different places - a `break` or a `continue` of
			// a loop around the statement beside the way off its end - are
			// sorted out when the loops are known.
			target := -1
			for _, copyStart := range goesOn {
				b := blocks[copyStart]
				jump := b.Instructions[len(b.Instructions)-1].Arg
				if target >= 0 && jump != target {
					target = -1
					break
				}
				target = jump
			}
			switch {
			case target >= 0 && !inRange(target) && !containsInt(copies, target):
				end = target
			case target < 0:
				targets = append(targets, goesOn...)
				end = handlerPc
			}
		}
		var protected [][2]int
		for _, piece := range pieces {
			protected = append(protected, [2]int{int(piece.StartPc), int(piece.EndPc)})
		}
		finallys = append(finallys, finallyRegion{
			StartPc: start, EndPc: end, HandlerPc: handlerPc,
			Body: body, BodyEnd: bodyEnd, RethrowPc: rethrow,
			Copies: copies, Ranges: protected, Targets: targets,
		})
	}
	return monitors, finallys, rest, nil
}

// asCatchAll is what is left for a catch-all this phase cannot read as a
// `finally`: `catch (Throwable t)`, which catches the same things. The cleanup
// javac wrote on the way out of the range stays where it is - source wrote it
// once and javac twice, and writing both back is the shape the bytecode has,
// not the shape source had. Only one protected range qualifies: javac splits a
// range around the copies, and a gap between two pieces is code it deliberately
// left unguarded, which a `try` cannot leave out. A handler that guards itself
// is out too - a `catch` does not catch what its own body throws.
func asCatchAll(entries []ExceptionEntry, handler *block, ranges int) (ExceptionEntry, bool) {
	if ranges != 1 || handler == nil || len(handler.Instructions) == 0 ||
		!strings.HasPrefix(handler.Instructions[0].Mnemonic, "astore") {
		return ExceptionEntry{}, false
	}
	var only ExceptionEntry
	for _, entry := range entries {
		if int(entry.StartPc) == int(entry.HandlerPc) {
			return ExceptionEntry{}, false
		}
		only = entry
	}
	only.CatchType = "java/lang/Throwable"
	return only, true
}

// lastInstructionBefore reports the instruction right before pc, or nil.
func lastInstructionBefore(instructions []Instruction, pc int) *Instruction {
	var last *Instruction
	for i := range instructions {
		if instructions[i].Pc >= pc {
			break
		}
		last = &instructions[i]
	}
	return last
}

// nextBlockStart reports the start of the block after the one at start, or -1.
func nextBlockStart(blocks map[int]*block, start int) int {
	next := -1
	for candidate := range blocks {
		if candidate > start && (next < 0 || candidate < next) {
			next = candidate
		}
	}
	return next
}

// tryRegion is one `try` statement: the range it protects, and the clauses
// guarding it.
type tryRegion struct {
	StartPc int
	EndPc   int
	// Ranges are what the handlers cover of [StartPc, EndPc): javac leaves out
	// what runs on the way out of the body.
	Ranges  [][2]int
	Clauses []*clause
}

// covers reports whether the handlers of the statement cover pc.
func (r *tryRegion) covers(pc int) bool {
	for _, one := range r.Ranges {
		if pc >= one[0] && pc < one[1] {
			return true
		}
	}
	return false
}

// tryRegions are the `try` statements of one method, from its exception table. A
// clause is one handler with the types that reach it (a multi-catch reaches the
// table as one entry per type); the clauses guarding the same range are one
// statement, in source order.
func tryRegions(exceptions []ExceptionEntry, blocks map[int]*block, self typeScope) ([]*tryRegion, error) {
	type clauseRanges struct {
		types   []string
		classes []string
		ranges  [][2]int
	}
	byHandler := map[int]*clauseRanges{}
	var order []int
	for _, entry := range exceptions {
		startPc, endPc, handlerPc := int(entry.StartPc), int(entry.EndPc), int(entry.HandlerPc)
		// monitorRegions has taken the catch-alls it knows, and rejected the rest.
		if entry.CatchType == "" {
			return nil, bail("a finally block")
		}
		if blocks[startPc] == nil || blocks[handlerPc] == nil {
			return nil, bail("a try range that starts mid-instruction")
		}
		if handlerPc >= startPc && handlerPc < endPc {
			return nil, bail("a handler inside its own try")
		}
		found := byHandler[handlerPc]
		if found == nil {
			found = &clauseRanges{}
			byHandler[handlerPc] = found
			order = append(order, handlerPc)
		}
		caught := typeName(entry.CatchType, self)
		if !containsString(found.types, caught) {
			found.types = append(found.types, caught)
			found.classes = append(found.classes, entry.CatchType)
		}
		// A multi-catch is one entry per type over the same range: one clause,
		// one range.
		if !containsRange(found.ranges, [2]int{startPc, endPc}) {
			found.ranges = append(found.ranges, [2]int{startPc, endPc})
		}
	}

	byRange := map[[2]int]*tryRegion{}
	guards := map[*tryRegion]string{}
	var regions []*tryRegion
	for _, handlerPc := range order {
		found := byHandler[handlerPc]
		sort.Slice(found.ranges, func(i, j int) bool { return found.ranges[i][0] < found.ranges[j][0] })
		merged := found.ranges[0]
		for _, next := range found.ranges[1:] {
			// javac splits the range of a `try` around what it does not protect:
			// the return or jump that ends a nested `catch`, or the `return`,
			// `break` or `continue` that leaves the body. Both are body in
			// source, so the gap may only hold blocks that jump or end, and none
			// may run past it.
			joined := next[0] <= merged[1]
			if !joined {
				joined = true
				for start, b := range blocks {
					if start < merged[1] || start >= next[0] {
						continue
					}
					last := b.Instructions[len(b.Instructions)-1]
					if (b.Kind != blockGoto && b.Kind != blockEnd) || last.Pc >= next[0] {
						joined = false
						break
					}
				}
			}
			if !joined {
				return nil, bail("a try with a split range")
			}
			merged = [2]int{merged[0], max(merged[1], next[1])}
		}
		guarded := ""
		for _, one := range found.ranges {
			guarded += strconv.Itoa(one[0]) + ":" + strconv.Itoa(one[1]) + ","
		}
		region := byRange[merged]
		if region == nil {
			region = &tryRegion{StartPc: merged[0], EndPc: merged[1], Ranges: found.ranges}
			byRange[merged] = region
			guards[region] = guarded
			regions = append(regions, region)
		} else if guards[region] != guarded {
			// Two clauses over the same span that do not guard the same ranges
			// are not the same `try`; which handler catches what is no longer
			// the clause order.
			return nil, bail("clauses that guard different ranges")
		}
		region.Clauses = append(region.Clauses, &clause{Types: found.types, Classes: found.classes, HandlerPc: handlerPc})
	}

	for _, region := range regions {
		for _, other := range regions {
			disjoint := other.EndPc <= region.StartPc || other.StartPc >= region.EndPc
			nested := (other.StartPc >= region.StartPc && other.EndPc <= region.EndPc) ||
				(region.StartPc >= other.StartPc && region.EndPc <= other.EndPc)
			if !disjoint && !nested {
				return nil, bail("overlapping try ranges")
			}
		}
	}
	return regions, nil
}

// reachableBlocks are the blocks reachable from the roots, which is all the
// structuring may cover.
func reachableBlocks(blocks map[int]*block, roots ...int) map[int]bool {
	seen := map[int]bool{}
	queue := append([]int{}, roots...)
	for len(queue) > 0 {
		at := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if seen[at] || blocks[at] == nil {
			continue
		}
		seen[at] = true
		queue = append(queue, blocks[at].Successors...)
	}
	return seen
}

// postDominators reports the immediate post-dominator of every block: the point
// where the two arms of a branch come back together, and so where the `if` it
// was written as ends. Blocks whose paths all leave the method map to exitBlock.
//
// Inside a loop this is computed over the loop's blocks alone (within), with the
// edges that `break` and `continue` take cut: they leave the statement they sit
// in exactly the way a `return` does, and counting them would put the merge of
// every `if` in the body at the loop's own test.
func postDominators(blocks map[int]*block, within, cut map[int]bool) map[int]int {
	starts := make([]int, 0, len(blocks))
	for start := range blocks {
		if within == nil || within[start] {
			starts = append(starts, start)
		}
	}
	sort.Ints(starts)
	leaves := func(successor int) bool {
		return successor == exitBlock || cut[successor] || (within != nil && !within[successor])
	}
	// A back edge makes reverse pc order stop being a topological one, so this
	// is a fixpoint: every set starts full and shrinks until nothing moves.
	all := map[int]bool{exitBlock: true}
	for _, start := range starts {
		all[start] = true
	}
	sets := map[int]map[int]bool{}
	for _, start := range starts {
		sets[start] = copySet(all)
	}
	for changed := true; changed; {
		changed = false
		for i := len(starts) - 1; i >= 0; i-- {
			start := starts[i]
			successors := blocks[start].Successors
			if len(successors) == 0 {
				successors = []int{exitBlock}
			}
			var shared map[int]bool
			for _, successor := range successors {
				of := map[int]bool{exitBlock: true}
				if !leaves(successor) && sets[successor] != nil {
					of = sets[successor]
				}
				if shared == nil {
					shared = copySet(of)
					continue
				}
				for at := range shared {
					if !of[at] {
						delete(shared, at)
					}
				}
			}
			shared[start] = true
			if !sameSet(shared, sets[start]) {
				sets[start] = shared
				changed = true
			}
		}
	}
	immediate := map[int]int{}
	for _, start := range starts {
		immediate[start] = exitBlock
		candidates := make([]int, 0, len(sets[start]))
		for at := range sets[start] {
			if at != start && at != exitBlock {
				candidates = append(candidates, at)
			}
		}
		sort.Ints(candidates)
		// The nearest one: the one every other candidate post-dominates too.
		for _, at := range candidates {
			nearest := true
			for _, other := range candidates {
				if !sets[at][other] {
					nearest = false
					break
				}
			}
			if nearest {
				immediate[start] = at
				break
			}
		}
	}
	return immediate
}

func copySet(of map[int]bool) map[int]bool {
	out := make(map[int]bool, len(of))
	for at := range of {
		out[at] = true
	}
	return out
}

func sameSet(a, b map[int]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for at := range a {
		if !b[at] {
			return false
		}
	}
	return true
}

// dominators reports which blocks every path from the entry to a block has to
// pass through.
func dominators(blocks map[int]*block, entry int) map[int]map[int]bool {
	starts := make([]int, 0, len(blocks))
	for start := range blocks {
		starts = append(starts, start)
	}
	sort.Ints(starts)
	predecessors := map[int][]int{}
	for _, start := range starts {
		for _, successor := range blocks[start].Successors {
			if blocks[successor] != nil {
				predecessors[successor] = append(predecessors[successor], start)
			}
		}
	}
	all := map[int]bool{}
	for _, start := range starts {
		all[start] = true
	}
	sets := map[int]map[int]bool{}
	for _, start := range starts {
		if start == entry {
			sets[start] = map[int]bool{entry: true}
			continue
		}
		sets[start] = copySet(all)
	}
	for changed := true; changed; {
		changed = false
		for _, start := range starts {
			if start == entry {
				continue
			}
			var shared map[int]bool
			for _, predecessor := range predecessors[start] {
				if shared == nil {
					shared = copySet(sets[predecessor])
					continue
				}
				for at := range shared {
					if !sets[predecessor][at] {
						delete(shared, at)
					}
				}
			}
			if shared == nil {
				shared = map[int]bool{}
			}
			shared[start] = true
			if !sameSet(shared, sets[start]) {
				sets[start] = shared
				changed = true
			}
		}
	}
	return sets
}

// loop is a loop, as the blocks it is made of and the two places control leaves
// it.
type loop struct {
	Header int
	// Body holds every block inside the loop, the header included.
	Body map[int]bool
	// Latches are the blocks whose branch closes the loop.
	Latches []int
	// Follow is where the code after the loop begins, or exitBlock when nothing
	// leaves it.
	Follow int
}

// retreatingEdges are the edges that close a cycle, found by a depth-first walk:
// an edge to a block the walk is still inside. pc order does not say this -
// javac lays a `while (a && b)` out with the second test jumping *backwards*
// into the body.
func retreatingEdges(blocks map[int]*block, entry int) [][2]int {
	type frame struct{ at, next int }
	var edges [][2]int
	open := map[int]bool{entry: true}
	done := map[int]bool{}
	stack := []frame{{at: entry}}
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		var successors []int
		if blocks[top.at] != nil {
			successors = blocks[top.at].Successors
		}
		if top.next >= len(successors) {
			delete(open, top.at)
			done[top.at] = true
			stack = stack[:len(stack)-1]
			continue
		}
		successor := successors[top.next]
		top.next++
		if blocks[successor] == nil || done[successor] {
			continue
		}
		if open[successor] {
			edges = append(edges, [2]int{top.at, successor})
			continue
		}
		open[successor] = true
		stack = append(stack, frame{at: successor})
	}
	return edges
}

// loopFollow reports where the code after the loop begins. The test decides it -
// the one at the head of a `while`, the one at the foot of a `do` - because a
// `break` leaves from a block that no longer reaches the latch, so it is not in
// the loop's body and its own target would otherwise look like a second way out.
func loopFollow(blocks map[int]*block, header int, latches []int, body, enclosing map[int]bool, monitors []monitorRegion) (int, error) {
	// A `synchronized` *inside* the loop keeps its own blocks: the `return` javac
	// writes in there leaves the loop, but it is part of that statement and the
	// statement is what writes it. A loop inside a `synchronized` is the other way
	// round - then the range holds the whole body, and its blocks are the loop's.
	var held []monitorRegion
	for _, region := range monitors {
		inside, outsideRange := false, false
		for start := range body {
			if start >= region.StartPc && start < region.EndPc {
				inside = true
			} else {
				outsideRange = true
			}
		}
		if inside && outsideRange {
			held = append(held, region)
		}
	}
	inStatement := func(start int) bool {
		for _, region := range held {
			if start >= region.StartPc && start < region.EndPc {
				return true
			}
		}
		return false
	}
	outside := func(start int) []int {
		var out []int
		if blocks[start] == nil {
			return out
		}
		for _, successor := range blocks[start].Successors {
			if !body[successor] && !inStatement(successor) {
				out = append(out, successor)
			}
		}
		return out
	}
	// Only a header that is the test itself: one that carries statements - a call
	// among them - is the start of a `do`'s body, and what leaves it is a
	// `break`, not the loop's end.
	if fromHeader := outside(header); blocks[header].Kind == blockConditional &&
		isPureBlock(blocks[header]) && len(fromHeader) == 1 {
		return fromHeader[0], nil
	}
	if len(latches) == 1 {
		latch := blocks[latches[0]]
		if fromLatch := outside(latch.Start); latch.Kind == blockConditional && len(fromLatch) == 1 {
			// `while (i.hasNext()) { if (i.next() == o) return true; }`: the
			// latch is the `if`, which jumps back to the test when it does not
			// hold, and its way out returns or throws - the `if`'s body. Where
			// a header that is only the test jumps out to is the end. One that
			// falls out into a return is a `do`'s `if (!a) return x;`, whose
			// latch is the loop's test.
			if fromHeader := outside(header); terminates(blocks[fromLatch[0]]) &&
				blocks[header].Kind == blockConditional && isConditionBlock(blocks[header]) &&
				len(fromHeader) == 1 && fromHeader[0] == blocks[header].Successors[1] && fromHeader[0] != fromLatch[0] {
				return fromHeader[0], nil
			}
			// `while ((x = ..) == null) { ..; if (c) break; }`: the test's
			// assignment makes the header more than a test, and the latch's way
			// out is the `break`, a lone `goto` to where the header leaves to -
			// which is the end.
			if hop := blocks[fromLatch[0]]; hop != nil && hop.Kind == blockGoto && len(hop.Instructions) == 1 {
				end := hop.Successors[0]
				if fromHeader := outside(header); blocks[header].Kind == blockConditional &&
					len(fromHeader) == 1 && fromHeader[0] == end {
					return fromHeader[0], nil
				}
				// `while (true) { ..; if (a) break; ..; if (b) break; }`: every
				// `break` is a lone `goto` to the end, the latch's way out among
				// them, and the end is where they go.
				hopsToEnd := func(at int) bool {
					b := blocks[at]
					return at == end || b != nil && b.Kind == blockGoto && len(b.Instructions) == 1 && b.Successors[0] == end
				}
				breaks, others := 0, false
				for start := range body {
					for _, successor := range outside(start) {
						switch {
						case successor == hop.Start:
						case hopsToEnd(successor):
							breaks++
						case !terminates(blocks[successor]):
							others = true
						}
					}
				}
				if breaks > 0 && !others {
					return end, nil
				}
			}
			// `for (Node q; (q = head) != null;) { if (c) { ..; break; } }`: the
			// header is the test, an assignment in it and all, and the latch's
			// way out is a `break` whose code runs on to where the test leaves
			// to - the end, inside the loops around this one.
			if fromHeader := outside(header); blocks[header].Kind == blockConditional &&
				isValueBlock(blocks[header], true) && len(fromHeader) == 1 && fromHeader[0] != fromLatch[0] &&
				(len(enclosing) == 0 || enclosing[fromHeader[0]]) && reachableBlocks(blocks, fromLatch[0])[fromHeader[0]] {
				return fromHeader[0], nil
			}
			return fromLatch[0], nil
		}
	}
	exits := map[int]bool{}
	for start := range body {
		for _, successor := range outside(start) {
			exits[successor] = true
		}
	}
	if len(exits) == 0 {
		return exitBlock, nil
	}
	if len(exits) == 1 {
		for exit := range exits {
			return exit, nil
		}
	}
	// Several ways out. The `return`s and `throw`s among them go nowhere the
	// loop has to come back to; of the rest, one that stays in the body of the
	// loop around this one is the end - the others `break` out of that loop
	// too, and reach its end only through this one's.
	candidates := make([]int, 0, len(exits))
	for exit := range exits {
		candidates = append(candidates, exit)
	}
	sort.Ints(candidates)
	var goesOn, inside []int
	for _, candidate := range candidates {
		if terminates(blocks[candidate]) {
			continue
		}
		goesOn = append(goesOn, candidate)
		if enclosing[candidate] {
			inside = append(inside, candidate)
		}
	}
	if len(inside) == 1 {
		return inside[0], nil
	}
	// The one they all reach ends the loop.
	for _, candidate := range candidates {
		merged := true
		for _, other := range candidates {
			if other != candidate && !reachableBlocks(blocks, other)[candidate] {
				merged = false
				break
			}
		}
		if merged {
			return candidate, nil
		}
	}
	// None of them reaches the others. Where the header is only the test (an
	// assignment used as a value in it and all) and every latch jumps straight
	// back to it, it is a `while`'s test, and where it leaves to is the end:
	// the other ways out are the `return`s and `break`s the body writes.
	fromHeader := outside(header)
	isTest := blocks[header].Kind == blockConditional && len(fromHeader) == 1
	for _, latch := range latches {
		if b := blocks[latch]; b == nil || b.Kind == blockConditional {
			isTest = false
		}
	}
	if isTest && isValueBlock(blocks[header], true) {
		return fromHeader[0], nil
	}
	// A `while (true)` left by `break`s out of an `if` or a `switch`: the first
	// block the ways out that go on all reach is the end.
	if len(inside) == 0 && len(goesOn) > 1 {
		common := reachableBlocks(blocks, goesOn[0])
		for _, candidate := range goesOn[1:] {
			reach := reachableBlocks(blocks, candidate)
			for start := range common {
				if !reach[start] {
					delete(common, start)
				}
			}
		}
		first := -1
		for start := range common {
			reach := reachableBlocks(blocks, start)
			firstOfAll := true
			for other := range common {
				if !reach[other] {
					firstOfAll = false
					break
				}
			}
			if firstOfAll && (first < 0 || start < first) {
				first = start
			}
		}
		if first >= 0 {
			return first, nil
		}
	}
	// A header with statements before its test still ends the loop where it
	// leaves to when that goes on - `while (++i < n) { .. return; }` - and the
	// other way round when it returns: then the header's is a `return` in a
	// `while (true)`, and the one way out that goes on is the end.
	if isTest && !terminates(blocks[fromHeader[0]]) {
		return fromHeader[0], nil
	}
	if len(goesOn) == 1 {
		return goesOn[0], nil
	}
	// Every way out returns or throws but the header's own: where the header
	// leaves to is the end.
	if len(goesOn) == 0 && blocks[header].Kind == blockConditional && len(fromHeader) == 1 {
		return fromHeader[0], nil
	}
	// Every way out returns or throws, the header's own included: a
	// `while (true)` that only ends by leaving the method has no end of its own.
	if len(goesOn) == 0 {
		return exitBlock, nil
	}
	return 0, bail("a loop with more than one exit")
}

// findLoops reports the natural loops of the method, keyed by header. Every
// cycle has to be one: an edge that closes a cycle without its target dominating
// its source means two ways into the same loop, which is not something Java
// source can say.
// withExceptionEdges is the graph with an edge from every protected block to the
// handlers guarding it. A handler is only reachable by throwing, so without those
// edges it has no predecessor at all: its dominator set collapses to itself and
// poisons every block it flows into, which makes a loop holding a `try` look
// irreducible. Only the loop analysis wants them - a merge point does not, since
// an `if` inside a `try` still ends where its own arms come back together.
func withExceptionEdges(blocks map[int]*block, regions []*tryRegion, monitors []monitorRegion) map[int]*block {
	if len(regions) == 0 && len(monitors) == 0 {
		return blocks
	}
	augmented := make(map[int]*block, len(blocks))
	for start, b := range blocks {
		var handlers []int
		for _, region := range regions {
			if start < region.StartPc || start >= region.EndPc {
				continue
			}
			for _, c := range region.Clauses {
				if !containsInt(b.Successors, c.HandlerPc) && !containsInt(handlers, c.HandlerPc) {
					handlers = append(handlers, c.HandlerPc)
				}
			}
		}
		// A `synchronized` is guarded the same way, and a handler nothing reaches
		// has no dominators of its own - which poisons every block it flows into.
		for _, region := range monitors {
			if start < region.StartPc || start >= region.EndPc {
				continue
			}
			if !containsInt(b.Successors, region.HandlerPc) && !containsInt(handlers, region.HandlerPc) {
				handlers = append(handlers, region.HandlerPc)
			}
		}
		if len(handlers) == 0 {
			augmented[start] = b
			continue
		}
		copied := *b
		copied.Successors = append(append([]int{}, b.Successors...), handlers...)
		augmented[start] = &copied
	}
	return augmented
}

func findLoops(blocks map[int]*block, entry int, regions []*tryRegion, monitors []monitorRegion) (map[int]*loop, error) {
	// Everything that asks which blocks a loop is made of runs over the graph
	// with the throwing edges in it; where the loop *ends* is read off the real
	// one, where entering a handler is not a way out of the body.
	flow := withExceptionEdges(blocks, regions, monitors)
	retreating := retreatingEdges(flow, entry)
	loops := map[int]*loop{}
	if len(retreating) == 0 {
		return loops, nil
	}
	doms := dominators(flow, entry)
	headers := []int{}
	latchesOf := map[int][]int{}
	for _, edge := range retreating {
		from, to := edge[0], edge[1]
		if !doms[from][to] {
			return nil, bail("irreducible control flow")
		}
		if latchesOf[to] == nil {
			headers = append(headers, to)
		}
		latchesOf[to] = append(latchesOf[to], from)
	}
	sort.Ints(headers)
	predecessors := map[int][]int{}
	for start, b := range flow {
		for _, successor := range b.Successors {
			predecessors[successor] = append(predecessors[successor], start)
		}
	}
	bodies := map[int]map[int]bool{}
	for _, header := range headers {
		// Everything that reaches a latch without leaving through the header.
		body := map[int]bool{header: true}
		queue := append([]int{}, latchesOf[header]...)
		for len(queue) > 0 {
			at := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			if body[at] {
				continue
			}
			body[at] = true
			queue = append(queue, predecessors[at]...)
		}
		bodies[header] = body
	}
	for _, header := range headers {
		// The bodies of the loops around this one, less their headers: a way out
		// that lands in them is this loop's own end, one that does not is a
		// `break` out of them too - and one to a header is a `continue` of theirs.
		enclosing := map[int]bool{}
		for other, body := range bodies {
			if other != header && body[header] {
				for start := range body {
					if start != other {
						enclosing[start] = true
					}
				}
			}
		}
		follow, err := loopFollow(blocks, header, latchesOf[header], bodies[header], enclosing, monitors)
		if err != nil {
			return nil, err
		}
		loops[header] = &loop{Header: header, Body: bodies[header], Latches: latchesOf[header], Follow: follow}
	}
	// Two loops are either nested or disjoint; anything else is one loop entered
	// at two places, which no `while` describes.
	for _, outer := range loops {
		for _, inner := range loops {
			if outer == inner {
				continue
			}
			shared := 0
			for start := range inner.Body {
				if outer.Body[start] {
					shared++
				}
			}
			if shared == 0 || shared == len(inner.Body) || shared == len(outer.Body) {
				continue
			}
			return nil, bail("overlapping loops")
		}
	}
	return loops, nil
}

// headerExits reports whether the test at the head of the loop is what leaves
// it - the `while (c)` shape, which javac writes with the test at the bottom and
// a `goto` into it. Only condition-only blocks count on the way there:
// `while (a && b)` is two of them, while a loop that leaves from inside its body
// is a `do` or a `for (;;)`. And only those the test alone reaches - through
// the `goto` that ends the first arm of a conditional in it, at most: one the
// body of an `if` at the head of the loop comes back to is the body's.
func headerExits(blocks map[int]*block, l *loop) bool {
	isTest := func(start int) bool {
		b := blocks[start]
		return b != nil && b.Kind == blockConditional && isConditionBlock(b)
	}
	if !isTest(l.Header) {
		return false
	}
	from := map[int][]int{}
	for start := range l.Body {
		if b := blocks[start]; b != nil {
			for _, successor := range b.Successors {
				from[successor] = append(from[successor], start)
			}
		}
	}
	test := map[int]bool{l.Header: true}
	only := func(start int) bool {
		for _, pred := range from[start] {
			if !test[pred] {
				return false
			}
		}
		return len(from[start]) > 0
	}
	ofTest := func(pred int) bool {
		b := blocks[pred]
		return test[pred] || b != nil && b.Kind == blockGoto && len(b.Instructions) == 1 && only(pred)
	}
	for grown := true; grown; {
		grown = false
		for start := range l.Body {
			if test[start] || !isTest(start) || len(from[start]) == 0 {
				continue
			}
			all := true
			for _, pred := range from[start] {
				all = all && ofTest(pred)
			}
			if all {
				test[start], grown = true, true
			}
		}
	}
	for start := range test {
		if containsInt(blocks[start].Successors, l.Follow) {
			return true
		}
	}
	return false
}

// activeLoop is a loop being written right now.
type activeLoop struct {
	Loop *loop
	// ContinueTarget is where `continue;` goes: the test, which a `do` keeps at
	// the bottom.
	ContinueTarget int
	// Continues says whether jumping to ContinueTarget really is `continue;`. A
	// `do`'s latch is the test *and* the tail of the body when nothing else jumps
	// to it - and `continue;` skips that tail, so a jump there is not one.
	Continues bool
	// Label names the loop once a jump from a loop inside it leaves or
	// continues it: `break label;` needs a `label:` on the header, which is
	// written after the body and so can still take it.
	Label string
}

// activeSwitch is a `switch` statement being written right now.
type activeSwitch struct {
	// Follow is where `break;` goes: the end of the statement.
	Follow int
	// LoopDepth is how many loops were being written when this `switch` was
	// entered. It is the innermost breakable statement only while that is still
	// true - a loop opened inside it takes every unlabeled `break` for itself.
	LoopDepth int
}

// literalFits reports whether an int literal is a value of a boolean, char,
// byte or short.
func literalFits(text, typ string) bool {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return false
	}
	switch typ {
	case "boolean":
		return n == 0 || n == 1
	case "char":
		return n >= 0 && n <= 0xFFFF
	case "byte":
		return n >= -128 && n <= 127
	case "short":
		return n >= -32768 && n <= 32767
	}
	return false
}

// allLiteralsFit reports whether every value stored into the variable so far
// was a literal of typ - or, for a boolean, a condition javac materialized.
func allLiteralsFit(entry *local, typ string) bool {
	for _, write := range entry.Writes {
		if typ == "boolean" && write.Value.AsInt != "" {
			continue
		}
		if !literalFits(write.Value.Text, typ) {
			return false
		}
	}
	return true
}

// onlyNull reports whether every value stored into the variable so far was
// `null` - and there was one: a parameter, never stored, is not.
func onlyNull(entry *local) bool {
	for _, write := range entry.Writes {
		if write.Value.Text != "null" {
			return false
		}
	}
	return len(entry.Writes) > 0
}

var primitiveTypeNames = map[string]bool{
	"boolean": true, "byte": true, "char": true, "short": true,
	"int": true, "long": true, "float": true, "double": true,
}

// allocations are the instructions that make an object or an array: an effect,
// but one a block may carry into a condition or a ternary arm.
var allocations = map[string]bool{"new": true, "newarray": true, "anewarray": true, "multianewarray": true}

// pureMnemonics are the instructions a *condition* may be built from: no store,
// no call, nothing that is a statement. A block made only of these can be folded
// into the condition of the branch before it (`a && b`) or into a ternary
// without changing what runs.
var pureMnemonics = regexp.MustCompile(`^(?:nop|aconst_null|[ilfd]const_\w+|bipush|sipush|ldc\w*|` +
	`[ilfda]load(?:_\d|_w)?|arraylength|[ilfdabcs]aload|` +
	`[ilfd](?:add|sub|mul|div|rem|neg|shl|shr|ushr|and|or|xor)|[ilfd]2[ilfdbcs]|` +
	`lcmp|[fd]cmp[lg]|getstatic|getfield|checkcast|instanceof|dup)$`)

// isConditionBlock reports whether a condition may be folded from a block. Like
// isPureBlock, but a call or an allocation is allowed: folding runs it exactly
// once and in the same place, which is not true of the ternary arms isPureBlock
// guards - those can be evaluated twice.
func isConditionBlock(b *block) bool {
	return isValueBlock(b, false)
}

// terminates reports whether a block leaves the method: its last instruction
// is a return or a throw.
func terminates(b *block) bool {
	if b == nil || len(b.Instructions) == 0 {
		return false
	}
	last := b.Instructions[len(b.Instructions)-1].Mnemonic
	return last == "athrow" || strings.HasSuffix(last, "return")
}

func isAssignment(base string) bool {
	return isOneOf(base, "ilfda", "store") || base == "putfield" || base == "putstatic" || isOneOf(base, "ilfdabcs", "astore")
}

// isStoringArmBlock is isArmBlock for the arm of a switch expression, which
// may store into locals as well: the block source wrote there.
func isStoringArmBlock(b *block) bool {
	kept := make([]Instruction, 0, len(b.Instructions))
	for i, one := range b.Instructions {
		dupped := i > 0 && strings.HasPrefix(b.Instructions[i-1].Mnemonic, "dup")
		if opBase(one.Mnemonic) == "iinc" || (isOneOf(opBase(one.Mnemonic), "ilfda", "store") && !dupped) {
			continue
		}
		kept = append(kept, one)
	}
	return isArmBlock(&block{Instructions: kept})
}

// isArmBlock is isConditionBlock for a conditional's arm, where an assignment
// used as a value - a store straight after a dup - is an expression too.
func isArmBlock(b *block) bool {
	return isValueBlock(b, true)
}

func isValueBlock(b *block, assignments bool) bool {
	literal := arrayLiteralStores(b.Instructions)
	heldUnder := map[int]bool{}
	for i, one := range b.Instructions {
		if !strings.HasPrefix(one.Mnemonic, "dup") || !strings.Contains(one.Mnemonic, "_x") {
			continue
		}
		for j := i + 1; j < len(b.Instructions); j++ {
			if base := opBase(b.Instructions[j].Mnemonic); isAssignment(base) {
				if base == "putfield" || base == "putstatic" || strings.HasSuffix(base, "astore") && len(base) == 7 {
					heldUnder[i], heldUnder[j] = true, true
				}
				break
			}
		}
	}
	for i, instruction := range b.Instructions {
		if pureMnemonics.MatchString(instruction.Mnemonic) || invokes[instruction.Mnemonic] ||
			instruction.Mnemonic == "invokedynamic" || allocations[instruction.Mnemonic] || literal[i] {
			continue
		}
		base := opBase(instruction.Mnemonic)
		if assignments && strings.HasPrefix(instruction.Mnemonic, "dup") && i+1 < len(b.Instructions) &&
			isAssignment(opBase(b.Instructions[i+1].Mnemonic)) {
			continue
		}
		if assignments && i > 0 && strings.HasPrefix(b.Instructions[i-1].Mnemonic, "dup") && isAssignment(base) {
			continue
		}
		// `this.pos++` and its kin: the value is copied under the field or
		// array element it goes into (`dup_x1`), and the store that follows
		// takes it - the copy is the value. A store into a local is no part of
		// that.
		if assignments && heldUnder[i] {
			continue
		}
		last := i == len(b.Instructions)-1
		if last && (conditionalBranches[instruction.Mnemonic] || isGotoMnemonic(instruction.Mnemonic)) {
			continue
		}
		return false
	}
	return true
}

// arrayLiteralStores marks the element stores of the array literals among
// instructions: `new T[n]`, then per element a `dup` of the array, the index,
// the value and the store into the copy, which is no assignment source wrote.
// A literal in an element is closed before the element is stored, so each
// store takes the latest `dup` still open.
func arrayLiteralStores(instructions []Instruction) map[int]bool {
	stores := map[int]bool{}
	var open []int
	for i, one := range instructions {
		switch {
		case one.Mnemonic == "dup" && i > 0 && i+1 < len(instructions) && indexConstant.MatchString(instructions[i+1].Mnemonic) &&
			(instructions[i-1].Mnemonic == "newarray" || instructions[i-1].Mnemonic == "anewarray" || stores[i-1]):
			open = append(open, i)
		case isOneOf(opBase(one.Mnemonic), "ilfdabcs", "astore") && len(open) > 0:
			stores[i] = true
			open = open[:len(open)-1]
		}
	}
	return stores
}

// postIncrementStores are the stores of the post-increments used as a value
// that are no `iinc`: a `char`'s, `byte`'s or `short`'s, `iload x; iload x;
// iconst_1; iadd` (`isub`), `i2c` (`i2b`, `i2s`), `istore x`, and a `long`'s,
// `float`'s or `double`'s, `lload x; dup2; lconst_1; ladd` (`lsub`), `lstore
// x` (`dup` for a `float`). Each leaves the first load on the stack as the
// value of `x++`.
func postIncrementStores(instructions []Instruction) map[int]bool {
	stores := map[int]bool{}
	for i := 4; i < len(instructions); i++ {
		if run := instructions[i-4 : i+1]; isWidePostIncrement(run) {
			stores[run[4].Pc] = true
		}
		if i < 5 {
			continue
		}
		run := instructions[i-5 : i+1]
		if opBase(run[0].Mnemonic) == "iload" && opBase(run[1].Mnemonic) == "iload" && opBase(run[5].Mnemonic) == "istore" &&
			slotOf(run[0]) == slotOf(run[1]) && slotOf(run[1]) == slotOf(run[5]) && run[2].Mnemonic == "iconst_1" &&
			(run[3].Mnemonic == "iadd" || run[3].Mnemonic == "isub") &&
			(run[4].Mnemonic == "i2b" || run[4].Mnemonic == "i2c" || run[4].Mnemonic == "i2s") {
			stores[run[5].Pc] = true
		}
	}
	return stores
}

// isWidePostIncrement reports whether run is a `long`'s, `float`'s or
// `double`'s post-increment (postIncrementStores).
func isWidePostIncrement(run []Instruction) bool {
	kind := run[0].Mnemonic[:1]
	copied := map[string]string{"l": "dup2", "f": "dup", "d": "dup2"}[kind]
	return copied != "" && opBase(run[0].Mnemonic) == kind+"load" && run[1].Mnemonic == copied &&
		run[2].Mnemonic == kind+"const_1" && (run[3].Mnemonic == kind+"add" || run[3].Mnemonic == kind+"sub") &&
		opBase(run[4].Mnemonic) == kind+"store" && slotOf(run[0]) == slotOf(run[4])
}

// indexConstant matches an instruction that pushes an array index javac
// writes as a constant.
var indexConstant = regexp.MustCompile(`^(?:iconst_[0-5]|bipush|sipush|ldc|ldc_w)$`)

func isPureBlock(b *block) bool {
	for i, instruction := range b.Instructions {
		if pureMnemonics.MatchString(instruction.Mnemonic) {
			continue
		}
		last := i == len(b.Instructions)-1
		if last && (conditionalBranches[instruction.Mnemonic] || isGotoMnemonic(instruction.Mnemonic)) {
			continue
		}
		return false
	}
	return true
}

// endOf reports where the code after a block's body begins - the pc a store at
// the end of it has to look its variable's scope up at. A branch ends at its
// terminator; a block that falls through ends where the next one starts.
func endOf(b *block) int {
	if b.Kind == blockFall {
		return b.Successors[0]
	}
	return b.Instructions[len(b.Instructions)-1].Pc
}

type bodyDecompiler struct {
	classFile *ClassFile
	// armStores says the next region valueOfRegion reads is an arm of a switch
	// expression, which is a block in source: a store in it is a statement of
	// that block, written in front of the `yield`.
	armStores bool
	// typeErasures maps each type variable in scope - the method's and its
	// class's - to the internal name of the class it erases to.
	typeErasures map[string]string
	locals       map[int]*local
	localTable   []localEntry
	// outerTable holds the debug tables of the bodies a lambda's is
	// written into: their locals, hoisted, may be declared around it.
	outerTable []localEntry
	returnType string
	isStatic   bool
	stack      []expr
	statements []stmt
	// throws is the method's `throws` clause, as internal names.
	throws []string
	// bridge is set on the body of a bridge the text writes (writtenBridge):
	// its call of the method it bridges to is virtual, which javac's is not
	// where that method is inherited, and a parameter it hands on to a wider
	// one is cast to that.
	bridge bool
	// sharedIDs numbers the copies a compound assignment's dup made.
	sharedIDs int
	// dupIDs numbers the copies a `dup_x1` made.
	dupIDs int
	// labels numbers the loop labels handed out.
	labels int
	// assignFieldAsValue is set by a `dup_x1` into a `putfield` (or a `dup`
	// into a `putstatic`): the field assignment is the value, not a statement.
	assignFieldAsValue bool
	// assignAsValue is set by a `dup` into a store: the store is the value, not
	// a statement.
	assignAsValue bool
	// hoisted are declarations of locals first stored inside a branch. Java
	// scopes them to that branch, the bytecode does not, so they are declared up
	// front and the store becomes an assignment; methodSource puts these first.
	//
	// ponytail: hoisting to the top of the method, not to the innermost block
	// that encloses every use - that is the upgrade path if the output reads
	// badly.
	hoisted []stmt
	// current is where statements are being appended right now: a branch's arm,
	// or the body.
	current *[]stmt
	depth   int
	// chained is the `super(...)`/`this(...)` statement a constructor opened
	// with, as written - the one thing hoisting keeps in front.
	chained string
	// arms is every statement block a branch or loop has captured: it may not
	// be in statements yet (the then-arm while the else-arm runs), and once it
	// is, it is there twice, which a scan does not mind.
	arms []*[]stmt
	// names is every local name handed out so far, so a reused slot cannot
	// shadow one.
	names    map[string]bool
	byName   map[string]*local
	blocks   map[int]*block
	followOf map[int]int
	loops    map[int]*loop
	regions  []*tryRegion
	// activeTries are the `try` statements being written right now.
	activeTries map[*tryRegion]bool
	// readAssertionFlag records a read of javac's assertion flag, whose `assert`
	// has to be written back or the body refused.
	readAssertionFlag bool
	// skipped are the instructions a construct has accounted for elsewhere: the
	// binding a pattern switch's arm opens with belongs to the case label.
	skipped map[int]bool
	// patternCases are the types a pattern-matching switch's indy answers with,
	// one per case index, waiting for the `switch` that reads them.
	patternCases map[int]string
	// stringCases are the labels of a `switch` over a String, one per index
	// javac's lowering answers with, waiting for the `switch` that reads it.
	stringCases map[int]string
	// patternNames counts the pattern variables written so far, so two cases
	// never declare the same name.
	patternNames int
	// enumBodies are the bodies of the constants an enum's `<clinit>` built as
	// subclasses of its own, keyed like enumArguments.
	enumBodies map[string]string
	// enumArguments are the arguments of each `new` an enum's `<clinit>` wrote,
	// by the text of the expression: source writes them in the constant list.
	enumArguments map[string][]string
	// enumLabels names the keys of the switch being written, when it is one
	// over an enum: the map javac keeps in a class beside this one says which
	// constant each key stands for.
	enumLabels map[int]string
	// skip counts instructions to drop from the front of a block: a handler
	// starts with the store of the exception, which source writes as the catch
	// parameter.
	skip map[int]int
	// methodFollowOf is followOf over the whole method, which followOf itself is
	// not inside a loop.
	methodFollowOf map[int]int
	// dominators over the graph the throwing edges are in, for a `try`'s own end.
	dominators map[int]map[int]bool
	// finallyStops are where the bodies of the finallys being written end,
	// innermost last, when that is one of their copies.
	finallyStops []int
	// flow is flowGraph's, once built, and flowDominators its dominators.
	flow           map[int]*block
	flowDominators map[int]map[int]bool
	// raw is what the blocks were built from, which flowGraph builds again
	// without keeping a finally's copies whole - as flowPlain, before the
	// exception edges go in.
	raw       rawBlocks
	flowPlain map[int]*block
	// ordered is every instruction of the method in order, once read.
	ordered []Instruction
	// active are the loops being written right now, innermost last.
	active []activeLoop
	// switches are the `switch` statements being written right now, innermost last.
	switches []activeSwitch
	// monitors are the `synchronized` statements of this method, and the slots
	// they hold; instructionAt is every instruction by pc, for the ones a
	// statement has to look up.
	monitors []monitorRegion
	// finallys are the `finally` statements of this method, and activeFinallys
	// the ones being written right now.
	finallys       []finallyRegion
	activeFinallys map[*finallyRegion]bool
	// bound are the variables type patterns have declared, in the order they
	// were: a fold that is rolled back takes back the ones it made, including
	// the ones a fold nested in it made.
	bound []*patternBinding
	// monitorSlots are the slots held by the `synchronized` statements being
	// written right now. javac frees the monitor's local when the statement ends
	// and reuses the slot for the next variable, so this may not outlive the body
	// it belongs to.
	monitorSlots  []int
	instructionAt map[int]Instruction
	// postIncrements are the pcs of the stores that end a post-increment used
	// as a value that is no `iinc` (postIncrementStores).
	postIncrements map[int]bool
	// prefixedAt is one more than the pc of the load that reads a
	// pre-increment used as a value, and prefixed the `++x` or `--x` it
	// pushes instead of the variable (step's `iinc`).
	prefixedAt int
	prefixed   string
	// captured are the locals a lambda or an anonymous class captured. Java
	// takes only effectively final ones, and a variable this hoisted to the top
	// of the method - or two of source that share one slot - may be written
	// more than once, which is only known when the whole body is out.
	captured []*local
	// inlining are the lambda bodies being inlined right now, so one cannot
	// inline itself.
	inlining map[string]bool
	visited  map[int]bool
	// pendingCount hands out the ids that tell the copies of one `new` apart.
	pendingCount int
	// initCount does the same for the copies of one array literal.
	initCount int
	// speculating counts the folds under way that may still be undone: a chain
	// under a test that does not line up yet, a conditional that may not be a
	// ternary, the arms of a test that may not be a conditional, or a switch
	// that may not be a switch expression. A store in a test is not folded
	// under one (chainFrom): not every undo takes back the declaration it
	// hoists and the write it records.
	speculating int
	// choosing counts the arms of a conditional used as a test being folded:
	// in one, a test may reach the shared outcome through the `goto` javac
	// ends the first arm with (landedOn).
	choosing int
	// armEnds are where the first arms of the conditionals used as tests
	// being folded end, while their second arms are: the tests the
	// conditional goes on to, not terms of the second arm (chainFrom).
	armEnds map[int]bool
	// innerFlags are the access flags of the nested classes this file names.
	innerFlags map[string]uint16
	// bootstraps is the BootstrapMethods table, which every invokedynamic indexes into.
	bootstraps []BootstrapMethod
	// conditions are every `if (...)` line emitted, with the condition it came
	// from: a local's type can still narrow after the line is written (the use
	// that proves it is a boolean may come later), and the text has to follow.
	conditions   []emittedCondition
	entryPc      int
	currentBlock int
	// pc is one more than the pc of the instruction last run, which a statement
	// written now is noted with (stmt.Pc).
	pc int
	// writtenLines are the source lines of the lambdas and anonymous classes
	// written into this body, by one more than the pc of the instruction that
	// creates each: their code is not this method's, and the line its
	// creation is written on is the one they map to.
	writtenLines map[int][]methodLine
	// lineMethod is the number of the method being written, in
	// ClassFile.marks.
	lineMethod int
	// enumLinesFrom is one more than the pc of the store of the enum constant
	// built last, when lines are marked: the code of the next one starts after.
	enumLinesFrom int
	// lineTable is the method's LineNumberTable, when its lines are marked.
	lineTable []lineEntry
	// cuts are the statements an earlier pass over the body refused, with the
	// reason: each is written as its bytecode instead (cutAt).
	cuts map[regionCut]string
	// lambdaArgument is set once a lambda or a method reference is passed as
	// it is, its interface not named (writtenInPart).
	lambdaArgument bool
	// unchecked tells of the call callArguments last wrote whether a value
	// the text names raw is passed where the parameter has type arguments, as
	// the class files declare it, by unchecked conversion, and whether source
	// passed one raw there too: javac then erases what the call returns (JLS
	// 15.12.2.6), which a class this file writes, declared erased, returns
	// raw anyway.
	unchecked, uncheckedInSource bool
}

// self is the class being decompiled, as its references have to spell it.
func (d *bodyDecompiler) self() string { return selfOf(d.classFile) }

// scope is the typeScope of the class being decompiled.
func (d *bodyDecompiler) scope() typeScope { return scopeOf(d.classFile) }

// coerceInto renders value as it has to read in a target-typed position. A local
// the bytecode only says is an int, used where a boolean/char/byte/short
// belongs, *is* one - the store opcode is the same for all of them - so its
// declaration and every assignment to it are rewritten to that type.
func (d *bodyDecompiler) coerceInto(value expr, target string) (string, error) {
	// A lambda takes its type from where it is written; when that is not the
	// interface itself, source had to say which one it is.
	if value.Lambda && target != value.Type {
		return "(" + value.Type + ") " + value.Text, nil
	}
	// A bare variable, or an assignment to one used as a value - `return b =
	// true` - where the variable's type was only inferred and this use narrows
	// it. For the assignment that can only be a refusal: its text is frozen.
	name := value.Text
	if m := assignedName.FindStringSubmatch(value.Text); m != nil {
		name = m[1]
	}
	if entry, ok := d.byName[name]; ok && !entry.Authoritative &&
		entry.Type == "int" && erasedToInt[target] {
		if err := d.retype(entry, target); err != nil {
			return "", err
		}
	} else if ok && entry.Guessed && entry.Type == target {
		entry.Guessed = false
	}
	// A variable that has only held `null`, or whose type is open, is of the
	// type its first use asks for - javac chose that overload, return or field
	// by the declared type, which may be narrower still: a supertype, until a
	// member call says exactly. A read before this one was a bare name, which
	// reads the same whatever the type turns out to be.
	if entry, ok := d.byName[name]; ok && !entry.Authoritative && name == value.Text &&
		entry.Type == "java.lang.Object" && target != "java.lang.Object" && !primitiveTypeNames[target] {
		// An `Object` fits nothing but an `Object`: one this use can still give
		// a type takes the target's, and one already settled as an Object has
		// lost whatever source declared.
		if (!onlyNull(entry) || entry.Reads > 1) && !entry.Open && !entry.Tentative {
			return "", bail("a variable an Object cannot be declared for")
		}
		if err := d.settle(entry, target, true); err != nil {
			return "", err
		}
		value = primary(entry.Name, entry.Type)
	} else if ok && entry.Tentative && name == value.Text && target != entry.Type && target != "java.lang.Object" &&
		!primitiveTypeNames[target] {
		// Two uses asking for different supertypes: the type every value has is
		// under both, but so is the narrower of the two asks, and the overload
		// the first one resolved is the one javac wrote. Nothing here decides it.
		return "", bail("a variable whose uses ask for different types")
	} else if ok && (entry.Open || entry.Tentative) && name == value.Text && target == "java.lang.Object" &&
		!entry.Authoritative && entry.Owner == "" {
		// An Object is asked for. One whose type is still open is that Object;
		// one that has a type keeps it until the end of the body, where a
		// variable no use asked anything narrower of becomes an Object too -
		// widening it here would break the uses already written.
		if entry.Open {
			if err := d.settle(entry, "java.lang.Object", true); err != nil {
				return "", err
			}
			value = primary(entry.Name, entry.Type)
		} else {
			entry.AskedObject = true
		}
	}
	if entry, ok := d.byName[name]; ok && name == value.Text && entry.Asked == "" && !primitiveTypeNames[target] &&
		target != "java.lang.Object" {
		entry.Asked = target
	}
	// A conditional's arm that is such a variable is asked for the same - by
	// anything but an Object, which every type is.
	if value.Arms != nil && !primitiveTypeNames[target] && target != "java.lang.Object" {
		for _, arm := range value.Arms {
			if entry, ok := d.byName[arm.Text]; ok && d.isOpen(arm) {
				value.Type = target
				if err := d.settle(entry, target, true); err != nil {
					return "", err
				}
			}
		}
	}
	// Where a number belongs, the value is used as one.
	if numericTargets[target] {
		if err := d.usedAsNumber(value); err != nil {
			return "", err
		}
	}
	// A conditional whose arms were written as the ints javac materialized
	// (`c ? x == 0 ? 1 : 0 : x`) cannot be read back as the boolean it was
	// without rewriting both arms and the variables in them.
	if target == "boolean" && value.Arms != nil && value.Type != "boolean" {
		return "", bail("a conditional with number arms where a boolean belongs")
	}
	return coerce(value, target), nil
}

// retype gives a local a narrower type, rewriting its declaration and assignments.
func (d *bodyDecompiler) retype(entry *local, target string) error {
	// An assignment written inside an expression was coerced to the type the
	// variable had then, and its text is already part of a bigger one: nothing
	// here can reach in and change it. That holds for the variable it assigns,
	// and for any variable whose own value has such an assignment inside it.
	// A reference type changes nothing in the text of an assignment, so the
	// declaration alone changes.
	if primitiveTypeNames[target] {
		for _, write := range entry.Writes {
			if write.InValue || embedsAssignment(write.Value.Text) {
				return bail("a retyped assignment used as a value")
			}
		}
	}
	// A boolean cannot be incremented, ordered or used as an index: a variable
	// that was is an int whose slot a boolean took over afterwards, which one
	// name cannot carry.
	if target == "boolean" && entry.Numeric {
		return bail("a variable used as both a number and a boolean")
	}
	// A value that is an int and nothing else - a call's result, arithmetic -
	// cannot be a char's, byte's or boolean's: a variable that holds one and is
	// used as the narrower type is two variables in one slot, which one name
	// cannot carry.
	if erasedToInt[target] && entry.Type == "int" {
		for _, write := range entry.Writes {
			value := write.Value
			source, bareLocal := d.byName[value.Text]
			if value.Type == target || literalFits(value.Text, target) || value.AsInt != "" ||
				bareLocal && source.Type == target {
				continue
			}
			if value.Type == "int" {
				return bail("a variable used as both an int and a %s", target)
			}
		}
	}
	entry.Type = target
	declaration := entry.Declaration
	if declaration != nil && !declaration.Inline {
		(*declaration.List)[declaration.Index].Text = target + " " + entry.Name + ";"
	}
	d.rewriteWrites(entry, false)
	// A condition stored in another variable may read this one, `v = c ? w :
	// x`, and was rendered against the old type too.
	if target == "boolean" {
		for _, other := range d.byName {
			if other != entry {
				d.rewriteWrites(other, true)
			}
		}
	}
	for _, emitted := range d.conditions {
		(*emitted.List)[emitted.Index].Text = emitted.Wrap(d.renderCondition(emitted.Condition).Text)
	}
	// A condition written into anything else - an argument, an operand, a
	// field - was rendered against the old type and is text now, `x == 0` or
	// `x != 0 ? 1 : 0` for what has become a boolean: there is nothing left that
	// can reach in and rewrite it.
	if target == "boolean" && d.frozenCondition(entry.Name) {
		return bail("a retyped variable in a condition already written")
	}
	return nil
}

// rewriteWrites writes every assignment to entry again for the type it has now.
// With changedConditions, only a stored condition whose text a retype of
// another variable changed.
func (d *bodyDecompiler) rewriteWrites(entry *local, changedConditions bool) {
	declaration := entry.Declaration
	for i, write := range entry.Writes {
		// An assignment inside an expression is part of that expression's
		// text, which reads the same for any reference type.
		if write.InValue || write.Frozen {
			continue
		}
		value := write.Value
		condition := value.Logic != nil || value.Choice != nil
		if changedConditions && !condition {
			continue
		}
		// A condition stored is rendered against the types its locals have now,
		// like one that was branched on: `w = !w` reads `w` on both sides. Only
		// for a boolean, or where another variable's retype changed it: a char
		// or byte keeps the int form the value carries.
		if condition && (entry.Type == "boolean" || changedConditions) {
			value = d.renderCondition(value)
		}
		if changedConditions {
			if value.Text == write.Value.Text {
				continue
			}
			// The int form is then the condition's as it reads now.
			if value.Type == "boolean" && write.Value.AsInt != "" && value.AsInt == "" {
				value.AsInt = at(value, precTernary+1) + " ? 1 : 0"
			}
		}
		assigned := coerce(value, entry.Type)
		text := entry.Name + " = " + assigned + ";"
		if i == 0 && declaration != nil && declaration.Inline {
			text = entry.Type + " " + entry.Name + " = " + assigned + ";"
		}
		(*write.List)[write.Index].Text = text
	}
}

// declareAtTheWrite moves the declaration of a local written once from the top
// of the body, where a store inside a branch or loop hoisted it, down to that
// store - which is where source declared it, when nothing outside the block
// the store is in reads it. Hoisted, a variable written once per turn of a
// loop is written in every turn, and a lambda cannot capture it.
func (d *bodyDecompiler) declareAtTheWrite(entry *local) bool {
	declaration := entry.Declaration
	if len(entry.Writes) != 1 || declaration == nil || declaration.Inline || declaration.List != &d.hoisted {
		return false
	}
	write := entry.Writes[0]
	if write.InValue || write.Frozen {
		return false
	}
	// Every read has to come after the store, in its own block. The write
	// holds the list it was captured into, not the block's own handle on it:
	// the two share the statements, not the pointer.
	if write.Index >= len(*write.List) {
		return false
	}
	written := func(list *[]stmt, i int) bool { return i < len(*list) && &(*list)[i] == &(*write.List)[write.Index] }
	outside := false
	var walk func(list *[]stmt, inside bool)
	walk = func(list *[]stmt, inside bool) {
		after := false
		for i, one := range *list {
			if written(list, i) {
				after = true
				continue
			}
			here := inside || after
			if one.Nested != nil {
				walk(one.Nested, here)
				continue
			}
			if !here && reads(withoutLiterals(one.Text), entry.Name) {
				outside = true
			}
		}
	}
	walk(&d.statements, false)
	if outside {
		return false
	}
	d.hoisted = append(d.hoisted[:declaration.Index], d.hoisted[declaration.Index+1:]...)
	for _, other := range d.byName {
		if other.Declaration != nil && other.Declaration.List == &d.hoisted && other.Declaration.Index > declaration.Index {
			other.Declaration.Index--
		}
	}
	entry.Declaration = &localDeclaration{List: write.List, Index: write.Index, Inline: true}
	(*write.List)[write.Index].Text = entry.Type + " " + entry.Name + " = " + coerce(write.Value, entry.Type) + ";"
	return true
}

// frozenCondition reports whether name is still compared with a number
// somewhere the rewrite cannot reach.
func (d *bodyDecompiler) frozenCondition(name string) bool {
	quoted := regexp.QuoteMeta(name)
	pattern := regexp.MustCompile(`(^|[^\w$.])` + quoted + ` [!=]= \d|\d [!=]= ` + quoted + `($|[^\w$])`)
	texts := flattenStatements(d.statements)
	for _, arm := range d.arms {
		texts = append(texts, flattenStatements(*arm)...)
	}
	for _, value := range d.stack {
		texts = append(texts, value.Text, value.AsInt)
	}
	for _, text := range texts {
		if pattern.MatchString(withoutLiterals(text)) {
			return true
		}
	}
	return false
}

// emittedCondition is an `if (...)` line and the condition it was rendered from.
type emittedCondition struct {
	List      *[]stmt
	Index     int
	Condition expr
	Wrap      func(text string) string
}

// emitCondition writes a condition as a line, kept re-renderable for as long as
// a local can retype. taken are the blocks of the tests folded into it.
func (d *bodyDecompiler) emitCondition(condition expr, taken []int, wrap func(text string) string) {
	d.conditions = append(d.conditions,
		emittedCondition{List: d.current, Index: len(*d.current), Condition: condition, Wrap: wrap})
	upto := 0
	for _, start := range taken {
		// A test, not a jump the condition lands on: that is a `break` or a
		// `continue` of its own.
		if b := d.blocks[start]; b != nil && b.Kind == blockConditional {
			upto = max(upto, b.Instructions[len(b.Instructions)-1].Pc+1)
		}
	}
	*d.current = append(*d.current, stmt{Text: wrap(d.renderCondition(condition).Text), Pc: d.pc, Upto: upto})
}

func ifWrap(text string) string { return "if (" + text + ") {" }

// assertFromIf writes back the `assert` javac compiled away. It guards every
// one with the flag it generates - `if (!$assertionsDisabled && <negated>)
// throw new AssertionError(..)` - and that flag's field is not source's, so
// leaving the test as it stands would not even compile.
func assertFromIf(condition expr, thenStatements []stmt) (asserted expr, message string, ok bool) {
	if len(thenStatements) != 1 || thenStatements[0].Nested != nil {
		return expr{}, "", false
	}
	if condition.Logic == nil {
		return expr{}, "", false
	}
	message, ok = assertionThrow(thenStatements[0].Text)
	if !ok {
		return expr{}, "", false
	}
	// `assert false;` compiles to the flag test alone.
	if readsAssertionFlag(condition) {
		return primary("false", "boolean"), message, true
	}
	compiled, ok := withoutAssertionFlag(condition)
	if !ok {
		return expr{}, "", false
	}
	// The bytecode carries the negation of what was asserted: the branch is
	// taken when the assertion does NOT hold.
	return negate(compiled), message, true
}

// withoutAssertionFlag takes the flag test off the front of the conjunction
// javac guards an assert with, leaving the compiled condition alone. A
// conjunction of more than two terms nests to the left, so the flag is the
// leftmost leaf, not always the left operand.
func withoutAssertionFlag(condition expr) (expr, bool) {
	if condition.Logic == nil || condition.Logic.Kind != logicAnd {
		return condition, false
	}
	left, right := *condition.Logic.Left, *condition.Logic.Right
	if readsAssertionFlag(left) {
		return right, true
	}
	if readsAssertionFlag(right) {
		return left, true
	}
	if rest, ok := withoutAssertionFlag(left); ok {
		return logicalExpr(logicAnd, rest, right), true
	}
	if rest, ok := withoutAssertionFlag(right); ok {
		return logicalExpr(logicAnd, left, rest), true
	}
	return condition, false
}

// readsAssertionFlag reports `!$assertionsDisabled` - the flag itself, not a
// field that merely carries the name.
func readsAssertionFlag(condition expr) bool {
	return condition.Logic != nil && condition.Logic.Kind == logicNot &&
		condition.Logic.Left.AssertionFlag
}

// isAssertionFlag reports the field javac adds to a class that asserts: static
// and synthetic, under the name it always uses. The declaring class is read
// beside this file when it is not this one - an interface keeps its flag on a
// synthetic class of its own - and a field it cannot reach is not taken for
// javac's.
func (d *bodyDecompiler) isAssertionFlag(field MemberRef) bool {
	if field.Name != "$assertionsDisabled" {
		return false
	}
	declaring := d.classFile
	if field.Owner != d.classFile.ThisClass {
		beside, ok := SiblingClass(d.classFile.Siblings, field.Owner)
		if !ok {
			return false
		}
		declaring = beside
	}
	for _, one := range declaring.Fields {
		if one.Name == field.Name {
			return one.Flags&accStatic != 0 && one.Flags&accSynthetic != 0
		}
	}
	return false
}

// assertionThrow reads the message of `throw new AssertionError(<message>);`,
// returning it as the ` : <message>` an assert spells it with.
func assertionThrow(statement string) (string, bool) {
	const prefix = "throw new java.lang.AssertionError("
	if !strings.HasPrefix(statement, prefix) || !strings.HasSuffix(statement, ");") {
		return "", false
	}
	message := statement[len(prefix) : len(statement)-len(");")]
	if message == "" {
		return "", true
	}
	return " : " + message, true
}

func whileWrap(text string) string { return "while (" + text + ") {" }

func doWhileWrap(text string) string { return "} while (" + text + ");" }

// renderCondition renders a condition against the types its locals are known to
// have *now*. `ifeq` on a local is how both `if (!b)` and `if (x == 0)` are
// compiled, so the comparison is written against an int until something proves
// the variable is a boolean - and then this rewrites it.
func (d *bodyDecompiler) renderCondition(condition expr) expr {
	// A conditional has no Logic of its own, but its choice and its arms may
	// have: a local in one may have turned out a boolean after the conditional
	// was folded, from a test after it. Rendering keeps the type of every arm,
	// so the conditional over them can always be written again.
	if condition.Choice != nil && condition.Arms != nil {
		choice := d.renderCondition(*condition.Choice)
		if value, ok := ternaryExpr(choice, d.renderCondition(condition.Arms[0]), d.renderCondition(condition.Arms[1])); ok {
			if value.Arms != nil {
				value.Choice = &choice
			}
			return value
		}
		return condition
	}
	logic := condition.Logic
	if logic == nil {
		return condition
	}
	switch logic.Kind {
	case logicAnd, logicOr:
		return logicalExpr(logic.Kind, d.renderCondition(*logic.Left), d.renderCondition(*logic.Right))
	case logicNot:
		return notExpr(d.renderCondition(*logic.Left))
	default:
		// The local may sit on either side (`true == w` puts it right).
		left, right := *logic.Left, *logic.Right
		changed := false
		if entry, ok := d.byName[left.Text]; ok && entry.Type != left.Type {
			left, changed = primary(entry.Name, entry.Type), true
		}
		if entry, ok := d.byName[right.Text]; ok && entry.Type != right.Type {
			right, changed = primary(entry.Name, entry.Type), true
		}
		if !changed {
			return condition
		}
		// A boolean tested against `0` is the boolean (or its negation); against
		// any other literal, the literal is written as the type it now has.
		if left.Type == "boolean" && right.Text == "0" || right.Type == "boolean" && left.Text == "0" {
			value := left
			if right.Type == "boolean" {
				value = right
			}
			if logic.Op == "!=" {
				return value
			}
			if logic.Op == "==" {
				return notExpr(value)
			}
		}
		if isIntegerText(right.Text) && right.Type == "int" {
			right = primary(coerce(right, left.Type), left.Type)
		} else if isIntegerText(left.Text) && left.Type == "int" {
			left = primary(coerce(left, right.Type), right.Type)
		}
		// Defensive, as a float comparison has no local to retype: keep the mark,
		// since the conditional above may still negate this as its choice.
		if logic.Unordered {
			return unorderedCompare(left, logic.Op, right)
		}
		return compareExpr(left, logic.Op, right)
	}
}

// reads reports whether text reads name - a variable or a field reference,
// matched whole so a longer name that contains it does not count.
func reads(text, name string) bool {
	if !strings.Contains(text, name) {
		return false
	}
	// Not `\b`: a name may end in a bracket (`a[i]`), where there is no word
	// boundary at all. A leading `.` is excluded so a field does not match a local
	// of the same name.
	return regexp.MustCompile(`(^|[^\w$.])` + regexp.QuoteMeta(name) + `($|[^\w$])`).MatchString(text)
}

// emit appends one statement where statements are currently going.
func (d *bodyDecompiler) emit(text string) {
	pc := d.pc
	// A brace, an `else`, a `try` or a `do` only opens or closes a block: no
	// instruction is its own.
	if strings.HasPrefix(text, "}") || text == "try {" || strings.HasSuffix(text, "do {") ||
		strings.HasSuffix(text, "while (true) {") {
		pc = 0
	}
	*d.current = append(*d.current, stmt{Text: text, Pc: pc})
}

// emitAt is emit for the head of a statement written after its body, at the
// instruction that opens it.
func (d *bodyDecompiler) emitAt(at Instruction, text string) {
	d.pc = at.Pc + 1
	d.emit(text)
}

// capture collects the statements run appends as a nested block rather than
// into the body.
func (d *bodyDecompiler) capture(run func() error) ([]stmt, error) {
	outer := d.current
	captured := []stmt{}
	d.current = &captured
	d.arms = append(d.arms, &captured)
	d.depth++
	err := run()
	d.current = outer
	d.depth--
	return captured, err
}

// staticRef writes a static field of this class with its simple name: that is
// what source used, and a blank `static final` can only be *assigned* that way.
// A local of the same name shadows it, so then the owner has to stay: one
// declared before this point, or one the debug table names anywhere in the
// method or in those a lambda is written into, whose declaration may be
// hoisted above (`String factory = factory;` reads the local it declares).
// A final field assigned keeps its simple name, the only way source can
// assign it, unless a local of its name is declared already; an anonymous
// class written inline has no name to qualify its own field with. Both are
// refused. A local of its name hoisted above may still take a final's
// assignment.
func (d *bodyDecompiler) staticRef(owner, name string, assigned bool) (string, error) {
	qualified := typeName(owner, d.scope()) + "." + name
	if owner != d.classFile.ThisClass {
		if d.inLocalClass(owner) {
			return "", bail("a static member of a local class")
		}
		return qualified, nil
	}
	named := func(entry localEntry) bool { return entry.Name == name }
	declared := d.names[name]
	if !declared && !slices.ContainsFunc(d.localTable, named) && !slices.ContainsFunc(d.outerTable, named) {
		return name, nil
	}
	final := slices.ContainsFunc(d.classFile.Fields, func(field Member) bool {
		return field.Name == name && field.Flags&accStatic != 0 && field.Flags&accFinal != 0
	})
	switch {
	case assigned && final && declared:
		return "", bail("a blank final a local of its name shadows")
	case assigned && final:
		return name, nil
	case d.classFile.Inlined:
		return "", bail("a static field of an anonymous class a local of its name shadows")
	}
	return qualified, nil
}

func (d *bodyDecompiler) push(e expr) { d.stack = append(d.stack, e) }

func (d *bodyDecompiler) popRaw() (expr, error) {
	if len(d.stack) == 0 {
		return expr{}, bail("stack underflow")
	}
	top := d.stack[len(d.stack)-1]
	d.stack = d.stack[:len(d.stack)-1]
	return top, nil
}

func (d *bodyDecompiler) pop() (expr, error) {
	top, err := d.popRaw()
	if err != nil {
		return expr{}, err
	}
	// An `lcmp` result has no source form of its own (`Long.compare` is a call,
	// which is a later phase), so only the branch that follows may consume it.
	if top.Compared != nil {
		return expr{}, bail("a comparison outside a branch")
	}
	// A half-written array literal has no source form: the elements already
	// consumed are gone from the statement list.
	if top.Init != nil && len(top.Init.Elements) > 0 {
		return expr{}, bail("incomplete array initializer")
	}
	// A copy that may only be written once is consumed by the read and the
	// write of a compound assignment, which take it raw.
	if top.Shared != 0 {
		return expr{}, bail("dup of a non-trivial value")
	}
	return top, nil
}

// arrayInitOf reports the literal a fresh array may still turn into. Only a
// constant length can: `{1, 2, 3}` is the only source that duplicates a new
// array and writes through the copies, and its length is the element count.
func (d *bodyDecompiler) arrayInitOf(prefix, element string, length expr) *arrayInit {
	size, err := strconv.Atoi(length.Text)
	if err != nil || size < 0 {
		return nil
	}
	d.initCount++
	return &arrayInit{ID: d.initCount, Prefix: prefix, Element: element, Length: size}
}

// fillArray takes one `dup; index; value; Xastore` of an array initializer. The
// store consumed one copy of the array; the copy left below it is the same
// array, so it is replaced by the literal grown by this element - and by the
// finished literal once the last one lands.
func (d *bodyDecompiler) fillArray(init *arrayInit, index, value expr) error {
	// javac writes an initializer front to back, one element per index.
	if index.Text != strconv.Itoa(len(init.Elements)) || len(init.Elements) >= init.Length {
		return bail("array initializer out of order")
	}
	below, err := d.popRaw()
	if err != nil {
		return err
	}
	if below.Init == nil || below.Init.ID != init.ID {
		return bail("array initializer copy lost")
	}
	element, err := d.coerceInto(value, init.Element)
	if err != nil {
		return err
	}
	elements := append(append([]string{}, init.Elements...), element)
	if len(elements) == init.Length {
		d.push(primary(init.Prefix+"{"+strings.Join(elements, ", ")+"}", below.Type))
		return nil
	}
	grown := *init
	grown.Elements = elements
	below.Init = &grown
	d.push(below)
	return nil
}

// local reports the variable living in slot at pc. javac reuses a slot for the
// next variable once the previous one goes out of scope, so a slot is not a
// variable: a new debug-table scope - or, with no debug table, a store of a
// different type - starts a new one, which has to be declared under its own name.
func (d *bodyDecompiler) local(slot, pc int, fallbackType string, isStore bool) (*local, error) {
	var scoped *localEntry
	for i := range d.localTable {
		if e := &d.localTable[i]; e.Slot == slot && pc >= e.StartPc && pc < e.EndPc {
			scoped = e
			break
		}
	}
	if existing, ok := d.locals[slot]; ok {
		switch {
		case scoped != nil:
			// javac writes one row per scope range, so the same variable can
			// appear twice for one slot (once per arm of an `if`, once more
			// for a pattern variable flow scoping keeps alive past one); the
			// name and type are what say it is the same one. Only in a
			// pattern's slot does a store whose row begins right after it
			// begin the next variable javac put there, whatever its name.
			origin := existing.Origin
			fresh := isStore && existing.FromPattern && origin != scoped && scoped.StartPc == pc
			if !fresh && (origin == scoped ||
				(origin != nil && origin.Name == scoped.Name && origin.Type == scoped.Type)) {
				return existing, nil
			}
		case isStore && existing.FromPattern:
			same, known := d.assignsPattern(existing, slot, pc, fallbackType)
			if !known {
				return nil, bail("a pattern variable whose scope this phase cannot tell")
			}
			if same {
				return existing, nil
			}
			// The pattern's variable is out of scope here, or this store
			// begins a new value nothing of the old one reaches: either way it
			// is declared where it is written.
		case isStore && existing.Origin != nil:
			// The debug table scoped the variable in this slot, and scopes
			// nothing here: its range is over, and this store begins a variable
			// source never named - a for-each's array copy or index, say - or is
			// a dead one past the variable's last use, which javac keeps no row
			// for. Either way it is not the old one.
		case !isStore || existing.Authoritative || existing.Type == fallbackType:
			// Without a debug table a slot is only a variable as long as one
			// definition explains every path to here: two arms that stored
			// differently-typed values were split into two variables, and which
			// one this reads is not something the bytecode still says.
			if !isStore && len(existing.StoreBlocks) > 0 &&
				d.reachesAvoiding(d.currentBlock, slot, existing) {
				return nil, bail("local %d is written in more than one branch", slot)
			}
			return existing, nil
		}
	}
	// Reaching a slot that was never stored means the local is read
	// uninitialized - javac cannot produce that, so the input is doing something
	// this phase does not model.
	if !isStore {
		return nil, bail("local %d is read before it is written", slot)
	}
	wanted := "var" + strconv.Itoa(slot)
	if scoped != nil && scoped.Name != "" {
		wanted = scoped.Name
	}
	declared := fallbackType
	authoritative := false
	if scoped != nil && scoped.Type != "" {
		declared = scoped.Type
		authoritative = true
	} else if declared == "" {
		return nil, bail("a conditional whose arms differ in type")
	}
	created := &local{
		Name:          d.freshName(wanted),
		Type:          sourceTypeText(declared, d.scope()),
		Origin:        scoped,
		Authoritative: authoritative,
		Guessed:       !authoritative && erasedToInt[declared] && declared != "boolean",
		StoreBlocks:   map[int]bool{},
	}
	d.locals[slot] = created
	d.byName[created.Name] = created
	return created, nil
}

// descriptorParameters is each parameter of a method descriptor as written
// in the descriptor.
func descriptorParameters(descriptor string) []string {
	var out []string
	for at := 1; at < len(descriptor) && descriptor[at] != ')'; {
		_, next := DescriptorType(descriptor, at)
		if next <= at {
			break
		}
		out = append(out, descriptor[at:next])
		at = next
	}
	return out
}

// declaredInThisFile reports a method or constructor that a class this file
// writes declares - this class, or one nested with it in the class at the
// top - other than an anonymous or local class's constructor. A method the
// owner inherits counts when the class or interface it is inherited from is
// one of those too; a constructor is never inherited.
func (d *bodyDecompiler) declaredInThisFile(owner, name, descriptor string) bool {
	return d.inThisFile(owner, name == "<init>", func(one Member) bool {
		return one.Name == name && one.Descriptor == descriptor
	})
}

// overloadedInThisFile reports a method or constructor declaredInThisFile
// that has an overload of as many parameters declared there too, of another
// reference type at the parameter at, which takes the argument: a call may
// bind that one instead where the argument is of a narrower type than the
// parameter. Not javac's bridges, which source does not declare. takes is
// told the overload's parameter, and never that a type variable may make it
// narrower: this file writes its classes' members erased and their
// receivers raw.
func (d *bodyDecompiler) overloadedInThisFile(owner, name, descriptor string, at int, takes func(string, bool) bool) bool {
	params := descriptorParameters(descriptor)
	return d.inThisFile(owner, name == "<init>", func(one Member) bool {
		if one.Name != name || one.Descriptor == descriptor || one.Flags&(accBridge|accSynthetic) != 0 {
			return false
		}
		other := descriptorParameters(one.Descriptor)
		return len(other) == len(params) && other[at] != params[at] && strings.IndexByte("L[", other[at][0]) >= 0 &&
			takes(other[at], false)
	})
}

// parameterTypeVariable is the type variable of its class a method's generic
// signature gives the descriptor's parameter at, of count, which the
// receiver's type arguments may make narrower than its erasure, or "". A type
// variable the method declares is inferred from the argument, unless it is
// bounded by one of the class (`<X extends T>`), and one in a type argument
// never makes the parameter narrower. (An array is cast to anyway: no
// argument is known to fit one.)
func parameterTypeVariable(signature string, at, count int) string {
	param, declared := signatureParameter(signature, at, count)
	for depth := 0; strings.HasPrefix(param, "T") && depth < 8; depth++ {
		name := strings.TrimSuffix(param[1:], ";")
		bound, own := declared[name]
		if !own {
			return name
		}
		param = bound
	}
	return ""
}

// superTypeArguments tells, of the type variables of super, the type an
// anonymous class gives each in its superclass's signature, erased: a class
// or an array, not a type variable of a method or a class around it, nor any
// where the superclass is an inner class of a parameterized one, whose
// signature gives the outer class's first. Nil where the classes do not
// tell, the superclass is named raw, or is not generic.
func (d *bodyDecompiler) superTypeArguments(anonymous, super string) map[string]string {
	read, ok := SiblingClass(d.classFile.Siblings, anonymous)
	if !ok {
		return nil
	}
	supertypes, ok := supertypeSignatures(read)
	if !ok || len(supertypes) == 0 {
		return nil
	}
	superclass := supertypes[0]
	open := strings.IndexByte(superclass, '<')
	if open < 0 {
		return nil
	}
	// A `.` outside the type arguments, not one a type argument has
	// (`GenL<Box<String>.In>`), goes on to the inner class.
	for depth, at := 0, open; at < len(superclass); at++ {
		switch superclass[at] {
		case '<':
			depth++
		case '>':
			depth--
		case '.':
			if depth == 0 {
				return map[string]string{}
			}
		}
	}
	declaring, ok := SiblingClass(d.classFile.Siblings, super)
	if !ok {
		return nil
	}
	formal := SignatureOf(declaring.Attributes, declaring.Pool)
	if !strings.HasPrefix(formal, "<") {
		return nil
	}
	arguments := map[string]string{}
	for from, at := 1, open+1; from < len(formal) && formal[from] != '>' && at < len(superclass) && superclass[at] != '>'; {
		colon := strings.IndexByte(formal[from:], ':')
		if colon < 0 {
			return nil
		}
		name := formal[from : from+colon]
		for from += colon; from < len(formal) && formal[from] == ':'; {
			if from++; from < len(formal) && formal[from] != ':' {
				from = skipSignatureType(formal, from)
			}
		}
		end := at + 1
		if superclass[at] != '*' {
			next := strings.IndexAny(superclass[at:], "L[T")
			if next < 0 {
				return nil
			}
			end = skipSignatureType(superclass, next+at)
		}
		if end > len(superclass) {
			return nil
		}
		argument := superclass[at:end]
		element := strings.TrimLeft(argument, "[")
		if class, ok := classSignatureErasure(element); ok && element[0] == 'L' {
			arguments[name] = argument[:len(argument)-len(element)] + "L" + class + ";"
		} else if element != argument && len(element) == 1 {
			arguments[name] = argument
		}
		at = end
	}
	return arguments
}

// signatureParameter is the parameter of a method's generic signature that
// the descriptor's parameter at, of count, stands for, with the type
// variables the method declares and the first bound of each. javac's
// signature leaves out what it adds in front, an inner class's outer
// instance; a local class's captured values, which it adds at the end, are
// not read here, as no call of one is.
func signatureParameter(signature string, at, count int) (string, map[string]string) {
	declared := map[string]string{}
	from := 0
	if strings.HasPrefix(signature, "<") {
		for from = 1; from < len(signature) && signature[from] != '>'; {
			colon := strings.IndexByte(signature[from:], ':')
			if colon < 0 {
				return "", nil
			}
			name := signature[from : from+colon]
			declared[name] = ""
			for from += colon; from < len(signature) && signature[from] == ':'; {
				if from++; from < len(signature) && strings.IndexByte("LT[", signature[from]) >= 0 {
					end := skipSignatureType(signature, from)
					if declared[name] == "" {
						declared[name] = signature[from:min(end, len(signature))]
					}
					from = end
				}
			}
		}
	}
	open := strings.IndexByte(signature[min(from, len(signature)):], '(')
	if open < 0 {
		return "", declared
	}
	var params []string
	for from += open + 1; from < len(signature) && signature[from] != ')'; {
		end := skipSignatureType(signature, from)
		params = append(params, signature[from:min(end, len(signature))])
		from = end
	}
	if at -= count - len(params); at < 0 || at >= len(params) {
		return "", declared
	}
	return params[at], declared
}

// skipSignatureType is where the type in a generic signature at at ends.
func skipSignatureType(signature string, at int) int {
	for at < len(signature) && signature[at] == '[' {
		at++
	}
	if at < len(signature) && (signature[at] == 'L' || signature[at] == 'T') {
		for depth := 0; at < len(signature) && (signature[at] != ';' || depth > 0); at++ {
			switch signature[at] {
			case '<':
				depth++
			case '>':
				depth--
			}
		}
	}
	return at + 1
}

// overloadedBeside reports a method or constructor of a class read beside
// this one that has an overload of as many parameters, like
// overloadedInThisFile, declared there or in a class above it, also one this
// file writes (`new N().m((Object) x)` of an `N extends Base` beside
// `Base.m(String)`): javac names the receiver's type as the owner, and a
// method inherited is a candidate as much as one declared. Not a private one,
// which this class does not see, but one of the owner a class of this file
// declares; a constructor is never inherited. The called method is the first
// the superclass chain declares, then the interfaces', as a class's method
// wins over an interface's, and only one whose signature gives no parameter a
// type variable. No type variable narrows an overload of a class this file
// writes, erased, nor of one above it but an anonymous class, which names its
// superclass's type arguments, nor of owner where raw says the text names it
// raw (a `new` of it, a variable, a raw value source, a constructor of a class
// with type parameters: callArguments), also an inner class of a parameterized
// one (`parameterized`), through an outer instance the text names raw
// (`rawInText`). Of an anonymous class's `new`, which names the
// type arguments of its superclass (arguments, of each type variable the
// erasure of a class or an array it is given), an overload's type variable
// takes what they say (`new GenC<StringBuilder>((CharSequence) sb) {}` beside
// GenC(T)), but of a class this file writes, and counts as its erasure too,
// which the program written whole writes for it. The cast names the
// parameter's type arguments where it has some (generic): cast to a raw
// `List`, the argument would take the method by unchecked conversion only,
// whose result javac then erases, and overloads of the result bind another way
// (`m((List) l).put(sb)`). Not where it names a class this class may not name
// (`Api<String>.Priv`, a private class nested in a parameterized one): there
// the cast is raw. The file imports the classes it names
// (ClassFile.castSignatures), and learns which of them are member classes from
// the class declaring the method, whose InnerClasses javac lists them in
// (learnNesting).
func (d *bodyDecompiler) overloadedBeside(owner string, raw bool, arguments map[string]string, name, descriptor string, at int, takes func(string, bool) bool) (overloaded bool, generic string) {
	var named string
	params := descriptorParameters(descriptor)
	called, found := false, false
	chain, interfaces, erased := []string{owner}, []string(nil), map[string]bool{}
	// The packages of the classes walked, the superclass chain's first: a
	// package-private method is the owner's only where each class below it is
	// of its package.
	packages := map[string]bool{}
	for seen := map[string]bool{}; len(chain)+len(interfaces) > 0; {
		next := &chain
		if len(chain) == 0 {
			next = &interfaces
		}
		class := (*next)[0]
		*next = (*next)[1:]
		if class == "" || seen[class] {
			continue
		}
		seen[class] = true
		declaring, ok := d.classFile, class == d.classFile.ThisClass
		if !ok {
			declaring, ok = SiblingClass(d.classFile.Siblings, class)
		}
		if !ok {
			continue
		}
		written := d.writtenHere(class)
		inherited := len(packages) == 0 || len(packages) == 1 && packages[packageOf(class)]
		packages[packageOf(class)] = true
		if class == owner && raw && (strings.HasPrefix(SignatureOf(declaring.Attributes, declaring.Pool), "<") ||
			d.parameterized(class)) {
			erased[class] = true
		}
		for _, one := range declaring.Methods {
			if one.Name != name || one.Flags&(accBridge|accSynthetic) != 0 ||
				one.Flags&accPrivate != 0 && (class != owner || !written) ||
				one.Flags&(accPublic|accProtected|accPrivate) == 0 && !inherited {
				continue
			}
			signature := SignatureOf(one.Attributes, declaring.Pool)
			variables := signature
			if written || erased[class] {
				signature = ""
				if written || arguments == nil {
					variables = ""
				}
			}
			if one.Descriptor == descriptor {
				if found {
					continue
				}
				found, called = true, !takesTypeVariable(signature)
				// An anonymous class's `new` names its superclass's type
				// arguments, and the cast the parameter's, where they name no
				// type variable: a raw one may take another overload as well.
				typed := signature
				if own := SignatureOf(one.Attributes, declaring.Pool); arguments != nil && !written {
					if param, _ := signatureParameter(own, at, len(params)); !takesTypeVariable("(" + param + ")V") {
						typed = own
					}
				}
				if param, _ := signatureParameter(typed, at, len(params)); strings.Contains(param, "<") &&
					!slices.ContainsFunc(signatureClasses(param), func(class string) bool { return !d.accessible(class) }) {
					d.learnNesting(declaring, param)
					generic, _, _ = fieldTypeSignature(param, 0, d.scope())
					named = param
				}
				continue
			}
			other := descriptorParameters(one.Descriptor)
			if len(other) != len(params) || other[at] == params[at] || strings.IndexByte("L[", other[at][0]) < 0 {
				continue
			}
			param, variable := other[at], false
			if typeVariable := parameterTypeVariable(variables, at, len(other)); typeVariable != "" {
				variable = true
				if argument, given := arguments[typeVariable]; given {
					// The program written whole writes the class erased, where
					// the overload takes what its erasure does (`GenB(T)` of a
					// `GenB<T extends CharSequence>` is `GenB(CharSequence)`).
					overloaded = overloaded || takes(other[at], false)
					param, variable = argument, false
				}
			}
			overloaded = overloaded || takes(param, variable)
		}
		if name != "<init>" {
			chain, interfaces = append(chain, declaring.SuperClass), append(interfaces, declaring.Interfaces...)
			if cut := strings.LastIndexByte(class, '$'); erased[class] || written && (cut < 0 || cut+1 == len(class) ||
				class[cut+1] < '0' || class[cut+1] > '9') {
				for _, above := range append([]string{declaring.SuperClass}, declaring.Interfaces...) {
					erased[above] = true
				}
			}
		}
	}
	if called && overloaded && named != "" {
		d.classFile.castSignatures = append(d.classFile.castSignatures, named)
	}
	return called && overloaded, generic
}

// learnNesting takes the member classes the signature names, as the
// InnerClasses of from lists them, for ones of this class's scope too: a
// class need not list a class it does not name itself, and one nested in a
// class the siblings do not read would be written by its binary name, which
// names nothing. The scope of a class without InnerClasses takes every `$`
// for one already (typeScope.member).
func (d *bodyDecompiler) learnNesting(from *ClassFile, signature string) {
	scope, listed := d.scope(), innerClasses(from)
	if scope.nested == nil {
		return
	}
	for _, class := range signatureClasses(signature) {
		for depth := 0; listed[class].outer != "" && depth < 64; depth++ {
			scope.nested[strings.ReplaceAll(class, "/", ".")] = true
			class = listed[class].outer
		}
	}
}

// mayTake reports whether a value of typ, as the text names it, may be
// passed to a parameter of that descriptor type: it is of it or of a type
// below it, as far as the siblings and the JDK's names (jdkNames) tell. A
// type they do not know may be, and so may a value of no known type. An
// array is a Cloneable and a Serializable too.
func (d *bodyDecompiler) mayTake(typ, param string) bool {
	if typ == "" || param == "Ljava/lang/Object;" {
		return true
	}
	if array := strings.HasSuffix(typ, "[]"); array || param[0] == '[' {
		return array && (param[0] == '[' || param == "Ljava/lang/Cloneable;" || param == "Ljava/io/Serializable;")
	}
	class := d.internalOf(typ)
	if class == "" {
		return true
	}
	reached, known := d.reaches(class, param[1:len(param)-1])
	return reached || !known
}

// wider reports whether the class type other is above the class type param,
// as far as the siblings and the JDK's names tell: for an argument whose type
// is known to be below param, an overload that takes other, erased, never
// binds instead of one that takes param.
func (d *bodyDecompiler) wider(param, other string) bool {
	if other[0] != 'L' {
		return false
	}
	reached, _ := d.reaches(param[1:len(param)-1], other[1:len(other)-1])
	return reached
}

// accessible reports whether this class may name the class, as far as the
// siblings read it: one of another package only where it is public or
// protected, a protected nested one there only in a subclass of the class
// around it or a class written in one's text, a private nested one only in the same
// top-level class, and the classes around a nested one too. A class they do
// not read is taken to be.
func (d *bodyDecompiler) accessible(class string) bool {
	top := func(binary string) string { return strings.SplitN(binary, "$", 2)[0] }
	for depth := 0; class != "" && depth < 64; depth++ {
		read, ok := d.classFile, class == d.classFile.ThisClass
		if !ok {
			read, ok = SiblingClass(d.classFile.Siblings, class)
		}
		if !ok {
			return true
		}
		flags := read.Flags
		if inner, nested := InnerClassFlags(read)[class]; nested {
			flags = inner
		}
		outer := innerClasses(read)[class].outer
		switch {
		case flags&accPrivate != 0 && top(class) != top(d.classFile.ThisClass):
			return false
		case flags&(accPublic|accProtected|accPrivate) == 0 && packageOf(class) != packageOf(d.classFile.ThisClass):
			return false
		case flags&accProtected != 0 && packageOf(class) != packageOf(d.classFile.ThisClass):
			// The body of a subclass, with the classes written in its text.
			subclass := false
			for around := d.classFile; around != nil && !subclass; around = around.around {
				subclass, _ = d.reaches(around.ThisClass, outer)
			}
			if !subclass {
				return false
			}
		}
		class = outer
	}
	return true
}

// reaches reports whether want, an internal name, is class or a type above
// it, and whether the siblings and the JDK's names know every type on the
// way: the JDK's as the class file's release has them.
func (d *bodyDecompiler) reaches(class, want string) (reached, known bool) {
	if want == "java/lang/Object" {
		return true, true
	}
	seen, next, known := map[string]bool{}, []string{class}, true
	for len(next) > 0 {
		one := next[0]
		next = next[1:]
		if one == want {
			return true, true
		}
		if seen[one] || one == "java/lang/Object" {
			continue
		}
		seen[one] = true
		read, ok := d.classFile, one == d.classFile.ThisClass
		if !ok {
			read, ok = SiblingClass(d.classFile.Siblings, one)
		}
		if ok {
			next = append(next, read.Interfaces...)
			if read.SuperClass != "" {
				next = append(next, read.SuperClass)
			}
			continue
		}
		entry, ok := jdkNames()[one]
		if !ok || !inReleases(entry.in, jdkRelease(d.classFile.Major)) {
			known = false
			continue
		}
		next = append(next, entry.supersIn(jdkRelease(d.classFile.Major))...)
	}
	return false, known
}

// internalOf is the internal name of a class the text names, dotted, where
// the class or the siblings or the JDK's names know it, and "" where none
// does.
func (d *bodyDecompiler) internalOf(dotted string) string {
	name, _, _ := strings.Cut(dotted, "<")
	name = strings.ReplaceAll(name, ".", "/")
	for {
		if name == d.classFile.ThisClass {
			return name
		}
		if _, ok := SiblingClass(d.classFile.Siblings, name); ok {
			return name
		}
		if _, ok := jdkNames()[name]; ok || name == "java/lang/Object" {
			return name
		}
		cut := strings.LastIndexByte(name, '/')
		if cut < 0 {
			return ""
		}
		name = name[:cut] + "$" + name[cut+1:]
	}
}

// writtenHere reports whether this file writes the class: the one at its top,
// or one nested in it, as the class's own InnerClasses or EnclosingMethod
// tells, or the InnerClasses of the class it is named for, which writes it
// where it lists it (NestedClasses, construct), whatever its own file says;
// not a top-level class whose name has a `$` (`Use$Gen` beside `Use`). A
// nested class decompiled on its own is at the top of its file, and writes
// none around it.
func (d *bodyDecompiler) writtenHere(class string) bool {
	root := d.classFile
	for root.around != nil {
		root = root.around
	}
	for range 64 {
		enclosing := enclosingOf(class)
		if class == root.ThisClass || enclosing == "" {
			return class == root.ThisClass
		}
		nested, _ := d.classFile.nestedClass(class)
		if !nested {
			read, ok := d.classFile, enclosing == d.classFile.ThisClass
			if !ok {
				read, ok = SiblingClass(d.classFile.Siblings, enclosing)
			}
			if ok {
				_, nested = InnerClassFlags(read)[class]
			}
		}
		if !nested {
			return false
		}
		class = enclosing
	}
	return false
}

// inThisFile reports whether owner, a class this file writes, declares a
// member that matches, or inherits one from such a class; a constructor is
// never inherited, nor counted for an anonymous or local class: javac writes
// an anonymous one's, which passes source's arguments on to the superclass's
// (superConstructor), and adds the captures after a local one's parameters.
func (d *bodyDecompiler) inThisFile(owner string, constructor bool, matches func(Member) bool) bool {
	seen := map[string]bool{}
	var declares func(owner string) bool
	declares = func(owner string) bool {
		if seen[owner] || !d.writtenHere(owner) {
			return false
		}
		seen[owner] = true
		if cut := strings.LastIndexByte(owner, '$'); constructor && cut >= 0 && cut+1 < len(owner) && owner[cut+1] >= '0' && owner[cut+1] <= '9' {
			return false
		}
		declaring := d.classFile
		if owner != d.classFile.ThisClass {
			read, ok := SiblingClass(d.classFile.Siblings, owner)
			if !ok {
				return false
			}
			declaring = read
		}
		if slices.ContainsFunc(declaring.Methods, matches) {
			return true
		}
		if constructor {
			return false
		}
		return declares(declaring.SuperClass) || slices.ContainsFunc(declaring.Interfaces, declares)
	}
	return declares(owner)
}

// innerOfGeneric reports whether the class of that dotted name is an inner
// class of a class with type parameters, also of one further out through
// inner classes (`Outer<T>.Mid.Inner`), as InnerClasses, the siblings and
// the JDK's table say. A class none of them knows may be one, and so may a
// name the scope does not know.
func (d *bodyDecompiler) innerOfGeneric(dotted string) bool {
	class := d.internalOf(dotted)
	if class == "" {
		return true
	}
	inner, flags := innerClasses(d.classFile), InnerClassFlags(d.classFile)
	for range 64 {
		outer := inner[class].outer
		if outer == "" || flags[class]&accStatic != 0 {
			return false
		}
		read, ok := d.classFile, outer == d.classFile.ThisClass
		if !ok {
			read, ok = SiblingClass(d.classFile.Siblings, outer)
		}
		if entry, jdk := jdkNames()[outer]; !ok && (!jdk || entry.generic) ||
			ok && strings.HasPrefix(SignatureOf(read.Attributes, read.Pool), "<") {
			return true
		}
		class = outer
	}
	return false
}

// rawInText reports whether the text names the class of the value raw, as
// an instance of outer, the class around an inner class, and whether only
// as construct casts it to outer, raw, which a whole program names it as
// too: a raw value source (rawSource, also a `new` through an instance
// it names raw or of a class with type parameters of its own), cast where
// javac infers its type arguments from nothing (expr.CastRaw); a variable,
// which this file declares erased, a `new` but of an anonymous class, or a
// checkcast, which names the class raw, of a parameterized class; any other
// value of one, cast where the siblings declare outer, which a whole program
// writes erased, its members too (where the text names it raw already, an
// array's element, the cast changes nothing); and any value, `this`, `X.this`
// and the read of javac's `this$0` too, of a class whose superclass chain up
// to outer names a parameterized class raw as the text names it: a class this
// file writes names its superclass erased, but an anonymous one written inside
// another, also where the siblings do not read it, which its Signature tells
// has type arguments; any other as its Signature says, cast where a class the
// siblings declare names one with type arguments (`Sub extends Outer<String>`)
// or outer is one they declare. A value of a class the text does not know is
// raw where it is a variable, a `new`, a checkcast or `this`, cast so, as the
// class may name outer with type arguments. Where this class may not name
// outer, a value that would be cast is taken as the original class files name
// it, not raw.
func (d *bodyDecompiler) rawInText(value expr, outer string) (raw, cast bool) {
	// A class this one may not name takes no cast: the instance is left as
	// the original class files name it.
	defer func() {
		if cast && !d.accessible(outer) {
			raw, cast = false, false
		}
	}()
	_, variable := d.byName[value.Text]
	named := variable || value.Allocated && !value.Qualified && value.Anonymous == "" ||
		value.Cast && !strings.Contains(value.Type, "<")
	this := value.Text == "this" || strings.HasSuffix(value.Text, ".this") || strings.HasPrefix(value.Text, "this.this$")
	class := d.internalOf(value.Type)
	switch {
	case value.Raw:
		return true, value.CastRaw
	case value.Text == "this":
		class = d.classFile.ThisClass
	case class == "":
		return named || this, named || this
	}
	// A whole program writes a class the siblings declare erased, its
	// members too: an instance of one the text names with type arguments is
	// raw there.
	_, sibling := SiblingClass(d.classFile.Siblings, outer)
	sibling = sibling && !d.writtenHere(outer) && d.parameterized(outer)
	if !this && d.parameterized(class) {
		return named || sibling, !named && sibling
	}
	root := d.classFile
	for root.around != nil {
		root = root.around
	}
	mixed := sibling
	for range 64 {
		read, ok := d.classFile, class == d.classFile.ThisClass
		if !ok {
			read, ok = SiblingClass(d.classFile.Siblings, class)
		}
		if class == outer || !ok {
			return mixed, mixed
		}
		super := "L" + read.SuperClass + ";"
		if all, _ := supertypeSignatures(read); len(all) > 0 {
			super = all[0]
		}
		above, ok := classSignatureErasure(super)
		if !ok {
			return false, false
		}
		typed, written := strings.Contains(super, "<"), d.writtenHere(class)
		switch {
		case !typed && d.parameterized(above),
			typed && written && (class == root.ThisClass || !d.anonymousClass(class)):
			return true, false
		case typed && !written:
			mixed = true
		}
		class = above
	}
	return false, false
}

// parameterized is javac's isParameterized of a class this file or the
// siblings read, which a raw type of it erases the members of: the class has
// type parameters, or is an inner class, not static, of one javac takes as
// parameterized, as its own InnerClasses tell; of another, the JDK's table
// says. An inner class of a class neither tells is taken as not
// parameterized.
func (d *bodyDecompiler) parameterized(class string) bool {
	for range 64 {
		one, ok := d.classFile, class == d.classFile.ThisClass
		if !ok {
			one, ok = SiblingClass(d.classFile.Siblings, class)
		}
		if !ok {
			return jdkNames()[class].generic
		}
		if strings.HasPrefix(SignatureOf(one.Attributes, one.Pool), "<") {
			return true
		}
		outer := innerClasses(one)[class].outer
		if outer == "" || InnerClassFlags(one)[class]&accStatic != 0 {
			return false
		}
		class = outer
	}
	return false
}

// rawSource reports whether the method or field of owner, as the siblings
// read it, is declared of a class with type parameters, or an inner class of
// one (parameterized), without type arguments (`ArrayList raw()`), not of
// one that has some, a type variable or a class without type parameters:
// first as the text reads it, then as source did. A member of a class this
// file writes is declared, as the text declares it, erased, and a method of
// another class whose type variable of its own no parameter names
// (`<X> Outer<X> gen()`) is taken to return a raw type as the text calls it,
// cast so, the third answer (expr.CastRaw): javac infers that type variable
// from nothing there, its bound beside the original class files, where a
// whole program, which writes the method erased, returns it raw, not from the
// type arguments source may have written (`H.<String>gen()`). javac names the
// type of the receiver as the owner, so the member may be one owner
// inherits, which the classes above it declare: the first a class of owner's
// superclass chain declares where it is a field or a method not abstract;
// else that abstract one, alone where a class above it declares a method not
// abstract (javac takes that one to implement the interfaces'), and else
// beside every method of the interfaces above but one another of them
// overrides (`J extends I`), raw only where all of them are. Not a member
// the access does not reach: one static where it is not (static), a private
// one of a class above, an interface's static method, a package-private one
// where a class below it is of another package, which does not inherit it,
// or of another package than this class's, nor a protected one of another
// package where this class is not below its class. javac's lookup of a field
// stops at the first class that declares one of the name, also one the
// access does not reach, and goes on to the interfaces of the classes below
// it. Through a supertype named raw (`implements G`), and one above that, a
// member not static of a generic class is erased, as javac's
// Types.memberType erases one of a class it takes as parameterized. A class
// of the chain neither the siblings nor the JDK's table know may declare a
// method, which leaves it unknown, not raw, before an abstract one is found;
// a field there would be ambiguous beside an interface's. One javac added
// has no Signature to tell: a bridge that makes a method public is passed
// for the method it calls above, and a captured `val$x` or a `this$0`,
// declared nowhere else, is taken to have type arguments; where the class is
// decompiled on its own, which declares them raw, the read takes them raw as
// the text names them (rawSynthetic), not as source passed them. The fourth
// answer tells whether a raw receiver of owner, of a member not static, erases
// it, as Types.memberType does: one a class javac takes as parameterized
// declares, not one a class or an interface without type parameters above
// declares (`G<T> extends Base`); where several interfaces declare it, all of
// them.
func (d *bodyDecompiler) rawSource(owner, name, descriptor string, static bool) (bool, bool, bool, bool) {
	method := strings.HasPrefix(descriptor, "(")
	caller := d.classFile.ThisClass
	read := func(class string) (*ClassFile, bool) {
		if class == d.classFile.ThisClass {
			return d.classFile, true
		}
		return SiblingClass(d.classFile.Siblings, class)
	}
	// declared is the member the access reaches in class, and whether class
	// declares a field of the name, where javac's lookup of one stops.
	declared := func(class string, one *ClassFile, inherited bool) (Member, bool, bool) {
		members := one.Fields
		if method {
			members = one.Methods
		}
		here := packageOf(class) == packageOf(caller)
		named := !method && slices.ContainsFunc(members, func(m Member) bool { return m.Name == name && m.Flags&accSynthetic == 0 })
		at := slices.IndexFunc(members, func(m Member) bool {
			access := m.Flags & (accPublic | accProtected | accPrivate)
			if m.Name != name || m.Descriptor != descriptor || m.Flags&accSynthetic != 0 || (m.Flags&accStatic != 0) != static ||
				access == accPrivate && class != owner || access == 0 && (!inherited || !here) ||
				method && one.Flags&accInterface != 0 && m.Flags&accStatic != 0 && class != owner {
				return false
			}
			below, known := d.reaches(caller, class)
			return access != accProtected || here || below || !known
		})
		if at < 0 {
			return Member{}, false, named
		}
		return members[at], true, named
	}
	erased := map[string]bool{}
	erase := func(class string, one *ClassFile) {
		all, _ := supertypeSignatures(one)
		for _, supertype := range all {
			if above, ok := classSignatureErasure(supertype); ok &&
				(erased[class] || !strings.Contains(supertype, "<") && d.parameterized(above)) {
				erased[above] = true
			}
		}
	}
	rawType := func(typ string) bool {
		return strings.HasPrefix(typ, "L") && !strings.Contains(typ, "<") && d.parameterized(typ[1:len(typ)-1])
	}
	raw := func(class string, one *ClassFile, member Member) (bool, bool, bool, bool) {
		erasable := d.parameterized(class)
		erasure := descriptor[strings.LastIndexByte(descriptor, ')')+1:]
		typ, signature := erasure, SignatureOf(member.Attributes, one.Pool)
		if signature != "" && (!erased[class] || member.Flags&accStatic != 0 || !d.parameterized(class)) {
			signature, _, _ = strings.Cut(signature, "^")
			typ = signature[strings.LastIndexByte(signature, ')')+1:]
		}
		if d.writtenHere(class) {
			return rawType(erasure), rawType(typ), false, erasable
		}
		inferred := method && !rawType(typ) && rawType(erasure) && inferredFromNothing(signature)
		return rawType(typ) || inferred, rawType(typ), inferred, erasable
	}
	type candidate struct {
		class  string
		read   *ClassFile
		member Member
	}
	var found []candidate
	var interfaces []string
	abstract := false
	packages := map[string]bool{}
	for class, seen := owner, map[string]bool{}; class != "" && !seen[class]; {
		seen[class] = true
		one, ok := read(class)
		if !ok {
			if _, jdk := jdkNames()[class]; !jdk && !abstract && method {
				return false, false, false, false
			}
			break
		}
		inherited := len(packages) == 0 || len(packages) == 1 && packages[packageOf(class)]
		packages[packageOf(class)] = true
		member, ok, named := declared(class, one, inherited)
		if !ok && named {
			break
		}
		concrete := ok && (!method || one.Flags&accInterface == 0 && member.Flags&accAbstract == 0)
		switch {
		case abstract && concrete:
			return raw(found[len(found)-1].class, found[len(found)-1].read, found[len(found)-1].member)
		case abstract:
		case concrete:
			return raw(class, one, member)
		default:
			erase(class, one)
			interfaces = append(interfaces, one.Interfaces...)
			if ok {
				found = append(found, candidate{class, one, member})
				abstract = one.Flags&accInterface == 0
			}
		}
		class = one.SuperClass
	}
	for seen := map[string]bool{}; len(interfaces) > 0; interfaces = interfaces[1:] {
		class := interfaces[0]
		one, ok := read(class)
		if seen[class] || !ok {
			continue
		}
		seen[class] = true
		erase(class, one)
		if member, ok, _ := declared(class, one, true); ok {
			found = append(found, candidate{class, one, member})
		}
		interfaces = append(interfaces, one.Interfaces...)
	}
	text, source, cast, erasable, some := true, true, false, true, false
	for _, one := range found {
		if slices.ContainsFunc(found, func(other candidate) bool {
			overrides, _ := d.reaches(other.class, one.class)
			return other.class != one.class && overrides
		}) {
			continue
		}
		inText, inSource, inferred, erased := raw(one.class, one.read, one.member)
		text, source, cast, erasable, some = text && inText, source && inSource, cast || inferred, erasable && erased, true
	}
	return some && text, some && source, some && text && cast, some && erasable
}

// inferredFromNothing reports whether a method's Signature returns a
// type that names a type variable of the method's own that no parameter
// names, in its type arguments (`<X> Outer<X> gen()`) or as itself
// (`<X, Y extends Outer<X>> Y genY()`).
func inferredFromNothing(signature string) bool {
	names, _, rest := typeParameters(signature)
	parameters, returned, ok := strings.Cut(rest, ")")
	if !ok {
		return false
	}
	for _, name := range names {
		if variable := "T" + name + ";"; strings.Contains(returned, variable) && !strings.Contains(parameters, variable) {
			return true
		}
	}
	return false
}

// typeParameters reads the type parameters a method's Signature opens with:
// their names, the text of each one's bounds, and what follows them, from
// the parameters on.
func typeParameters(signature string) ([]string, map[string]string, string) {
	r := &signatureReader{text: signature}
	if r.peek() != '<' {
		return nil, nil, signature
	}
	r.take()
	var names []string
	bounds := map[string]string{}
	for r.peek() != '>' && r.at < len(r.text) {
		colon := strings.IndexByte(r.text[r.at:], ':')
		if colon < 0 {
			return nil, nil, ""
		}
		name := r.text[r.at : r.at+colon]
		r.at += colon
		from := r.at
		for r.peek() == ':' {
			if r.take(); r.peek() != ':' {
				r.referenceType()
			}
		}
		names, bounds[name] = append(names, name), r.text[from:r.at]
	}
	return names, bounds, r.text[min(r.at+1, len(r.text)):]
}

// rawSynthetic reports a field javac added to this class (`this$0`,
// `val$x`), which has no Signature, read where the class is at the top of its
// file: the text declares it, of the raw type its descriptor names.
func (d *bodyDecompiler) rawSynthetic(field MemberRef) bool {
	if field.Owner != d.classFile.ThisClass || d.classFile.around != nil || !strings.HasPrefix(field.Descriptor, "L") {
		return false
	}
	for _, one := range d.classFile.Fields {
		if one.Name == field.Name && one.Descriptor == field.Descriptor {
			return one.Flags&accSynthetic != 0 && d.parameterized(field.Descriptor[1:len(field.Descriptor)-1])
		}
	}
	return false
}

// superConstructor tells, of the constructor of an anonymous class read
// beside, the superclass constructor the arguments source wrote in its `new`
// go on to: the class, the descriptor, erased as the superclass declares it,
// and which of them each argument is, -1 for one it does not pass on. That
// is what the constructor's own `super(..)` loads (superArguments): what
// javac captured, it stores into a field instead, and for a release of 18
// or later it hands an anonymous class the enclosing instance also where
// nothing reads it, and keeps it nowhere. Not where that call loads
// anything else.
func (d *bodyDecompiler) superConstructor(owner, descriptor string) (string, string, []int, bool) {
	if !d.anonymousClass(owner) {
		return "", "", nil, false
	}
	anonymous, ok := SiblingClass(d.classFile.Siblings, owner)
	if !ok {
		return "", "", nil, false
	}
	loads, called, ok := superArguments(anonymous, descriptor)
	if !ok {
		return "", "", nil, false
	}
	params := descriptorParameters(descriptor)
	at, passed := make([]int, len(params)), make([]string, len(loads))
	for i, one := range parameterSlots(descriptor, false) {
		if at[i] = slices.Index(loads, one.Slot); at[i] >= 0 {
			passed[at[i]] = params[i]
		}
	}
	if slices.Contains(passed, "") {
		return "", "", nil, false
	}
	return anonymous.SuperClass, called, at, true
}

// superArguments reads the constructor of the descriptor given that javac
// wrote for an anonymous class, for its `super(..)`: the slot each argument
// is loaded from, and the descriptor of the constructor called. Before
// nestmates (11) javac reaches a private one through one of its own, which
// takes a null last: that is not an argument. False where the constructor or
// that call is not there, or an argument is not a load.
func superArguments(anonymous *ClassFile, descriptor string) ([]int, string, bool) {
	for _, method := range anonymous.Methods {
		if method.Name != "<init>" || method.Descriptor != descriptor {
			continue
		}
		code, err := ReadCode(method, anonymous.Pool)
		if err != nil || code == nil {
			return nil, "", false
		}
		instructions, err := DecodeInstructions(anonymous, code.Code)
		if err != nil {
			return nil, "", false
		}
		instructions = withoutNullChecks(instructions, anonymous.Pool)
		for i, one := range instructions {
			if one.Mnemonic != "invokespecial" {
				continue
			}
			call, ok := PoolMemberRef(anonymous.Pool, uint16(one.Arg))
			if !ok || call.Owner != anonymous.SuperClass {
				return nil, "", false
			}
			params := descriptorParameters(call.Descriptor)
			if len(params) > 0 && i > 0 && instructions[i-1].Mnemonic == "aconst_null" {
				params, i = params[:len(params)-1], i-1
			}
			n := len(params)
			if i < n {
				return nil, "", false
			}
			var loads []int
			for _, load := range instructions[i-n : i] {
				if !isOneOf(opBase(load.Mnemonic), "ilfda", "load") {
					return nil, "", false
				}
				loads = append(loads, slotOf(load))
			}
			return loads, "(" + strings.Join(params, "") + ")V", true
		}
		return nil, "", false
	}
	return nil, "", false
}

// callArguments pops a call's arguments, coerced to the parameter types of
// its descriptor. A literal `null` where `Object` is declared is cast - except
// on a call whose receiver (when the call has one) is itself a call: that
// receiver has the parameterized type the real class gives it, and a generic
// `T` there erases to `Object` in the descriptor but is not one to javac, so
// the cast would not compile; without it another overload may be taken. That
// is a refusal, unless the pass casts such a receiver to the raw class the
// call names (ClassFile.rawReceivers), whose members are erased as the
// descriptor is. A `new` of a class is no such receiver, written raw, unless
// of an anonymous one, which names its type arguments (`new ArrayList<String>()
// { .. }`), or of an inner class of a generic one through an instance, which
// is of that instance's parameterized type (`o.new Inner()`, innerOfGeneric);
// a call on a `new` is. The arguments of an anonymous class's `new` bind the
// superclass constructor they go on to, and are cast for its overloads; what
// javac captured is read back by name, and never cast.
func (d *bodyDecompiler) callArguments(owner, name, descriptor string, hasReceiver bool) ([]string, error) {
	params := parameterSlots(descriptor, true)
	binds, bindsDescriptor, bindsAt, arguments := owner, descriptor, []int(nil), map[string]string(nil)
	if name == "<init>" {
		if super, superDescriptor, at, ok := d.superConstructor(owner, descriptor); ok {
			binds, bindsDescriptor, bindsAt, arguments = super, superDescriptor, at, d.superTypeArguments(owner, super)
		}
	}
	// The constructor a call binds is told as erased where its class has type
	// parameters, or is not read: a `new` names no type arguments, and an
	// anonymous class's are put in for an overload's type variables
	// (overloadedBeside). One of an inner class of a parameterized class is of
	// its outer instance's type, the first argument, raw where the text names
	// that raw (rawInText).
	receiverIsCall, rawOwner := false, false
	if name == "<init>" {
		read, ok := d.classFile, binds == d.classFile.ThisClass
		if !ok {
			read, ok = SiblingClass(d.classFile.Siblings, binds)
		}
		rawOwner = !ok || strings.HasPrefix(SignatureOf(read.Attributes, read.Pool), "<")
		if outer := len(d.stack) - len(params); !rawOwner && binds == owner && outer >= 0 && len(params) > 0 &&
			params[0].Type == strings.ReplaceAll(enclosingOf(owner), "/", ".") {
			rawOwner, _ = d.rawInText(d.stack[outer], enclosingOf(owner))
		}
	}
	receiverAt := len(d.stack) - len(params) - 1
	if hasReceiver && receiverAt >= 0 {
		receiver := d.stack[receiverAt]
		receiverIsCall = receiver.Effects && receiver.Pending == 0 && (!receiver.Allocated ||
			strings.Contains(receiver.Type, "<") || !strings.HasPrefix(receiver.Text, "new ") && d.innerOfGeneric(receiver.Type))
		// The text names the owner raw where the receiver is a `new` of it, a
		// variable of it, a cast to it or a raw value source of it, also a
		// `new` through an instance the text names raw or of a class with type
		// parameters of its own (construct).
		rawOwner = d.namedRaw(receiver) && d.internalOf(receiver.Type) == owner
	}
	rawReceiver := false
	d.unchecked, d.uncheckedInSource = false, false
	args := make([]string, len(params))
	for i := len(params) - 1; i >= 0; i-- {
		value, err := d.pop()
		if err != nil {
			return nil, err
		}
		target := params[i].Type
		text, err := d.coerceInto(value, target)
		if err != nil {
			return nil, err
		}
		// A signature-polymorphic method is linked against the types its
		// arguments have in source, which the call site's descriptor names:
		// written as anything narrower, as a lambda, which has no type of its
		// own, or as a bare `null`, the call asks for another method type, and
		// invokeExact throws WrongMethodTypeException. So an argument is cast
		// unless it is sure to have the type named: a variable declared so, a
		// cast and a string. A call or a field may be of a type variable,
		// erased here and inferred by javac, and javac types a conditional
		// Object. An anonymous class has no name to cast to - not one
		// written inline, which its own file knows by one - and its `new`
		// and its `this` are of its own type already.
		if _, polymorphic := signaturePolymorphic[owner+"."+name]; polymorphic && !primitiveTypeNames[target] &&
			(!d.classFile.Inlined || target != strings.ReplaceAll(d.classFile.ThisClass, "/", ".")) {
			typ, writable := sourceTypeName(target, d.scope())
			held, named := d.byName[value.Text]
			exact := value.Type == typ && text == value.Text &&
				(named && held.Authoritative || value.Cast || stringText.MatchString(text))
			if writable && !exact {
				operand := at(value, precUnary)
				if text != value.Text {
					operand = "(" + text + ")"
				}
				text = "(" + typ + ") " + operand
			}
		}
		// A bridge hands a parameter on to a wider one where it calls a
		// method of the raw superclass (`tryAdvance(Object)` behind
		// `tryAdvance(Consumer)`): as it is, the call would take the bridge
		// itself.
		if d.bridge && text == value.Text && !value.Cast && !primitiveTypeNames[target] &&
			value.Type != sourceTypeText(target, d.scope()) {
			text = "(" + sourceTypeText(target, d.scope()) + ") " + at(value, precUnary)
		}
		if value.Lambda && text == value.Text && lambdaOverloaded[owner+"."+name] {
			text = namedLambda(value).Text
		}
		d.lambdaArgument = d.lambdaArgument || value.Lambda && text == value.Text
		bound := i
		if bindsAt != nil {
			bound = bindsAt[i]
		}
		// A variable whose type is only a guess - no debug table, and not a
		// parameter - is declared as what was stored into it, which can be
		// narrower than what source declared: javac then binds another
		// overload (`Object x = s; log(x);` with `log(CharSequence)` beside
		// `log(Object)`). Passed as the type the call was compiled against,
		// it binds the same one; a widening cast compiles to nothing. Only
		// for a method one of the classes this file writes declares, whose
		// members are written erased: one of a library keeps its type
		// arguments, which an erased type does not satisfy (`a.compareTo((Enum)
		// b)` - inherited from Enum - or `List.of((Object) x)`), and may take a
		// type this class cannot name.
		if guessed, ok := d.byName[value.Text]; ok && text == value.Text && !guessed.Authoritative && bound >= 0 &&
			d.declaredInThisFile(binds, name, bindsDescriptor) &&
			!primitiveTypeNames[target] && !primitiveTypeNames[guessed.Type] &&
			sourceTypeText(target, d.scope()) != guessed.Type {
			text = "(" + sourceTypeText(target, d.scope()) + ") " + text
		}
		// Beside an overload of as many parameters, of another type at this
		// one, an argument of a narrower type than the parameter may bind
		// that one: a literal (`pub("s")` for `pub((Object) "s")` beside
		// `pub(String)`), a value of a subclass, and a call of a generic
		// method, whose type javac infers where its descriptor says Object
		// (`pub(id("z"))`). Passed as the type the call was compiled against,
		// it binds the same method.
		if text == value.Text && text != "null" && !value.Lambda && !primitiveTypeNames[target] &&
			!primitiveTypeNames[value.Type] && bound >= 0 {
			// An anonymous class's parameter is of the type its `new` gives the
			// superclass constructor's, that of a class this file writes
			// erased, as that class is written.
			param, paramType := descriptorParameters(descriptor)[i], target
			if bindsAt != nil && d.writtenHere(binds) {
				param, paramType = descriptorParameters(bindsDescriptor)[bound], parameterSlots(bindsDescriptor, true)[bound].Type
			}
			typ, writable := sourceTypeName(paramType, d.scope())
			// A variable is of the type it is declared, whatever was last
			// stored in it. A call that returns Object or an array of it may
			// be of any type, as a generic method's, not a `new`.
			valueType, settled := value.Type, true
			if held, named := d.byName[value.Text]; named {
				valueType, settled = held.Type, !held.Open && !held.Tentative
			}
			if valueType == typ && (target == "java.lang.Object" || target == "java.lang.Object[]") && value.Effects &&
				!value.Cast && !value.Allocated {
				valueType = ""
			}
			// An overload of a parameter above this one, erased, never binds
			// instead of it for an argument known to be below this one. A
			// variable only tentatively of its type is below it all the same,
			// but may be declared narrower yet, after the call is written:
			// which overloads take it is not known.
			fits := false
			if valueType != "" && param[0] == 'L' && !strings.HasSuffix(valueType, "[]") {
				if class := d.internalOf(valueType); class != "" {
					fits, _ = d.reaches(class, param[1:len(param)-1])
				}
			}
			if !settled {
				valueType = ""
			}
			takes := func(other string, variable bool) bool {
				return d.mayTake(valueType, other) && (!fits || variable || !d.wider(param, other))
			}
			// Nor is it cast to a type this class may not name, which source
			// could not have written either.
			element := strings.TrimLeft(param, "[")
			if writable && valueType != typ && (element[0] != 'L' || d.accessible(element[1:len(element)-1])) {
				overloaded, cast := d.declaredInThisFile(binds, name, bindsDescriptor) &&
					d.overloadedInThisFile(binds, name, bindsDescriptor, bound, takes), ""
				if !overloaded {
					overloaded, cast = d.overloadedBeside(binds, rawOwner, arguments, name, bindsDescriptor, bound, takes)
				}
				if cast == "" || value.Unchecked {
					cast = typ
				}
				// A value is typed on its own inside a cast, not by the parameter
				// (`(List<String>) List.of()` is a List<Object>, and so is a
				// field or a variable of one): through the raw type, the cast
				// with type arguments takes it.
				if operand := at(value, precUnary); overloaded {
					if cast != typ {
						operand = "(" + typ + ") " + operand
					}
					text = "(" + cast + ") " + operand
				}
			}
		}
		// Java narrows an int constant implicitly when it is assigned, but never
		// when it is passed: `f((byte) 3)` is the only way to write the call.
		narrows := (target == "byte" || target == "short") && intLiteralText.MatchString(text)
		// A bare `null` where an `Object` is declared re-resolves the overload -
		// `String.valueOf(null)` binds `char[]` and throws - so the type the call
		// was compiled against is written back. Only `Object` gets it: a cast to
		// any other reference type is a `checkcast` the original did not have.
		//
		// ponytail: that leaves a narrower hole - a parameter typed `CharSequence`
		// with a `String` overload alongside it also re-resolves. Closing it needs
		// the callee's other overloads, which live outside this class file.
		if text == "null" && target == "java.lang.Object" && receiverIsCall {
			if !d.classFile.rawReceivers || d.stack[receiverAt].Shared != 0 {
				return nil, bail(nullArgumentOfACall)
			}
			rawReceiver = true
		}
		if narrows || (text == "null" && target == "java.lang.Object") {
			text = "(" + sourceTypeText(target, d.scope()) + ") " + text
		}
		// A char, byte or short passed where a wider integral type is declared
		// is the same widening in bytecode and possibly another overload in
		// source: `print(c)` writes the character, and `(int) c` is what the
		// descriptor says was meant.
		if target == "int" && (value.Type == "char" || value.Type == "byte" || value.Type == "short") ||
			target == "short" && value.Type == "byte" {
			text = "(" + target + ") " + at(value, precUnary)
		}
		args[i] = text
		// A cast with type arguments takes the value out of the raw type; a
		// generic method's call javac infers from the parameter here, not
		// from nothing (expr.CastRaw).
		if typed := strings.HasPrefix(text, "(") && strings.Contains(text[:strings.IndexByte(text, ')')+1], "<"); (value.Raw ||
			d.namedRaw(value) && d.parameterized(d.internalOf(value.Type))) && !value.CastRaw && !typed &&
			d.takesTypeArguments(owner, name, descriptor, i) {
			d.unchecked, d.uncheckedInSource = true, d.uncheckedInSource || value.Unchecked
		}
	}
	if rawReceiver {
		receiver := d.stack[len(d.stack)-1]
		ownerType := typeName(owner, d.scope())
		receiver.Text = "(" + ownerType + ") " + at(receiver, precUnary)
		receiver.Prec, receiver.Type, receiver.Raw = precUnary, ownerType, receiver.Raw || d.parameterized(owner)
		d.stack[len(d.stack)-1] = receiver
	}
	return args, nil
}

// namedRaw reports whether the text names the type of a value without type
// arguments: a raw value (expr.Raw), a variable the text declares erased, not
// one an anonymous class types (`Gen<Integer> var1 = new Gen<Integer>() {}`),
// a `new`, an anonymous one only where it names none (`new Gen() {}`), not one
// through an outer instance, which construct tells, or a cast that names none.
func (d *bodyDecompiler) namedRaw(value expr) bool {
	held, variable := d.byName[value.Text]
	return value.Raw || variable && !strings.Contains(held.Type, "<") ||
		value.Allocated && !value.Qualified && (value.Anonymous == "" || !strings.Contains(value.Type, "<")) ||
		value.Cast && !strings.Contains(value.Type, "<")
}

// takesTypeArguments reports whether the parameter at of the method that
// owner, a class or an interface above it, or this class, as source declared
// it, declares is of a class with type arguments, as its Signature says,
// or of a type variable of the method's own bounded by one, also through
// another (`<Y extends Outer<String>.In, X extends Y> m(X x)`); not of `?`
// alone or `? extends Object`, which javac takes a raw value for with no
// unchecked warning, and erases nothing (`List<?>`). The first of owner's
// superclass chain that declares it is the one, then the interfaces'; a
// class of the chain the siblings do not read may declare it, which leaves
// it unknown, taken as not, but one of the JDK's, as jdkClass or the table
// in any release tells, taken to declare nothing (`Thread`, `jdk.jfr.Event`):
// one the table lists of a package the JDK has dropped too, which
// a library gives where the JDK does not (JAXB's `XmlAdapter`),
// mostly with the API of the JDK's last release that had it, which
// releaseOf reads for it too. A type variable of the class is of
// the type arguments of a receiver, which the text does not know.
func (d *bodyDecompiler) takesTypeArguments(owner, name, descriptor string, at int) bool {
	count := len(descriptorParameters(descriptor))
	read := func(class string) (*ClassFile, bool) {
		if class == d.classFile.ThisClass {
			return d.classFile, true
		}
		return SiblingClass(d.classFile.Siblings, class)
	}
	// declared tells whether class declares the method, and if so whether
	// it takes type arguments at.
	declared := func(class *ClassFile) (bool, bool) {
		i := slices.IndexFunc(class.Methods, func(m Member) bool { return m.Name == name && m.Descriptor == descriptor })
		if i < 0 {
			return false, false
		}
		signature := SignatureOf(class.Methods[i].Attributes, class.Pool)
		param, _ := signatureParameter(signature, at, count)
		_, bounds, _ := typeParameters(signature)
		for depth := 0; strings.HasPrefix(param, "T") && depth < 8; depth++ {
			bound, own := bounds[param[1:len(param)-1]]
			if !own {
				break
			}
			param = strings.TrimLeft(bound, ":")
		}
		return true, strings.HasPrefix(param, "L") && strings.Contains(unboundedWildcards.ReplaceAllString(param, ""), "<")
	}
	var interfaces []string
	for class, depth := owner, 0; class != "" && depth < 64; depth++ {
		one, ok := read(class)
		if _, listed := jdkNames()[class]; !ok && !listed && !jdkClass(class) {
			return false
		} else if !ok {
			break
		}
		if found, takes := declared(one); found {
			return takes
		}
		interfaces = append(interfaces, one.Interfaces...)
		class = one.SuperClass
	}
	for seen := map[string]bool{}; len(interfaces) > 0 && len(seen) < 64; interfaces = interfaces[1:] {
		one, ok := read(interfaces[0])
		if seen[interfaces[0]] || !ok {
			continue
		}
		seen[interfaces[0]] = true
		if found, takes := declared(one); found {
			return takes
		}
		interfaces = append(interfaces, one.Interfaces...)
	}
	return false
}

// unboundedWildcards matches the type arguments of a Signature that are `?`
// or `? extends Object` alone.
var unboundedWildcards = regexp.MustCompile(`<(?:\*|\+Ljava/lang/Object;)+>`)

// nullArgumentOfACall is the refusal of a null argument to a method of a
// call's result, which a pass with raw receivers may write after all.
const nullArgumentOfACall = "a null argument to a method of a call's result"

// intLiteralText matches a rendered int constant, which is what may need a cast.
var intLiteralText = regexp.MustCompile(`^-?\d+$`)

// noSpaceText matches a rendered value that is a single token: a name or a literal.
var noSpaceText = regexp.MustCompile(`^\S+$`)

// castText matches a rendered value that is a primitive cast of one.
var castText = regexp.MustCompile(`^\((?:int|char|byte|short)\) `)

// coercedExpr is value where a target-typed value belongs, kept an expression so
// the caller can still parenthesize it.
func (d *bodyDecompiler) coercedExpr(value expr, target string) (expr, error) {
	text, err := d.coerceInto(value, target)
	if err != nil {
		return expr{}, err
	}
	if text == value.Text {
		return value, nil
	}
	// What the rewrite produces is a literal (`true`, `'a'`) or something with an
	// operator in it (`(char) 200`, a materialized boolean's own ternary); the
	// latter gets the lowest precedence, so it is parenthesized wherever it lands
	// rather than needing its real level worked out.
	prec := 0
	if noSpaceText.MatchString(text) {
		prec = precPrimary
	} else if castText.MatchString(text) {
		prec = precUnary
	}
	return expr{Text: text, Prec: prec, Type: target}, nil
}

// concat reconstructs a string concatenation, which javac compiles to an
// invokedynamic whose bootstrap is StringConcatFactory.makeConcatWithConstants:
// the recipe (its first bootstrap argument) is the result text with \u0001 where
// a stack argument goes and \u0002 where one of the remaining bootstrap
// constants does. makeConcat is the same call with no literal parts at all.
// dynamic writes one invokedynamic. javac writes two of them: a string
// concatenation, and the lambda or method reference LambdaMetafactory builds.
func (d *bodyDecompiler) dynamic(index uint16) error {
	pool := d.classFile.Pool
	entry := PoolAt(pool, index)
	if entry == nil || entry.Tag != TagInvokeDynamic {
		return bail("bad invokedynamic reference")
	}
	_, siteDescriptor, haveSite := PoolNameAndType(pool, entry.NameAndType)
	var factory MemberRef
	haveFactory := false
	var bootstrap BootstrapMethod
	haveBootstrap := int(entry.Bootstrap) < len(d.bootstraps)
	if haveBootstrap {
		bootstrap = d.bootstraps[entry.Bootstrap]
		if handle := PoolAt(pool, bootstrap.HandleIndex); handle != nil && handle.Tag == TagMethodHandle {
			factory, haveFactory = PoolMemberRef(pool, handle.RefIndex)
		}
	}
	if !haveSite || !haveBootstrap || !haveFactory {
		return bail("bad invokedynamic reference")
	}
	if factory.Owner == "java/lang/invoke/StringConcatFactory" {
		return d.concat(siteDescriptor, bootstrap, factory)
	}
	if factory.Owner == "java/lang/invoke/LambdaMetafactory" {
		// `altMetafactory` takes the same three arguments first and flags after
		// them. A serializable lambda and the bridges an interface asks for are
		// nothing source wrote - javac derives both from the type the lambda is
		// assigned to - so those write back as the lambda they were. Extra
		// marker interfaces do not: source names them in an intersection cast,
		// which this phase does not write.
		if factory.Name == "metafactory" ||
			(factory.Name == "altMetafactory" && lambdaFlagsAreImplied(pool, bootstrap)) {
			return d.lambda(siteDescriptor, bootstrap)
		}
	}
	// Named for what source wrote, where the bootstrap says it: a reader of the
	// bail has to know which construct of theirs is missing.
	if factory.Owner == "java/lang/runtime/SwitchBootstraps" {
		if factory.Name == "typeSwitch" {
			return d.typeSwitch(bootstrap)
		}
		return bail("a pattern-matching switch")
	}
	if factory.Owner == "java/lang/runtime/ObjectMethods" {
		return bail("a member generated for a record")
	}
	return bail("an invokedynamic that is neither a lambda nor a concatenation")
}

// typeSwitch takes the `SwitchBootstraps.typeSwitch` a pattern-matching switch
// is compiled into: it is handed the selector and a restart index and answers
// which case matched, and the cases themselves are its bootstrap arguments, one
// per index. The `switch` that follows is left to read the selector straight,
// with the type each index stands for as its label.
func (d *bodyDecompiler) typeSwitch(bootstrap BootstrapMethod) error {
	restart, err := d.pop()
	if err != nil {
		return err
	}
	// javac keeps the restart index in a local of its own, set to zero in front
	// of the switch; a guarded case sets it to the next case and comes back to
	// the indy, so a second write to that local is a `when` clause - and
	// reading the selector straight would lose where the switch restarts,
	// which is the branch it then takes.
	if restart.Text != "0" && !d.restartAlwaysZero(restart.Text) {
		return bail("a pattern-matching switch with a guard")
	}
	selector, err := d.pop()
	if err != nil {
		return err
	}
	labels := map[int]string{}
	for index, argument := range bootstrap.ArgumentIndexes {
		name := PoolClassName(d.classFile.Pool, argument)
		if name == "" {
			// A constant case label (`case 1 ->` over an Integer, an enum
			// constant) is not a type, and the number is no label for it.
			return bail("a pattern-matching switch over constants")
		}
		labels[index] = typeName(name, d.scope())
	}
	if len(labels) == 0 {
		return bail("a pattern-matching switch without cases")
	}
	// A `case null` is the index javac answers with for a null selector; every
	// other switch over a reference throws instead, which is the null check in
	// front of the indy.
	labels[-1] = ""
	d.patternCases = labels
	d.push(selector)
	return nil
}

// restartAlwaysZero reports a restart index this body only ever sets to zero.
// javac writes `iconst_0; istore` in front of every pattern switch - two
// switches in one method share the local - while a guard stores the case to go
// on from, which is never zero.
func (d *bodyDecompiler) restartAlwaysZero(name string) bool {
	slot, found := -1, false
	for at, one := range d.locals {
		if one != nil && one.Name == name {
			slot, found = at, true
			break
		}
	}
	if !found {
		return false
	}
	for _, b := range d.blocks {
		if b == nil {
			continue
		}
		for at, instruction := range b.Instructions {
			base := opBase(instruction.Mnemonic)
			stores := isOneOf(base, "ilfda", "store") || base == "iinc"
			if !stores || slotOf(instruction) != slot {
				continue
			}
			if at == 0 || b.Instructions[at-1].Mnemonic != "iconst_0" {
				return false
			}
		}
	}
	return true
}

// lambdaFlagsAreImplied reports an `altMetafactory` whose flags say nothing
// about what source wrote: FLAG_SERIALIZABLE (1) and FLAG_BRIDGES (4) follow
// from the interface the lambda is assigned to, FLAG_MARKERS (2) does not.
func lambdaFlagsAreImplied(pool []*Constant, bootstrap BootstrapMethod) bool {
	if len(bootstrap.ArgumentIndexes) < 4 {
		return false
	}
	entry := PoolAt(pool, bootstrap.ArgumentIndexes[3])
	if entry == nil || entry.Tag != TagInt {
		return false
	}
	const flagMarkers = 2
	return entry.Int&flagMarkers == 0
}

// lambda writes a lambda or a method reference: `LambdaMetafactory.metafactory`
// is handed the interface method's type, the method javac compiled the body
// into, and the type it is instantiated at; the call site takes the captured
// values and returns the interface. A body javac generated is inlined, which is
// the lambda source wrote; a method reference points at a method that was
// already there.
func (d *bodyDecompiler) lambda(siteDescriptor string, bootstrap BootstrapMethod) error {
	pool := d.classFile.Pool
	if len(bootstrap.ArgumentIndexes) < 3 {
		return bail("a lambda without an implementation")
	}
	samType := PoolAt(pool, bootstrap.ArgumentIndexes[0])
	handle := PoolAt(pool, bootstrap.ArgumentIndexes[1])
	instantiated := PoolAt(pool, bootstrap.ArgumentIndexes[2])
	if samType == nil || samType.Tag != TagMethodType || handle == nil ||
		handle.Tag != TagMethodHandle || instantiated == nil || instantiated.Tag != TagMethodType {
		return bail("a lambda without an implementation")
	}
	sam := PoolUtf8(pool, samType.Index)
	exact := PoolUtf8(pool, instantiated.Index)
	target, okTarget := PoolMemberRef(pool, handle.RefIndex)
	if sam == "" || exact == "" || !okTarget {
		return bail("a lambda without an implementation")
	}
	// The captured values are the call site's arguments; the interface method's
	// own parameters are what the lambda has to name.
	captureTypes := parameterSlots(siteDescriptor, true)
	captures := make([]string, len(captureTypes))
	for i := len(captureTypes) - 1; i >= 0; i-- {
		value, err := d.pop()
		if err != nil {
			return err
		}
		capture, err := d.coerceInto(value, captureTypes[i].Type)
		if err != nil {
			return err
		}
		captures[i] = capture
		entry, isLocal := d.byName[captures[i]]
		if isLocal {
			d.captured = append(d.captured, entry)
		}
		// javac evaluates a captured value *here* and hands it over; the lambda
		// this writes reads the text again every time it runs. That is the same
		// value only for a variable - a field or an array element can change, and
		// `name::toUpperCase` would then upper-case whatever the field holds later.
		if !isLocal && captures[i] != "this" && !isConstantText(captures[i]) {
			return bail("a lambda that captures more than a variable")
		}
	}
	// A parameter the interface passes as its erased type is cast at the use,
	// which is what the body javac generated does.
	erased := parameterSlots(sam, true)
	wanted := parameterSlots(exact, true)
	if len(erased) != len(wanted) {
		return bail("a lambda that binds differently")
	}
	parameters := make([]string, len(erased))
	passed := append([]string{}, captures...)
	for i := range erased {
		parameters[i] = d.freshName("p")
		if erased[i].Type == wanted[i].Type {
			passed = append(passed, parameters[i])
		} else {
			passed = append(passed, "("+sourceTypeText(wanted[i].Type, d.scope())+") "+parameters[i])
		}
	}
	// What kind of call the handle is decides both forms below; an unknown one is
	// not a call at all.
	switch handle.RefKind {
	case 5, 6, 7, 8, 9:
	default:
		return bail("a lambda that is not a call")
	}
	// The interface the lambda stands for is a type like any other: written
	// nested, it is named the way the file declares it.
	sourceType := sourceTypeText(methodReturnType(siteDescriptor), d.scope())
	// A body javac generated is the lambda source wrote: inlining it is what
	// brings that source back, and javac generates the same method from it.
	if target.Owner == d.classFile.ThisClass {
		for _, method := range d.classFile.Methods {
			if method.Name != target.Name || method.Descriptor != target.Descriptor ||
				method.Flags&accSynthetic == 0 {
				continue
			}
			text, err := d.inlineLambda(method, captures, passed, methodReturnType(sam))
			if err != nil {
				return err
			}
			d.push(expr{
				Text:   "(" + strings.Join(parameters, ", ") + ") -> " + text,
				Prec:   0,
				Type:   sourceType,
				Lambda: true,
			})
			return nil
		}
	}
	implParams := len(parameterSlots(target.Descriptor, true))
	var call string
	switch handle.RefKind {
	case 6: // REF_invokeStatic
		if len(passed) != implParams {
			return bail("a lambda that binds differently")
		}
		callee, err := d.staticCallee(target.Owner, target.Name)
		if err != nil {
			return err
		}
		call = callee + "(" + strings.Join(passed, ", ") + ")"
	case 8: // REF_newInvokeSpecial
		if len(passed) != implParams {
			return bail("a lambda that binds differently")
		}
		call = "new " + typeName(target.Owner, d.scope()) + "(" + strings.Join(passed, ", ") + ")"
	case 5, 7, 9:
		// The receiver is the captured value, or - for an unbound reference like
		// `String::length` - the first parameter.
		if len(passed) != implParams+1 {
			return bail("a lambda that binds differently")
		}
		receiver := passed[0]
		if strings.HasPrefix(receiver, "(") {
			receiver = "(" + receiver + ")"
		}
		call = receiver + "." + target.Name + "(" + strings.Join(passed[1:], ", ") + ")"
	default:
		return bail("a lambda that is not a call")
	}
	// With nothing captured and nothing to cast, source's own form is a method
	// reference - and that is what javac compiles back to this same call site.
	reference := len(captures) == 0
	for i := range parameters {
		if passed[i] != parameters[i] {
			reference = false
		}
	}
	if reference {
		written := typeName(target.Owner, d.scope()) + "::" + target.Name
		if handle.RefKind == 8 {
			written = typeName(target.Owner, d.scope()) + "::new"
		}
		// A method reference takes its type from where it is written, exactly as
		// a lambda does, so it needs the interface named in the same places.
		d.push(expr{Text: written, Prec: precPrimary, Type: sourceType, Lambda: true})
		return nil
	}
	d.push(expr{
		Text:   "(" + strings.Join(parameters, ", ") + ") -> " + call,
		Prec:   0,
		Type:   sourceType,
		Lambda: true,
	})
	return nil
}

// inlineLambda is the body of a lambda, as the expression or block source wrote:
// the method javac generated is decompiled with its parameters bound to what the
// call site captured and to the lambda's own parameters.
func (d *bodyDecompiler) inlineLambda(body Member, captures, passed []string, yields string) (string, error) {
	key := body.Name + body.Descriptor
	if d.inlining[key] {
		return "", bail("a lambda that inlines itself")
	}
	isStatic := body.Flags&accStatic != 0
	code, err := ReadCode(body, d.classFile.Pool)
	if err != nil || code == nil {
		return "", bail("a lambda without a body")
	}
	// A cast binds looser than a member access, so a bound value that is not a
	// plain name is parenthesized where the body reads it.
	bound := make([]string, 0, len(passed))
	for _, text := range passed {
		if plainName.MatchString(text) {
			bound = append(bound, text)
		} else {
			bound = append(bound, "("+text+")")
		}
	}
	if !isStatic {
		// An instance body reads the enclosing object as `this`, which is what
		// the call site captured first.
		if len(captures) == 0 || captures[0] != "this" {
			return "", bail("a lambda on another object")
		}
		bound = bound[1:]
	}
	instructions, err := DecodeInstructions(d.classFile, code.Code)
	if err != nil {
		return "", bail("a lambda without a body")
	}
	localTable := readLocalVariables(code, d.classFile.Pool)
	locals := buildLocals(body, d.classFile, localTable, isStatic, d.scope())
	slots := parameterSlots(body.Descriptor, isStatic)
	if len(slots) != len(bound) {
		return "", bail("a lambda that binds differently")
	}
	for i, slot := range slots {
		if entry, ok := locals[slot.Slot]; ok {
			entry.Name = bound[i]
			// A captured variable is declared where the lambda is written, and
			// a type guessed there is what javac sees in here too, where it
			// is not the type javac declared the parameter as.
			if outer, ok := d.byName[bound[i]]; ok && !outer.Authoritative && outer.Type != entry.Type {
				entry.Type, entry.Authoritative = outer.Type, false
			}
		}
	}
	nested := &bodyDecompiler{
		classFile:    d.classFile,
		typeErasures: d.typeErasures,
		locals:       locals,
		localTable:   localTable,
		outerTable:   slices.Concat(d.localTable, d.outerTable),
		returnType:   yields,
		isStatic:     isStatic,
		names:        d.names,
		byName:       map[string]*local{},
		visited:      map[int]bool{},
		activeTries:  map[*tryRegion]bool{},
		skip:         map[int]int{},
		innerFlags:   d.innerFlags,
		bootstraps:   d.bootstraps,
		inlining:     d.inlining,
	}
	nested.current = &nested.statements
	for _, parameter := range locals {
		nested.names[parameter.Name] = true
		nested.byName[parameter.Name] = parameter
	}
	d.inlining[key] = true
	err = nested.run(instructions, code.Exceptions)
	delete(d.inlining, key)
	if err != nil {
		// A statement the lambda's body refused is one of its own method, which
		// this body cannot be written again without.
		var refused *notDecompilable
		if errors.As(err, &refused) {
			refused.cut = nil
		}
		return "", err
	}
	// A lambda passed as it is in the lambda's body is one this body passes.
	d.lambdaArgument = d.lambdaArgument || nested.lambdaArgument
	// A body that assigns to one of its parameters would be assigning to what
	// the call site handed it, which source cannot write.
	for _, slot := range slots {
		if entry, ok := locals[slot.Slot]; ok && len(entry.Writes) > 0 {
			return "", bail("a lambda that assigns to its parameter")
		}
	}
	if marks := d.classFile.marks; marks != nil {
		written := methodLines(body, d.classFile, marks)
		for _, more := range nested.writtenLines {
			written = append(written, more...)
		}
		d.noteWritten(written)
	}
	lines := withHoisted(flattenStatements(nested.hoisted), flattenStatements(nested.statements), "")
	pcs, uptos := linePcs(lines, nested.statements)
	if len(lines) > 0 && lines[len(lines)-1] == "return;" {
		lines, pcs, uptos = lines[:len(lines)-1], pcs[:len(lines)-1], uptos[:len(lines)-1]
	}
	// One expression is the form source wrote; anything else needs the block.
	if len(lines) == 1 {
		only := lines[0]
		if strings.HasPrefix(only, "return ") && strings.HasSuffix(only, ";") {
			return strings.TrimSuffix(strings.TrimPrefix(only, "return "), ";"), nil
		}
		if isStatementExpression(only) {
			return strings.TrimSuffix(only, ";"), nil
		}
	}
	// A block carries the lines of its own statements, as a method's body does.
	closing := "}"
	if marks := d.classFile.marks; marks != nil {
		id := marks.id(MethodKey{d.classFile.ThisClass, body.Name, body.Descriptor})
		perLine, after := attributeLines(readLineNumbers(code),
			bodyLines{method: id, pcs: pcs, uptos: uptos, written: nested.writtenLines, instructions: instructions})
		lines = slices.Clone(lines)
		for i, marked := range perLine {
			lines[i] = lineMarker(marked) + lines[i]
		}
		closing = lineMarker(after) + closing
	}
	return "{ " + strings.Join(lines, " ") + " " + closing, nil
}

var (
	plainName        = regexp.MustCompile(`^[\w$.]+$`)
	statementKeyword = regexp.MustCompile(`^(?:throw|if|while|for|do|switch|try|synchronized|assert|break|continue|return|else)\b`)
	declarationStart = regexp.MustCompile(`^[A-Za-z_$][\w.$]*(?:\[\])*(?:<[^;]*>)?\s+[A-Za-z_$][\w$]*\s*[=;]`)
	expressionStart2 = regexp.MustCompile(`^[A-Za-z_$(]`)
)

// isStatementExpression reports whether one line is a statement *expression* -
// the only thing a lambda may carry without a block. A `throw` and a declaration
// are statements and neither is one, however much they look like a call.
func isStatementExpression(line string) bool {
	if !strings.HasSuffix(line, ";") || strings.Contains(line, "{") {
		return false
	}
	if statementKeyword.MatchString(line) || declarationStart.MatchString(line) {
		return false
	}
	return expressionStart2.MatchString(line)
}

func (d *bodyDecompiler) concat(siteDescriptor string, bootstrap BootstrapMethod, factory MemberRef) error {
	pool := d.classFile.Pool
	if (factory.Name != "makeConcatWithConstants" && factory.Name != "makeConcat") ||
		methodReturnType(siteDescriptor) != "java.lang.String" {
		return bail("an invokedynamic that is not a string concatenation")
	}

	params := parameterSlots(siteDescriptor, true)
	args := make([]expr, len(params))
	for i := len(params) - 1; i >= 0; i-- {
		value, err := d.pop()
		if err != nil {
			return err
		}
		arg, err := d.coercedExpr(value, params[i].Type)
		if err != nil {
			return err
		}
		// A char concatenated as an int prints its number, so the `(int)` that
		// got it there is written back.
		if params[i].Type == "int" && value.Type == "char" {
			arg = expr{Text: "(int) " + at(value, precUnary), Prec: precUnary, Type: "int", Effects: value.Effects}
		}
		args[i] = arg
	}

	recipe := strings.Repeat("\u0001", len(args))
	if factory.Name == "makeConcatWithConstants" {
		if len(bootstrap.ArgumentIndexes) == 0 {
			return bail("a concatenation without a recipe")
		}
		first := PoolAt(pool, bootstrap.ArgumentIndexes[0])
		if first == nil || first.Tag != TagString {
			return bail("a concatenation without a recipe")
		}
		recipe = PoolUtf8(pool, first.Index)
	}

	type concatPart struct {
		Value    expr
		IsString bool
	}
	var parts []concatPart
	literal := ""
	flush := func() {
		if literal == "" {
			return
		}
		parts = append(parts, concatPart{primary(`"`+javaStringText(literal)+`"`, "java.lang.String"), true})
		literal = ""
	}
	taken := 0
	constant := 1
	// Byte by byte, not rune by rune: an unpaired surrogate reaches here as the
	// bytes PoolUtf8 kept, and re-encoding a decoded rune would turn them into
	// replacement characters instead of the `?` escapeString writes.
	for i := 0; i < len(recipe); i++ {
		switch recipe[i] {
		case '\u0001':
			if taken >= len(args) {
				return bail("a recipe that wants more arguments")
			}
			flush()
			parts = append(parts, concatPart{args[taken], params[taken].Type == "java.lang.String"})
			taken++
		case '\u0002':
			// A literal part javac could not put in the recipe itself, because it
			// contains one of the two tag characters: it is spliced back in as text.
			if constant >= len(bootstrap.ArgumentIndexes) {
				return bail("a recipe that wants more constants")
			}
			at := PoolAt(pool, bootstrap.ArgumentIndexes[constant])
			constant++
			if at == nil || at.Tag != TagString {
				return bail("a concatenation constant that is not a string")
			}
			literal += PoolUtf8(pool, at.Index)
		default:
			// The byte itself, not `string(recipe[i])` - that would read it as a
			// code point and re-encode a WTF-8 byte into something else.
			literal += recipe[i : i+1]
		}
	}
	flush()
	if taken != len(args) {
		return bail("a recipe that leaves arguments unused")
	}
	// With every part in the recipe the result is a constant expression, and javac
	// folds one of those to an `ldc` instead of the call it came from.
	if len(args) == 0 {
		return bail("a concatenation of constants")
	}

	// The result is a String, so one of the first two operands has to be one:
	// `"" + i + j` and `i + j` compile to the same arguments but are not the same
	// expression. A single operand needs the empty literal too - `s + ""` is a
	// concatenation, and `null + ""` is `"null"` where `s` alone is null.
	if len(parts) < 2 || (!parts[0].IsString && !parts[1].IsString) {
		parts = append([]concatPart{{primary(`""`, "java.lang.String"), true}}, parts...)
	}
	result := parts[0].Value
	for _, part := range parts[1:] {
		result = binaryExpr(result, "+", part.Value, precAdd, "java.lang.String")
	}
	// A part that calls something makes the concatenation itself a value that does
	// something: dropping it has to keep the call, not delete it.
	for _, arg := range args {
		if arg.Effects {
			result.Effects = true
			break
		}
	}
	d.push(result)
	return nil
}

// staticCallee names a static call: unqualified when it is this class's own
// method.
func (d *bodyDecompiler) staticCallee(owner, name string) (string, error) {
	if owner == d.classFile.ThisClass {
		return name, nil
	}
	if d.inLocalClass(owner) {
		return "", bail("a static method of a local class")
	}
	return typeName(owner, d.scope()) + "." + name, nil
}

// inLocalClass reports whether owner is a local class - a local interface
// holding a constant, for one - or a class declared in a local or an
// anonymous one, as this file's InnerClasses says (innerClasses). Its
// declaration is in a method, one this phase does not restore, and its
// binary name resolves to nothing - also in a local class decompiled on its
// own, which writes its members by it. Not an anonymous class itself,
// javac's own (`Outer$1.$SwitchMap$...`). A file with no InnerClasses names
// no nested class, unless it was stripped of it (by an obfuscator): only the
// name is left to go by then, of a class of this file's nest (NestHost, or
// without one this class's name up to a `$` and a digit, where it is local
// or anonymous itself; a top-level `Top$X` is its own) that the scope does
// not name and that is not all digits after the last `$`.
func (d *bodyDecompiler) inLocalClass(owner string) bool {
	if _, listed := FindAttribute(d.classFile.Attributes, "InnerClasses"); !listed {
		host := d.classFile.ThisClass
		for at := strings.LastIndexByte(host, '/') + 1; at+1 < len(host); at++ {
			if host[at] == '$' && host[at+1] >= '0' && host[at+1] <= '9' {
				host = host[:at]
				break
			}
		}
		if attribute, ok := FindAttribute(d.classFile.Attributes, "NestHost"); ok && len(attribute.Bytes) == 2 {
			host = PoolClassName(d.classFile.Pool, uint16(attribute.Bytes[0])<<8|uint16(attribute.Bytes[1]))
		}
		tail := owner[strings.LastIndexByte(owner, '$')+1:]
		_, named := sourceTypeName(strings.ReplaceAll(owner, "/", "."), d.scope())
		return strings.HasPrefix(owner, host+"$") && !named && strings.Trim(tail, "0123456789") != ""
	}
	nested := innerClasses(d.classFile)
	for class, depth := owner, 0; depth < 64; depth++ {
		entry, ok := nested[class]
		switch {
		case !ok:
			return false
		case entry.outer == "":
			return entry.named || class != owner
		}
		class = entry.outer
	}
	return false
}

// receiverCallee names an instance call, with the receiver the bytecode pushed
// before the arguments.
func (d *bodyDecompiler) receiverCallee(mnemonic string, target MemberRef, iface bool) (string, error) {
	owner, name := target.Owner, target.Name
	receiver, err := d.pop()
	if err != nil {
		return "", err
	}
	// A variable whose type is still open is of the class the method called on
	// it belongs to: javac wrote the receiver's static type there. Except for
	// Object's own methods, which older javac (before JDK 18) wrote as Object's
	// on an interface-typed receiver too: that only says it is at least one.
	if entry, ok := d.byName[receiver.Text]; ok && entry.Owner == "" && owner != "java/lang/Object" && mnemonic != "invokespecial" {
		entry.Owner = owner
	}
	if entry, ok := d.byName[receiver.Text]; ok && (entry.Open || entry.Tentative) && mnemonic != "invokespecial" {
		if owner != "java/lang/Object" {
			if err := d.settle(entry, typeName(owner, d.scope()), false); err != nil {
				return "", err
			}
		} else if entry.Open {
			if err := d.settle(entry, "", true); err != nil {
				return "", err
			}
		}
		receiver = primary(entry.Name, entry.Type)
	}
	// A lambda has no type of its own, so calling a method on one needs the
	// interface named - source could not have written it any other way.
	if receiver.Lambda {
		return "(" + namedLambda(receiver).Text + ")." + name, nil
	}
	switch mnemonic {
	case "invokevirtual":
		receiver = d.qualified(receiver, owner, name, target.Descriptor)
	case "invokeinterface":
		receiver = d.castRaw(receiver)
	}
	if mnemonic != "invokespecial" || owner == d.classFile.ThisClass {
		return at(receiver, precPrimary) + "." + name, nil
	}
	// The only other invokespecial source writes is `super.m()` - on `this`, of
	// a method of a superclass (javac names the one that declares it, which may
	// be further up) or of a direct superinterface, `Iface.super.m()`. The JVM
	// allows nothing else here.
	if receiver.Text != "this" {
		return "", bail("unsupported instruction invokespecial")
	}
	if iface {
		return typeName(owner, d.scope()) + ".super." + name, nil
	}
	return "super." + name, nil
}

// castRaw casts a call whose type arguments javac infers from nothing to its
// class, raw (expr.CastRaw), which source named too: a member is reached
// through no class it may not name.
func (d *bodyDecompiler) castRaw(instance expr) expr {
	if class := d.internalOf(instance.Type); instance.CastRaw && class != "" {
		raw := typeName(class, d.scope())
		return expr{Text: "(" + raw + ") " + at(instance, precUnary), Prec: precUnary, Type: raw}
	}
	return instance
}

// qualified is the instance a member of owner is reached through, cast to
// owner where the instance is of another type that may not have the member:
// javac names the type of the instance source wrote as the member's owner. A
// private member is none of a subclass, a package-private one none of a
// subclass in another package, which may declare one of its own of that
// name (`((AWTEvent) e).isPosted` on a FocusEvent), and a field of any
// access is hidden by one a class below the owner or an interface it
// implements declares (hidden). A field has no descriptor here. A
// `new Iface() { .. }` is of the class javac wrote for it (expr.Anonymous):
// a member of the type it extends is reached through it as through an
// instance of a subclass. An anonymous owner, as this file's InnerClasses
// says (or its name and its own file, where they do not list it:
// strippedAnonymous), is the type of the expression source wrote, which the
// text has as the type the class extends, but for the `new` itself, also as
// an arm of a conditional or a switch (anonymousOf), and `this` in the
// class: a variable, also one captured, a conditional or an assignment of
// one. A member the class inherits or overrides binds the same through that
// type and is read uncast; one it declares apart (bindsApart) gets the cast to
// the binary name, which does not compile, rather than silently reading the
// other, but not where javac cast the instance to the class already (castTo:
// `id(new Sx() {..})`, also as an arm of a conditional whose other arms are
// null or conditionals of nulls), whose one cast compiles beside the original
// class files where javac resolves the name once. Through `this`, a field of
// this class's superclass is `super.f`, which reaches a protected one of
// another package too. A call whose type arguments javac infers from nothing
// is cast to its class, raw, first (expr.CastRaw).
func (d *bodyDecompiler) qualified(instance expr, owner, name, descriptor string) expr {
	instance = d.castRaw(instance)
	typ := typeName(owner, d.scope())
	class := d.internalOf(instance.Type)
	if instance.Anonymous != "" {
		class = instance.Anonymous
	}
	if instance.Type == "" || instance.Lambda || instance.Anonymous == owner {
		return instance
	}
	cast := expr{Text: "(" + typ + ") " + at(instance, precUnary), Prec: precUnary, Type: typ}
	if d.anonymousClass(owner) {
		if instance.Text == "this" && owner == d.classFile.ThisClass || castTo(instance, typ) ||
			!d.bindsApart(owner, name, descriptor) {
			return instance
		}
		return cast
	}
	if instance.Anonymous == "" && instance.Type == typ {
		return instance
	}
	if !d.privateOrPackage(owner, name, descriptor) && (descriptor != "" || !d.hidden(class, owner, name)) {
		return instance
	}
	if descriptor == "" && instance.Text == "this" && owner == d.classFile.SuperClass {
		return expr{Text: "super", Prec: precPrimary, Type: typ}
	}
	return cast
}

// castTo reports whether instance is of typ by javac's own cast: a checkcast
// to it, or a conditional one of whose arms is one, the others null, also as
// conditionals of such.
func castTo(instance expr, typ string) bool {
	if instance.Cast || instance.Arms == nil || instance.Untyped {
		return instance.Cast && instance.Type == typ
	}
	cast := false
	for _, arm := range instance.Arms {
		switch {
		case castTo(arm, typ):
			cast = true
		case !nullsOnly(arm):
			return false
		}
	}
	return cast
}

// nullsOnly reports whether value is `null` or a conditional of nulls only,
// which the text types as Object.
func nullsOnly(value expr) bool {
	if value.Arms == nil {
		return value.Text == "null"
	}
	for _, arm := range value.Arms {
		if !nullsOnly(arm) {
			return false
		}
	}
	return true
}

// bindsApart reports whether owner, an anonymous class, declares the field of
// the name (no descriptor), not one javac added (`val$x`, `this$0`, which
// later passes read back), or a method of the name and descriptor that
// overrides none of a supertype's: through the type the class extends, the
// member is another one or none. One that overrides a generic method with its
// type arguments (javac's bridge beside it) binds apart too: a whole program
// decompiled at once writes that method erased, and the override is none. A
// supertype the siblings do not read, the JDK's, is taken to have the method
// a public or protected one overrides, but Object, whose methods are known,
// and not where a type above that they read declares a method the call may
// take instead (overloadTakes): one the call sees, not a private one but of
// the type the text names, the class's superclass or its one interface, in
// this nest, which the call binds also where it has the member's descriptor,
// nor a package-private one of another package. As the JDK's methods are not
// known, which the call may bind where the guess is wrong (`print(short)`
// beside a `PrintStream`, which takes it as `print(int)`), an interface's
// static method counts too, also of the member's own descriptor, though it is
// not inherited, and a primitive is related to any reference type: cast where
// source needed none, rather than bound to another method silently. A class
// not read binds apart.
func (d *bodyDecompiler) bindsApart(owner, name, descriptor string) bool {
	read, ok := d.classFile, true
	if owner != d.classFile.ThisClass {
		read, ok = SiblingClass(d.classFile.Siblings, owner)
	}
	if !ok {
		return true
	}
	if descriptor == "" {
		return slices.ContainsFunc(read.Fields, func(field Member) bool { return field.Name == name && field.Flags&accSynthetic == 0 })
	}
	at := slices.IndexFunc(read.Methods, func(m Member) bool { return m.Name == name && m.Descriptor == descriptor })
	if at < 0 {
		return false
	}
	own := read.Methods[at]
	named, top := read.SuperClass, func(binary string) string { return strings.SplitN(binary, "$", 2)[0] }
	if named == "java/lang/Object" && len(read.Interfaces) == 1 {
		named = read.Interfaces[0]
	}
	overloaded, unread := false, false
	seen, next := map[string]bool{}, append([]string{read.SuperClass}, read.Interfaces...)
	for len(next) > 0 {
		one := next[0]
		next = next[1:]
		if one == "" || seen[one] {
			continue
		}
		seen[one] = true
		super, ok := SiblingClass(d.classFile.Siblings, one)
		switch {
		case one == "java/lang/Object":
			if objectMethods[name+descriptor] {
				return false
			}
			continue
		case !ok:
			unread = true
			continue
		}
		if slices.ContainsFunc(super.Methods, func(m Member) bool {
			return m.Name == name && m.Descriptor == descriptor && m.Flags&(accPrivate|accStatic) == 0 &&
				(m.Flags&(accPublic|accProtected) != 0 || packageOf(one) == packageOf(owner))
		}) {
			return false
		}
		overloaded = overloaded || slices.ContainsFunc(super.Methods, func(m Member) bool {
			return m.Name == name && (m.Descriptor != descriptor || m.Flags&(accPrivate|accStatic) != 0) &&
				m.Flags&(accBridge|accSynthetic) == 0 &&
				(m.Flags&accPrivate == 0 || one == named && top(one) == top(d.classFile.ThisClass)) &&
				(m.Flags&(accPublic|accProtected) != 0 || packageOf(one) == packageOf(d.classFile.ThisClass)) &&
				d.overloadTakes(m, descriptor)
		})
		next = append(append(next, super.SuperClass), super.Interfaces...)
	}
	return overloaded || !unread || own.Flags&(accPublic|accProtected) == 0
}

// overloadTakes reports whether a call of the method of that descriptor may
// take the overload instead, where it does not see that method: it has as
// many parameters, or is a varargs method of as many or fewer before its
// array, and each of those before it may take a value of the method's
// (related); what the array takes is not looked at. Its own type parameters
// are erased, a static method counts as well.
func (d *bodyDecompiler) overloadTakes(overload Member, descriptor string) bool {
	params, other := descriptorParameters(descriptor), descriptorParameters(overload.Descriptor)
	fixed := len(other)
	if overload.Flags&accVarargs != 0 && fixed > 0 {
		fixed--
	}
	if len(params) < fixed || len(params) > fixed && overload.Flags&accVarargs == 0 {
		return false
	}
	for i, param := range params[:fixed] {
		if !d.related(param, other[i]) {
			return false
		}
	}
	return true
}

// related reports whether one value may be passed to parameters of both
// descriptor types, as far as the siblings and the JDK's names tell, or is
// taken to: one is the other or below it, a type on the way is not known, or
// one is an interface the siblings read and the other no final class they
// read, which a class of the JDK's, whose table does not tell, is taken for:
// a lambda fits two functional interfaces. A primitive type is related to
// any but boolean beside another primitive, and, also boolean, to any
// reference type, wider than boxing reaches (`int` to `String`, `byte[]` to
// `int`), which bindsApart needs beside the JDK's methods it does not know;
// an array to an array of a related reference element type, and to Object,
// Cloneable and Serializable.
func (d *bodyDecompiler) related(one, other string) bool {
	if one == other {
		return true
	}
	reference := func(typ string) bool { return typ[0] == 'L' || typ[0] == '[' }
	switch {
	case !reference(one) && !reference(other):
		return (one == "Z") == (other == "Z")
	case !reference(one) || !reference(other):
		return true
	case one[0] == '[' && other[0] == '[':
		return reference(one[1:]) && reference(other[1:]) && d.related(one[1:], other[1:])
	case one[0] == '[' || other[0] == '[':
		class := other
		if other[0] == '[' {
			class = one
		}
		return class == "Ljava/lang/Object;" || class == "Ljava/lang/Cloneable;" || class == "Ljava/io/Serializable;"
	}
	up, upKnown := d.reaches(one[1:len(one)-1], other[1:len(other)-1])
	down, downKnown := d.reaches(other[1:len(other)-1], one[1:len(one)-1])
	read := func(typ string) (*ClassFile, bool) {
		if class := typ[1 : len(typ)-1]; class != d.classFile.ThisClass {
			return SiblingClass(d.classFile.Siblings, class)
		}
		return d.classFile, true
	}
	implementable := func(iface, class string) bool {
		one, ok := read(iface)
		if !ok || one.Flags&accInterface == 0 {
			return false
		}
		other, ok := read(class)
		return !ok || other.Flags&accFinal == 0
	}
	return up || down || !upKnown || !downKnown || implementable(one, other) || implementable(other, one)
}

// anonymousClass reports whether owner is an anonymous class: as this file's
// InnerClasses list it, with neither a class it is a member of nor a name,
// or, where they do not list it, as strippedAnonymous tells. Its name does
// not tell: a member class may be named `In$1` too.
func (d *bodyDecompiler) anonymousClass(owner string) bool {
	entry, listed := innerClasses(d.classFile)[owner]
	return listed && entry.outer == "" && !entry.named || !listed && d.strippedAnonymous(owner)
}

// strippedAnonymous reports whether owner, which this file's InnerClasses do
// not list, is an anonymous class all the same: named as javac names one, a
// `$` and digits at the end, and local or anonymous as its own file says,
// which keeps an EnclosingMethod (JVMS 4.7.7) where an obfuscator stripped
// the InnerClasses. A top-level `Made$1` is neither.
func (d *bodyDecompiler) strippedAnonymous(owner string) bool {
	cut := strings.LastIndexByte(owner, '$')
	if cut < 0 || cut+1 == len(owner) || strings.Trim(owner[cut+1:], "0123456789") != "" {
		return false
	}
	read, ok := d.classFile, owner == d.classFile.ThisClass
	if !ok {
		read, ok = SiblingClass(d.classFile.Siblings, owner)
	}
	if !ok {
		return false
	}
	_, nested := FindAttribute(read.Attributes, "EnclosingMethod")
	return nested
}

// objectMethods are the methods of Object a class may override, by name and
// descriptor.
var objectMethods = map[string]bool{
	"equals(Ljava/lang/Object;)Z": true, "hashCode()I": true, "toString()Ljava/lang/String;": true,
	"clone()Ljava/lang/Object;": true, "finalize()V": true,
}

// privateOrPackage reports whether the field (no descriptor) or method of
// owner, or of the superclass it inherits it from, is private or has no
// access modifier, as far as the siblings read them.
func (d *bodyDecompiler) privateOrPackage(owner, name, descriptor string) bool {
	for depth := 0; owner != "" && depth < 64; depth++ {
		declaring := d.classFile
		if owner != d.classFile.ThisClass {
			read, ok := SiblingClass(d.classFile.Siblings, owner)
			if !ok {
				return false
			}
			declaring = read
		}
		members := declaring.Methods
		if descriptor == "" {
			members = declaring.Fields
		}
		for _, one := range members {
			if one.Name == name && (descriptor == "" || one.Descriptor == descriptor) {
				return one.Flags&(accPublic|accProtected) == 0
			}
		}
		owner = declaring.SuperClass
	}
	return false
}

// hidden reports whether a class from class up to owner, not owner itself,
// or an interface one of those implements declares a field of the name,
// which an instance of class then reads instead of owner's or finds
// ambiguous, as far as the siblings read them.
func (d *bodyDecompiler) hidden(class, owner, name string) bool {
	read := func(class string) (*ClassFile, bool) {
		if class == d.classFile.ThisClass {
			return d.classFile, true
		}
		return SiblingClass(d.classFile.Siblings, class)
	}
	declares := func(one *ClassFile) bool {
		return slices.ContainsFunc(one.Fields, func(field Member) bool { return field.Name == name })
	}
	for depth := 0; class != "" && class != owner && depth < 64; depth++ {
		declaring, ok := read(class)
		if !ok {
			return false
		}
		if declares(declaring) {
			return true
		}
		seen, next := map[string]bool{}, slices.Clone(declaring.Interfaces)
		for len(next) > 0 {
			one := next[0]
			next = next[1:]
			if seen[one] {
				continue
			}
			seen[one] = true
			if iface, ok := read(one); ok {
				if declares(iface) {
					return true
				}
				next = append(next, iface.Interfaces...)
			}
		}
		class = declaring.SuperClass
	}
	return false
}

// anonymousBody is the body of `new Iface() { .. }`: javac compiles it to a
// class of its own, named for the method it sits in, which is the file beside
// this one. Its captured values arrive as constructor parameters kept in
// synthetic fields; the body reads them through those fields, and source read
// the variables the `new` was handed.
func (d *bodyDecompiler) anonymousBody(
	target MemberRef, args []string, outer *expr,
) (string, string, []string, error) {
	if d.classFile.Siblings == nil {
		return "", "", nil, bail("an anonymous class read without its own file")
	}
	// A class file javac wrote cannot nest anonymous classes without end, but
	// one that was edited could, and each level reads another file.
	if d.depth > 16 {
		return "", "", nil, bail("anonymous classes nested without end")
	}
	anonymous, ok := SiblingClass(d.classFile.Siblings, target.Owner)
	if !ok {
		return "", "", nil, bail("an anonymous class whose file is not beside this one")
	}
	// Every argument is a captured value: source names the variable itself, and
	// the body reads it through a synthetic field of its own. Which field takes
	// which argument is in the constructor javac wrote.
	captured, err := capturedFields(anonymous, target.Descriptor)
	if err != nil {
		return "", "", nil, err
	}
	// The constructor's parameters by slot: a long or a double takes two, so
	// the slot a field was stored from is not its position on its own.
	position := map[int]int{}
	for i, one := range parameterSlots(target.Descriptor, false) {
		position[one.Slot] = i
	}
	names := map[string]string{}
	taken := map[int]bool{}
	through := ""
	for slot, field := range captured {
		// The enclosing instance comes first and is not an argument any more.
		at, known := position[slot]
		if outer != nil {
			at--
		}
		switch {
		case !known:
			return "", "", nil, bail("an anonymous class whose captures are not named")
		case strings.HasPrefix(field, "this$"):
			enclosing := simpleClassName(d.classFile.ThisClass)
			if outer == nil || outer.Text != "this" {
				return "", "", nil, bail("an anonymous class holding an enclosing instance with no name")
			}
			// `Outer$1.this` is not a name: a class javac named for the method
			// it sits in has none of its own. What javac 21 reads through it
			// is a value that class captured - `this.this$0.val$a`, where
			// later javac captures it again - and written inside that class,
			// it is the capture passed on, which the pass around rewrites.
			if namedForAMethod.MatchString(enclosing[strings.LastIndexByte(enclosing, '$')+1:]) {
				if !d.classFile.Inlined {
					return "", "", nil, bail("an anonymous class holding an enclosing instance with no name")
				}
				through = field
				continue
			}
			// Written nested, the class is named as source declares it there,
			// not by its binary name.
			if d.classFile.DeclaredNested {
				enclosing = selfOf(d.classFile)
			}
			names[field] = enclosing + ".this"
		case at < 0 || at >= len(args):
			return "", "", nil, bail("an anonymous class whose capture is not an argument")
		// A capture passed on reads as the field of the class around this one,
		// which only the pass writing that class rewrites: standing on its
		// own, there is no such pass and the name means nothing.
		case !capturedValue.MatchString(args[at]) &&
			(!d.classFile.Inlined || !passedOnCapture.MatchString(args[at])):
			// Anything but a name would be evaluated once per use in the body,
			// where source evaluated it once at the `new`.
			return "", "", nil, bail("an anonymous class capturing more than a name")
		default:
			names[field] = args[at]
			taken[at] = true
			d.capturedLocal(args[at])
		}
	}
	// What is left is the superclass constructor's, which source wrote inside
	// the `new Super(..) { .. }` - an interface's `new` takes none
	// (callArguments casts them for that constructor's overloads).
	var kept []string
	for i, arg := range args {
		if !taken[i] {
			kept = append(kept, arg)
		}
	}
	// A generic supertype is written with its type arguments - `new
	// Function<A, B>() { .. }` - and without them the body's method does not
	// override the erased one it came from. They are in the class's signature.
	scope := d.scope().with(anonymous)
	superType := typeName(anonymous.SuperClass, scope)
	interfaces := make([]string, len(anonymous.Interfaces))
	for i, one := range anonymous.Interfaces {
		interfaces[i] = typeName(one, scope)
	}
	if signature := SignatureOf(anonymous.Attributes, anonymous.Pool); signature != "" {
		generic, genericInterfaces, ok := classSignatureTypes(signature, scope)
		// A type variable of the method or class around it has no name here -
		// the members are written erased - so it is written as what it erases
		// to: the body's methods take exactly that, and override what they did.
		if erased, rewritten := withTypeVariablesErased(signature, d.typeErasures); !ok && rewritten {
			generic, genericInterfaces, ok = classSignatureTypes(erased, scope)
		}
		// A local or anonymous class among the type arguments has only its
		// binary name, which no source can write.
		if ok && localClassName.MatchString(generic+" "+strings.Join(genericInterfaces, " ")) {
			ok = false
		}
		if !ok || len(genericInterfaces) != len(interfaces) {
			// The type arguments cannot be written here - a type variable of
			// the enclosing method has no name this phase keeps. The erased
			// types still compile, and the body still overrides what it came
			// from, as long as javac wrote no bridge: a bridge is where the
			// body's own method is narrower than the one it overrides, and
			// raw types would leave that one unimplemented.
			// Only where the class implements an interface and extends nothing:
			// the body's methods are then the erased ones the raw interface
			// asks for. A generic *class* brings methods of its own hierarchy -
			// `Sink.ChainedDouble<U>` specializes `Consumer<Double>.accept` for
			// a double - and raw types leave those unimplemented. A bridge says
			// the body is narrower than what it overrides, which raw types lose
			// the same way.
			if anonymous.SuperClass != "java/lang/Object" || hasBridge(anonymous) {
				return "", "", nil, bail("an anonymous class with a generic supertype")
			}
			generic, genericInterfaces = superType, interfaces
		}
		// The class this file declares is written without its type parameters,
		// so naming it with type arguments would not compile. Only the types
		// that come from elsewhere keep theirs.
		own := func(binary, generic, erased string) string {
			if binary == d.classFile.ThisClass {
				return erased
			}
			return generic
		}
		superType = own(anonymous.SuperClass, generic, superType)
		for i := range interfaces {
			interfaces[i] = own(anonymous.Interfaces[i], genericInterfaces[i], interfaces[i])
		}
	}
	// `new Iface() { .. }` implements one interface, `new Super() { .. }`
	// extends one class; javac writes the other side as `java/lang/Object`.
	named := ""
	switch {
	case len(interfaces) == 1 && anonymous.SuperClass == "java/lang/Object":
		if len(kept) > 0 {
			return "", "", nil, bail("an anonymous class of an interface taking arguments")
		}
		named = interfaces[0]
	case len(interfaces) == 0 && anonymous.SuperClass != "":
		// An inner class's constructor takes the enclosing instance, and source
		// names it in front of the `new` - `outer.new Inner(..) { .. }`. The
		// instance is one of the arguments here, not a qualifier this phase
		// writes, so the `new` would lose it.
		if takesAnEnclosingInstance(anonymous, d.innerFlags) {
			return "", "", nil, bail("an anonymous class of an inner class")
		}
		named = superType
	default:
		return "", "", nil, bail("an anonymous class of no type source could name")
	}
	// The body reads a captured value by the name the `new` was handed, so no
	// local of its own may carry that name.
	reserved := map[string]bool{}
	for _, name := range names {
		if !strings.HasSuffix(name, ".this") {
			reserved[name] = true
		}
	}
	// Read back as the `new` source wrote, this class's own captures are
	// rewritten by the pass below, so one it passes on may name a field of its.
	anonymous.Inlined = true
	d.classFile.writes(anonymous)
	block, err := initializerBlock(anonymous, target.Descriptor, syntheticFields(anonymous), reserved)
	if err != nil {
		return "", "", nil, err
	}
	// Its methods carry the lines of their own statements; its constructor is
	// read for what it captures and initializes, which the text of a marked
	// statement does not say the same way.
	anonymous.marks = d.classFile.marks
	lines, err := anonymousMembers(anonymous, block, reserved)
	if err != nil {
		return "", "", nil, err
	}
	d.lambdaArgument = d.lambdaArgument || anonymous.passesLambda
	body := strings.Join(lines, "\n") + "\n"
	// The body reads a captured value through its synthetic field; source read
	// the variable the `new` was handed. A body that already uses that name
	// for something of its own would read the wrong one.
	for _, name := range names {
		// A capture passed on from the class around this one reads as that
		// class's own field, which is exactly what the body says and what the
		// outer pass rewrites; it collides with nothing.
		if strings.HasSuffix(name, ".this") || (d.classFile.Inlined && passedOnCapture.MatchString(name)) {
			continue
		}
		if standaloneName(name).MatchString(body) {
			return "", "", nil, bail("an anonymous class whose captured name is taken")
		}
	}
	// One pass: `this.val$a` is a prefix of `this.val$ab`, and replacing one
	// field at a time would rewrite the other's name.
	// What this class handed on to an anonymous class inside it reads as this
	// class's own field, and stays for the pass around this one to rewrite.
	passedOn := map[string]bool{}
	for _, name := range names {
		if d.classFile.Inlined && passedOnCapture.MatchString(name) {
			passedOn[name] = true
		}
	}
	body = syntheticRead.ReplaceAllStringFunc(body, func(match string) string {
		if name, ok := names[strings.TrimPrefix(match, "this.")]; ok {
			return name
		}
		return match
	})
	// Read through the instance of the class around, the instance that class
	// was created against is the one of the class around it in turn:
	// `Chain.Mid.this.this$0` is `Chain.this`, outwards as far as the text
	// is written inside those classes.
	for field, name := range names {
		if !strings.HasPrefix(field, "this$") {
			continue
		}
		for from := d.classFile; ; {
			cut := strings.LastIndex(from.ThisClass, "$")
			if cut < 0 {
				break
			}
			around := from.ThisClass[:cut]
			enclosing, ok := enclosingField(from)
			if !ok || !d.writtenInside(around) {
				break
			}
			read, written := name+"."+enclosing.Name, typeName(around, d.scope())+".this"
			reads := standaloneName(read)
			if !reads.MatchString(body) {
				break
			}
			for reads.MatchString(body) {
				body = reads.ReplaceAllStringFunc(body, func(match string) string {
					return strings.Replace(match, read, written, 1)
				})
			}
			if from, ok = SiblingClass(d.classFile.Siblings, around); !ok {
				break
			}
			name = written
		}
	}
	// A field left over is one the constructor did not explain - except a
	// capture this class passed on to one inside it, which still reads as this
	// class's own field and which the pass around this one rewrites, and one
	// read through the instance of the class around that has no name.
	var rewritten strings.Builder
	last := 0
	for _, at := range syntheticRead.FindAllStringIndex(body, -1) {
		match := body[at[0]:at[1]]
		if passedOn[match] {
			continue
		}
		if through == "" || match != "this."+through || !capturedRead.MatchString(body[at[1]:]) {
			return "", "", nil, bail("an anonymous class holding a field its constructor did not explain")
		}
		rewritten.WriteString(body[last:at[0]] + "this")
		last = at[1]
	}
	if last > 0 {
		body = rewritten.String() + body[last:]
	}
	// Written where it is created, the class has no name: a body that still
	// names it by its binary one - a variable of its type, a cast to it - does
	// not compile.
	simple := regexp.QuoteMeta(simpleClassName(anonymous.ThisClass))
	if regexp.MustCompile(`(^|[^\w$])` + simple + `($|[^\w$])`).MatchString(withoutLiterals(body)) {
		return "", "", nil, bail("an anonymous class whose body names its own type")
	}
	if marks := d.classFile.marks; marks != nil {
		d.noteWritten(classLines(anonymous, marks))
	}
	return body, named, kept, nil
}

// writtenInside reports whether the text of this class is written inside the
// class binary, so that `Name.this` names its instance: one of the classes
// whose texts hold it, going out, is binary. A class decompiled on its own -
// `Chain$Mid.class` - is inside none, and a class written in it only inside
// it, whatever the names say.
func (d *bodyDecompiler) writtenInside(binary string) bool {
	for around := d.classFile.around; around != nil; around = around.around {
		if around.ThisClass == binary {
			return true
		}
	}
	return false
}

// accessorName matches the static method javac writes so that a nested class
// reaches what only the class around it may: a protected member of that
// class's superclass in another package, its superclass's method through
// `super`, and before Java 11 its private members.
var accessorName = regexp.MustCompile(`^access\$\d+$`)

// accessor reads javac's accessor that target calls - a static method of the
// class around, around - as the instruction it is made of: the parameters
// loaded in order, then one field read or method called, then its value
// returned; or a field assigned, the value assigned returned. A private
// method called with invokespecial, before nestmates, is the invokevirtual
// source writes; any other invokespecial is a call through `super`. Any other
// body stays a call, of a method the text does not declare.
func (d *bodyDecompiler) accessor(target MemberRef) (op string, ref MemberRef, around string, ok bool) {
	owner, ok := d.classFile, target.Owner == d.classFile.ThisClass
	if !ok {
		owner, ok = SiblingClass(d.classFile.Siblings, target.Owner)
	}
	if !ok {
		return "", MemberRef{}, "", false
	}
	at := slices.IndexFunc(owner.Methods, func(m Member) bool {
		return m.Name == target.Name && m.Descriptor == target.Descriptor &&
			m.Flags&accStatic != 0 && m.Flags&accSynthetic != 0
	})
	if at < 0 {
		return "", MemberRef{}, "", false
	}
	code, err := ReadCode(owner.Methods[at], owner.Pool)
	if err != nil || code == nil {
		return "", MemberRef{}, "", false
	}
	instructions, err := DecodeInstructions(owner, code.Code)
	if err != nil {
		return "", MemberRef{}, "", false
	}
	slots := parameterSlots(target.Descriptor, true)
	loaded := 0
	for loaded < len(slots) && loaded < len(instructions) &&
		isOneOf(opBase(instructions[loaded].Mnemonic), "ilfda", "load") &&
		slotOf(instructions[loaded]) == slots[loaded].Slot {
		loaded++
	}
	ops := instructions[loaded:]
	if loaded != len(slots) || len(ops) < 2 || len(ops) > 3 || !strings.HasSuffix(ops[len(ops)-1].Mnemonic, "return") {
		return "", MemberRef{}, "", false
	}
	access := ops[len(ops)-2]
	op = access.Mnemonic
	if ref, ok = PoolMemberRef(owner.Pool, uint16(access.Arg)); !ok || ref.Name == "<init>" {
		return "", MemberRef{}, "", false
	}
	// The receiver, where there is one, is the first parameter, of the class
	// around; the value assigned the last, duplicated under it.
	switch {
	case len(ops) == 3:
		dup := ops[0].Mnemonic
		ok = op == "putfield" && len(slots) == 2 && (dup == "dup_x1" || dup == "dup2_x1") ||
			op == "putstatic" && len(slots) == 1 && (dup == "dup" || dup == "dup2")
	case op == "getfield":
		ok = len(slots) == 1
	case op == "getstatic":
		ok = len(slots) == 0
	case op == "invokevirtual" || op == "invokeinterface" || op == "invokestatic":
	case op == "invokespecial" && ref.Owner == owner.ThisClass:
		op = "invokevirtual"
	case op == "invokespecial":
	default:
		ok = false
	}
	return op, ref, owner.ThisClass, ok
}

// accessField writes a call of the accessor target as the field access it
// makes, op of field: a read, or an assignment whose value is the call's. A
// field read through `super` is of through, not of the instance handed over.
func (d *bodyDecompiler) accessField(target MemberRef, op string, field MemberRef, through string) error {
	args, err := d.callArguments(target.Owner, target.Name, target.Descriptor, false)
	if err != nil {
		return err
	}
	owner := typeName(field.Owner, d.scope())
	switch {
	case through != "":
		owner = through
	case op == "getfield" || op == "putfield":
		owner = args[0]
		if !plainName.MatchString(owner) {
			owner = "(" + owner + ")"
		}
	}
	typ := sourceTypeText(methodReturnType(target.Descriptor), d.scope())
	if op == "getfield" || op == "getstatic" {
		d.push(primary(owner+"."+field.Name, typ))
		return nil
	}
	d.push(expr{Text: owner + "." + field.Name + " = " + args[len(args)-1], Prec: precAssign, Type: typ, Effects: true})
	return nil
}

// capturedLocal records a variable an anonymous class was handed. Whether it is the
// effectively final one source captured is only known at the end of the body:
// two variables of source that share a slot read back as one name, and Java
// takes only an effectively final one into an inner class.
func (d *bodyDecompiler) capturedLocal(name string) {
	if entry, ok := d.byName[name]; ok {
		d.captured = append(d.captured, entry)
	}
}

// syntheticRead matches a read of a synthetic field through `this`, which is
// how the body of an anonymous class reaches a captured value.
var syntheticRead = regexp.MustCompile(`this\.(?:val\$|this\$)[\w$]+`)

// capturedRead matches what follows the read of an enclosing instance when
// the field read through it is one that instance's class captured.
var capturedRead = regexp.MustCompile(`^\.(?:val\$|this\$)`)

// namedForAMethod matches the name javac gives a class that source wrote
// inside a method: `Outer$1`, `Outer$1Local`.
var namedForAMethod = regexp.MustCompile(`^\d`)

// standaloneName matches an identifier that is not part of a longer one.
func standaloneName(name string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[^\w$.])` + regexp.QuoteMeta(name) + `($|[^\w$])`)
}

// capturedValue matches a value a body may read as often as it likes: a
// variable, a parameter or a literal. Anything else would be evaluated once
// per read, where source evaluated it once at the `new`.
var capturedValue = regexp.MustCompile(`^(?:[A-Za-z_$][\w$]*|-?\d+[LlFfDd]?|"[^"\\]*"|'[^'\\]*'|true|false|null)$`)

// passedOnCapture matches a read of a field javac keeps a capture in. An
// anonymous class inside another one is handed what the outer one captured,
// which at this point still reads as the outer's own field; the pass that
// finishes the outer body rewrites it to the name source wrote, and the
// read itself is of a final field javac wrote, so it costs nothing to repeat.
var passedOnCapture = regexp.MustCompile(`^this\.(?:val\$|this\$)[\w$]+$`)

// initializerBlock is what an anonymous class's constructor holds beyond the
// capture stores and the super call: the field initializers and instance
// blocks source wrote, which Java writes back as one instance initializer.
// Nothing of it may read the constructor's own parameters - the names those
// carry here are not the ones the enclosing body gave the captured values.
func initializerBlock(anonymous *ClassFile, descriptor string, synthetic map[string]bool, reserved map[string]bool) ([]string, error) {
	var method Member
	for _, one := range anonymous.Methods {
		if one.Name == "<init>" && one.Descriptor == descriptor {
			method = one
		}
	}
	code, err := ReadCode(method, anonymous.Pool)
	if err != nil || code == nil {
		return nil, bail("an anonymous class whose constructor has no code")
	}
	instructions, err := DecodeInstructions(anonymous, code.Code)
	if err != nil {
		return nil, bail("an anonymous class whose constructor does not decode")
	}
	// A constructor that holds nothing but the capture stores and the super
	// call has no block to write, and needs no reconstruction to say so -
	// javac puts those stores in front of the `super()`, which on its own is
	// a shape this phase refuses.
	// javac null-checks the enclosing instance even where the class keeps
	// nothing of it, and then throws the value away: the check is its own, and
	// the `pop` left behind is nothing source wrote either.
	instructions = withoutNullChecks(instructions, anonymous.Pool)
	extra := false
	for i, one := range instructions {
		switch {
		case one.Mnemonic == "putfield":
			// Only a store into one of javac's own fields is javac's own work:
			// `Object self = this;` is a store of a load too, and dropping it
			// would drop what source wrote.
			target, ok := PoolMemberRef(anonymous.Pool, uint16(one.Arg))
			if !ok || !synthetic[target.Name] {
				extra = true
			}
		case isOneOf(opBase(one.Mnemonic), "ilfda", "load"):
		case one.Mnemonic == "return" && i == len(instructions)-1:
		case one.Mnemonic == "pop", one.Mnemonic == "pop2":
		// Before nestmates (11) javac reaches a private constructor through one
		// of its own, which takes a null last: that is its own too, and a null
		// source wrote goes to an instruction that is not.
		case one.Mnemonic == "aconst_null":
		case one.Mnemonic == "invokespecial":
			target, ok := PoolMemberRef(anonymous.Pool, uint16(one.Arg))
			if !ok || target.Name != "<init>" {
				extra = true
			}
		default:
			extra = true
		}
	}
	if !extra {
		return nil, nil
	}
	// The constructor is javac's, and nothing source wrote stands in front of it.
	_, lines, reconstructed, err := methodParts(method, anonymous, reserved)
	if err != nil {
		return nil, err
	}
	if !reconstructed {
		return nil, bail("an anonymous class with a body of its own")
	}
	var kept []string
	for _, line := range lines[1 : len(lines)-1] {
		statement := strings.TrimSpace(line)
		switch {
		// javac's own: the capture stores and the super call.
		case syntheticStore.MatchString(statement):
			continue
		case strings.HasPrefix(statement, "super("):
			continue
		case parameterRead.MatchString(statement):
			// Whatever reads a parameter of this constructor reads a name the
			// enclosing body does not know under that spelling.
			return nil, bail("an anonymous class with a body of its own")
		}
		kept = append(kept, line)
	}
	if len(kept) == 0 {
		return nil, nil
	}
	return append(append([]string{"{"}, kept...), "}"), nil
}

// localClassName matches the binary name of a local or anonymous class in a
// rendered type: `Outer$1Sink`, `Outer$2`.
var localClassName = regexp.MustCompile(`\$\d`)

// syntheticStore matches the store of a captured value into the field javac
// keeps it in - the enclosing instance's written as the `Outer.this` its reads
// become, which source can never assign - and parameterRead a read of one of
// the constructor's own parameters.
var (
	syntheticStore = regexp.MustCompile(`^(?:this\.(?:val\$|this\$)[\w$]+|[\w$.]+\.this) = [\w$.]+;$`)
	parameterRead  = regexp.MustCompile(`(^|[^\w$.])arg\d+($|[^\w$])`)
)

// syntheticFields names the fields javac added to an anonymous class to carry
// what the `new` was handed: the captured values and the enclosing instance,
// never anything source wrote. A static one carries nothing from there - the
// assertion flag of a body that asserts is the common one - and counting it
// would leave the constructor looking as though it had missed a capture.
func syntheticFields(anonymous *ClassFile) map[string]bool {
	out := map[string]bool{}
	for _, field := range anonymous.Fields {
		if field.Flags&accSynthetic != 0 && field.Flags&accStatic == 0 {
			out[field.Name] = true
		}
	}
	return out
}

// capturedFields reads the constructor javac wrote for an anonymous class: it
// stores each argument it is handed into a synthetic field of its own, and
// that is the only place which argument is which is written down.
func capturedFields(anonymous *ClassFile, descriptor string) (map[int]string, error) {
	synthetic := syntheticFields(anonymous)
	for _, method := range anonymous.Methods {
		if method.Name != "<init>" || method.Descriptor != descriptor {
			continue
		}
		code, err := ReadCode(method, anonymous.Pool)
		if err != nil || code == nil {
			return nil, bail("an anonymous class whose constructor has no code")
		}
		instructions, err := DecodeInstructions(anonymous, code.Code)
		if err != nil {
			return nil, bail("an anonymous class whose constructor does not decode")
		}
		// javac guards the enclosing instance with a null check between the
		// load and the store - `aload_1; dup; requireNonNull; pop; putfield` -
		// and that check is its own, not part of what source captured.
		instructions = withoutNullChecks(instructions, anonymous.Pool)
		out := map[int]string{}
		for i := 0; i+2 < len(instructions); i++ {
			run := instructions[i : i+3]
			if run[0].Mnemonic != "aload_0" || !isOneOf(opBase(run[1].Mnemonic), "ilfda", "load") ||
				run[2].Mnemonic != "putfield" {
				continue
			}
			field, ok := PoolMemberRef(anonymous.Pool, uint16(run[2].Arg))
			if !ok || !synthetic[field.Name] {
				continue
			}
			out[slotOf(run[1])] = field.Name
		}
		if len(out) != len(synthetic) {
			return nil, bail("an anonymous class whose constructor stores a capture this phase cannot follow")
		}
		return out, nil
	}
	return nil, bail("an anonymous class with no constructor of that shape")
}

// anonymousMembers renders the fields and methods of an anonymous class as the
// body of a `new Iface() { .. }`: the synthetic fields the captured values
// arrive in are javac's, and so is the constructor - which capturedFields has
// already checked holds nothing source wrote.
func anonymousMembers(classFile *ClassFile, block []string, reserved map[string]bool) ([]string, error) {
	// `new @A Runnable() { .. }` is not written back; the body says so.
	lines := annotationsOf(classFile.Attributes, classFile).leftOut()
	for _, field := range classFile.Fields {
		if field.Flags&accSynthetic != 0 {
			continue
		}
		// The constructor is javac's and is not written back, so a field it
		// assigned cannot stay final. One with an initializer of its own is
		// not written back here either - capturedFields refuses that class.
		lines = append(lines, fieldSource(field, classFile, false, nil))
	}
	for i := range classFile.Methods {
		method := classFile.Methods[i]
		if method.Flags&(accSynthetic|accBridge) != 0 || method.Name == "<init>" {
			continue
		}
		// A static initializer is not something an anonymous class's source
		// wrote, and dropping it would lose what it set - unless it is the one
		// javac writes for a body that asserts, which sets only the assertion
		// flag and is written again from the same source.
		if method.Name == "<clinit>" {
			if setsOnlyTheAssertionFlag(method, classFile) {
				continue
			}
			return nil, bail("an anonymous class with a static initializer")
		}
		body, _, err := methodSource(method, classFile, reserved)
		if err != nil {
			return nil, err
		}
		lines = append(append(lines, ""), body...)
	}
	if len(block) > 0 {
		lines = append(append(lines, ""), block...)
	}
	return lines, nil
}

// construct writes a constructor call: either `new C(...)`, whose object is
// already on the stack, or the `super(...)`/`this(...)` that opens a
// constructor - which is not a call in source but the shape of one, and without
// which no constructor decompiles at all.
func (d *bodyDecompiler) construct(target MemberRef) error {
	// An inner class's constructor takes the enclosing instance as its first
	// argument, which source passes another way: implicitly, from a method of
	// the enclosing class, or as the `outer.new Inner(...)` qualifier. The
	// InnerClasses attribute of *this* file says which of the nested classes it
	// names are `static`; without an entry, the shape of the descriptor is all
	// there is to go on. An anonymous or local class is named for the method it
	// lives in, which is a declaration this phase does not restore. A class
	// that says it is top-level is none of them, whatever its `$` (#96).
	enclosing := ""
	if cut := strings.LastIndexByte(target.Owner, '$'); cut > 0 &&
		!d.scope().topLevel(strings.ReplaceAll(target.Owner, "/", ".")) {
		enclosing = target.Owner[:cut]
	}
	// A member class is named for the class it is a member of, which
	// InnerClasses tells where its own name has a `$` too (`Outer$In$1`): the
	// binary name begins with that class's and a `$`.
	entry, listed := innerClasses(d.classFile)[target.Owner]
	if listed && entry.outer != "" && strings.HasPrefix(target.Owner, entry.outer+"$") {
		enclosing = entry.outer
	}
	params := parameterSlots(target.Descriptor, true)
	var outer *expr
	anonBody, anonType, anonymous := "", "", false
	if enclosing != "" {
		// A static nested class may take the outer type first too, which is why
		// the flag decides where there is one; a class the emitter wrote may be
		// inner without taking the instance at all, and then there is none to
		// pass on.
		takesOuter := len(params) > 0 && params[0].Type == strings.ReplaceAll(enclosing, "/", ".")
		// An anonymous or local class - static or not - is named for the
		// method it lives in, a declaration this phase does not restore.
		// Which it is InnerClasses say, as a local class may be named `In$1`
		// too; without them, its name.
		tail := target.Owner[len(enclosing)+1:]
		digits := tail != "" && tail[0] >= '0' && tail[0] <= '9'
		switch {
		case listed && entry.outer == "" && entry.named, !listed && digits && strings.Trim(tail, "0123456789") != "":
			return bail("a local class")
		case listed && entry.outer == "", !listed && digits:
			anonymous = true
		case d.inLocalClass(target.Owner):
			return bail("a class declared in a local or an anonymous class")
		}
		access, ok := d.innerFlags[target.Owner]
		inner := ok && access&accStatic == 0
		if !ok && takesOuter {
			// javac lists every nested class a file refers to; without the entry
			// the shape of the descriptor is all there is, and a static nested
			// class may take the outer type first too.
			return bail("an inner class constructor")
		}
		if inner && takesOuter {
			if len(d.stack) < len(params) {
				return bail("stack underflow")
			}
			value := d.stack[len(d.stack)-len(params)]
			outer = &value
		}
	}
	args, err := d.callArguments(target.Owner, target.Name, target.Descriptor, false)
	if err != nil {
		return err
	}
	// The enclosing instance is implicit where source is a method of the
	// enclosing class and passed `this`; anywhere else it qualifies the call.
	// A class creating another instance of itself keeps the argument while it
	// stands on its own, where its constructors still take the parameter;
	// written where it is declared, they do not.
	// The text gives the class no type arguments (`o.new In()`): the `new` is
	// raw where the class has type parameters of its own, or is an inner
	// class of a parameterized one made through an instance the text names
	// raw.
	qualifier, bare, own, rawOuter := "", "", false, false
	if outer != nil && (target.Owner != d.classFile.ThisClass || d.classFile.DeclaredInner) {
		args = args[1:]
		if outer.Text != "this" || d.classFile.ThisClass != enclosing {
			qualifier = at(*outer, precPrimary)
			bare = qualifier
			read, ok := d.classFile, target.Owner == d.classFile.ThisClass
			if !ok {
				read, ok = SiblingClass(d.classFile.Siblings, target.Owner)
			}
			own = ok && strings.HasPrefix(SignatureOf(read.Attributes, read.Pool), "<")
			raw, cast := d.rawInText(*outer, enclosing)
			rawOuter = raw && d.parameterized(target.Owner)
			// An instance the text names with type arguments only beside the
			// original class files, which a whole program writes erased, is
			// cast to the outer class, raw, which reads the same both ways;
			// so is one it names with type arguments where the class has
			// type parameters of its own, whose raw `new` javac takes for
			// no type through it. Not where a constructor chains to another,
			// `super(..)` or `this(..)`, whose class's own declaration names
			// the type. Nor where this class may not name the outer class:
			// there the instance is left as the class files name it.
			if !anonymous && d.accessible(enclosing) && (rawOuter && cast || own && !raw && d.parameterized(enclosing)) {
				qualifier = "((" + typeName(enclosing, d.scope()) + ") " + at(*outer, precUnary) + ")"
			}
		}
	}
	if anonymous {
		body, named, kept, err := d.anonymousBody(target, args, outer)
		if err != nil {
			return err
		}
		anonBody, anonType, args = body, named, kept
	}
	receiver, err := d.pop()
	if err != nil {
		return err
	}
	if receiver.Pending == 0 {
		// A constructor's `super(..)` or `this(..)` makes no type of the
		// instance, which the class's own declaration gives: no cast.
		qualifier = bare
		superClass := d.classFile.SuperClass
		if superClass == "" {
			superClass = "java/lang/Object"
		}
		isSuper := target.Owner == superClass
		if !isSuper && target.Owner != d.classFile.ThisClass {
			return bail("constructor call to an unrelated class")
		}
		if receiver.Text != "this" {
			return bail("constructor call on another object")
		}
		// Statements in front of the call are ones source could not have
		// written: the synthetic field an inner class assigns before its
		// `super()`, for one. Written back they follow the `super()` instead,
		// and only a statement that cannot throw survives that move -
		// `Object`'s constructor is where the object is registered for
		// finalization, so one that throws in front of it leaves an object
		// that is never registered, and after it one that is.
		trivialSuper := isSuper && len(args) == 0 && target.Owner == "java/lang/Object"
		for _, one := range d.statements {
			if !cannotThrow(one) {
				trivialSuper = false
			}
		}
		// Written nested, the store of the enclosing instance is javac's: it
		// writes the same store from the declaration, where standing on its
		// own nothing would assign the field at all.
		if d.classFile.DeclaredInner && len(d.statements) > 0 && d.depth == 0 &&
			storesOnlyTheEnclosingInstance(d) {
			*d.current = (*d.current)[:0]
			d.statements = d.statements[:0]
		}
		if (len(d.statements) > 0 && !trivialSuper) || d.depth > 0 {
			return bail("constructor call is not first")
		}
		// javac writes the implicit `super()` into every constructor; source
		// does not, and re-emitting puts it back. An enum constructor's
		// `super(name, ordinal)` is generated too - and writing it is a compile
		// error.
		if isSuper && qualifier == "" && (len(args) == 0 || isEnumDeclaration(d.classFile)) {
			return nil
		}
		keyword := "this"
		if isSuper {
			keyword = "super"
			// Written nested, a superclass that is an inner class of the same
			// class takes its enclosing instance implicitly - source wrote
			// `super(..)`, and the qualifier is the parameter javac added,
			// read as `Outer.this`. Any other instance is source's
			// `other.super(..)`.
			sameOuter := d.classFile.DeclaredInner &&
				enclosingOf(target.Owner) == enclosingOf(d.classFile.ThisClass) &&
				qualifier == typeName(enclosingOf(d.classFile.ThisClass), d.scope())+".this"
			if qualifier != "" && !sameOuter {
				keyword = qualifier + ".super"
			}
		}
		// An enum constructor is handed the constant's name and ordinal in front
		// of what source wrote, and this phase declares neither: a `this(..)`
		// chain passes them on, where source passed only its own arguments.
		if !isSuper && isEnumDeclaration(d.classFile) && len(args) >= 2 {
			args = args[2:]
		}
		d.chained = keyword + "(" + strings.Join(args, ", ") + ");"
		d.emit(d.chained)
		return nil
	}
	text := "new " + receiver.Type + "(" + strings.Join(args, ", ") + ")"
	if qualifier != "" {
		text = qualifier + ".new " + target.Owner[len(enclosing)+1:] + "(" + strings.Join(args, ", ") + ")"
	}
	valueType := receiver.Type
	if anonBody != "" {
		// The class javac wrote for `new Iface() { .. }` is named after the
		// method it sits in; source names the type it extends, and the body
		// follows it.
		text = "new " + anonType + "(" + strings.Join(args, ", ") + ") {\n" + anonBody + "}"
		valueType = anonType
	}
	value := expr{
		Text:      text,
		Prec:      precPrimary,
		Type:      valueType,
		Effects:   true,
		Allocated: true,
	}
	if anonBody != "" {
		value.Anonymous = target.Owner
	} else if qualifier != "" {
		value.Qualified, value.Raw = true, own || rawOuter
	}
	// An enum constant's `new` carries the name and the ordinal javac added in
	// front of what source wrote.
	// A constant with a body of its own is built as a subclass javac wrote, so
	// the `new` names that subclass; the body belongs to the constant.
	if isEnumDeclaration(d.classFile) && len(args) >= 2 &&
		(target.Owner == d.classFile.ThisClass || (anonymous && anonType == d.self())) {
		if d.enumArguments == nil {
			d.enumArguments = map[string][]string{}
		}
		d.enumArguments[text] = args[2:]
		if anonBody != "" {
			if d.enumBodies == nil {
				d.enumBodies = map[string]string{}
			}
			d.enumBodies[text] = anonBody
		}
	}
	// The `dup` in front of the call left one other copy of the same object. Two
	// would mean the object is used twice, and writing `new C(...)` in both
	// places would make two of them.
	kept := 0
	for i := range d.stack {
		if d.stack[i].Pending != receiver.Pending {
			continue
		}
		d.stack[i] = value
		kept++
	}
	if kept > 1 {
		return bail("one object used twice")
	}
	if kept == 0 {
		d.emit(value.Text + ";")
	}
	return nil
}

// freshName is wanted, kept distinct from the names already handed out. Two
// sibling scopes can declare the same name over the same slot; the body they
// decompile to is flat, so the second one has to be renamed.
func (d *bodyDecompiler) freshName(wanted string) string {
	name := wanted
	for n := 2; d.names[name]; n++ {
		name = wanted + "_" + strconv.Itoa(n)
	}
	d.names[name] = true
	return name
}

// slotOf reports the local slot of `iload_1`-style mnemonics, or the decoded operand.
func slotOf(instruction Instruction) int {
	m := instruction.Mnemonic
	if len(m) > 2 && m[len(m)-2] == '_' && m[len(m)-1] >= '0' && m[len(m)-1] <= '9' {
		return int(m[len(m)-1] - '0')
	}
	return instruction.Arg
}

// opBase strips the `_0`..`_3` and `_w` suffixes off a load/store mnemonic.
func opBase(m string) string {
	if len(m) > 2 && m[len(m)-2] == '_' {
		last := m[len(m)-1]
		if last == 'w' || (last >= '0' && last <= '9') {
			return m[:len(m)-2]
		}
	}
	return m
}

var singleSlotStore = regexp.MustCompile(`^[ifa]store(_[0-3])?$`)

var wideStore = regexp.MustCompile(`^[ld]store(_[0-3])?$`)

// assignedName is the variable an assignment-as-value assigns.
var assignedName = regexp.MustCompile(`^([A-Za-z_$][\w$]*) = `)

// usedAsNumber notes a use of value where only a number can go, when it is a
// variable. A variable this took for a boolean cannot be there: it is an int
// whose slot a dead boolean had, merged into one name that cannot carry both.
func (d *bodyDecompiler) usedAsNumber(value expr) error {
	// A materialized boolean reads as its condition - which may be a bare
	// variable - but is a number already, written as the ternary it carries.
	if value.AsInt != "" {
		return nil
	}
	// javac never puts a boolean bare where a number belongs; it materializes
	// one. So a value that reads as a boolean here has an int in it that this
	// took for a boolean - a variable whose slot a dead boolean had.
	if value.Type == "boolean" {
		return bail("a variable used as both a number and a boolean")
	}
	if entry, ok := d.byName[value.Text]; ok {
		entry.Numeric = true
	}
	return nil
}

// asNumber is numeric, with the use noted.
func (d *bodyDecompiler) asNumber(value expr) (expr, error) {
	if err := d.usedAsNumber(value); err != nil {
		return expr{}, err
	}
	return numeric(value), nil
}

// provenBoolean is value where its partner in a boolean operation is a boolean:
// Java has no `int & boolean`, so an int-typed local there is a boolean whose
// type was only inferred, and this is the use that proves it.
func (d *bodyDecompiler) provenBoolean(value, partner expr) (expr, error) {
	// A boolean javac erased to `1`/`0` proves nothing: `buf | (c ? 1 : 0)` is
	// an int operation. Only one that could never have been a number does.
	if partner.Type != "boolean" || erasedBoolean(partner) || value.Type != "int" {
		return value, nil
	}
	// Nor does a variable whose boolean type was only inferred from such a
	// value; one that was stored a genuine boolean does.
	if other, ok := d.byName[partner.Text]; ok && !other.Authoritative && !other.Proven {
		return value, nil
	}
	// The variable itself, or the one an assignment used as a value assigns.
	name := value.Text
	if m := assignedName.FindStringSubmatch(value.Text); m != nil {
		name = m[1]
	}
	entry, ok := d.byName[name]
	if !ok || entry.Authoritative {
		return value, nil
	}
	if _, err := d.coerceInto(value, "boolean"); err != nil {
		return expr{}, err
	}
	value.Type = "boolean"
	return value, nil
}

// checkDuplicable says what a `dup` may copy: only a value that reads the same
// thing every time may be written twice; an expression would be *computed*
// twice.
func checkDuplicable(value expr) error {
	if value.Effects {
		return bail("dup of a call")
	}
	// The text is written once per copy, so an increment inside it would run
	// once per copy too.
	if increments(value.Text) {
		return bail("dup of an increment")
	}
	if value.Compared != nil {
		return bail("dup of a comparison")
	}
	if value.Pending == 0 && value.Init == nil &&
		(value.Prec != precPrimary || strings.HasPrefix(value.Text, "new ")) {
		return bail("dup of a non-trivial value")
	}
	return nil
}

// settle gives an open variable its type. An empty type closes it as the
// Object it is.
func (d *bodyDecompiler) settle(entry *local, typ string, tentative bool) error {
	entry.Open, entry.Tentative = false, tentative
	typ = sourceTypeText(typ, d.scope())
	if typ != "" && typ != entry.Type {
		return d.retype(entry, typ)
	}
	return nil
}

// isOpen reports whether value is a variable whose type is still open, or
// only tentatively an Object: that Object is a placeholder, not a type another
// variable should take.
func (d *bodyDecompiler) isOpen(value expr) bool {
	entry, ok := d.byName[value.Text]
	return ok && (entry.Open || entry.Tentative && entry.Type == "java.lang.Object")
}

// usedAsArray types a variable indexed or asked its length: only an array can
// be, so the array type its values have is the one it was declared. Nothing
// else says it - an `Object` is what a use asking for one left behind.
func (d *bodyDecompiler) usedAsArray(array *expr) error {
	entry, ok := d.byName[array.Text]
	if !ok || entry.Authoritative {
		return nil
	}
	if strings.HasSuffix(entry.Type, "]") {
		// Pinned: an `Object` a use asks for cannot widen it any more.
		entry.Tentative, entry.Pinned = false, true
		return nil
	}
	held := d.heldType(entry)
	if !strings.HasSuffix(held, "]") {
		return bail("a variable used as an array whose type no value says")
	}
	if err := d.settle(entry, held, false); err != nil {
		return err
	}
	entry.Pinned = true
	*array = primary(entry.Name, entry.Type)
	return nil
}

// heldType reports the one reference type every value stored into the variable
// has - `null` and variables whose own type is still a placeholder aside - or
// "" when they differ or there is none.
func (d *bodyDecompiler) heldType(entry *local) string {
	held := ""
	for _, write := range entry.Writes {
		typ := write.Value.Type
		if write.Value.Text == "null" || typ == "" || primitiveTypeNames[typ] {
			continue
		}
		if source, ok := d.byName[write.Value.Text]; ok {
			if d.isOpen(write.Value) {
				continue
			}
			typ = source.Type
		}
		if held != "" && held != typ {
			return ""
		}
		held = typ
	}
	return held
}

// settleLinks types the variables still open once every use has spoken, by
// the variables they were assigned or assigned to. The one assigned holds the
// other: the source is at most the target's type, so a source only tentatively
// an Object (a use asked for one, which says nothing) takes the target's; the
// target is at least the source's, which is only a guess, taken when no use
// asked anything of it and every other value it holds is of that type too.
// Two settled by their own uses are left as they are: whether one is the
// other's supertype this cannot tell, and javac can.
func (d *bodyDecompiler) settleLinks() error {
	names := make([]string, 0, len(d.byName))
	for name := range d.byName {
		names = append(names, name)
	}
	sort.Strings(names)
	for changed := true; changed; {
		changed = false
		for _, name := range names {
			entry := d.byName[name]
			for _, source := range entry.From {
				var open, typed *local
				switch {
				case entry.Open && !source.Open && d.agree(entry.From, source.Type) && d.holdsOnly(entry, source.Type):
					open, typed = entry, source
				case (source.Open || source.Tentative && source.Type == "java.lang.Object") && !entry.Open:
					open, typed = source, entry
				default:
					continue
				}
				if typed.Type == "java.lang.Object" {
					continue
				}
				if err := d.settle(open, typed.Type, typed.Tentative); err != nil {
					return err
				}
				// The variable it was assigned to holds it: that is narrower
				// than the `Object` any use asked for.
				open.AskedObject = false
				changed = true
			}
			// A variable typed by nothing but the variables assigned to it took
			// their types as they were then; one that has since widened - it
			// held a subclass first - widens this one with it. Not one a use
			// typed: that said what it is.
			if entry.Authoritative || entry.Open || entry.Tentative || len(entry.From) == 0 || !d.holdsOnly(entry, "") ||
				entry.Owner != "" || entry.Asked != "" {
				continue
			}
			held, tentative := "", false
			for _, source := range entry.From {
				if source.Open || held != "" && held != source.Type {
					held = ""
					break
				}
				held, tentative = source.Type, source.Tentative
			}
			if held != "" && held != entry.Type && held != "java.lang.Object" {
				if err := d.settle(entry, held, tentative); err != nil {
					return err
				}
				changed = true
			}
		}
	}
	// What is left has to hold what was assigned to it. Which of two differing
	// types is the wider one is not in the class file, so: a type no use asked
	// for gives way to one that a use did, and where both were asked for, or
	// neither, nothing here can order them.
	for _, name := range names {
		entry := d.byName[name]
		for _, source := range entry.From {
			if entry.Type == source.Type || entry.Type == "java.lang.Object" || strings.HasSuffix(entry.Type, "]") {
				continue
			}
			switch {
			case !asked(entry) && asked(source):
				if err := d.settle(entry, source.Type, source.Tentative); err != nil {
					return err
				}
				entry.AskedObject = false
			case asked(entry) && !asked(source) && d.holdsOnly(source, entry.Type):
				if err := d.settle(source, entry.Type, entry.Tentative); err != nil {
					return err
				}
				source.AskedObject = false
			default:
				return bail("a variable assigned one whose type differs")
			}
		}
	}
	return nil
}

// asked reports whether a use, or the class file itself, says what the type is:
// a parameter or a debug-table row, a member call's owner, or an argument,
// return or field the variable went into.
func asked(entry *local) bool {
	return entry.Authoritative || entry.Owner != "" || entry.Asked != ""
}

// agree reports whether every settled variable among sources is of the type,
// and none is still a placeholder: one that is not would settle the other way.
func (d *bodyDecompiler) agree(sources []*local, typ string) bool {
	for _, source := range sources {
		if source.Open || source.Type != typ {
			return false
		}
	}
	return true
}

// holdsOnly reports whether every value stored into the variable that is not
// `null` or another variable is of the type ("" for none at all).
func (d *bodyDecompiler) holdsOnly(entry *local, typ string) bool {
	for _, write := range entry.Writes {
		if write.Value.Text == "null" {
			continue
		}
		if _, ok := d.byName[write.Value.Text]; ok {
			continue
		}
		if write.Value.Type != typ {
			return false
		}
	}
	return true
}

// popShared pops a value that may be one of a compound assignment's copies.
func (d *bodyDecompiler) popShared() (expr, error) {
	top, err := d.popRaw()
	if err != nil {
		return expr{}, err
	}
	if top.Shared != 0 {
		return top, nil
	}
	d.push(top)
	return d.pop()
}

// compoundOps are the operators with a compound assignment form.
var compoundOps = map[string]bool{
	"+": true, "-": true, "*": true, "/": true, "%": true,
	"<<": true, ">>": true, ">>>": true, "&": true, "|": true, "^": true,
}

// compoundAssign writes `target op= rhs` for a value that is the read of the
// same target (through the copies marked shared) combined with one operand -
// the only shape a receiver written once can carry. A narrowing conversion
// javac put on the result is the compound assignment's own.
func (d *bodyDecompiler) compoundAssign(target string, shared int, value expr, targetType string) error {
	if value.Inner != nil && value.Type == targetType {
		value = *value.Inner
	}
	if value.Bin == nil || value.Bin.Left.ReadOf != shared || !compoundOps[value.Bin.Op] ||
		value.Bin.Left.Text != target {
		return bail("dup of a non-trivial value")
	}
	text := target + " " + value.Bin.Op + "= " + at(value.Bin.Right, precAssign+1)
	// One the stack still wants is the expression it is, in place.
	if d.assignFieldAsValue {
		d.assignFieldAsValue = false
		d.push(expr{Text: text, Prec: precAssign, Type: targetType, Effects: true})
		return nil
	}
	if d.postfix(target, value, targetType) {
		return nil
	}
	for _, stacked := range d.stack {
		if observesWrites(stacked, d.names) {
			return bail("an assignment with a value that could see it on the stack")
		}
	}
	d.emit(text + ";")
	return nil
}

// postfix writes `f++` or `f--` where the value stored back is the field's own
// read plus or minus one, and a `dup` left a copy of that read on the stack
// (under the receiver, for an instance field): the copy is the old value,
// which is what the postfix form yields, so it becomes the expression in place. A narrowing javac put on the result
// of a byte, short or char field's increment is the form's own.
func (d *bodyDecompiler) postfix(target string, value expr, targetType string) bool {
	if value.Inner != nil && value.Type == targetType {
		value = *value.Inner
	}
	top := len(d.stack) - 1
	if top < 0 || value.Bin == nil || value.Bin.Left.Dup == 0 || value.Bin.Left.Dup != d.stack[top].Dup ||
		value.Bin.Left.Text != target || (value.Bin.Op != "+" && value.Bin.Op != "-") ||
		(value.Bin.Right.Text != "1" && value.Bin.Right.Text != "1L") {
		return false
	}
	d.stack[top] = expr{Text: target + value.Bin.Op + value.Bin.Op, Prec: precPrimary, Type: targetType, Effects: true}
	return true
}

// storeAsValue writes a store whose value the stack still wants as the
// assignment it is, in the place the value was. The variable cannot be declared
// here - an expression is no place for a declaration - so it is hoisted.
func (d *bodyDecompiler) storeAsValue(slot, scopePc int, value expr, declaredType string) error {
	target, err := d.local(slot, scopePc, declaredType, true)
	if err != nil {
		return err
	}
	d.storedIn(target, slot, scopePc)
	text, err := d.coerceInto(value, target.Type)
	if err != nil {
		return err
	}
	if !target.Declared {
		target.Declared = true
		target.Declaration = &localDeclaration{List: &d.hoisted, Index: len(d.hoisted)}
		d.hoisted = append(d.hoisted, stmt{Text: target.Type + " " + target.Name + ";"})
	}
	target.Writes = append(target.Writes,
		localWrite{List: d.current, Index: len(*d.current), Value: value, InValue: true})
	// The value is the assignment, whose text is coerced to the variable's type
	// as it stands and can never be rewritten. Where that type was only inferred
	// it is not what the next variable in a chain should learn from -
	// `int i = (c = s.charAt(0))` is an int, whatever `c` turned out to be - so
	// an inferred int-family type is handed on as the `int` it was erased to.
	// A boolean is not erased: a `Z`-typed value stored with `istore` is a
	// boolean in source, and so is the assignment.
	typ := target.Type
	if !target.Authoritative && typ != "boolean" && (typ == "int" || erasedToInt[typ]) {
		typ = "int"
	}
	d.push(expr{
		Text:    target.Name + " = " + text,
		Prec:    precAssign,
		Type:    typ,
		Effects: true,
	})
	return nil
}

func (d *bodyDecompiler) store(slot, scopePc int, value expr, declaredType string) error {
	target, err := d.local(slot, scopePc, declaredType, true)
	if err != nil {
		return err
	}
	// A variable assigned another is linked to it: where either's type is
	// still a placeholder at the end, the other's is what it takes. A fresh
	// one assigned a placeholder is open too, and this store asks nothing of it.
	linked := false
	if source, ok := d.byName[value.Text]; ok && source != target && !target.Authoritative &&
		!primitiveTypeNames[source.Type] && value.Logic == nil && value.AsInt == "" {
		target.From = append(target.From, source)
		if d.isOpen(value) && target.Type == "java.lang.Object" && len(target.Writes) == 0 {
			target.Open = true
			linked = true
		}
	}
	// A `char`, `byte` or `short` post-increment is not an `iinc`: javac loads
	// the variable, loads it again, adds or takes one, narrows and stores, and
	// the first load is the value of `x++`. A `long`, `float` or `double` one
	// copies the load instead, and does not narrow. As for an `iinc`, that is
	// the top of the stack and nothing else: a value under it was computed
	// before, and is written to its left.
	if top := len(d.stack) - 1; d.postIncrements[d.pc-1] && top >= 0 && d.stack[top].Text == target.Name &&
		value.Type == target.Type {
		sum, one := value, "1"
		if value.Inner != nil {
			sum = *value.Inner
		}
		switch target.Type {
		case "long":
			one = "1L"
		case "float":
			one = "1.0f"
		case "double":
			one = "1.0"
		}
		suffix := ""
		switch sum.Text {
		case target.Name + " + " + one:
			suffix = "++"
		case target.Name + " - " + one:
			suffix = "--"
		}
		if suffix != "" {
			d.stack[top] = expr{Text: target.Name + suffix, Prec: precPrimary, Type: d.stack[top].Type, Effects: true}
			return nil
		}
	}
	// Otherwise the assignment is a statement here, so it runs before
	// everything the stack already holds - and those read the variable as it is
	// *after* it. A value that increments is wrong the other way round: this
	// would run before an increment that has already happened.
	for _, one := range d.stack {
		if increments(one.Text) || reads(withoutLiterals(one.Text), target.Name) {
			return bail("an assignment to a variable that is already on the stack")
		}
	}
	d.storedIn(target, slot, scopePc)
	text := value.Text
	if !linked {
		text, err = d.coerceInto(value, target.Type)
	}
	if err != nil {
		return err
	}
	if !target.Declared {
		target.Declared = true
		if d.depth == 0 {
			target.Declaration = &localDeclaration{List: d.current, Index: len(*d.current), Inline: true}
			target.Writes = append(target.Writes,
				localWrite{List: d.current, Index: len(*d.current), Value: value})
			d.emit(target.Type + " " + target.Name + " = " + text + ";")
			return nil
		}
		target.Declaration = &localDeclaration{List: &d.hoisted, Index: len(d.hoisted)}
		d.hoisted = append(d.hoisted, stmt{Text: target.Type + " " + target.Name + ";"})
	}
	target.Writes = append(target.Writes,
		localWrite{List: d.current, Index: len(*d.current), Value: value})
	d.emit(target.Name + " = " + text + ";")
	return nil
}

func (d *bodyDecompiler) run(instructions []Instruction, exceptions []ExceptionEntry) error {
	blocks, err := buildBlocks(instructions, exceptions, nil, nil)
	if err != nil {
		return err
	}
	d.blocks = blocks
	d.instructionAt = map[int]Instruction{}
	for _, one := range instructions {
		d.instructionAt[one.Pc] = one
	}
	d.postIncrements = postIncrementStores(instructions)
	// A `finally` writes its body twice, and the copy begins where the protected
	// range ends - in the middle of a block. Only that shape wants the split: a
	// monitor's range ends inside the expression it releases.
	var splits []int
	for _, entry := range exceptions {
		if entry.CatchType != "" || int(entry.StartPc) == int(entry.HandlerPc) {
			continue
		}
		if _, isMonitor := isMonitorHandler(blocks[int(entry.HandlerPc)]); isMonitor {
			continue
		}
		if _, _, isFinally := finallyBody(blocks, int(entry.HandlerPc)); isFinally {
			splits = append(splits, int(entry.EndPc))
			continue
		}
		if _, _, rethrow, branches := branchingFinallyBody(instructions, int(entry.HandlerPc)); branches {
			// The rethrow the cleanup ends at is where it is read up to, and
			// a body that falls into it leaves nothing to split there.
			splits = append(splits, int(entry.EndPc), rethrow)
		}
	}
	atomic := finallyCopies(instructions, exceptions)
	d.raw = rawBlocks{instructions, exceptions, splits}
	if len(splits) > 0 {
		rebuilt, err := buildBlocks(instructions, exceptions, splits, atomic)
		if err != nil {
			return err
		}
		blocks = rebuilt
		d.blocks = blocks
	}
	monitors, finallys, rest, err := monitorRegions(exceptions, blocks, instructions)
	if err != nil {
		return err
	}
	d.monitors = monitors
	d.finallys = finallys
	d.activeFinallys = map[*finallyRegion]bool{}
	regions, err := tryRegions(rest, blocks, d.scope())
	if err != nil {
		return err
	}
	d.regions = regions
	d.followOf = postDominators(blocks, nil, nil)
	d.methodFollowOf = d.followOf
	entry := 0
	if len(instructions) > 0 {
		entry = instructions[0].Pc
	}
	if len(d.regions) > 0 || len(d.monitors) > 0 {
		d.dominators = dominators(withExceptionEdges(blocks, d.regions, d.monitors), entry)
	}
	loops, err := findLoops(blocks, entry, d.regions, d.monitors)
	if err != nil {
		return err
	}
	d.loops = loops
	d.entryPc = entry
	d.currentBlock = entry
	// A parameter is defined on entry, on every path: a read after a branch
	// that reassigned it is as unambiguous as any other.
	for _, parameter := range d.locals {
		parameter.StoreBlocks[entry] = true
		parameter.Parameter = true
	}
	if err := d.structure(entry, exitBlock); err != nil {
		return err
	}
	if len(d.stack) > 0 {
		return bail("a value left on the stack at the end of the method")
	}
	// Only now is it known how often a captured variable is written: Java takes
	// an effectively final one, and hoisting can leave a loop variable assigned
	// once per turn. A parameter is written nowhere; anything else has to carry
	// its one value at the declaration.
	for _, entry := range d.captured {
		settled := len(entry.Writes) == 0 ||
			(len(entry.Writes) == 1 && entry.Declaration != nil && entry.Declaration.Inline) ||
			d.declareAtTheWrite(entry)
		if !settled {
			return bail("a captured variable that is not final")
		}
	}
	// A block that was never entered would silently drop its statements, and one
	// entered twice would duplicate them: either means the layout is not the nest
	// of `if`s this phase reconstructs.
	roots := []int{entry}
	for _, region := range d.regions {
		for _, c := range region.Clauses {
			roots = append(roots, c.HandlerPc)
		}
	}
	for start := range reachableBlocks(d.blocks, roots...) {
		if !d.visited[start] {
			return bail("reachable code that was not written")
		}
	}
	return nil
}

// structure appends the statements for the blocks from entry up to (not
// including) stop.
func (d *bodyDecompiler) structure(entry, stop int) error {
	return d.structureFrom(entry, stop, false)
}

// structureFrom appends the statements for the blocks from entry up to (not
// including) stop. The block a `while (true)` opens with *is* its continue
// target: arriving there later is a `continue`, but entering it is the body
// starting, which `opening` says.
func (d *bodyDecompiler) structureFrom(entry, stop int, opening bool) error {
	at := entry
	entering := opening
	for at != stop && at != exitBlock {
		jump, jumped := "", false
		if !entering {
			var err error
			jump, jumped, err = d.loopJump(at)
			if err != nil {
				return err
			}
		}
		entering = false
		if jumped {
			d.emit(jump)
			return nil
		}
		if guarded := d.finallyAt(at); guarded != nil {
			next, err := d.statementAt(at, stop, "finally", func() (int, error) { return d.finallyStatement(guarded) })
			if err != nil {
				return err
			}
			at = next
			continue
		}
		if region := d.regionAt(at); region != nil {
			// A `try` inside another may begin at the same pc; it ends sooner.
			kind := "try " + strconv.Itoa(region.EndPc)
			next, err := d.statementAt(at, stop, kind, func() (int, error) { return d.tryStatement(region) })
			if err != nil {
				return err
			}
			at = next
			continue
		}
		if l := d.loops[at]; l != nil && !d.inActive(l) {
			next, err := d.statementAt(at, stop, "loop", func() (int, error) { return d.loop(l) })
			if err != nil {
				return err
			}
			at = next
			continue
		}
		b := d.blocks[at]
		if b == nil {
			return bail("a branch lands outside the method")
		}
		if d.visited[at] {
			// The `continue` of a `for` jumps to its update, not to the test -
			// so the update is entered twice, once from the jump and once from
			// the body running off its end. Writing it needs the `for` form.
			if len(d.active) > 0 {
				inner := d.active[len(d.active)-1]
				if inner.Loop.Body[at] && at != inner.ContinueTarget {
					return bail("a jump into the middle of a loop")
				}
				if inner.Loop.Body[at] {
					return bail("the continue target of a loop entered a second time")
				}
				return bail("a block outside the loop being written entered a second time")
			}
			return bail("a block entered a second time")
		}
		body := b.Instructions[d.skip[at]:]
		kind := ""
		switch {
		case len(body) > 0 && body[len(body)-1].Mnemonic == "monitorenter":
			kind = "synchronized"
		case b.Kind == blockSwitch:
			kind = "switch"
		case b.Kind == blockConditional:
			kind = "if"
		}
		next, err := d.statementAt(at, stop, kind, func() (int, error) { return d.blockStatement(b, body, stop) })
		if err != nil {
			return err
		}
		at = next
	}
	return nil
}

// blockStatement writes what b holds - the statement it opens, or its
// instructions alone - and reports where the code after it begins.
func (d *bodyDecompiler) blockStatement(b *block, body []Instruction, stop int) (int, error) {
	d.visited[b.Start] = true
	if len(body) > 0 && body[len(body)-1].Mnemonic == "monitorenter" {
		return d.synchronizedStatement(b, body)
	}
	if b.Kind == blockSwitch {
		next, folded, err := d.stringSwitch(b, body, stop)
		if err != nil || folded {
			return next, err
		}
	}
	if b.Kind == blockConditional || b.Kind == blockGoto || b.Kind == blockSwitch {
		body = body[:len(body)-1]
	}
	if err := d.runInstructions(body, endOf(b), b.Start); err != nil {
		return 0, err
	}
	// The `break` or `continue` the goto is written as comes next, and is
	// written at it.
	if b.Kind == blockGoto {
		d.pc = b.Instructions[len(b.Instructions)-1].Pc + 1
	}
	if b.Kind == blockEnd {
		return exitBlock, nil
	}
	if b.Kind == blockSwitch {
		return d.switchStatement(b, stop)
	}
	if b.Kind != blockConditional {
		return b.Successors[0], nil
	}
	return d.conditional(b, stop)
}

// synchronizedStatement writes one `synchronized`, from the `monitorenter` that
// ends b, and reports where the statement after it begins.
func (d *bodyDecompiler) synchronizedStatement(b *block, kept []Instruction) (int, error) {
	var region *monitorRegion
	for i := range d.monitors {
		if len(b.Successors) > 0 && d.monitors[i].StartPc == b.Successors[0] {
			region = &d.monitors[i]
			break
		}
	}
	if region == nil {
		return 0, bail("unsupported instruction monitorenter")
	}
	// javac evaluates the monitor, copies it into a synthetic local and enters:
	// the copy is what the handler releases, and source wrote only the expression.
	if len(kept) < 3 {
		return 0, bail("a monitor that is not held in a local")
	}
	head := kept[:len(kept)-3]
	copyInstruction, store := kept[len(kept)-3], kept[len(kept)-2]
	if copyInstruction.Mnemonic != "dup" || !strings.HasPrefix(store.Mnemonic, "astore") ||
		slotOf(store) != region.Slot {
		return 0, bail("a monitor that is not held in a local")
	}
	if err := d.runInstructions(head, copyInstruction.Pc, b.Start); err != nil {
		return 0, err
	}
	monitor, err := d.pop()
	if err != nil {
		return 0, err
	}
	if len(d.stack) > 0 {
		return 0, bail("a value on the stack when a synchronized block begins")
	}
	// The body leaves through the jump over the handler; with no jump there,
	// every path out of it returns or throws.
	follow := exitBlock
	if exit, ok := d.instructionAt[region.EndPc]; ok && isGotoMnemonic(exit.Mnemonic) && d.blocks[exit.Arg] != nil {
		follow = exit.Arg
	}
	// The release and the rethrow are the statement's own, not the body's.
	d.visited[region.HandlerPc] = true
	// Inside the body, a merge is a merge of the body's own paths: what leaves
	// the statement leaves it the way a `return` does, and counting it would put
	// the merge of an `if` in here past the end of the `synchronized`.
	within := map[int]bool{}
	queue := []int{region.StartPc}
	for len(queue) > 0 {
		at := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if at == follow || within[at] || d.blocks[at] == nil {
			continue
		}
		within[at] = true
		queue = append(queue, d.blocks[at].Successors...)
	}
	outer := d.followOf
	d.followOf = postDominators(d.blocks, within, map[int]bool{follow: true})
	d.monitorSlots = append(d.monitorSlots, region.Slot)
	statements, err := d.capture(func() error { return d.structure(region.StartPc, follow) })
	d.followOf = outer
	d.monitorSlots = d.monitorSlots[:len(d.monitorSlots)-1]
	if err != nil {
		return 0, err
	}
	if len(d.stack) > 0 {
		return 0, bail("a value left on the stack by a synchronized block")
	}
	d.emitAt(b.Instructions[len(b.Instructions)-1], "synchronized ("+monitor.Text+") {")
	*d.current = append(*d.current, stmt{Nested: &statements})
	// The release on the way out, and the jump over the handler, are the `}`'s:
	// javac puts them on its line.
	closing := stmt{Text: "}"}
	if follow != exitBlock {
		closing.Pc = region.EndPc + 1
	}
	*d.current = append(*d.current, closing)
	return follow, nil
}

// protects reports whether pc is in the protected range.
func (region *finallyRegion) protects(pc int) bool {
	for _, piece := range region.Ranges {
		if pc >= piece[0] && pc < piece[1] {
			return true
		}
	}
	return false
}

// covers reports whether every block is in the protected range, the copies of
// the body on the ways out included.
func (region *finallyRegion) covers(body map[int]bool) bool {
	for start := range body {
		if containsInt(region.Copies, start) {
			continue
		}
		inside := false
		for _, piece := range region.Ranges {
			if start >= piece[0] && start < piece[1] {
				inside = true
			}
		}
		if !inside {
			return false
		}
	}
	return true
}

// endsAFinally reports whether start is where a `try`/`finally` being written
// ends.
func (d *bodyDecompiler) endsAFinally(start int) bool {
	for region := range d.activeFinallys {
		if region.EndPc == start {
			return true
		}
	}
	return false
}

// finallyAt is the `try`/`finally` that begins at at, if one does.
func (d *bodyDecompiler) finallyAt(at int) *finallyRegion {
	// The outermost first: a `finally` inside another begins at the same
	// block, and is written when the outer body reaches it again.
	var candidates []*finallyRegion
	for i := range d.finallys {
		guarded := &d.finallys[i]
		if guarded.StartPc != at || d.visited[at] || d.activeFinallys[guarded] {
			continue
		}
		// A loop that begins here and runs past the protected range is the
		// statement around it - `while (c) { try { .. } finally { .. } }`,
		// whose cleanup runs once per turn, not once.
		if l := d.loops[at]; l != nil && !d.inActive(l) && !guarded.covers(l.Body) {
			continue
		}
		candidates = append(candidates, guarded)
	}
	// The outer one protects the inner one's handler, the inner one not the
	// outer's. Where they end says the same until both end at one place -
	// both go on to the code after the outer cleanup's copy.
	var outermost *finallyRegion
	for _, guarded := range candidates {
		if outermost == nil || guarded.EndPc > outermost.EndPc {
			outermost = guarded
		}
	}
	for _, guarded := range candidates {
		if !slices.ContainsFunc(candidates, func(other *finallyRegion) bool {
			return other != guarded && !guarded.protects(other.HandlerPc)
		}) {
			outermost = guarded
			break
		}
	}
	return outermost
}

// finallyStatement writes one `try`/`finally`. javac writes the body of the
// `finally` twice - once on the way out of the protected range, once in the
// catch-all that rethrows - and only the second one is written back; the copy on
// the way out is dropped, because source wrote it once.
func (d *bodyDecompiler) finallyStatement(region *finallyRegion) (int, error) {
	if len(d.stack) > 0 {
		return 0, bail("a value on the stack when a try with a finally begins")
	}
	// What is left of a copy block is the jump over the handler, or the `return`
	// javac protected the value of - and a jump to nowhere is not a statement.
	for _, start := range region.Copies {
		copied := d.blocks[start]
		jump := copied.Instructions[len(copied.Instructions)-1]
		if copied.Kind != blockEnd && d.blocks[jump.Arg] == nil {
			return 0, bail("a finally that leaves the method")
		}
		// The copies on the way out are not statements: what is left of each
		// block is the `return` or the jump it was written in front of.
		d.skip[start] = len(region.Body)
	}
	// A handler whose body branches is written from its blocks, and those are
	// marked as they are walked; one that does not is written from its
	// instructions, and its blocks are no statements of the method.
	if region.RethrowPc == 0 {
		for at := d.blocks[region.HandlerPc]; at != nil; at = d.blocks[at.Successors[0]] {
			d.visited[at.Start] = true
			if at.Kind != blockFall || len(at.Successors) != 1 {
				break
			}
		}
	}
	// Of the ways out that go on to different places, the ones that land on a
	// loop's own edge are its `break`s and `continue`s; what is left, if
	// anything, is where the statement ends - and where the body stops, or
	// the way through that copy runs on into the code after the statement as
	// if it were the body's.
	stop, follow := region.EndPc, region.EndPc
	if region.EndPc == region.HandlerPc {
		follow = exitBlock
		// Only a jump to where a loop goes on or ends is one of its own: a
		// latch that holds the rest of the body - `print(s); i++;` before the
		// jump back - is the code after this statement.
		leaves := func(at int) bool {
			for _, entered := range d.active {
				if entered.ContinueTarget == at || entered.Loop.Follow == at {
					return true
				}
			}
			return false
		}
		for _, copyStart := range region.Targets {
			copied := d.blocks[copyStart]
			jump := copied.Instructions[len(copied.Instructions)-1].Arg
			if leaves(copyStart) || leaves(jump) {
				continue
			}
			if follow != exitBlock {
				return 0, bail("a finally with more than one way out")
			}
			follow = copyStart
		}
		if follow != exitBlock {
			stop = follow
		}
	}
	d.activeFinallys[region] = true
	if stop != region.EndPc {
		d.finallyStops = append(d.finallyStops, stop)
	}
	// opening: the body begins where the statement does, and where that is also
	// a loop's header the first block is the body, not a `continue` into it.
	body, err := d.capture(func() error { return d.structureFrom(region.StartPc, stop, true) })
	if stop != region.EndPc {
		d.finallyStops = d.finallyStops[:len(d.finallyStops)-1]
	}
	delete(d.activeFinallys, region)
	if err != nil {
		return 0, err
	}
	if len(d.stack) > 0 {
		return 0, bail("a value left on the stack by the body of a try with a finally")
	}
	cleanup, err := d.capture(func() error {
		if region.RethrowPc == 0 {
			return d.runInstructions(region.Body, region.BodyEnd, region.HandlerPc)
		}
		// The store of the exception is javac's, and the rethrow it ends at is
		// where the statement the cleanup belongs to goes on.
		d.skip[region.HandlerPc] = 1
		if err := d.structureFrom(region.HandlerPc, region.RethrowPc, true); err != nil {
			return err
		}
		d.visited[region.RethrowPc] = true
		return nil
	})
	if err != nil {
		return 0, err
	}
	if len(d.stack) > 0 {
		return 0, bail("a value left on the stack by a finally")
	}
	d.emit("try {")
	*d.current = append(*d.current, stmt{Nested: &body})
	d.emit("} finally {")
	*d.current = append(*d.current, stmt{Nested: &cleanup})
	d.emit("}")
	return follow, nil
}

// regionAt is the `try` statement that begins at at, if one does. The outermost
// comes first: an inner `try` sharing the start is written when the body reaches
// it again. A loop whose header is the same block is the outer statement, unless
// the protected range covers the whole loop.
func (d *bodyDecompiler) regionAt(at int) *tryRegion {
	if d.visited[at] {
		return nil
	}
	var region *tryRegion
	for _, candidate := range d.regions {
		if candidate.StartPc != at || d.activeTries[candidate] {
			continue
		}
		if region == nil || candidate.EndPc > region.EndPc {
			region = candidate
		}
	}
	if region == nil {
		return nil
	}
	if l := d.loops[at]; l != nil && !d.inActive(l) {
		for start := range l.Body {
			if start < region.StartPc || start >= region.EndPc {
				return nil
			}
		}
	}
	return region
}

// tryStatement writes one `try` with its clauses. It returns where the statement
// after it begins.
func (d *bodyDecompiler) tryStatement(region *tryRegion) (int, error) {
	if len(d.stack) > 0 {
		return 0, bail("a value on the stack when a try begins")
	}
	bodyStop, err := d.tryFollow(region)
	if err != nil {
		return 0, err
	}
	// Inside the body of a finally that ends at one of its copies, a try
	// whose own ways on run through that copy ends there too: past it is the
	// code after the finally, not this statement's.
	if n := len(d.finallyStops); n > 0 {
		if stop := d.finallyStops[n-1]; stop != bodyStop && d.reachableForward(region.StartPc)[stop] &&
			(bodyStop == exitBlock || d.reachableForward(stop)[bodyStop]) {
			bodyStop = stop
		}
	}
	// Where the body leaves off is not always where the statement ends: when the
	// exit is also a branch target, javac's jump over the handlers stands in a
	// block of its own. That block is the end of the `try`, not a statement.
	follow := bodyStop
	for follow != exitBlock {
		b := d.blocks[follow]
		if b.Kind != blockGoto || len(b.Instructions) != 1 || d.visited[follow] {
			break
		}
		d.visited[follow] = true
		follow = b.Successors[0]
	}
	d.activeTries[region] = true
	defer delete(d.activeTries, region)
	before := maps.Clone(d.visited)
	body, err := d.capture(func() error { return d.structure(region.StartPc, bodyStop) })
	if err != nil {
		return 0, err
	}
	// Code the body wrote from outside the protected range runs under the
	// catch now; that is only the same program when it cannot throw.
	for start := range d.visited {
		if !before[start] && !region.covers(start) && !d.blockCannotThrow(start) {
			return 0, bail("a try whose body runs into code its handlers do not cover")
		}
	}
	// javac keeps the `return` of a value computed inside the `try` outside the
	// protected range: the body leaves the value on the stack and the block
	// after the statement returns it. Source wrote that `return` in the body,
	// and it goes back there - when nothing else reaches the return.
	returned := false
	if len(d.stack) == 1 && d.returnsOnly(follow, region) {
		value, err := d.pop()
		if err != nil {
			return 0, err
		}
		text, err := d.coerceInto(value, d.returnType)
		if err != nil {
			return 0, err
		}
		body = append(body, stmt{Text: "return " + text + ";"})
		d.visited[follow] = true
		returned = true
	}
	if len(d.stack) > 0 {
		return 0, bail("a value left on the stack by the body of a try")
	}
	type written struct {
		head       string
		statements []stmt
	}
	var clauses []written
	for _, c := range region.Clauses {
		// The parameter has to be named before the handler runs: its store is
		// what the name comes from, and that store is not a statement.
		name, restore, err := d.catchName(c)
		if err != nil {
			return 0, err
		}
		statements, err := d.capture(func() error { return d.structure(c.HandlerPc, follow) })
		if err != nil {
			return 0, err
		}
		// The parameter's scope is its clause; the slot goes back to whatever
		// variable it held before, which javac reuses it for afterwards.
		restore()
		if len(d.stack) > 0 {
			return 0, bail("a value left on the stack by a catch")
		}
		clauses = append(clauses, written{
			head:       "} catch (" + strings.Join(c.Types, " | ") + " " + name + ") {",
			statements: statements,
		})
	}
	d.emit("try {")
	*d.current = append(*d.current, stmt{Nested: &body})
	for i := range clauses {
		d.emit(clauses[i].head)
		*d.current = append(*d.current, stmt{Nested: &clauses[i].statements})
	}
	d.emit("}")
	if returned {
		return exitBlock, nil
	}
	return follow, nil
}

// endsTheMethod reports whether the block at start returns or throws and goes
// nowhere else, outside every `try` and `finally`: no handler takes over from
// it, and no copy of a `finally` is in it. Inside `synchronized` it may be: a
// return releases the monitor first, and a throw is taken by the monitor's
// handler, which only releases it and throws again; the statement writes both
// (#96).
func (d *bodyDecompiler) endsTheMethod(start int) bool {
	b := d.blocks[start]
	if b == nil || len(b.Successors) > 0 || len(b.Instructions) == 0 ||
		!isBlockEndMnemonic(b.Instructions[len(b.Instructions)-1].Mnemonic) {
		return false
	}
	for _, region := range d.regions {
		if region.covers(start) {
			return false
		}
	}
	for i := range d.finallys {
		if d.finallys[i].protects(start) || containsInt(d.finallys[i].Copies, start) {
			return false
		}
	}
	return true
}

// returnsOnly reports whether start is the `return` javac wrote outside the
// protected range for a value computed inside it: the block returns and
// nothing else, and only the range reaches it.
func (d *bodyDecompiler) returnsOnly(start int, region *tryRegion) bool {
	b := d.blocks[start]
	if b == nil || len(b.Instructions) != 1 || !strings.HasSuffix(b.Instructions[0].Mnemonic, "return") ||
		b.Instructions[0].Mnemonic == "return" {
		return false
	}
	for from, other := range d.blocks {
		if from >= region.StartPc && from < region.EndPc {
			continue
		}
		if containsInt(other.Successors, start) {
			return false
		}
	}
	return true
}

// tryFollow is where a `try` statement ends. What leaves the protected range
// normally is the statement's own follow; a `break`, a `continue` or a `return`
// leaves the statement the way it leaves an `if`, and says nothing about where
// it ends. When nothing leaves the body at all, the code after the statement is
// whatever the handlers fall into.
func (d *bodyDecompiler) tryFollow(region *tryRegion) (int, error) {
	// What javac left out of the range between two parts of it is body in
	// source when it only jumps or returns; what can throw there - the close
	// of a try-with-resources before a `return` - runs after the statement.
	inside := map[int]bool{}
	for start := range d.blocks {
		if start >= region.StartPc && start < region.EndPc && (region.covers(start) || d.blockCannotThrow(start)) {
			inside[start] = true
		}
	}
	jumps := map[int]bool{}
	for _, entered := range d.active {
		jumps[entered.Loop.Follow] = true
		// A `do`'s continue target is its latch, and javac puts the tail of the
		// body in there: falling into it is the body running on, not a `continue`.
		latch := d.blocks[entered.ContinueTarget]
		if entered.ContinueTarget == entered.Loop.Header || (latch != nil && isPureBlock(latch)) {
			jumps[entered.ContinueTarget] = true
		}
	}
	exits := map[int]bool{}
	for start := range inside {
		for _, successor := range d.blocks[start].Successors {
			if !inside[successor] && !jumps[successor] {
				// A copy of a `finally` around this statement is dropped; the
				// way out goes where the copy jumps - unless the copy is where
				// that `finally` statement itself ends.
				if copied := d.blocks[successor]; d.skip[successor] > 0 && copied != nil && copied.Kind != blockEnd &&
					!d.endsAFinally(successor) {
					successor = copied.Instructions[len(copied.Instructions)-1].Arg
				}
				exits[successor] = true
			}
		}
	}
	// A `return` or a `throw` javac kept out of the protected range shows up as
	// an edge leaving it, but it is body, not the end of the statement: it only
	// counts when nothing else leaves.
	var leaving []int
	for exit := range exits {
		if b := d.blocks[exit]; b == nil || b.Kind != blockEnd {
			leaving = append(leaving, exit)
		}
	}
	if len(leaving) == 1 {
		return leaving[0], nil
	}
	if len(leaving) > 1 {
		return 0, bail("a try whose body goes on in different places")
	}
	if len(exits) > 1 {
		return 0, bail("a try with several returns or throws outside its range")
	}
	follows := map[int]bool{}
	for _, c := range region.Clauses {
		follow, ok := d.methodFollowOf[c.HandlerPc]
		if !ok {
			follow = exitBlock
		}
		// The post-dominator of a handler that branches is a merge *inside* it,
		// and so is anything only the handler reaches: taking either would end
		// the statement in the middle of its own `catch`.
		if follow != exitBlock && !jumps[follow] && !d.dominators[follow][c.HandlerPc] {
			follows[follow] = true
		}
	}
	// A body that only returns or throws ends nowhere, and the code after
	// the statement is where the handlers go on - `if (s != null) { try {
	// return f(s); } catch (E e) { } } return null;` - not the `return` javac
	// kept out of the range, which is body. Only a way out that cannot throw
	// moves into the body that way: `return f(i);` or a `throw` after the
	// statement would be caught there.
	if len(follows) == 1 {
		for exit := range exits {
			if !d.blockCannotThrow(exit) {
				return exit, nil
			}
		}
		for follow := range follows {
			return follow, nil
		}
	}
	for exit := range exits {
		return exit, nil
	}
	if len(follows) > 1 {
		return 0, bail("a try whose handlers go on in different places")
	}
	return exitBlock, nil
}

// blockCannotThrow reports whether nothing in a block can throw, past the
// copy of a `finally` it starts with. Inside a `try` or after it, it runs the
// same.
func (d *bodyDecompiler) blockCannotThrow(start int) bool {
	b := d.blocks[start]
	return b != nil && instructionsCannotThrow(b.Instructions[d.skip[start]:])
}

// instructionsCannotThrow reports whether the instructions only load, push
// constants, jump and return - or release the monitor of a `synchronized`,
// which is not written: javac releases it again where the block is left.
func instructionsCannotThrow(instructions []Instruction) bool {
	for _, in := range instructions {
		m := in.Mnemonic
		switch {
		case strings.HasPrefix(m, "iload"), strings.HasPrefix(m, "lload"), strings.HasPrefix(m, "fload"),
			strings.HasPrefix(m, "dload"), strings.HasPrefix(m, "aload"),
			m == "aconst_null", strings.HasPrefix(m, "iconst_"), strings.HasPrefix(m, "lconst_"),
			strings.HasPrefix(m, "fconst_"), strings.HasPrefix(m, "dconst_"), m == "bipush", m == "sipush",
			m == "goto", m == "goto_w", m == "nop", strings.HasSuffix(m, "return"), m == "monitorexit":
		default:
			return false
		}
	}
	return true
}

// catchName is the catch parameter of one clause. A handler is entered with the
// exception on the stack, so it starts by storing it - or dropping it, when
// source never named it.
func (d *bodyDecompiler) catchName(c *clause) (string, func(), error) {
	b := d.blocks[c.HandlerPc]
	if len(b.Instructions) == 0 {
		return "", nil, bail("an exception handler that keeps the exception")
	}
	first := b.Instructions[0]
	if first.Mnemonic != "pop" && !strings.HasPrefix(first.Mnemonic, "astore") {
		return "", nil, bail("an exception handler that keeps the exception")
	}
	d.skip[c.HandlerPc] = 1
	if first.Mnemonic == "pop" {
		return d.freshName("e"), func() {}, nil
	}
	slot := slotOf(first)
	// The debug table scopes the parameter from *after* its store, which is
	// where the handler's own code begins - and when the store is all there is,
	// that is where the block ends.
	scopePc := endOf(b)
	if len(b.Instructions) > 1 {
		scopePc = b.Instructions[1].Pc
	}
	var scoped *localEntry
	for i := range d.localTable {
		entry := &d.localTable[i]
		if entry.Slot == slot && scopePc >= entry.StartPc && scopePc < entry.EndPc {
			scoped = entry
			break
		}
	}
	// ponytail: a multi-catch with no debug table is declared as its first type -
	// the common supertype source used is not written to the class file.
	declared, name := c.Types[0], "e"
	if scoped != nil {
		if scoped.Type != "" {
			declared = scoped.Type
		}
		if scoped.Name != "" {
			name = scoped.Name
		}
	}
	entry := &local{
		Name:          d.freshName(name),
		Type:          sourceTypeText(declared, d.scope()),
		Declared:      true,
		Origin:        scoped,
		Authoritative: true, // the clause says what the parameter's type is
		StoreBlocks:   map[int]bool{c.HandlerPc: true},
	}
	shadowed, wasSet := d.locals[slot]
	d.byName[entry.Name] = entry
	d.locals[slot] = entry
	restore := func() {
		if wasSet {
			d.locals[slot] = shadowed
		} else {
			delete(d.locals, slot)
		}
	}
	return entry.Name, restore, nil
}

// loopJump reports `break;` or `continue;` when at is where the innermost
// loop's next iteration, or the code after it, begins - and `break label;` or
// `continue label;` for an enclosing loop, which the label then names.
func (d *bodyDecompiler) loopJump(at int) (string, bool, error) {
	// Only the innermost breakable statement can be left without a label, and a
	// loop opened inside a `switch` is the innermost one.
	switchIsInner := len(d.switches) > 0 && d.switches[len(d.switches)-1].LoopDepth == len(d.active)
	// The end of the `switch` comes first, even when it is also the loop's
	// continue target: a `do`'s continue target is its latch, and javac puts the
	// tail of the body in there - `continue;` would skip it.
	if switchIsInner && at == d.switches[len(d.switches)-1].Follow {
		return "break;", true, nil
	}
	// A `switch` catches `break` but not `continue`, so the innermost loop still
	// owns its own continue target even from inside one.
	if len(d.active) > 0 && at == d.active[len(d.active)-1].ContinueTarget {
		// Unless the jump lands in the tail of a `do`'s body, which a `continue;`
		// would skip: nothing in this phase can write that jump.
		if !d.active[len(d.active)-1].Continues {
			return "", false, bail("a jump into the tail of a do-while")
		}
		return "continue;", true, nil
	}
	if !switchIsInner && len(d.active) > 0 && at == d.active[len(d.active)-1].Loop.Follow {
		return "break;", true, nil
	}
	outerLoops := d.active
	if !switchIsInner && len(d.active) > 0 {
		outerLoops = d.active[:len(d.active)-1]
	}
	// Innermost first: the nearest loop the jump fits is the one source named.
	for i := len(outerLoops) - 1; i >= 0; i-- {
		outer := &outerLoops[i]
		if at != outer.ContinueTarget && at != outer.Loop.Follow {
			continue
		}
		if at == outer.ContinueTarget && !outer.Continues {
			return "", false, bail("a jump into the tail of an outer do-while")
		}
		if outer.Label == "" {
			d.labels++
			outer.Label = d.freshName("label" + strconv.Itoa(d.labels))
		}
		if at == outer.ContinueTarget {
			return "continue " + outer.Label + ";", true, nil
		}
		return "break " + outer.Label + ";", true, nil
	}
	outerSwitches := d.switches
	if switchIsInner {
		outerSwitches = d.switches[:len(d.switches)-1]
	}
	for _, outer := range outerSwitches {
		if at == outer.Follow {
			return "", false, bail("a labeled break or continue")
		}
	}
	return "", false, nil
}

func (d *bodyDecompiler) inActive(l *loop) bool {
	for _, entered := range d.active {
		if entered.Loop == l {
			return true
		}
	}
	return false
}

// isLoopEdge reports whether start is a loop's own edge, which no expression may
// fold away.
func (d *bodyDecompiler) isLoopEdge(start int) bool {
	if d.loops[start] != nil {
		return true
	}
	for _, entered := range d.active {
		if entered.ContinueTarget == start || entered.Loop.Follow == start {
			return true
		}
	}
	return false
}

// trimTail drops a trailing `continue;` a loop's own fallthrough already says.
func trimTail(statements []stmt, text string) []stmt {
	if len(statements) > 0 {
		last := statements[len(statements)-1]
		if last.Nested == nil && last.Text == text {
			return statements[:len(statements)-1]
		}
	}
	return statements
}

// loop writes one loop, from its header, and reports where the statement after
// it begins.
func (d *bodyDecompiler) loop(l *loop) (int, error) {
	if len(d.stack) > 0 {
		return 0, bail("a value on the stack when a loop begins")
	}
	header := d.blocks[l.Header]
	var latch *block
	if len(l.Latches) == 1 {
		latch = d.blocks[l.Latches[0]]
	}
	isWhile := l.Follow != exitBlock && header.Kind == blockConditional &&
		isConditionBlock(header) && headerExits(d.blocks, l)
	isDoWhile := !isWhile && l.Follow != exitBlock && latch != nil &&
		latch.Kind == blockConditional &&
		containsInt(latch.Successors, l.Header) && containsInt(latch.Successors, l.Follow)
	// Inside the body, the merge of an `if` is a merge of the body's own paths:
	// the edges a `continue` and a `break` take are exits, not joins. A `do`'s
	// latch only counts when it is the test alone - javac puts the tail of the
	// body in the same block when nothing jumps to the test, and that tail is a
	// join like any other. A call in there is body, not test, so this is the
	// strict predicate: cutting a join would drop the statements after it.
	cut := map[int]bool{l.Header: true}
	if isDoWhile && isPureBlock(latch) {
		cut[latch.Start] = true
	}
	outer := d.followOf
	d.followOf = postDominators(d.blocks, l.Body, cut)
	defer func() { d.followOf = outer }()
	if isWhile {
		return d.whileLoop(l, header)
	}
	if isDoWhile {
		return d.doWhileLoop(l, latch)
	}
	return d.foreverLoop(l)
}

// livesPast reports whether the debug table keeps a variable alive at pc, the
// merge of a switch: a row of its slot and name covers it. An arm's own
// variable is in scope inside its arm alone; one that lives on past the
// switch is too at the merge - by a row the last arm's store opened and that
// runs through it, or one that opens there.
func (d *bodyDecompiler) livesPast(one *local, pc int) bool {
	if one.Origin == nil {
		return true
	}
	for _, row := range d.localTable {
		if row.Slot == one.Origin.Slot && row.Name == one.Origin.Name && row.StartPc <= pc && pc < row.EndPc {
			return true
		}
	}
	return false
}

// rawBlocks is what buildBlocks made the blocks from.
type rawBlocks struct {
	instructions []Instruction
	exceptions   []ExceptionEntry
	splits       []int
}

// flowGraph is the method's control flow as the instructions have it: the
// blocks with every way an exception leaves them - into the handlers of a
// try, a synchronized and a finally around them, which is how a value
// stored in a try reaches the catch, the finally or the code after - and a
// finally's copies on the ways off its range split where they branch. The
// blocks the statements are written from keep each copy whole, where a
// store past a jump in it may or may not run.
func (d *bodyDecompiler) flowGraph() map[int]*block {
	if d.flow == nil {
		blocks := d.blocks
		if len(d.raw.instructions) > 0 {
			if exact, err := buildBlocks(d.raw.instructions, d.raw.exceptions, d.raw.splits, nil); err == nil {
				blocks = exact
			}
		}
		d.flowPlain = blocks
		guarded := append([]monitorRegion{}, d.monitors...)
		// A finally guards the pieces of its range javac split around the
		// copies - a catch's handler among them - not just where it ends.
		for _, one := range d.finallys {
			for _, piece := range one.Ranges {
				guarded = append(guarded, monitorRegion{StartPc: piece[0], EndPc: piece[1], HandlerPc: one.HandlerPc})
			}
		}
		d.flow = withExceptionEdges(blocks, d.regions, guarded)
	}
	return d.flow
}

// reachableForward is the blocks some path from start reaches without going
// round a loop: a loop's header is reached, but not walked on from - beyond
// it is the next turn, not what follows start.
func (d *bodyDecompiler) reachableForward(start int) map[int]bool {
	seen := map[int]bool{}
	queue := []int{start}
	for len(queue) > 0 {
		at := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if seen[at] || d.blocks[at] == nil {
			continue
		}
		seen[at] = true
		if at == start || d.loops[at] == nil {
			queue = append(queue, d.blocks[at].Successors...)
		}
	}
	return seen
}

// flowBlockAt is the start of the block of flowGraph that holds pc.
func (d *bodyDecompiler) flowBlockAt(pc int) int {
	found := -1
	for start := range d.flowGraph() {
		if start <= pc && start > found {
			found = start
		}
	}
	return found
}

// assignsPattern reports whether a store at pc - the pc after it - into a
// pattern's slot assigns the pattern's variable, without a debug table to say
// where its scope ends, and whether that can be told at all.
//
// It is the pattern's variable when the store shares a read with the binding:
// what reads the slot afterwards reads either - through a catch or a finally
// too. A finally's cleanup is written from the copy in the handler, which
// rethrows and reads nothing after the store; the copies javac laid out on
// the ways off the range go on to the reads, and are what answer.
//
// It is another variable when the test that binds the pattern does not lead
// to the store: the scope is over, and javac reused the slot. Under the test
// and with no read in common, both are possible - a variable after a block
// the test sat in, or the pattern's own assigned a value that replaces the
// old one everywhere it is read. Written as a variable of its own, both run
// the same - as long as it is of the same type, and no store after it is the
// pattern's own: that one would be taken for this one's, and the read it
// feeds would see this one's value. Otherwise nothing says.
func (d *bodyDecompiler) assignsPattern(pattern *local, slot, pc int, valueType string) (same, known bool) {
	if d.sharesRead(pattern, slot, pc-1) {
		return true, true
	}
	copies, _ := d.finallyCopies(slot, pc)
	for _, store := range copies {
		if d.sharesReadAt(pattern, slot, store.Pc) {
			return true, true
		}
	}
	if d.flowDominators == nil {
		d.flowDominators = dominators(d.flowGraph(), d.entryPc)
	}
	if !d.flowDominators[d.currentBlock][pattern.Binding] {
		return false, true
	}
	return false, valueType == pattern.Type && !d.joinedLater(pattern, slot, pc-1)
}

// joinedLater reports whether a store into slot reachable after the one at
// pc - in the code written, or in a finally's copies of it - shares a read
// with the pattern's variable. That store is the pattern's own then, and
// writing this one as a variable of its own would leave the slot with two
// candidates for it: the one chosen is the variable in the slot at that
// point, which is this one's, and the read that store feeds would see this
// one's value instead.
func (d *bodyDecompiler) joinedLater(pattern *local, slot, pc int) bool {
	flow := d.flowGraph()
	theirs := d.readsOfStores(pattern, slot, -1)
	if len(theirs) == 0 {
		return false
	}
	binding := flow[d.flowBlockAt(pattern.Binding)]
	joins := func(one Instruction) bool {
		if !isOneOf(opBase(one.Mnemonic), "ilfda", "store") || slotOf(one) != slot {
			return false
		}
		if binding != nil && slices.ContainsFunc(binding.Instructions, func(own Instruction) bool { return own.Pc == one.Pc }) {
			return false
		}
		for read := range d.readsAfter(one.Pc, slot) {
			if theirs[read] {
				return true
			}
		}
		return false
	}
	starts := []int{pc}
	copies, _ := d.finallyCopies(slot, pc+1)
	for _, store := range copies {
		starts = append(starts, store.Pc)
	}
	seen := map[int]bool{}
	var queue []int
	for _, start := range starts {
		block := flow[d.flowBlockAt(start)]
		if block == nil {
			continue
		}
		for _, one := range block.Instructions {
			if one.Pc > start && joins(one) {
				return true
			}
		}
		queue = append(queue, block.Successors...)
	}
	for len(queue) > 0 {
		at := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if seen[at] || flow[at] == nil {
			continue
		}
		seen[at] = true
		if slices.ContainsFunc(flow[at].Instructions, joins) {
			return true
		}
		queue = append(queue, flow[at].Successors...)
	}
	return false
}

// storedIn records the block a store to the variable sits in - and, for a
// finally's cleanup, the blocks of the copies on the ways off its range,
// which are not written but do store: a read after the statement is
// reached through them.
func (d *bodyDecompiler) storedIn(target *local, slot, pc int) {
	target.StoreBlocks[d.currentBlock] = true
	copies, branches := d.finallyCopies(slot, pc)
	for _, store := range copies {
		// A copy of a cleanup that branches is one block, where a store past
		// a jump may be skipped: it is where reads may come from, not a block
		// every path through stores.
		if branches {
			target.CopyStores = append(target.CopyStores, store.Pc)
		} else {
			target.StoreBlocks[d.blockAt(store.Pc)] = true
		}
	}
}

// finallyCopies is, for a store into slot that a finally's cleanup makes - in
// the handler's copy, which is what is written, ending before pc - the same
// store in each copy javac laid out on a way off the protected range, and
// whether the cleanup branches. The handler opens with the store of the
// exception, which no copy has; after it, instruction for instruction, the
// copies match - their jumps moved, for a cleanup that branches.
func (d *bodyDecompiler) finallyCopies(slot, pc int) ([]Instruction, bool) {
	for _, region := range d.finallys {
		if d.currentBlock < region.HandlerPc || d.currentBlock >= region.BodyEnd {
			continue
		}
		handler := d.instructionsFrom(region.HandlerPc)
		at := -1
		for i, one := range handler {
			if one.Pc >= pc {
				break
			}
			if isOneOf(opBase(one.Mnemonic), "ilfda", "store") && slotOf(one) == slot {
				at = i
			}
		}
		if at < 1 {
			return nil, false
		}
		var stores []Instruction
		for _, copyStart := range region.Copies {
			copied := d.instructionsFrom(copyStart)
			if at-1 < len(copied) && copied[at-1].Mnemonic == handler[at].Mnemonic && slotOf(copied[at-1]) == slot {
				stores = append(stores, copied[at-1])
			}
		}
		return stores, region.RethrowPc != 0
	}
	return nil, false
}

// instructionsFrom is the method's instructions from pc on, in order.
func (d *bodyDecompiler) instructionsFrom(pc int) []Instruction {
	if d.ordered == nil {
		for _, b := range d.blocks {
			d.ordered = append(d.ordered, b.Instructions...)
		}
		slices.SortFunc(d.ordered, func(a, b Instruction) int { return a.Pc - b.Pc })
	}
	at, _ := slices.BinarySearchFunc(d.ordered, pc, func(one Instruction, pc int) int { return one.Pc - pc })
	return d.ordered[at:]
}

// blockAt is the start of the block that holds pc.
func (d *bodyDecompiler) blockAt(pc int) int {
	found := -1
	for start := range d.blocks {
		if start <= pc && start > found {
			found = start
		}
	}
	return found
}

// reachesArm reports whether one arm of a branch runs into the other, which
// makes the second one the code after the `if` rather than its `else`. A `break`
// or a `continue` ends the walk: it leaves the statement, like a `return`. So
// does a throw, but into a `try` the arm opens - one that begins between the
// two: its `catch` is part of the arm, and where that falls into the other
// arm is a way in like any other.
func (d *bodyDecompiler) reachesArm(from, to int) bool {
	stop := map[int]bool{}
	if len(d.active) > 0 {
		inner := d.active[len(d.active)-1]
		stop[inner.ContinueTarget] = true
		stop[inner.Loop.Follow] = true
	}
	for _, entered := range d.switches {
		stop[entered.Follow] = true
	}
	seen := map[int]bool{}
	queue := []int{from}
	for len(queue) > 0 {
		at := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if at == to {
			return true
		}
		if seen[at] || stop[at] || d.blocks[at] == nil {
			continue
		}
		seen[at] = true
		queue = append(queue, d.blocks[at].Successors...)
		for _, region := range d.regions {
			if region.StartPc >= from && region.StartPc < to && at >= region.StartPc && at < region.EndPc {
				for _, c := range region.Clauses {
					queue = append(queue, c.HandlerPc)
				}
			}
		}
	}
	return false
}

// onLoopEdge reports whether start is where a `continue` or a `break` of a
// loop around the current statement goes.
func (d *bodyDecompiler) onLoopEdge(start int) bool {
	for _, entered := range d.active {
		if entered.ContinueTarget == start || entered.Loop.Follow == start ||
			containsInt(entered.Loop.Latches, start) {
			return true
		}
	}
	return false
}

// armsMeet reports the first block both arms of a branch reach, or exitBlock
// when there is none or it is not the same first block on every path. The walk
// stops at stop and on the edges of every loop and switch around the branch: a
// way out of the statement around it is no merge of its arms.
func (d *bodyDecompiler) armsMeet(whenTrue, whenFalse, stop int) int {
	stops := map[int]bool{stop: true}
	for _, entered := range d.active {
		stops[entered.ContinueTarget] = true
		stops[entered.Loop.Follow] = true
	}
	for _, entered := range d.switches {
		stops[entered.Follow] = true
	}
	walk := func(from int, halt map[int]bool) map[int]bool {
		seen := map[int]bool{}
		queue := []int{from}
		for len(queue) > 0 {
			at := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			if seen[at] || stops[at] || d.blocks[at] == nil {
				continue
			}
			seen[at] = true
			if halt[at] {
				continue
			}
			queue = append(queue, d.blocks[at].Successors...)
		}
		return seen
	}
	common := walk(whenTrue, nil)
	for start := range walk(whenFalse, nil) {
		if !common[start] {
			continue
		}
		common[start] = false
	}
	for start, only := range common {
		if only {
			delete(common, start)
		} else {
			common[start] = true
		}
	}
	if len(common) == 0 {
		return exitBlock
	}
	first := exitBlock
	for _, arm := range []int{whenTrue, whenFalse} {
		for start := range walk(arm, common) {
			if !common[start] {
				continue
			}
			if first != exitBlock && first != start {
				return exitBlock
			}
			first = start
		}
	}
	return first
}

func containsInt(values []int, wanted int) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

// whileLoop writes `while (c) { ... }`: the header is the test, and the loop
// runs while it holds.
func (d *bodyDecompiler) whileLoop(l *loop, header *block) (int, error) {
	update := d.forUpdate(l)
	continueTarget := l.Header
	if update != nil {
		continueTarget = update.Start
	}
	d.active = append(d.active, activeLoop{Loop: l, ContinueTarget: continueTarget, Continues: true})
	defer func() { d.active = d.active[:len(d.active)-1] }()
	d.visited[l.Header] = true
	last := header.Instructions[len(header.Instructions)-1]
	statementsBefore := len(*d.current)
	if err := d.runInstructions(header.Instructions[:len(header.Instructions)-1], last.Pc, header.Start); err != nil {
		return 0, err
	}
	// The test runs once per iteration, and what it computes goes into the
	// `while (...)` line - a statement in there would run once, ahead of the
	// loop, which is not what the bytecode says.
	if len(*d.current) != statementsBefore {
		return 0, bail("a loop test that is a statement")
	}
	var taken []int
	jump, err := d.jumpConditionOf(header, &taken, nil)
	if err != nil {
		return 0, err
	}
	for _, start := range taken {
		d.visited[start] = true
	}
	if jump.Target != l.Follow && jump.Fallthrough != l.Follow {
		return 0, bail("a while whose test does not lead out of the loop")
	}
	// The branch that leaves the loop is the negation of what source wrote.
	condition, body := jump.Condition, jump.Target
	if jump.Target == l.Follow {
		condition, body = negate(jump.Condition), jump.Fallthrough
	}
	statements, err := d.capture(func() error { return d.structure(body, continueTarget) })
	if err != nil {
		return 0, err
	}
	statements = trimTail(statements, "continue;")
	// `for (; c; update)` is the same bytecode as the `while` whose last
	// statement is the update - but it is where a `continue` goes, so it is the
	// only form that can write one.
	clause := ""
	if update != nil {
		clause, err = d.updateClause(update)
		if err != nil {
			return 0, err
		}
	}
	label := labelPrefix(d.active[len(d.active)-1].Label)
	d.pc = last.Pc + 1
	if clause == "" {
		// A `continue` target with nothing in it: the jump back to the test, on
		// its own. There is no update to write, so this stays a `while`.
		d.emitCondition(condition, taken, func(text string) string { return label + whileWrap(text) })
	} else {
		d.emitCondition(condition, taken, func(text string) string {
			return label + "for (; " + text + "; " + clause + ") {"
		})
	}
	*d.current = append(*d.current, stmt{Nested: &statements})
	d.emit("}")
	return l.Follow, nil
}

// labelPrefix is `label: ` for a loop a jump named, and nothing otherwise.
func labelPrefix(label string) string {
	if label == "" {
		return ""
	}
	return label + ": "
}

// forUpdate is the update of a `for`, which javac lays out at the bottom of the
// body with the test at the top. It is only worth naming when something *jumps*
// to it - a body that simply runs into it is a `while` whose last statement is
// the update, which is what this wrote before there was a `for` form.
func (d *bodyDecompiler) forUpdate(l *loop) *block {
	if len(l.Latches) != 1 {
		return nil
	}
	latch := d.blocks[l.Latches[0]]
	// The update runs before the test, so it ends in the jump back to it, and it
	// has to hold something besides that jump.
	if latch == nil || latch.Start == l.Header || latch.Kind != blockGoto {
		return nil
	}
	if d.visited[latch.Start] {
		return nil
	}
	// Only an increment can be written as the update clause, and this has to be
	// decided before the body is - `continue;` goes here only if it does. Any
	// other tail stays a statement of the body, where the `while` form has always
	// put it: a local stored in here could still be *retyped*, and a clause
	// frozen into the `for` line would not carry the rewrite.
	for _, instruction := range latch.Instructions[:len(latch.Instructions)-1] {
		if strings.TrimSuffix(instruction.Mnemonic, "_w") != "iinc" {
			return nil
		}
	}
	predecessors := 0
	for _, b := range d.blocks {
		for _, successor := range b.Successors {
			if successor == latch.Start {
				predecessors++
				break
			}
		}
	}
	if predecessors > 1 {
		return latch
	}
	return nil
}

// updateClause is the `for`'s update clause: the update block's statements, which
// are increments, so every one of them is an expression statement. It reports ""
// for a block that holds only the jump back to the test.
func (d *bodyDecompiler) updateClause(update *block) (string, error) {
	d.visited[update.Start] = true
	statements, err := d.capture(func() error {
		return d.runInstructions(update.Instructions[:len(update.Instructions)-1], endOf(update), update.Start)
	})
	if err != nil {
		return "", err
	}
	var written []string
	for _, text := range flattenStatements(statements) {
		written = append(written, strings.TrimSuffix(text, ";"))
	}
	return strings.Join(written, ", "), nil
}

// doWhileLoop writes `do { ... } while (c);`: the test is the latch, and the
// body runs first.
func (d *bodyDecompiler) doWhileLoop(l *loop, latch *block) (int, error) {
	d.active = append(d.active, activeLoop{Loop: l, ContinueTarget: latch.Start, Continues: isPureBlock(latch)})
	defer func() { d.active = d.active[:len(d.active)-1] }()
	var condition expr
	var taken []int
	last := latch.Instructions[len(latch.Instructions)-1]
	statements, err := d.capture(func() error {
		if err := d.structure(l.Header, latch.Start); err != nil {
			return err
		}
		if d.visited[latch.Start] {
			return bail("a do-while whose test was already written with its body")
		}
		d.visited[latch.Start] = true
		// The latch holds the last of the body and then the test, which is what
		// the instructions before its branch leave on the stack.
		if err := d.runInstructions(latch.Instructions[:len(latch.Instructions)-1], last.Pc, latch.Start); err != nil {
			return err
		}
		jump, err := d.jumpConditionOf(latch, &taken, nil)
		if err != nil {
			return err
		}
		for _, start := range taken {
			d.visited[start] = true
		}
		if jump.Target != l.Header || jump.Fallthrough != l.Follow {
			return bail("a do-while whose test does not jump back to its start and fall out of the loop")
		}
		condition = jump.Condition
		return nil
	})
	if err != nil {
		return 0, err
	}
	d.emit(labelPrefix(d.active[len(d.active)-1].Label) + "do {")
	*d.current = append(*d.current, stmt{Nested: &statements})
	d.pc = last.Pc + 1
	d.emitCondition(condition, taken, doWhileWrap)
	return l.Follow, nil
}

// foreverLoop writes `while (true) { ... }`: nothing at the head decides whether
// to go round again.
func (d *bodyDecompiler) foreverLoop(l *loop) (int, error) {
	d.active = append(d.active, activeLoop{Loop: l, ContinueTarget: l.Header, Continues: true})
	defer func() { d.active = d.active[:len(d.active)-1] }()
	statements, err := d.capture(func() error { return d.structureFrom(l.Header, exitBlock, true) })
	if err != nil {
		return 0, err
	}
	statements = trimTail(statements, "continue;")
	d.emit(labelPrefix(d.active[len(d.active)-1].Label) + "while (true) {")
	*d.current = append(*d.current, stmt{Nested: &statements})
	d.emit("}")
	return l.Follow, nil
}

// switchFollowOf is where a `switch` ends when its cases do not all come back
// together: a case that returns leaves the post-dominator at exitBlock, and what
// follows the statement is then the first block the switch as a whole leads to
// that no single case owns.
func (d *bodyDecompiler) switchFollowOf(b *block, cases []int, defaultTarget int, orDefaultBody bool) int {
	// A jump that leaves an enclosing loop is that loop's, not this statement's:
	// taking it for the follow would write a `break` that breaks the wrong one.
	barriers := map[int]bool{}
	for _, entered := range d.active {
		barriers[entered.ContinueTarget] = true
		barriers[entered.Loop.Follow] = true
	}
	// Only a `try` needs the dominators up front; a `switch` this deep into the
	// rules is rare enough to pay for them here instead of in every method.
	if len(d.dominators) == 0 {
		d.dominators = dominators(withExceptionEdges(d.blocks, d.regions, d.monitors), d.entryPc)
	}
	reachable := reachableBlocks(d.blocks, append(append([]int{}, cases...), defaultTarget)...)
	leadsTo := func(owners []int) int {
		follow := exitBlock
		for start := range reachable {
			above := d.dominators[start]
			if start <= b.Start || barriers[start] || above == nil || !above[b.Start] {
				continue
			}
			owned := false
			for _, owner := range owners {
				if above[owner] {
					owned = true
					break
				}
			}
			if owned || (follow != exitBlock && start >= follow) {
				continue
			}
			follow = start
		}
		return follow
	}
	merged := leadsTo(append(append([]int{}, cases...), defaultTarget))
	if merged != exitBlock || !orDefaultBody {
		return merged
	}
	// A `switch` with no `default` of its own ends where the table's default
	// sends it - which the pass above ruled out as the default's own body. A
	// default that a case falls into is still ruled out, by that case.
	return leadsTo(cases)
}

// builtEnumConstant is one constant an enum's `<clinit>` built: its name and
// the arguments source wrote after it.
type builtEnumConstant struct {
	Name      string
	Arguments []string
	// Body is the members of a constant that has a body of its own, empty
	// for one that has none.
	Body string
	// Lines are the source lines that built it, when they are marked: the
	// `<clinit>` code that constructs it, and the code of its body.
	Lines []methodLine
}

// caseLabel names one key of the switch being written.
func (d *bodyDecompiler) caseLabel(key int) (string, error) {
	if d.enumLabels == nil {
		return strconv.Itoa(key), nil
	}
	name, ok := d.enumLabels[key]
	if !ok {
		// The map class does not name this key: which constant source wrote is
		// not in either file, and a number is no label for an enum.
		return "", bail("an enum switch")
	}
	return name, nil
}

// enumSwitch reads the `$SwitchMap$` array a switch over an enum looks its
// selector up in: the array lives in a class javac wrote beside this one,
// whose initializer stores one key per constant. It reports the enum value
// being switched over and the name each key stands for.
func (d *bodyDecompiler) enumSwitch(selector expr) (expr, map[int]string, error) {
	mark := strings.Index(selector.Text, ".$SwitchMap$")
	open := strings.Index(selector.Text, "[")
	if mark < 0 || open < mark || !strings.HasSuffix(selector.Text, ".ordinal()]") || d.classFile.Siblings == nil {
		return expr{}, nil, bail("an enum switch")
	}
	mapper, ok := SiblingClass(d.classFile.Siblings, strings.ReplaceAll(selector.Text[:mark], ".", "/"))
	if !ok {
		return expr{}, nil, bail("an enum switch")
	}
	field := selector.Text[mark+1 : open]
	value := selector.Text[open+1 : len(selector.Text)-len(".ordinal()]")]
	labels := map[int]string{}
	enumType := ""
	for _, method := range mapper.Methods {
		if method.Name != "<clinit>" {
			continue
		}
		code, err := ReadCode(method, mapper.Pool)
		if err != nil || code == nil {
			return expr{}, nil, bail("an enum switch")
		}
		instructions, err := DecodeInstructions(mapper, code.Code)
		if err != nil {
			return expr{}, nil, bail("an enum switch")
		}
		// `getstatic $SwitchMap$..; getstatic E.CONST; invokevirtual ordinal;
		// <key>; iastore` is one constant's row.
		for i := 0; i+4 < len(instructions); i++ {
			run := instructions[i : i+5]
			if run[0].Mnemonic != "getstatic" || run[1].Mnemonic != "getstatic" ||
				run[2].Mnemonic != "invokevirtual" || run[4].Mnemonic != "iastore" {
				continue
			}
			array, arrayOk := PoolMemberRef(mapper.Pool, uint16(run[0].Arg))
			constant, constantOk := PoolMemberRef(mapper.Pool, uint16(run[1].Arg))
			ordinal, ordinalOk := PoolMemberRef(mapper.Pool, uint16(run[2].Arg))
			key, keyOk := intConstant(run[3])
			if !arrayOk || !constantOk || !ordinalOk || !keyOk ||
				array.Name != field || ordinal.Name != "ordinal" || constant.Owner != ordinal.Owner {
				continue
			}
			if enumType != "" && enumType != constant.Owner {
				return expr{}, nil, bail("an enum switch")
			}
			enumType = constant.Owner
			labels[key] = constant.Name
		}
	}
	if len(labels) == 0 || enumType == "" {
		return expr{}, nil, bail("an enum switch")
	}
	return primary(value, typeName(enumType, d.scope())), labels, nil
}

// intConstant is the value an instruction pushes, when it pushes an int.
func intConstant(instruction Instruction) (int, bool) {
	switch {
	case strings.HasPrefix(instruction.Mnemonic, "iconst_"):
		if instruction.Mnemonic == "iconst_m1" {
			return -1, true
		}
		value, err := strconv.Atoi(instruction.Mnemonic[len("iconst_"):])
		return value, err == nil
	case instruction.Mnemonic == "bipush" || instruction.Mnemonic == "sipush":
		return instruction.Arg, true
	}
	return 0, false
}

// stringSwitch writes a `switch` over a String back as one. javac lowers it to
// two: the first over the selector's hash, whose cases compare it to each
// label and store that label's index in a local of its own, and the second
// over that index, with the bodies source wrote. Nothing of the first is
// source's, so it goes, and the second takes the String and its labels back.
// It reports false, with nothing run, for anything that is not that shape.
func (d *bodyDecompiler) stringSwitch(b *block, body []Instruction, stop int) (int, bool, error) {
	n := len(body)
	if n < 6 {
		return 0, false, nil
	}
	// `astore t; iconst_m1; istore i; aload t; invokevirtual hashCode; switch`
	tail := body[n-6:]
	if opBase(tail[0].Mnemonic) != "astore" || tail[1].Mnemonic != "iconst_m1" ||
		opBase(tail[2].Mnemonic) != "istore" || opBase(tail[3].Mnemonic) != "aload" ||
		!d.callsString(tail[4], "hashCode", "()I") {
		return 0, false, nil
	}
	text, index := slotOf(tail[0]), slotOf(tail[2])
	if slotOf(tail[3]) != text {
		return 0, false, nil
	}
	table := tail[5]
	indexed := d.blocks[table.Arg]
	if indexed == nil || indexed.Kind != blockSwitch || len(indexed.Instructions) != 2 ||
		opBase(indexed.Instructions[0].Mnemonic) != "iload" || slotOf(indexed.Instructions[0]) != index ||
		d.visited[indexed.Start] {
		return 0, false, nil
	}
	// Each case of the first is a chain of `if (t.equals("..")) i = k;`, one
	// per label sharing the hash, and every one of them ends on the second.
	labels := map[int][]string{}
	owned := map[int]bool{}
	for _, entry := range table.SwitchCases {
		for at := entry.Target; at != indexed.Start; {
			test := d.blocks[at]
			if test == nil || owned[at] || test.Kind != blockConditional || len(test.Instructions) != 4 {
				return 0, false, nil
			}
			ins := test.Instructions
			if opBase(ins[0].Mnemonic) != "aload" || slotOf(ins[0]) != text ||
				(ins[1].Mnemonic != "ldc" && ins[1].Mnemonic != "ldc_w") ||
				!d.callsString(ins[2], "equals", "(Ljava/lang/Object;)Z") || ins[3].Mnemonic != "ifeq" {
				return 0, false, nil
			}
			// The label is only the one the case compares with when its hash is
			// the key: javac's always is, a hand-written chain need not be, and
			// a constant this phase cannot render exactly (a lone surrogate)
			// hashes differently once decoded.
			constant := PoolAt(d.classFile.Pool, uint16(ins[1].Arg))
			if constant == nil || constant.Tag != TagString ||
				javaHashCode(PoolUtf8(d.classFile.Pool, constant.Index)) != int32(entry.Key) {
				return 0, false, nil
			}
			literal, err := constantExpr(d.classFile.Pool, uint16(ins[1].Arg), d.scope())
			if err != nil {
				return 0, false, nil
			}
			store := d.blocks[test.Successors[0]]
			if store == nil || owned[store.Start] || len(store.Successors) != 1 ||
				store.Successors[0] != indexed.Start || len(store.Instructions) < 2 {
				return 0, false, nil
			}
			key, isInt := intConstant(store.Instructions[0])
			if !isInt || opBase(store.Instructions[1].Mnemonic) != "istore" || slotOf(store.Instructions[1]) != index ||
				len(store.Instructions) > 3 || (len(store.Instructions) == 3 && !isGotoMnemonic(store.Instructions[2].Mnemonic)) {
				return 0, false, nil
			}
			labels[key] = append(labels[key], literal.Text)
			owned[at], owned[store.Start] = true, true
			at = test.Successors[1]
		}
	}
	// Every case of the second answers to a label of the first.
	for _, entry := range indexed.Instructions[1].SwitchCases {
		if _, ok := labels[entry.Key]; !ok && entry.Target != indexed.Instructions[1].Arg {
			return 0, false, nil
		}
	}
	// Nothing but the lowering lies between the two tables.
	for start := range d.blocks {
		if start > b.Start && start < indexed.Start && (!owned[start] || d.visited[start]) {
			return 0, false, nil
		}
	}
	if err := d.runInstructions(body[:n-6], tail[0].Pc, b.Start); err != nil {
		return 0, true, err
	}
	for start := range owned {
		d.visited[start] = true
	}
	d.visited[indexed.Start] = true
	d.stringCases = map[int]string{}
	for key, texts := range labels {
		d.stringCases[key] = strings.Join(texts, ", ")
	}
	next, err := d.switchStatement(indexed, stop)
	return next, true, err
}

// javaHashCode is String.hashCode over the UTF-16 code units of s.
func javaHashCode(s string) int32 {
	var h int32
	for _, unit := range utf16Units(s) {
		h = 31*h + int32(unit)
	}
	return h
}

// utf16Units are the UTF-16 code units of a decoded constant, whose unpaired
// surrogates are kept as their WTF-8 bytes (see decodeModifiedUTF8).
func utf16Units(s string) []uint16 {
	var units []uint16
	for i := 0; i < len(s); {
		if unit, ok := loneSurrogate(s, i); ok {
			units = append(units, unit)
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		units = utf16.AppendRune(units, r)
		i += size
	}
	return units
}

// loneSurrogate reads the WTF-8 bytes of an unpaired surrogate at i.
func loneSurrogate(s string, i int) (uint16, bool) {
	if i+2 >= len(s) || s[i] != 0xed || s[i+1] < 0xa0 {
		return 0, false
	}
	return 0xd000 | uint16(s[i+1]&0x3f)<<6 | uint16(s[i+2]&0x3f), true
}

// javaStringText is a constant as the inside of a Java string literal. Where
// javap writes an unpaired surrogate as "?", which is another string, source
// needs its escape.
func javaStringText(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); {
		if unit, ok := loneSurrogate(s, i); ok {
			fmt.Fprintf(&out, "\\u%04x", unit)
			i += 3
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		out.WriteString(escapeString(s[i : i+size]))
		i += size
	}
	return out.String()
}

// callsString reports an invokevirtual of the named method of String.
func (d *bodyDecompiler) callsString(instruction Instruction, name, descriptor string) bool {
	if instruction.Mnemonic != "invokevirtual" {
		return false
	}
	ref, ok := PoolMemberRef(d.classFile.Pool, uint16(instruction.Arg))
	return ok && ref.Owner == "java/lang/String" && ref.Name == name && ref.Descriptor == descriptor
}

// switchStatement writes one `switch`, from the table that ends b, and reports
// where the statement after it begins.
func (d *bodyDecompiler) switchStatement(b *block, stop int) (int, error) {
	table := b.Instructions[len(b.Instructions)-1]
	selector, err := d.pop()
	if err != nil {
		return 0, err
	}
	// A pattern-matching switch reads its selector as it is: the indy before
	// the table turned it into the matching case's index, and what source
	// switched over is the reference itself.
	patternCases := d.patternCases
	d.patternCases = nil
	stringCases := d.stringCases
	d.stringCases = nil
	if patternCases == nil && stringCases == nil {
		// The selector is an int, so a condition javac materialized as `1`/`0`
		// has to become the ternary again - `switch (flag)` is not Java.
		selector, err = d.asNumber(selector)
		if err != nil {
			return 0, err
		}
	}
	// A value under the selector - the receiver of a store, an operand to the
	// left - is one only a switch expression can leave there: a statement
	// would have to run before it.
	pending := len(d.stack) > 0
	// javac compiles a `switch` over an enum into a lookup through a synthetic
	// `$SwitchMap$` array held by a class of its own - which has no name source
	// can write. The `case CONSTANT:` form comes back from that holder's
	// initializer, in the file beside this one.
	outerLabels := d.enumLabels
	defer func() { d.enumLabels = outerLabels }()
	d.enumLabels = stringCases
	if patternCases != nil {
		labels := map[int]string{}
		for _, entry := range table.SwitchCases {
			typ, ok := patternCases[entry.Key]
			if !ok {
				continue
			}
			if typ == "" {
				labels[entry.Key] = "null"
				continue
			}
			// The arm opens with the binding javac stored - `aload selector;
			// checkcast T; astore k` - which is what the case label says. The
			// label takes that variable over, and the store goes.
			if name, taken := d.takeOverBinding(entry.Target, typ); taken {
				labels[entry.Key] = typ + " " + name
				continue
			}
			// Without that shape the body keeps its own cast, so the label
			// binds a name of its own that nothing reads.
			d.patternNames++
			labels[entry.Key] = typ + " p" + strconv.Itoa(d.patternNames)
		}
		d.enumLabels = labels
	}
	if strings.Contains(selector.Text, "$SwitchMap$") {
		value, labels, err := d.enumSwitch(selector)
		if err != nil {
			return 0, err
		}
		selector, d.enumLabels = value, labels
	}
	defaultTarget := table.Arg
	// Every key that lands on the same block is one list of labels. A key that
	// lands on the default is dropped: a tableswitch pads its gaps that way, and
	// a case that shares the default's body says nothing a `default:` does not.
	keysOf := map[int][]int{}
	seen := map[int]bool{}
	var cases []int
	for _, entry := range table.SwitchCases {
		// A repeated key is not a table javac wrote, and source cannot say it
		// twice, so the reconstruction would not compile.
		if seen[entry.Key] {
			return 0, bail("a switch table with a repeated key")
		}
		seen[entry.Key] = true
		if entry.Target == defaultTarget {
			// `case null, default ->` lands both on one block, and there the
			// null label is not something a `default:` says: a pattern switch
			// without it throws where source ran the default arm. The label
			// goes with the default's own, on the same block.
			if patternCases != nil && entry.Key == -1 {
				keysOf[defaultTarget] = append(keysOf[defaultTarget], entry.Key)
			}
			continue
		}
		if _, seen := keysOf[entry.Target]; !seen {
			cases = append(cases, entry.Target)
		}
		keysOf[entry.Target] = append(keysOf[entry.Target], entry.Key)
	}
	targets := append(append([]int{}, cases...), defaultTarget)
	sort.Ints(targets)
	if targets[0] <= b.Start {
		return 0, bail("a switch that jumps backwards")
	}

	follow, ok := d.followOf[b.Start]
	if !ok {
		follow = exitBlock
	}
	// The merge can sit outside this statement: a case that returns makes the
	// post-dominator exitBlock, while the rest still comes back together where
	// the statement around this one ends. That only counts when no case begins
	// past it: a loop's `stop` is its header, behind them. A case *on* it is the
	// end of this statement, which is `case k: break;`.
	if follow == exitBlock && targets[len(targets)-1] <= stop {
		for _, target := range targets {
			if d.reachesArm(target, stop) {
				follow = stop
				break
			}
		}
	}
	if follow == exitBlock {
		follow = d.switchFollowOf(b, cases, defaultTarget, true)
	}
	// A `continue` in one case skips the end of the statement, which leaves both
	// the post-dominator and the end of the statement around this one on the
	// loop's own edge instead of on it. Where it really ends is then the block
	// every case leads to - which is never that edge. (Only that strict pass: the
	// `default`'s own body ends a `switch` that has none, and inside a loop that
	// is not this.)
	if follow != exitBlock {
		onLoopEdge := false
		for _, entered := range d.active {
			if entered.ContinueTarget == follow || entered.Loop.Follow == follow {
				onLoopEdge = true
				break
			}
		}
		if onLoopEdge {
			if earlier := d.switchFollowOf(b, cases, defaultTarget, false); earlier != exitBlock && earlier < follow {
				follow = earlier
			}
		}
	}
	// javac lays the case bodies out in one run before the end of the statement,
	// so a candidate that sits between them ends nothing: the statement has no
	// follow at all then, and every case runs into the next or leaves on its own.
	if follow != exitBlock && targets[len(targets)-1] > follow {
		follow = exitBlock
	}
	// A case that lands on the end of the statement has no body: it is
	// `case k: break;`, written last so nothing can fall into it.
	var bodies []int
	for _, target := range targets {
		if target != follow {
			bodies = append(bodies, target)
		}
	}

	// A `switch` whose every case leaves one value where they all come back
	// together - or throws - is a switch expression, and the value is what the
	// code after the merge picks up.
	if follow != exitBlock && len(bodies) == len(targets) {
		value, found, err := d.trySwitchExpression(selector, bodies, keysOf, defaultTarget, follow, patternCases != nil)
		if err != nil {
			return 0, err
		}
		if found {
			d.push(value)
			return follow, nil
		}
	}
	// The end found above can be the wrong one for an expression: with one arm
	// that leaves a value and every other one throwing, that arm dominates the
	// merge, so the search took a throwing body for the end; with an arm that
	// throws inside an `if`, the end is the `if`'s. The value lands where every
	// arm that does not throw leads.
	merge, agreed := exitBlock, true
	for _, target := range targets {
		if b := d.blocks[target]; b != nil && len(b.Instructions) > 0 &&
			b.Instructions[len(b.Instructions)-1].Mnemonic == "athrow" {
			continue
		}
		next, ok := d.followOf[target]
		if !ok || next == exitBlock || (merge != exitBlock && next != merge) {
			agreed = false
			break
		}
		merge = next
	}
	if agreed && merge != exitBlock && merge != follow && merge > targets[len(targets)-1] {
		value, found, err := d.trySwitchExpression(selector, targets, keysOf, defaultTarget, merge, patternCases != nil)
		if err != nil {
			return 0, err
		}
		if found {
			d.push(value)
			return merge, nil
		}
	}
	if pending {
		return 0, bail("a value under the selector of a switch that is no switch expression")
	}

	// An exhaustive switch over a sealed type has no default in source: javac
	// adds one that throws, and lays it out first, where a pattern label after
	// it would be dominated by it. That arm is javac's, so it goes - the
	// `permits` clause of the selector's type is what makes the rest
	// exhaustive again.
	if patternCases != nil && len(bodies) > 1 && bodies[0] == defaultTarget &&
		!d.throwsMatchException(defaultTarget) {
		return 0, bail("a pattern-matching switch over a sealed type")
	}
	d.switches = append(d.switches, activeSwitch{Follow: follow, LoopDepth: len(d.active)})
	// The bodyless cases come first: nothing can fall into them there, and their
	// own `break;` keeps them from falling into the first body.
	clauses := []stmt{}
	for _, target := range targets {
		if target != follow {
			continue
		}
		for _, key := range keysOf[target] {
			label, err := d.caseLabel(key)
			if err != nil {
				return 0, err
			}
			clauses = append(clauses, stmt{Text: "case " + label + ":"})
		}
		if len(keysOf[target]) > 0 {
			broke := []stmt{{Text: "break;"}}
			clauses = append(clauses, stmt{Nested: &broke})
		}
	}
	// A pattern switch has to cover every value, so the empty `default -> {}`
	// source wrote is not something to drop - and it goes last, where a
	// pattern label after it would be dominated by it.
	emptyDefault := patternCases != nil && defaultTarget == follow
	err = func() error {
		defer func() { d.switches = d.switches[:len(d.switches)-1] }()
		for i, target := range bodies {
			// Running off the end of one case is a fallthrough into the next, so
			// a body stops where the next one begins.
			end := follow
			if i+1 < len(bodies) {
				end = bodies[i+1]
			}
			// javac's own arm is still walked - the block has to be accounted
			// for - and then dropped.
			if patternCases != nil && target == defaultTarget && d.throwsMatchException(target) {
				if _, err := d.capture(func() error { return d.structure(target, end) }); err != nil {
					return err
				}
				continue
			}
			for _, key := range keysOf[target] {
				label, err := d.caseLabel(key)
				if err != nil {
					return err
				}
				clauses = append(clauses, stmt{Text: "case " + label + ":"})
			}
			if target == defaultTarget {
				clauses = append(clauses, stmt{Text: "default:"})
			}
			statements, err := d.capture(func() error { return d.structure(target, end) })
			if err != nil {
				return err
			}
			clauses = append(clauses, stmt{Nested: &statements})
			if len(d.stack) > 0 {
				return bail("a value left on the stack by an arm of a switch")
			}
		}
		return nil
	}()
	if err != nil {
		return 0, err
	}
	if emptyDefault {
		broke := []stmt{{Text: "break;"}}
		clauses = append(clauses, stmt{Text: "default:"}, stmt{Nested: &broke})
	}
	d.emitAt(table, "switch ("+selector.Text+") {")
	*d.current = append(*d.current, stmt{Nested: &clauses})
	d.emit("}")
	return follow, nil
}

// takeOverBinding gives the case label the variable javac bound at the top of
// the arm - `aload selector; checkcast T; astore k` - and drops those three
// instructions, which the label now says. It reports the name the label binds.
func (d *bodyDecompiler) takeOverBinding(start int, typ string) (string, bool) {
	b := d.blocks[start]
	if b == nil || len(b.Instructions) < 3 {
		return "", false
	}
	load, cast, store := b.Instructions[0], b.Instructions[1], b.Instructions[2]
	if opBase(load.Mnemonic) != "aload" || cast.Mnemonic != "checkcast" ||
		opBase(store.Mnemonic) != "astore" {
		return "", false
	}
	if typeName(orDefault(PoolClassName(d.classFile.Pool, uint16(cast.Arg))), d.scope()) != typ {
		return "", false
	}
	slot := slotOf(store)
	// The arm has not run yet, so the slot holds nothing: the variable the
	// label binds is declared here, where its name and type are both known.
	// A slot already carrying a variable is one javac reused, which this does
	// not take over - unless it is another pattern's, whose scope is over.
	if one, taken := d.locals[slot]; taken && one != nil && !one.FromPattern {
		return "", false
	}
	// With a debug table the arm's reads look the variable up by its row,
	// which begins right after the store - and carries the name source gave.
	// The store is at most a `wide astore`, four bytes.
	var scoped *localEntry
	for i := range d.localTable {
		if e := &d.localTable[i]; e.Slot == slot && e.StartPc > store.Pc && e.StartPc <= store.Pc+4 {
			scoped = e
			break
		}
	}
	d.patternNames++
	wanted := "p" + strconv.Itoa(d.patternNames)
	if scoped != nil && scoped.Name != "" {
		wanted = scoped.Name
	}
	one := &local{
		Name:          d.freshName(wanted),
		Type:          typ,
		Declared:      true,
		FromPattern:   true,
		Authoritative: true,
		Binding:       start,
		Origin:        scoped,
		StoreBlocks:   map[int]bool{start: true},
	}
	d.locals[slot] = one
	d.byName[one.Name] = one
	if d.skipped == nil {
		d.skipped = map[int]bool{}
	}
	d.skipped[load.Pc], d.skipped[cast.Pc], d.skipped[store.Pc] = true, true, true
	return one.Name, true
}

// setsOnlyTheAssertionFlag reports the `<clinit>` javac writes for a class that
// asserts: it reads `desiredAssertionStatus` and stores the flag, and nothing
// else. Source wrote no static initializer there, and javac writes this one
// again from the same body.
func setsOnlyTheAssertionFlag(method Member, classFile *ClassFile) bool {
	code, err := ReadCode(method, classFile.Pool)
	if err != nil || code == nil {
		return false
	}
	instructions, err := DecodeInstructions(classFile, code.Code)
	if err != nil {
		return false
	}
	stored := false
	for _, one := range instructions {
		switch one.Mnemonic {
		case "ldc", "ldc_w", "iconst_0", "iconst_1", "ifne", "goto", "return":
		case "invokevirtual":
			target, ok := PoolMemberRef(classFile.Pool, uint16(one.Arg))
			if !ok || target.Name != "desiredAssertionStatus" {
				return false
			}
		case "putstatic":
			target, ok := PoolMemberRef(classFile.Pool, uint16(one.Arg))
			if !ok || target.Owner != classFile.ThisClass || target.Name != "$assertionsDisabled" {
				return false
			}
			stored = true
		default:
			return false
		}
	}
	return stored
}

// takesAnEnclosingInstance reports an anonymous class whose superclass is an
// inner class: its constructor is handed the enclosing instance of that class,
// which source wrote as the qualifier of the `new`.
func takesAnEnclosingInstance(anonymous *ClassFile, innerFlags map[string]uint16) bool {
	access, known := innerFlags[anonymous.SuperClass]
	if !known || access&accStatic != 0 {
		return false
	}
	at := strings.LastIndex(anonymous.SuperClass, "$")
	if at < 0 {
		return false
	}
	enclosing := strings.ReplaceAll(anonymous.SuperClass[:at], "/", ".")
	for _, method := range anonymous.Methods {
		if method.Name != "<init>" {
			continue
		}
		params := parameterSlots(method.Descriptor, true)
		for _, one := range params {
			if one.Type == enclosing {
				return true
			}
		}
	}
	return false
}

// writtenBridge reports a bridge javac wrote that the text writes as a method
// of its own. The class's supertypes are written raw, and a raw generic
// supertype's methods take the erased types - all the way up, what it extends
// is raw too - which only the bridge overrides: `compareTo(Object)` beside
// `compareTo(Delayed)` of a class that implements `RunnableScheduledFuture<V>`.
// Written, it is what javac would have written for it. Not where a supertype
// written as it is, `File` or `Delayed`, reaches the method it overrides
// (declaresAbove): that one is generic still, and javac writes the bridge
// itself, which then clashes. One that hands a parameter on uncast, to a
// wider one of the method it calls, calls a method of the superclass it
// inherits, and is written only where the head writes that superclass raw
// (`tryAdvance(Object)` behind `tryAdvance(Consumer)`), its argument cast:
// called virtually as it is, the call would take the bridge itself. Of a
// superclass written as it is, the method is generic, `m(String)` of a
// `Base<String>` behind `m(String)` of an interface, and javac writes the
// bridge. And not a bridge that calls a method of the same
// parameters, which differs only in the return type: that cannot be written,
// and needs not be, as source overrides with a narrower return type as it is.
func writtenBridge(method Member, classFile *ClassFile) bool {
	if method.Flags&accBridge == 0 {
		return false
	}
	raw, plain, ok := supertypesAsWritten(classFile)
	if !ok || !raw {
		return false
	}
	code, err := ReadCode(method, classFile.Pool)
	if err != nil || code == nil {
		return false
	}
	instructions, err := DecodeInstructions(classFile, code.Code)
	if err != nil {
		return false
	}
	parameters := method.Descriptor[:strings.IndexByte(method.Descriptor, ')')+1]
	cast := map[string]bool{}
	for _, one := range instructions {
		if one.Mnemonic == "checkcast" {
			cast[orDefault(PoolClassName(classFile.Pool, uint16(one.Arg)))] = true
		}
		if !invokes[one.Mnemonic] {
			continue
		}
		target, ok := PoolMemberRef(classFile.Pool, uint16(one.Arg))
		if !ok || target.Name != method.Name || strings.HasPrefix(target.Descriptor, parameters) {
			return false
		}
		all, _ := supertypeSignatures(classFile)
		rawOwner := slices.ContainsFunc(all, func(one string) bool {
			name, ok := classSignatureErasure(one)
			return ok && name == target.Owner && strings.Contains(one, "<")
		})
		own, narrowed := descriptorParameters(method.Descriptor), map[string]bool{}
		for i, wanted := range descriptorParameters(target.Descriptor) {
			if i >= len(own) || wanted == own[i] || wanted[0] != 'L' && wanted[0] != '[' {
				continue
			}
			name := strings.TrimSuffix(strings.TrimPrefix(wanted, "L"), ";")
			element := name
			if wanted[0] == '[' {
				name, element = wanted, strings.TrimSuffix(strings.TrimPrefix(strings.TrimLeft(wanted, "["), "L"), ";")
			}
			switch {
			case cast[name]:
				narrowed[element] = true
			case !rawOwner:
				return false
			}
		}
		return !slices.ContainsFunc(plain, func(supertype string) bool {
			return declaresAbove(classFile, "L"+supertype+";", method.Name, parameters, narrowed)
		})
	}
	return false
}

// supertypesAsWritten reads the class's signature for the supertypes its head
// names: whether one has type arguments, which the head drops, and the ones
// that have none, which it writes as they are. Not an enum's `Enum<E>`, which
// its head does not name. Without a signature no supertype is generic.
func supertypesAsWritten(classFile *ClassFile) (raw bool, plain []string, ok bool) {
	all, ok := supertypeSignatures(classFile)
	if !ok {
		return false, nil, false
	}
	for i, supertype := range all {
		switch name, ok := classSignatureErasure(supertype); {
		case !ok:
			return false, nil, false
		case i == 0 && isEnumDeclaration(classFile):
		case strings.Contains(supertype, "<"):
			raw = true
		default:
			plain = append(plain, name)
		}
	}
	return raw, plain, true
}

// supertypeSignatures is the class type signature of each supertype of the
// class, with the type arguments its signature gives it; without a
// signature, each as it is erased.
func supertypeSignatures(classFile *ClassFile) ([]string, bool) {
	signature := SignatureOf(classFile.Attributes, classFile.Pool)
	if signature == "" {
		var all []string
		for _, one := range append([]string{classFile.SuperClass}, classFile.Interfaces...) {
			if one != "" {
				all = append(all, "L"+one+";")
			}
		}
		return all, true
	}
	at := 0
	if strings.HasPrefix(signature, "<") {
		for depth := 0; at < len(signature); at++ {
			if signature[at] == '<' {
				depth++
			} else if signature[at] == '>' {
				if depth--; depth == 0 {
					at++
					break
				}
			}
		}
	}
	var all []string
	for at < len(signature) {
		end, ok := skipFieldType(signature, at)
		if !ok {
			return nil, false
		}
		all = append(all, signature[at:end])
		at = end
	}
	return all, true
}

// declaresAbove reports whether supertype, a class type signature, or a type
// above it declares a method of that name and parameters a subclass inherits,
// as far as the siblings read them. Of a type of the JDK's, its supertypes
// are known (jdkNames), not their type arguments: it reaches the method where
// it or one of them has a method of the name and erased parameters that
// takes a type variable in the class's release (jdknames.txt lists them),
// `Comparable` above `Calendar` for `compareTo(Calendar)`,
// `Comparator<Order>` for `compare(Order, Order)`; `Number` and
// `RuntimeException` reach nothing, nor does `Supplier<String>` a
// `handle(String)`. A type of the table the JDK of the class's release does
// not have is read as of another release (releaseOf). Any other library's
// type is taken to reach it where it or its type arguments name a class the
// bridge narrows a parameter to (an element's class for an array): what a
// type extends with type arguments is mostly about itself. A package-private
// method is inherited only through classes of the class's own package, all
// the way up to the one declaring it.
func declaresAbove(classFile *ClassFile, supertype, name, parameters string, narrowed map[string]bool) bool {
	type step struct {
		signature string
		inPackage bool
	}
	pkg := packageOf(classFile.ThisClass)
	inPackage := func(signature string) bool {
		erased, ok := classSignatureErasure(signature)
		return ok && packageOf(erased) == pkg
	}
	seen, next := map[string]bool{}, []step{{supertype, inPackage(supertype)}}
	for len(next) > 0 {
		one := next[0]
		next = next[1:]
		erased, ok := classSignatureErasure(one.signature)
		if !ok || seen[one.signature] {
			continue
		}
		seen[one.signature] = true
		read, ok := SiblingClass(classFile.Siblings, erased)
		if !ok {
			if entry, jdk := jdkNames()[erased]; jdk {
				if reachesGenericJDK(erased, name+parameters, releaseOf(entry.in, jdkRelease(classFile.Major))) {
					return true
				}
			} else if slices.ContainsFunc(signatureClasses(one.signature), func(class string) bool { return narrowed[class] }) {
				return true
			}
			continue
		}
		if slices.ContainsFunc(read.Methods, func(m Member) bool {
			return m.Flags&(accPrivate|accStatic) == 0 && m.Name == name && strings.HasPrefix(m.Descriptor, parameters) &&
				takesTypeVariable(SignatureOf(m.Attributes, read.Pool)) &&
				(m.Flags&(accPublic|accProtected) != 0 || one.inPackage)
		}) {
			return true
		}
		above, ok := supertypeSignatures(read)
		if !ok {
			return true
		}
		for _, signature := range above {
			next = append(next, step{signature, one.inPackage && inPackage(signature)})
		}
	}
	return false
}

// packageOf is the package of a class, by its internal name: "" for the
// default package.
func packageOf(class string) string {
	return class[:max(strings.LastIndexByte(class, '/'), 0)]
}

// takesTypeVariable reports whether a method's generic signature gives a
// parameter a type variable (`m(T)`, `m(List<T>)`): only such a method takes
// another type erased than with a subclass's type arguments, which is what
// javac writes a bridge for. One declared as it is (`m(String)` of a plain
// interface) asks for the bridge.
func takesTypeVariable(signature string) bool {
	open, closing := strings.IndexByte(signature, '('), strings.IndexByte(signature, ')')
	if open < 0 || closing < open {
		return false
	}
	parameters := signature[open+1 : closing]
	for at := 0; at < len(parameters); {
		switch parameters[at] {
		case 'T':
			return true
		case 'L', '.':
			end := strings.IndexAny(parameters[at+1:], ";<")
			if end < 0 {
				return false
			}
			at += end + 1
		default:
			at++
		}
	}
	return false
}

// reachesGenericJDK reports whether class, of the JDK's, or a type above it
// has a method of that name and parameters that takes a type variable
// (`compareTo(Ljava/lang/Object;)`) in that release, as jdknames.txt lists
// them, through the supertypes of that release: `ArrayList` an
// `addFirst(Object)` from 21 on, `ForkJoinPool` a `schedule` from 25.
func reachesGenericJDK(class, method string, release int) bool {
	seen, next := map[string]bool{}, []string{class}
	for len(next) > 0 {
		one := next[0]
		next = next[1:]
		if seen[one] {
			continue
		}
		seen[one] = true
		if jdkNames()[one].hasMethod(method, release) {
			return true
		}
		next = append(next, jdkNames()[one].supersIn(release)...)
	}
	return false
}

// signatureClasses is every class a class type signature names, its type
// arguments' too, and a class nested in a parameterized one by its binary
// name (`LOuter<..>.Pub;` names Outer and Outer$Pub).
func signatureClasses(signature string) []string {
	var all, outer []string // outer: the class at each depth of type arguments
	depth := 0
	for at := 0; at < len(signature); {
		switch signature[at] {
		case 'L', 'T', '.':
			end := strings.IndexAny(signature[at:], ";<")
			if end < 0 {
				return all
			}
			switch name := signature[at+1 : at+end]; {
			case signature[at] == 'L':
				outer = append(outer[:min(depth, len(outer))], name)
				all = append(all, name)
			case signature[at] == '.' && depth < len(outer):
				outer[depth] += "$" + name
				all = append(all, outer[depth])
			}
			if signature[at+end] == '<' {
				depth++
			}
			at += end + 1
		case '>':
			depth--
			at++
		default:
			at++
		}
	}
	return all
}

// hasBridge reports a class javac gave a bridge method: the body implements a
// narrower signature than the one it overrides, which only the type arguments
// of the supertype explain.
func hasBridge(classFile *ClassFile) bool {
	for _, method := range classFile.Methods {
		if method.Flags&accBridge != 0 {
			return true
		}
	}
	return false
}

// throwsMatchException reports a block that does nothing but throw the
// `MatchException` javac adds to an exhaustive switch over a sealed type - the
// arm no source wrote.
func (d *bodyDecompiler) throwsMatchException(start int) bool {
	b := d.blocks[start]
	if b == nil {
		return false
	}
	threw := false
	for _, instruction := range b.Instructions {
		switch instruction.Mnemonic {
		case "new":
			if PoolClassName(d.classFile.Pool, uint16(instruction.Arg)) != "java/lang/MatchException" {
				return false
			}
		case "dup", "aconst_null":
		case "invokespecial":
			target, ok := PoolMemberRef(d.classFile.Pool, uint16(instruction.Arg))
			if !ok || target.Owner != "java/lang/MatchException" {
				return false
			}
		case "athrow":
			threw = true
		default:
			return false
		}
	}
	return threw
}

// trySwitchExpression writes the cases as `case k -> value;` arms when each is
// a single value left for the merge, or a `throw`. Nothing is kept of a try
// that does not fit.
func (d *bodyDecompiler) trySwitchExpression(selector expr, bodies []int, keysOf map[int][]int, defaultTarget, follow int, patterns bool) (expr, bool, error) {
	stackBefore, pcBefore := append([]expr(nil), d.stack...), d.pc
	statements := d.current
	statementsBefore := len(*statements)
	visitedBefore := map[int]bool{}
	for k, v := range d.visited {
		visitedBefore[k] = v
	}
	armsBefore := len(d.arms)
	// An arm that stores declares and writes locals: taken back with it.
	localsBefore, byNameBefore, namesBefore := maps.Clone(d.locals), maps.Clone(d.byName), maps.Clone(d.names)
	hoistedBefore, boundBefore, capturedBefore := len(d.hoisted), len(d.bound), len(d.captured)
	writesBefore, fromBefore := map[*local]int{}, map[*local]int{}
	for _, one := range d.byName {
		writesBefore[one], fromBefore[one] = len(one.Writes), len(one.From)
	}
	restore := func() {
		d.unbindFrom(boundBefore)
		d.captured = d.captured[:capturedBefore]
		d.stack, d.pc = stackBefore, pcBefore
		*statements = (*statements)[:statementsBefore]
		d.visited = visitedBefore
		d.arms = d.arms[:armsBefore]
		maps.DeleteFunc(d.locals, func(slot int, _ *local) bool { _, kept := localsBefore[slot]; return !kept })
		maps.Copy(d.locals, localsBefore)
		maps.DeleteFunc(d.byName, func(name string, _ *local) bool { _, kept := byNameBefore[name]; return !kept })
		maps.DeleteFunc(d.names, func(name string, _ bool) bool { _, kept := namesBefore[name]; return !kept })
		d.hoisted = d.hoisted[:hoistedBefore]
		for one, n := range writesBefore {
			one.Writes = one.Writes[:min(n, len(one.Writes))]
		}
		for one, n := range fromBefore {
			one.From = one.From[:min(n, len(one.From))]
		}
	}
	// What an arm's block wrote becomes text in the arm, where a retype can no
	// longer reach it: the variables it writes have to have their type for
	// certain.
	//
	// A variable the block declares lives only there and forgets the lines
	// that were its own. One declared outside it - before the switch, or
	// hoisted to the top of the body by its first store, inside a loop or a
	// branch - lives on, may be read after the switch, and keeps its writes,
	// marked as text now: they still say whether it is effectively final.
	//
	// Inside a loop or a branch even the arm's own variable is hoisted by its
	// first store. Which one it is the debug table says: a variable that lives
	// on past the switch is in scope where the arms meet. The arm's own is
	// declared at that first store, where source declared it.
	freeze := func(from int) bool {
		inArm := func(list *[]stmt, index int) bool { return list == statements && index >= from }
		var scoped, hoisted, kept []*local
		for _, one := range d.byName {
			declared := one.Declaration != nil && inArm(one.Declaration.List, one.Declaration.Index)
			written := slices.ContainsFunc(one.Writes, func(write localWrite) bool { return inArm(write.List, write.Index) })
			if !declared && !written {
				continue
			}
			if !one.Authoritative {
				return false
			}
			switch {
			case declared:
				scoped = append(scoped, one)
			case one.Declaration != nil && one.Declaration.List == &d.hoisted && one.Declaration.Index >= hoistedBefore &&
				!one.Writes[0].InValue && !d.livesPast(one, follow):
				hoisted = append(hoisted, one)
				scoped = append(scoped, one)
			default:
				kept = append(kept, one)
			}
		}
		// Latest first, so the indices of the ones still to go stay right.
		slices.SortFunc(hoisted, func(a, b *local) int { return b.Declaration.Index - a.Declaration.Index })
		for _, one := range hoisted {
			at := one.Declaration.Index
			d.hoisted = slices.Delete(d.hoisted, at, at+1)
			for _, other := range d.byName {
				if other.Declaration != nil && other.Declaration.List == &d.hoisted && other.Declaration.Index > at {
					other.Declaration.Index--
				}
			}
			write := one.Writes[0]
			(*write.List)[write.Index].Text = one.Type + " " + (*write.List)[write.Index].Text
		}
		for _, one := range kept {
			for i := range one.Writes {
				if inArm(one.Writes[i].List, one.Writes[i].Index) {
					one.Writes[i].Frozen = true
				}
			}
		}
		// The slot - and the debug table the name - go to the next arm's own,
		// which is another variable with a declaration of its own. The name
		// stays taken: a variable after the switch hoisted to the top of the
		// body would otherwise be declared over the arm's.
		for _, one := range scoped {
			one.Writes = slices.DeleteFunc(one.Writes, func(write localWrite) bool { return inArm(write.List, write.Index) })
			one.Declaration = nil
			maps.DeleteFunc(d.locals, func(_ int, held *local) bool { return held == one })
			delete(d.byName, one.Name)
		}
		return true
	}
	consumed := []int{}
	// Each arm is its text and, for one that takes a value, where the value
	// goes - a placeholder in the text would be found again in a `throw` whose
	// message holds one.
	type switchArm struct {
		Text     string
		Prefix   string
		Suffix   string
		HasValue bool
	}
	arms := []switchArm{}
	values := []expr{}
	d.speculating++
	defer func() { d.speculating-- }()
	for _, target := range bodies {
		label := "default"
		if target != defaultTarget {
			keys := make([]string, len(keysOf[target]))
			for i, key := range keysOf[target] {
				label, err := d.caseLabel(key)
				if err != nil {
					restore()
					return expr{}, false, err
				}
				keys[i] = label
			}
			label = "case " + strings.Join(keys, ", ")
		}
		b := d.blocks[target]
		if b != nil && len(b.Instructions) > 0 && b.Instructions[len(b.Instructions)-1].Mnemonic == "athrow" {
			captured, err := d.capture(func() error { return d.structure(target, follow) })
			if err != nil {
				restore()
				return expr{}, false, err
			}
			lines := flattenStatements(captured)
			if len(lines) != 1 || !strings.HasPrefix(lines[0], "throw ") {
				restore()
				return expr{}, false, nil
			}
			// javac's own arm for an exhaustive switch over a sealed type is
			// dropped here too: written first, as it is laid out, it would
			// dominate every pattern label after it.
			if patterns && target == defaultTarget && d.throwsMatchException(target) {
				continue
			}
			arms = append(arms, switchArm{Text: label + " -> " + lines[0]})
			continue
		}
		armBefore := len(*statements)
		d.armStores = true
		value, found, err := d.valueOfRegion(target, follow, &consumed)
		if err != nil {
			restore()
			return expr{}, false, err
		}
		if !found || len(d.stack) != len(stackBefore) {
			restore()
			return expr{}, false, nil
		}
		values = append(values, value)
		// A pattern arm opens with the binding javac stored, which is a
		// statement: source wrote the arm as a block then, and the value it
		// leaves is what `yield` says.
		if len(*statements) > armBefore {
			// Source wrote the arm as a block then, and the value it leaves is
			// what `yield` says.
			if !freeze(armBefore) {
				restore()
				return expr{}, false, nil
			}
			written := flattenStatements((*statements)[armBefore:])
			*statements = (*statements)[:armBefore]
			arms = append(arms, switchArm{
				Prefix:   label + " -> { " + strings.Join(written, " ") + " yield ",
				Suffix:   "; }",
				HasValue: true,
			})
			continue
		}
		arms = append(arms, switchArm{Prefix: label + " -> ", Suffix: ";", HasValue: true})
	}
	if len(values) == 0 || len(*statements) != statementsBefore {
		restore()
		return expr{}, false, nil
	}
	for _, start := range consumed {
		d.visited[start] = true
	}
	// The value's type is the arms' common one, as for a conditional; arms that
	// are all a boolean javac erased make a boolean, with the int form kept.
	typ := values[0].Type
	untyped := false
	allErased, anyBoolean := true, false
	for _, value := range values {
		if !erasedBoolean(value) {
			allErased = false
			if value.Type == "boolean" {
				anyBoolean = true
			}
		}
		if value.Type == typ {
			continue
		}
		left, right := widthOf(typ), widthOf(value.Type)
		switch {
		case left >= 0 && right >= 0 && right > left:
			typ = value.Type
		case value.Text == "null":
		case typ == "java.lang.Object" || value.Type == "java.lang.Object":
			typ = "java.lang.Object"
		case !primitiveTypeNames[typ] && !primitiveTypeNames[value.Type]:
			untyped = true
		}
	}
	render := func(arm func(expr) string) string {
		texts := []string{}
		next := 0
		for _, one := range arms {
			if !one.HasValue {
				texts = append(texts, one.Text)
				continue
			}
			texts = append(texts, one.Prefix+arm(values[next])+one.Suffix)
			next++
		}
		return "switch (" + selector.Text + ") { " + strings.Join(texts, " ") + " }"
	}
	// A switch expression binds like a cast, not a primary: `(switch .. {
	// .. }).length()` needs the parentheses, `a + switch .. { .. }` does not.
	if allErased {
		return expr{
			Text:    render(func(v expr) string { return asBoolean(v).Text }),
			Prec:    precUnary,
			Type:    "boolean",
			AsInt:   render(func(v expr) string { return numeric(v).Text }),
			Effects: true,
		}, true, nil
	}
	// An arm that is a boolean and nothing else makes the others' `1`/`0` the
	// `true`/`false` they were.
	if anyBoolean {
		for _, value := range values {
			if value.Type != "boolean" && !erasedBoolean(value) {
				restore()
				return expr{}, false, nil
			}
		}
		return expr{Text: render(func(v expr) string { return asBoolean(v).Text }), Prec: precUnary, Type: "boolean", Effects: true}, true, nil
	}
	// An arm javac materialized as `1`/`0` beside arms that are numbers is one
	// of those numbers: its condition is what the `1`/`0` came from, and the
	// `switch` yields an int.
	return expr{
		Text: render(func(v expr) string {
			if primitiveTypeNames[typ] && typ != "boolean" && v.AsInt != "" {
				return numeric(v).Text
			}
			return v.Text
		}),
		Prec:      precUnary,
		Type:      typ,
		Untyped:   untyped,
		Effects:   true,
		Anonymous: anonymousOf(values...),
	}, true, nil
}

// anonymousOf is the anonymous class of a conditional's or a switch's values
// where one is a `new` of it and every other is null or a conditional of nulls
// (nullsOnly): source's value is of that class, as the `new` is
// (expr.Anonymous), not of the type it extends.
func anonymousOf(values ...expr) string {
	anonymous := ""
	for _, value := range values {
		switch {
		case nullsOnly(value):
		case value.Anonymous != "" && anonymous == "":
			anonymous = value.Anonymous
		default:
			return ""
		}
	}
	return anonymous
}

// conditional writes one `if`, from the branch that ends b, and reports where
// the statement after it begins.
func (d *bodyDecompiler) conditional(b *block, stop int) (int, error) {
	var taken []int
	jump, err := d.jumpConditionOf(b, &taken, nil)
	if err != nil {
		return 0, err
	}
	for _, start := range taken {
		d.visited[start] = true
	}
	// javac emits the arms in source order, so the `then` is whichever comes
	// first; the branch is written to select it.
	condition := negate(jump.Condition)
	whenTrue, whenFalse := jump.Fallthrough, jump.Target
	if jump.Target < jump.Fallthrough {
		condition = jump.Condition
		whenTrue, whenFalse = jump.Target, jump.Fallthrough
	}
	merge, ok := d.followOf[b.Start]
	if !ok {
		merge = exitBlock
	}

	// Inside a loop the arms of a `?:` that leaves it - `return c ? a : b;`, or
	// one assigned on the way out - meet past the loop's body, where its merge
	// points end: the method's say where. Only in a block that ends the method
	// (endsTheMethod): what goes on from anywhere else is not the loop's to
	// write.
	valueMerge := merge
	if merge == exitBlock {
		if outer, ok := d.methodFollowOf[b.Start]; ok && d.endsTheMethod(outer) {
			valueMerge = outer
		}
	}
	if valueMerge != exitBlock {
		value, found, err := d.tryTernary(condition, whenTrue, whenFalse, valueMerge)
		if err != nil {
			return 0, err
		}
		if found {
			d.push(value)
			return valueMerge, nil
		}
	}
	// An arm that flows into the other one is an `if` without an `else`: the
	// second arm is what follows the statement, not a branch of it. The merge
	// point cannot say so when the first arm also ends in a `return`, a `break`
	// or a `continue` - those paths never reach it.
	follow := merge
	if d.reachesArm(whenTrue, whenFalse) {
		follow = whenFalse
	}
	// A `return` (or a `break`) in one of them makes the post-dominator
	// exitBlock while the arms still come back together: `if (a) { .. } else
	// if (b) { .. } else { return; }` merges after the `else if`. The first
	// block both arms reach - without leaving the statement around this one -
	// is where.
	if follow == exitBlock && !d.reachesArm(whenFalse, whenTrue) {
		if common := d.armsMeet(whenTrue, whenFalse, stop); common != exitBlock {
			follow = common
		}
	}
	// Inside a `try` the merge can sit outside the statement: a `return` on one
	// path makes the post-dominator exitBlock, but the arms still come back
	// together where the statement around this one ends.
	if follow == exitBlock && stop != exitBlock &&
		(d.reachesArm(whenTrue, stop) || d.reachesArm(whenFalse, stop)) {
		follow = stop
	}
	// Or on a loop's edge: a `continue` copied out of a `try` inside a loop
	// makes the post-dominator the loop's update, past the end of the `try`.
	// A `continue` or a `break` is a way out, not a merge: where the arms meet
	// short of the edge is the end, or the end of the statement around this one.
	if follow != exitBlock && stop != exitBlock && follow != stop && d.onLoopEdge(follow) {
		if common := d.armsMeet(whenTrue, whenFalse, stop); common != exitBlock {
			follow = common
		} else if d.reachesArm(whenTrue, stop) || d.reachesArm(whenFalse, stop) {
			follow = stop
		}
	}
	// `if (c) return x;` has no merge point. Both arms leave the method - every
	// path does, since a block that runs off the end is rejected - so the arm
	// that branches is the whole statement and the other one is what follows it,
	// at the same level rather than inside an `else`.
	if follow == exitBlock {
		// The arm still ends where the statement around it does: `stop` is the
		// end of the `try` or the loop body this `if` sits in, not always the
		// method.
		d.pc = d.armPc(b, taken, whenTrue)
		exiting, err := d.capture(func() error { return d.structure(whenTrue, stop) })
		if err != nil {
			return 0, err
		}
		d.pushIf(b, taken, condition, exiting, nil)
		d.pc = d.armPc(b, taken, whenFalse)
		return whenFalse, nil
	}
	d.pc = d.armPc(b, taken, whenTrue)
	thenStatements, err := d.capture(func() error { return d.structure(whenTrue, follow) })
	if err != nil {
		return 0, err
	}
	d.pc = d.armPc(b, taken, whenFalse)
	elseStatements, err := d.capture(func() error { return d.structure(whenFalse, follow) })
	if err != nil {
		return 0, err
	}
	if len(thenStatements) == 0 && len(elseStatements) > 0 {
		d.pushIf(b, taken, negate(condition), elseStatements, nil)
		return follow, nil
	}
	d.pushIf(b, taken, condition, thenStatements, elseStatements)
	return follow, nil
}

// armPc is where an arm that is only a `break` or a `continue` is written, so
// that its line is the jump's (stmt.Pc): at the `goto` among the tests folded
// into the condition that jumps there - the one source wrote - and else at the
// branch that ends b, not wherever the arm before it ended.
func (d *bodyDecompiler) armPc(b *block, taken []int, arm int) int {
	for _, start := range taken {
		if one := d.blocks[start]; one != nil && one.Kind == blockGoto && len(one.Successors) > 0 && one.Successors[0] == arm {
			return one.Instructions[len(one.Instructions)-1].Pc + 1
		}
	}
	return b.Instructions[len(b.Instructions)-1].Pc + 1
}

// pushIf writes an `if` after its arms, at the branch that ends b; taken are
// the blocks of the tests folded into its condition.
func (d *bodyDecompiler) pushIf(b *block, taken []int, condition expr, thenStatements, elseStatements []stmt) {
	d.pc = b.Instructions[len(b.Instructions)-1].Pc + 1
	if asserted, message, ok := assertFromIf(condition, thenStatements); ok {
		// Registered like any other condition, not rendered on the spot: a
		// variable in it can still be retyped, and then the statement is
		// written again from the expression.
		d.emitCondition(asserted, taken, func(text string) string { return "assert " + text + message + ";" })
		// The arm that threw is gone, so what the `else` held is simply what
		// follows the assert.
		*d.current = append(*d.current, elseStatements...)
		return
	}
	d.emitCondition(condition, taken, ifWrap)
	*d.current = append(*d.current, stmt{Nested: &thenStatements})
	if len(elseStatements) > 0 {
		d.emit("} else {")
		*d.current = append(*d.current, stmt{Nested: &elseStatements})
	}
	d.emit("}")
}

// jump is a conditional branch, once the tests that belong with it are folded in.
type jump struct {
	Condition   expr
	Target      int
	Fallthrough int
}

// jumpConditionOf reports the condition under which b's branch is taken, with
// any further tests that belong to the same source condition folded in: javac
// lays a short-circuit out as a chain of branches that share their outcomes. The
// blocks folded away are appended to taken, for the caller to account for.
func (d *bodyDecompiler) jumpConditionOf(b *block, taken *[]int, folded map[int]bool) (jump, error) {
	inChain := folded
	if inChain == nil {
		inChain = map[int]bool{b.Start: true}
	}
	condition, err := d.branchExpr(b.Instructions[len(b.Instructions)-1])
	if err != nil {
		return jump{}, err
	}
	target, fallthrough_ := b.Successors[1], b.Successors[0]
	for {
		merged := false
		// The shortest fold first: a test that carries its own chain may not line
		// up with this one, while the single branch at its head does.
		for _, deep := range []bool{false, true} {
			// A test on the *fallthrough* path shares an outcome with this one:
			// `a || b` when both jump to the same place, `a || !b` when the
			// second falls into where the first jumped.
			onFall, found, undo, bind, err := d.chainFrom(fallthrough_, target, taken, inChain, deep, condition)
			if err != nil {
				return jump{}, err
			}
			if found {
				onFall = d.landedOn(onFall, target, taken, inChain)
				if onFall.Target == target || onFall.Fallthrough == target {
					second := onFall.Condition
					if onFall.Target != target {
						second = negate(second)
					}
					if bind != nil {
						bindPattern(&condition, bind.Term, bind.Name)
					}
					condition = logicalExpr(logicOr, condition, second)
					if onFall.Target == target {
						fallthrough_ = onFall.Fallthrough
					} else {
						fallthrough_ = onFall.Target
					}
					merged = true
					break
				}
				undo()
			}
			// A test on the *target* path: landing on the fallthrough now means
			// either this branch was not taken, or the second one sent us there.
			onTarget, found, undo, bind, err := d.chainFrom(target, fallthrough_, taken, inChain, deep, condition)
			if err != nil {
				return jump{}, err
			}
			if found {
				onTarget = d.landedOn(onTarget, fallthrough_, taken, inChain)
				if onTarget.Target == fallthrough_ || onTarget.Fallthrough == fallthrough_ {
					second := onTarget.Condition
					jumpsBack := onTarget.Target == fallthrough_
					if !jumpsBack {
						second = negate(second)
					}
					if bind != nil {
						bindPattern(&condition, bind.Term, bind.Name)
					}
					condition = logicalExpr(logicOr, negate(condition), second)
					target = fallthrough_
					if jumpsBack {
						fallthrough_ = onTarget.Fallthrough
					} else {
						fallthrough_ = onTarget.Target
					}
					merged = true
					break
				}
				undo()
			}
		}
		if !merged {
			// No test shares one outcome with this one; it may still choose
			// between two tests that share both.
			chosen, found, err := d.conditionTernary(condition, target, fallthrough_, taken, inChain)
			if err != nil {
				return jump{}, err
			}
			if !found {
				return jump{Condition: condition, Target: target, Fallthrough: fallthrough_}, nil
			}
			condition, target, fallthrough_ = chosen.Condition, chosen.Target, chosen.Fallthrough
		}
	}
}

// conditionTernary folds a conditional used as a test - `if (e == null ?
// end != null : !e.equals(end))`, `a && (p ? x : y)`: each way out of the
// test runs into a test of its own, and those two end in the same two
// places. The `goto` javac jumps over the other arm with is part of it. The
// arms are speculative: they are taken back when they do not line up, with
// the names a lambda in them took.
func (d *bodyDecompiler) conditionTernary(condition expr, target, fallthrough_ int, taken *[]int, folded map[int]bool) (jump, bool, error) {
	depth := len(d.stack)
	for _, deep := range []bool{false, true} {
		namesBefore := maps.Clone(d.names)
		var undos []func()
		back := func() {
			for i := len(undos) - 1; i >= 0; i-- {
				undos[i]()
			}
			maps.DeleteFunc(d.names, func(name string, _ bool) bool { return !namesBefore[name] })
		}
		arm := func(start, other int) (jump, bool, error) {
			d.speculating++
			d.choosing++
			defer func() { d.speculating--; d.choosing-- }()
			test, found, undo, bind, err := d.chainFrom(start, other, taken, folded, deep, condition)
			if err != nil || !found {
				return jump{}, false, err
			}
			undos = append(undos, undo)
			return test, bind == nil && len(d.stack) == depth, nil
		}
		whenFalse, found, err := arm(fallthrough_, target)
		if err != nil {
			return jump{}, false, err
		}
		if !found {
			back()
			continue
		}
		// With the first arm folded, folded tests are all that reach where it
		// ends, and a deep second arm would fold that in as well.
		ends := map[int]bool{}
		maps.Copy(ends, d.armEnds)
		for _, end := range []int{whenFalse.Target, whenFalse.Fallthrough} {
			landed, _ := d.landing(end, folded)
			ends[landed] = true
		}
		armEnds := d.armEnds
		d.armEnds = ends
		whenTrue, found, err := arm(target, fallthrough_)
		d.armEnds = armEnds
		if err != nil {
			return jump{}, false, err
		}
		if !found {
			back()
			continue
		}
		var hops []int
		land := func(start int) int {
			landed, hop := d.landing(start, folded)
			if hop >= 0 {
				hops = append(hops, hop)
			}
			return landed
		}
		yes, no := land(whenFalse.Target), land(whenFalse.Fallthrough)
		trueYes, trueNo := land(whenTrue.Target), land(whenTrue.Fallthrough)
		second := whenTrue.Condition
		if trueYes != yes {
			second = negate(second)
			trueYes, trueNo = trueNo, trueYes
		}
		// javac tests the condition source wrote and jumps to the second arm
		// when it does not hold: the arm it falls into is the first.
		choice := negate(condition)
		value, ok := ternaryExpr(choice, whenFalse.Condition, second)
		if !ok || trueYes != yes || trueNo != no || yes == no || folded[yes] || folded[no] {
			back()
			continue
		}
		if value.Arms != nil {
			value.Choice = &choice
		}
		for _, hop := range hops {
			folded[hop] = true
			*taken = append(*taken, hop)
		}
		return jump{Condition: value, Target: yes, Fallthrough: no}, true, nil
	}
	return jump{}, false, nil
}

// landing is where start leads, past a lone `goto` that only the folded tests
// reach - the jump javac ends the first arm of a conditional used as a test
// with - and that goto, or -1.
func (d *bodyDecompiler) landing(start int, folded map[int]bool) (int, int) {
	b := d.blocks[start]
	if b != nil && b.Kind == blockGoto && len(b.Instructions) == 1 && !d.visited[start] && !folded[start] &&
		d.predecessorsOf(start, folded) == 0 {
		return b.Successors[0], start
	}
	return start, -1
}

// landedOn is test with an outcome that reaches shared through such a
// `goto` taken as reaching it directly, and the goto folded with the test:
// `c ? a || b : d` ends a's chain there. Only in an arm: elsewhere the goto
// is a statement's own.
func (d *bodyDecompiler) landedOn(test jump, shared int, taken *[]int, folded map[int]bool) jump {
	if d.choosing == 0 || test.Target == shared || test.Fallthrough == shared {
		return test
	}
	for _, outcome := range []*int{&test.Target, &test.Fallthrough} {
		if landed, hop := d.landing(*outcome, folded); hop >= 0 && landed == shared {
			*outcome = shared
			folded[hop] = true
			*taken = append(*taken, hop)
			break
		}
	}
	return test
}

// chainFrom reports the branch start amounts to once its own chain is folded, or
// nothing when it is not a test that belongs to this condition. It is
// speculative: undo puts everything back when the outcomes do not line up -
// shared is the outcome the fold has to have in common with the test before it.
func (d *bodyDecompiler) chainFrom(
	start, shared int,
	taken *[]int,
	folded map[int]bool,
	deep bool,
	condition expr,
) (jump, bool, func(), *patternBinding, error) {
	next := d.blocks[start]
	if next == nil || next.Kind != blockConditional {
		return jump{}, false, nil, nil, nil
	}
	// A type pattern binds its variable at the head of the block the test
	// guards: the cast and the store are javac's, and `o instanceof X x` is
	// what source wrote in front of the rest of the condition.
	steps, bind := next.Instructions, (*patternBinding)(nil)
	if !isArmBlock(next) {
		found, ok := d.bindingAt(next, condition)
		if !ok {
			return jump{}, false, nil, nil, nil
		}
		rest := &block{Start: next.Start, Instructions: steps[3:], Kind: next.Kind, Successors: next.Successors}
		if len(rest.Instructions) == 0 || !isArmBlock(rest) {
			return jump{}, false, nil, nil, nil
		}
		steps, bind = steps[3:], found
	}
	if folded[start] || d.visited[start] || d.armEnds[start] {
		return jump{}, false, nil, nil, nil
	}
	// An assignment used as a value is a term too - `a == null || (b =
	// a.get()) == null` - but running it declares and assigns the variable,
	// which undo cannot take back. So a test that stores is only folded where
	// the fold stays: on its own, not under a chain or a ternary that may still
	// be undone, sharing the outcome asked for, and with no call in it that
	// returns nothing, which would be a statement.
	if !isConditionBlock(&block{Instructions: steps}) &&
		(deep || d.speculating > 0 || !containsInt(next.Successors, shared) || d.callsAVoidMethod(steps)) {
		return jump{}, false, nil, nil, nil
	}
	// A loop's own test is a statement, not a term of the condition in front of it.
	if d.isLoopEdge(start) {
		return jump{}, false, nil, nil, nil
	}
	// Nothing outside the chain may reach it, or folding would skip a path in.
	if d.predecessorsOf(start, folded) != 0 {
		return jump{}, false, nil, nil, nil
	}
	boundBefore := len(d.bound)
	if bind != nil && !d.bindLocal(bind, next, steps[0].Pc) {
		return jump{}, false, nil, nil, nil
	}
	stackBefore, pcBefore := append([]expr(nil), d.stack...), d.pc
	statementsBefore := len(*d.current)
	takenCount := len(*taken)
	foldedBefore := make([]int, 0, len(folded))
	for at := range folded {
		foldedBefore = append(foldedBefore, at)
	}
	folded[start] = true
	*taken = append(*taken, start)
	last := steps[len(steps)-1]
	if err := d.runInstructions(steps[:len(steps)-1], last.Pc, start); err != nil {
		return jump{}, false, nil, nil, err
	}
	var folded_ jump
	var err error
	if deep {
		d.speculating++
		folded_, err = d.jumpConditionOf(next, taken, folded)
		d.speculating--
	} else {
		var test expr
		test, err = d.branchExpr(last)
		folded_ = jump{Condition: test, Target: next.Successors[1], Fallthrough: next.Successors[0]}
	}
	if err != nil {
		return jump{}, false, nil, nil, err
	}
	undo := func() {
		d.stack, d.pc = stackBefore, pcBefore
		*d.current = (*d.current)[:statementsBefore]
		*taken = (*taken)[:takenCount]
		// Every pattern this fold declared a variable for goes back, its own
		// and the ones the folds under it made: a rolled-back fold must leave
		// no trace, or the slot stays taken and the attempt that is kept finds
		// nothing left to bind.
		//
		// What the run learned about the types of locals stays (retype,
		// settle, usedAsNumber, usedAsArray): it is what these instructions
		// say wherever the block is written, about the same variables, as
		// only the condition reaches it and no store is folded under
		// speculation. Text written against an older type is rendered again
		// (renderCondition) or refused (frozenCondition) - see GO-PATTERNS.md,
		// "Speculative recursion".
		d.unbindFrom(boundBefore)
		for at := range folded {
			delete(folded, at)
		}
		for _, at := range foldedBefore {
			folded[at] = true
		}
	}
	// A statement means the block did more than compute a value - a call whose
	// result is dropped, say - and folding it into a condition would move it.
	if len(*d.current) != statementsBefore {
		undo()
		return jump{}, false, nil, nil, nil
	}
	return folded_, true, undo, bind, nil
}

// callsAVoidMethod reports whether one of the instructions calls a method
// that returns nothing, a constructor aside: such a call is a statement.
func (d *bodyDecompiler) callsAVoidMethod(instructions []Instruction) bool {
	for _, one := range instructions {
		descriptor := ""
		switch {
		case invokes[one.Mnemonic]:
			ref, ok := PoolMemberRef(d.classFile.Pool, uint16(one.Arg))
			if !ok {
				return true
			}
			if ref.Name == "<init>" {
				continue
			}
			descriptor = ref.Descriptor
		case one.Mnemonic == "invokedynamic":
			entry := PoolAt(d.classFile.Pool, uint16(one.Arg))
			if entry == nil || entry.Tag != TagInvokeDynamic {
				return true
			}
			_, typ, ok := PoolNameAndType(d.classFile.Pool, entry.NameAndType)
			if !ok {
				return true
			}
			descriptor = typ
		default:
			continue
		}
		if strings.HasSuffix(descriptor, ")V") {
			return true
		}
	}
	return false
}

// patternBinding is the variable a type pattern binds, found in the block the
// `instanceof` guards: javac writes `o instanceof X x` as the test, then the
// cast and the store of x at the head of the block the test falls into.
type patternBinding struct {
	Term string
	Type string
	Name string
	Slot int
	// Skipped are javac's cast and store a conditional's arm left out, which
	// go back in with the variable.
	Skipped []int
}

// bindingAt reports the type pattern the head of b binds, against the test
// condition already written. The test has to be the one and only `instanceof`
// of that type on that value in the condition so far: more than one and which
// of them binds is not something the bytecode still says.
func (d *bodyDecompiler) bindingAt(b *block, condition expr) (*patternBinding, bool) {
	if len(b.Instructions) < 4 {
		return nil, false
	}
	load, cast, store := b.Instructions[0], b.Instructions[1], b.Instructions[2]
	if !strings.HasPrefix(load.Mnemonic, "aload") || cast.Mnemonic != "checkcast" ||
		!strings.HasPrefix(store.Mnemonic, "astore") {
		return nil, false
	}
	typ := typeName(orDefault(PoolClassName(d.classFile.Pool, uint16(cast.Arg))), d.scope())
	source, err := d.local(slotOf(load), load.Pc, "", false)
	if err != nil || source == nil {
		return nil, false
	}
	var found *patternTest
	seen := 0
	var walk func(value *expr)
	walk = func(value *expr) {
		if value == nil {
			return
		}
		if value.Pattern != nil && value.Pattern.Type == typ && value.Pattern.Operand == source.Name {
			found, seen = value.Pattern, seen+1
		}
		if value.Logic != nil {
			walk(value.Logic.Left)
			walk(value.Logic.Right)
		}
	}
	walk(&condition)
	if seen != 1 || strings.Count(condition.Text, found.Term) != 1 {
		return nil, false
	}
	// The slot the pattern binds has to be a new variable: one javac already
	// put something else in is not the pattern's.
	slot := slotOf(store)
	if _, taken := d.locals[slot]; taken {
		return nil, false
	}
	return &patternBinding{Term: found.Term, Type: typ, Slot: slot}, true
}

// bindLocal declares the variable a type pattern binds. The pattern is the
// declaration, so nothing is hoisted for it.
func (d *bodyDecompiler) bindLocal(bind *patternBinding, b *block, pc int) bool {
	bound, err := d.local(bind.Slot, pc, bind.Type, true)
	if err != nil || bound == nil {
		return false
	}
	// Its type is the one the pattern names - what source declared.
	bound.Declared, bound.FromPattern, bound.Binding, bound.Authoritative = true, true, b.Start, true
	bound.StoreBlocks[b.Start] = true
	bind.Name = bound.Name
	d.bound = append(d.bound, bind)
	return true
}

// unbindFrom takes back the pattern variables declared since mark, for a fold
// that is being rolled back. Without it the slot stays taken and the next
// attempt at the same block - the one that is kept - finds no variable to bind.
func (d *bodyDecompiler) unbindFrom(mark int) {
	for _, one := range d.bound[mark:] {
		delete(d.locals, one.Slot)
		delete(d.names, one.Name)
		for _, pc := range one.Skipped {
			delete(d.skipped, pc)
		}
	}
	d.bound = d.bound[:mark]
}

// withOwnNodes copies the logical nodes and pattern tests under value, which
// bindPattern otherwise writes into wherever else they are held.
func withOwnNodes(value expr) expr {
	if value.Pattern != nil {
		pattern := *value.Pattern
		value.Pattern = &pattern
	}
	if value.Logic != nil {
		logic := *value.Logic
		for _, side := range []**expr{&logic.Left, &logic.Right} {
			if *side != nil {
				copied := withOwnNodes(**side)
				*side = &copied
			}
		}
		value.Logic = &logic
	}
	return value
}

// bindPattern writes the variable a type pattern binds into the test it belongs
// to, wherever that test reads - the condition's own text and every logical
// node under it keep a rendering of their own.
func bindPattern(value *expr, term, name string) {
	if value == nil {
		return
	}
	if strings.Count(value.Text, term) == 1 {
		value.Text = strings.Replace(value.Text, term, term+" "+name, 1)
	}
	if value.Pattern != nil && value.Pattern.Term == term {
		value.Pattern.Term += " " + name
	}
	if value.Logic != nil {
		bindPattern(value.Logic.Left, term, name)
		bindPattern(value.Logic.Right, term, name)
	}
}

func (d *bodyDecompiler) predecessorsOf(start int, ignore map[int]bool) int {
	count := 0
	for _, b := range d.blocks {
		if ignore[b.Start] {
			continue
		}
		for _, successor := range b.Successors {
			if successor == start {
				count++
				break
			}
		}
	}
	return count
}

// branchExpr reports the source condition a branch instruction tests, with its
// operands popped.
func (d *bodyDecompiler) branchExpr(instruction Instruction) (expr, error) {
	mnemonic := instruction.Mnemonic
	if mnemonic == "ifnull" || mnemonic == "ifnonnull" {
		value, err := d.pop()
		if err != nil {
			return expr{}, err
		}
		op := "!="
		if mnemonic == "ifnull" {
			op = "=="
		}
		return compareExpr(value, op, primary("null", "java.lang.Object")), nil
	}
	if mnemonic == "if_acmpeq" || mnemonic == "if_acmpne" {
		right, err := d.pop()
		if err != nil {
			return expr{}, err
		}
		left, err := d.pop()
		if err != nil {
			return expr{}, err
		}
		op := "!="
		if mnemonic == "if_acmpeq" {
			op = "=="
		}
		return compareExpr(left, op, right), nil
	}
	suffix := strings.TrimPrefix(strings.Replace(mnemonic, "if_icmp", "if", 1), "if")
	op, ok := comparisons[suffix]
	if !ok {
		return expr{}, bail("unsupported branch %s", mnemonic)
	}
	if strings.HasPrefix(mnemonic, "if_icmp") {
		right, err := d.pop()
		if err != nil {
			return expr{}, err
		}
		left, err := d.pop()
		if err != nil {
			return expr{}, err
		}
		// `==` and `!=` are the only comparisons a boolean takes; on one, both
		// sides are booleans and a materialized one keeps its own text.
		if op == "==" || op == "!=" {
			if left, err = d.provenBoolean(left, right); err != nil {
				return expr{}, err
			}
			if right, err = d.provenBoolean(right, left); err != nil {
				return expr{}, err
			}
			if l, r, ok := booleanOperands(left, right); ok {
				return compareExpr(l, op, r), nil
			}
		}
		// A variable whose type is still open beside a materialized condition
		// is `b == (x > 3)` as much as `n == (x > 3 ? 1 : 0)`, and the text has
		// to be one of them now.
		if op == "==" || op == "!=" {
			for _, pair := range [2][2]expr{{left, right}, {right, left}} {
				if entry, ok := d.byName[pair[0].Text]; ok && !entry.Authoritative && pair[1].AsInt != "" {
					return expr{}, bail("a variable compared with a materialized boolean")
				}
			}
		}
		// Not a comparison of two booleans, then: both sides are numbers -
		// unless one side is the `0`/`1` a boolean may still turn out to be
		// compared with.
		if (op != "==" && op != "!=") || (!erasedBoolean(left) && !erasedBoolean(right)) {
			if err := d.usedAsNumber(left); err != nil {
				return expr{}, err
			}
			if err := d.usedAsNumber(right); err != nil {
				return expr{}, err
			}
		}
		return compareExpr(numeric(left), op, numeric(right)), nil
	}
	value, err := d.popRaw()
	if err != nil {
		return expr{}, err
	}
	// `lcmp`/`fcmpl`/`dcmpg` only exist to feed one of these: what source wrote
	// is the comparison of their two operands.
	if pair := value.Compared; pair != nil {
		if pair.OnNaN == 0 {
			return compareExpr(pair.Left, op, pair.Right), nil
		}
		// The branch is taken on NaN when what the fcmp/dcmp yields for it
		// passes the test: no comparison is true then, but the negation of
		// the flipped one is (`dcmpg; ifge` is `!(x < y)`).
		less := op == "<" || op == "<="
		if (less || op == ">" || op == ">=") && less == (pair.OnNaN < 0) {
			return notExpr(unorderedCompare(pair.Left, flippedComparison[op], pair.Right)), nil
		}
		return unorderedCompare(pair.Left, op, pair.Right), nil
	}
	if value.Type == "boolean" && (op == "==" || op == "!=") {
		if op == "!=" {
			return value, nil
		}
		return negate(value), nil
	}
	// `ifeq` is how a boolean is tested too; an ordering is a number's alone.
	if op != "==" && op != "!=" {
		if err := d.usedAsNumber(value); err != nil {
			return expr{}, err
		}
	}
	return compareExpr(numeric(value), op, intLiteral(0)), nil
}

// tryTernary writes the two arms of a branch as `condition ? a : b`, when both
// are side-effect-free and leave one value behind - which is how javac writes a
// conditional expression, and how a boolean ends up in a variable.
func (d *bodyDecompiler) tryTernary(condition expr, whenTrue, whenFalse, follow int) (expr, bool, error) {
	consumed := []int{}
	before, pcBefore := append([]expr(nil), d.stack...), d.pc
	statements := d.current
	statementsBefore := len(*statements)
	boundBefore := len(d.bound)
	// A switch expression in an arm marks the blocks it took as it goes.
	visitedBefore := maps.Clone(d.visited)
	d.speculating++
	value, found, err := d.armValues(condition, whenTrue, whenFalse, follow, &consumed)
	d.speculating--
	if err != nil {
		return expr{}, false, err
	}
	// A statement means an arm did more than compute a value - a call whose
	// result is dropped, say - and it would end up in front of the `?:`.
	if !found || len(*statements) != statementsBefore {
		// An arm may have consumed values that were already on the stack, so the
		// depth alone does not put it back.
		d.stack, d.pc = before, pcBefore
		*statements = (*statements)[:statementsBefore]
		d.unbindFrom(boundBefore)
		d.visited = visitedBefore
		return expr{}, false, nil
	}
	for _, start := range consumed {
		d.visited[start] = true
	}
	return value, true, nil
}

func (d *bodyDecompiler) armValues(
	condition expr,
	whenTrue, whenFalse, follow int,
	consumed *[]int,
) (expr, bool, error) {
	// `o instanceof X x ? x.f() : ..`: javac's cast and store of x open the
	// arm the test guards, and the pattern in the condition is what declares
	// it. The caller takes the variable back with everything else when the
	// conditional does not fold.
	if b := d.blocks[whenTrue]; b != nil && !d.visited[whenTrue] {
		if bind, ok := d.bindingAt(b, condition); ok && d.bindLocal(bind, b, b.Instructions[3].Pc) {
			if d.skipped == nil {
				d.skipped = map[int]bool{}
			}
			for _, one := range b.Instructions[:3] {
				d.skipped[one.Pc] = true
				bind.Skipped = append(bind.Skipped, one.Pc)
			}
			// The condition's nodes are shared with whoever tries the branch
			// next, as a statement, when this does not fold: the name goes
			// into a copy of its own.
			condition = withOwnNodes(condition)
			bindPattern(&condition, bind.Term, bind.Name)
		}
	}
	thenValue, found, err := d.valueOfRegion(whenTrue, follow, consumed)
	if err != nil || !found {
		return expr{}, false, err
	}
	elseValue, found, err := d.valueOfRegion(whenFalse, follow, consumed)
	if err != nil || !found {
		return expr{}, false, err
	}
	// `c ? 1 : 0` is a boolean that javac erased to an int; source wrote the
	// condition itself.
	if thenValue.Text == "1" && elseValue.Text == "0" {
		return materializedBoolean(condition, condition, "1"), true, nil
	}
	if thenValue.Text == "0" && elseValue.Text == "1" {
		return materializedBoolean(negate(condition), condition, "0"), true, nil
	}
	value, ok := ternaryExpr(condition, thenValue, elseValue)
	if !ok {
		return expr{}, false, nil
	}
	// `c ? x : (a < b ? 1 : 0)`: a boolean arm beside an int one is written as
	// the int javac made of it, so a variable in the other arm is read as a
	// number. Found a boolean later, it would need the conditional over
	// booleans, which its retype cannot write.
	if (thenValue.Type == "boolean") != (elseValue.Type == "boolean") {
		for _, arm := range []expr{thenValue, elseValue} {
			if arm.Type != "boolean" {
				if err := d.usedAsNumber(arm); err != nil {
					return expr{}, false, err
				}
			}
		}
	}
	// The condition is kept for a retype to render the conditional again.
	if value.Arms != nil {
		value.Choice = &condition
	}
	return value, true, nil
}

// valueOfRegion reports the blocks from start to follow as a single value:
// either one side-effect-free block that leaves it on the stack, or - because a
// short-circuit nests them - another branch whose arms are values themselves.
func (d *bodyDecompiler) valueOfRegion(start, follow int, consumed *[]int) (expr, bool, error) {
	stores := d.armStores
	d.armStores = false
	b := d.blocks[start]
	if b == nil {
		return expr{}, false, nil
	}
	// A block the two arms share (the merge of a `||`) is taken twice, so it may
	// only be one that has no side effects - then evaluating it twice is the
	// same value twice. An arm of its own may call something. What a case label
	// has taken over is not part of either shape.
	shape := d.withoutSkipped(b)
	if b.Kind != blockSwitch && !isPureBlock(shape) &&
		(containsInt(*consumed, start) || !isArmBlock(shape) && (!stores || !isStoringArmBlock(shape))) {
		return expr{}, false, nil
	}
	if d.isLoopEdge(start) {
		return expr{}, false, nil
	}
	// A block already emitted as a statement cannot also be a value; one that two
	// arms of the same expression share (the merge of a `||`) is fine - it has no
	// side effects, so evaluating it twice is the same value twice.
	if d.visited[start] {
		return expr{}, false, nil
	}
	terminator := b.Instructions[len(b.Instructions)-1]
	if b.Kind == blockConditional {
		follow_, ok := d.followOf[start]
		// A conditional that comes back together before the region ends is an
		// operand of what the rest of the region computes - `new X(b ? A : B)`
		// as an arm: its value goes on the stack, and the blocks after its
		// merge take it with whatever went on before it.
		if ok && follow_ > start && follow_ < follow {
			entry := len(d.stack)
			head, found, err := d.valueOfRegion(start, follow_, consumed)
			if err != nil || !found {
				return expr{}, false, err
			}
			d.push(head)
			for at := follow_; at != follow; {
				tail := d.blocks[at]
				// Another one that comes back together inside the region is the
				// next operand: `(a ? x : y) + (b ? z : w)`.
				if merge, ok := d.followOf[at]; ok && tail != nil && tail.Kind == blockConditional && merge > at && merge < follow {
					operand, found, err := d.valueOfRegion(at, merge, consumed)
					if err != nil || !found {
						return expr{}, false, err
					}
					d.push(operand)
					at = merge
					continue
				}
				if tail == nil || tail.Kind == blockConditional || tail.Kind == blockSwitch || len(tail.Successors) != 1 ||
					tail.Successors[0] <= at || tail.Successors[0] > follow || d.isLoopEdge(at) || d.visited[at] ||
					containsInt(*consumed, at) || !isArmBlock(d.withoutSkipped(tail)) {
					return expr{}, false, nil
				}
				body := tail.Instructions
				if tail.Kind == blockGoto {
					body = body[:len(body)-1]
				}
				if err := d.runInstructions(body, endOf(tail), at); err != nil {
					return expr{}, false, err
				}
				*consumed = append(*consumed, at)
				at = tail.Successors[0]
			}
			if len(d.stack) != entry+1 {
				return expr{}, false, nil
			}
			value, err := d.pop()
			return value, err == nil, err
		}
		if !ok || follow_ != follow {
			return expr{}, false, nil
		}
		if err := d.runInstructions(b.Instructions[:len(b.Instructions)-1], terminator.Pc, start); err != nil {
			return expr{}, false, err
		}
		inner, err := d.jumpConditionOf(b, consumed, nil)
		if err != nil {
			return expr{}, false, err
		}
		*consumed = append(*consumed, start)
		condition := negate(inner.Condition)
		armTrue, armFalse := inner.Fallthrough, inner.Target
		if inner.Target < inner.Fallthrough {
			condition = inner.Condition
			armTrue, armFalse = inner.Target, inner.Fallthrough
		}
		return d.armValues(condition, armTrue, armFalse, follow, consumed)
	}
	// A `switch` here is a switch expression nested in this one, and its value
	// is what the region leaves - but only when it is one through and through,
	// writing no statement and ending where this region does.
	if b.Kind == blockSwitch {
		// A statement form that is then thrown away would leave the locals it
		// declared behind, so no local may be written in here - but for the
		// two of javac's lowering of a String, which the fold never writes.
		lowering := map[int]bool{}
		if n := len(b.Instructions); n >= 6 && opBase(b.Instructions[n-6].Mnemonic) == "astore" &&
			opBase(b.Instructions[n-4].Mnemonic) == "istore" {
			lowering[slotOf(b.Instructions[n-6])] = true
			lowering[slotOf(b.Instructions[n-4])] = true
		}
		for at, other := range d.blocks {
			if at < start || at >= follow {
				continue
			}
			for _, one := range other.Instructions {
				if opBase(one.Mnemonic) == "iinc" || (isOneOf(opBase(one.Mnemonic), "ilfda", "store") && !lowering[slotOf(one)]) {
					return expr{}, false, nil
				}
			}
		}
		stackBefore, pcBefore := append([]expr(nil), d.stack...), d.pc
		visitedBefore := maps.Clone(d.visited)
		armsBefore, capturedBefore := len(d.arms), len(d.captured)
		restore := func() {
			d.stack, d.visited, d.arms, d.pc = stackBefore, visitedBefore, d.arms[:armsBefore], pcBefore
			d.captured = d.captured[:capturedBefore]
		}
		d.visited[start] = true
		next := 0
		captured, err := d.capture(func() error {
			body := b.Instructions[d.skip[start]:]
			var folded bool
			var err error
			if next, folded, err = d.stringSwitch(b, body, follow); err != nil || folded || len(lowering) > 0 {
				return err
			}
			if err := d.runInstructions(body[:len(body)-1], terminator.Pc, start); err != nil {
				return err
			}
			next, err = d.switchStatement(b, follow)
			return err
		})
		// What the statement form cannot write is only no value here: the
		// region is still written some other way.
		var reason *notDecompilable
		if errors.As(err, &reason) {
			restore()
			return expr{}, false, nil
		}
		if err != nil {
			return expr{}, false, err
		}
		// javac can end the nested one on a `goto` of its own to this one's end.
		if hop := d.blocks[next]; hop != nil && next != follow && !d.visited[next] && len(hop.Instructions) == 1 &&
			hop.Kind == blockGoto && len(hop.Successors) == 1 && hop.Successors[0] == follow {
			*consumed = append(*consumed, next)
			next = follow
		}
		if next != follow || len(captured) != 0 || len(d.stack) != len(stackBefore)+1 {
			restore()
			return expr{}, false, nil
		}
		*consumed = append(*consumed, start)
		value, err := d.pop()
		return value, true, err
	}
	if len(b.Successors) != 1 || b.Successors[0] != follow {
		return expr{}, false, nil
	}
	before := len(d.stack)
	body := b.Instructions
	if b.Kind == blockGoto {
		body = body[:len(body)-1]
	}
	if err := d.runInstructions(body, endOf(b), start); err != nil {
		return expr{}, false, err
	}
	if len(d.stack) != before+1 {
		return expr{}, false, nil
	}
	*consumed = append(*consumed, start)
	value, err := d.pop()
	if err != nil {
		return expr{}, false, err
	}
	return value, true, nil
}

// withoutSkipped is the block as the shape checks should see it: without the
// instructions a construct has accounted for elsewhere, nor the null checks
// running it drops (withoutNullChecks).
func (d *bodyDecompiler) withoutSkipped(b *block) *block {
	kept := make([]Instruction, 0, len(b.Instructions))
	for _, one := range withoutNullChecks(b.Instructions, d.classFile.Pool) {
		if !d.skipped[one.Pc] {
			kept = append(kept, one)
		}
	}
	if len(kept) == len(b.Instructions) {
		return b
	}
	view := *b
	view.Instructions = kept
	return &view
}

// reachesAvoiding reports whether a path from the entry reaches target without
// passing a store.
func (d *bodyDecompiler) reachesAvoiding(target, slot int, entry *local) bool {
	// A store in the reading block itself comes first: the read is what follows
	// it, so that path is covered.
	if entry.StoreBlocks[target] {
		return false
	}
	// The stores in a branching cleanup's copies are in blocks of their own
	// in the flow graph, which every path through stores.
	flow := d.flowGraph()
	stores := maps.Clone(entry.StoreBlocks)
	for _, pc := range entry.CopyStores {
		stores[d.flowBlockAt(pc)] = true
	}
	// The ways out an exception takes are paths too: a catch beside the one
	// that stores reads what was there before - also from a block that
	// stores, when something in it can throw before it does. A parameter is
	// stored before the first block runs.
	seen := map[int]bool{}
	queue := []int{d.entryPc}
	for len(queue) > 0 {
		at := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if seen[at] || flow[at] == nil {
			continue
		}
		if at == target {
			return true
		}
		seen[at] = true
		if !stores[at] {
			queue = append(queue, flow[at].Successors...)
			continue
		}
		// A parameter's value is there before its block runs.
		late := false
		for i, one := range flow[at].Instructions {
			if at == d.entryPc && entry.Parameter {
				break
			}
			if isOneOf(opBase(one.Mnemonic), "ilfda", "store") && slotOf(one) == slot {
				late = i > 0
				break
			}
		}
		if !late {
			continue
		}
		for _, successor := range flow[at].Successors {
			if !containsInt(d.flowPlain[at].Successors, successor) {
				queue = append(queue, successor)
			}
		}
	}
	return false
}

// sharesRead reports whether the variable's stores and a store to its slot at
// pc flow to one read of the slot - a read reachable from both before another
// store. Two arms of one `if` that assign one variable read it after the join;
// two variables of their own in the slot - one per arm, or a dead one before a
// new one - never reach one read together: javac keeps a variable assigned on
// every path to where it is read. That is the one sign, without a debug table,
// that two stores are one variable.
func (d *bodyDecompiler) sharesRead(entry *local, slot, pc int) bool {
	if d.blocks[d.currentBlock] == nil {
		return false
	}
	return d.sharesReadAt(entry, slot, pc)
}

// sharesReadOrCopies is sharesRead for the store at pc that also asks the
// copies of a finally's cleanup when that is where the store is: the copy
// that is written rethrows and reads nothing after it.
func (d *bodyDecompiler) sharesReadOrCopies(entry *local, slot, pc int) bool {
	if d.sharesRead(entry, slot, pc) {
		return true
	}
	copies, _ := d.finallyCopies(slot, pc+1)
	for _, store := range copies {
		if d.sharesReadAt(entry, slot, store.Pc) {
			return true
		}
	}
	return false
}

// sharesReadAt is sharesRead for the store at pc, which need not be in the
// block being written: a finally's copy is not written at all.
func (d *bodyDecompiler) sharesReadAt(entry *local, slot, pc int) bool {
	theirs := d.readsOfStores(entry, slot, d.blockAt(pc))
	if len(theirs) == 0 {
		return false
	}
	for read := range d.readsAfter(pc, slot) {
		if theirs[read] {
			return true
		}
	}
	return false
}

// readsOfStores is the loads of the slot the variable's stores reach - those
// in the block own aside, which is the store being decided.
func (d *bodyDecompiler) readsOfStores(entry *local, slot, own int) map[int]bool {
	flow := d.flowGraph()
	theirs := map[int]bool{}
	for start := range entry.StoreBlocks {
		if start == own {
			continue
		}
		// The block's stores are its last say about the slot; what follows
		// the block is what they reach.
		stored := d.blocks[start]
		if stored == nil || len(stored.Instructions) == 0 {
			continue
		}
		last := flow[d.flowBlockAt(stored.Instructions[len(stored.Instructions)-1].Pc)]
		if last == nil {
			continue
		}
		for read := range d.readsBeforeStore(last.Successors, slot) {
			theirs[read] = true
		}
	}
	for _, store := range entry.CopyStores {
		for read := range d.readsAfter(store, slot) {
			theirs[read] = true
		}
	}
	return theirs
}

// readsAfter is the loads of the slot that the value stored at pc reaches:
// in its own block of flowGraph after it, and past that block - through its
// handlers too, which what throws before a later store in the block reaches
// with this value.
func (d *bodyDecompiler) readsAfter(pc, slot int) map[int]bool {
	flow := d.flowGraph()
	start := d.flowBlockAt(pc)
	block := flow[start]
	reads := map[int]bool{}
	if block == nil {
		return reads
	}
	for _, instruction := range block.Instructions {
		if instruction.Pc <= pc {
			continue
		}
		base := opBase(instruction.Mnemonic)
		if (isOneOf(base, "ilfda", "load") || base == "iinc") && slotOf(instruction) == slot {
			reads[instruction.Pc] = true
		}
		if isOneOf(base, "ilfda", "store") && slotOf(instruction) == slot {
			var handlers []int
			for _, successor := range block.Successors {
				if !containsInt(d.flowPlain[start].Successors, successor) {
					handlers = append(handlers, successor)
				}
			}
			maps.Copy(reads, d.readsBeforeStore(handlers, slot))
			return reads
		}
	}
	maps.Copy(reads, d.readsBeforeStore(block.Successors, slot))
	return reads
}

// readsBeforeStore is the pcs of the loads of the slot some path from the
// starts reaches before storing to it.
func (d *bodyDecompiler) readsBeforeStore(starts []int, slot int) map[int]bool {
	reads := map[int]bool{}
	seen := map[int]bool{}
	queue := append([]int(nil), starts...)
	for len(queue) > 0 {
		at := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		flow := d.flowGraph()
		if seen[at] || flow[at] == nil {
			continue
		}
		seen[at] = true
		stored := false
		for _, instruction := range flow[at].Instructions {
			base := opBase(instruction.Mnemonic)
			if (isOneOf(base, "ilfda", "load") || base == "iinc") && slotOf(instruction) == slot {
				reads[instruction.Pc] = true
			}
			if isOneOf(base, "ilfda", "store") && slotOf(instruction) == slot {
				stored = true
				break
			}
		}
		if !stored {
			queue = append(queue, flow[at].Successors...)
			continue
		}
		// What throws before the store reaches the handlers with the value
		// from before it.
		for _, successor := range flow[at].Successors {
			if !containsInt(d.flowPlain[at].Successors, successor) {
				queue = append(queue, successor)
			}
		}
	}
	return reads
}

func (d *bodyDecompiler) runInstructions(instructions []Instruction, endPc, blockStart int) error {
	outer := d.currentBlock
	d.currentBlock = blockStart
	err := d.runSteps(instructions, endPc)
	d.currentBlock = outer
	return err
}

func (d *bodyDecompiler) runSteps(steps []Instruction, endPc int) error {
	instructions := withoutNullChecks(steps, d.classFile.Pool)
	if len(d.skipped) > 0 {
		kept := make([]Instruction, 0, len(instructions))
		for _, one := range instructions {
			if !d.skipped[one.Pc] {
				kept = append(kept, one)
			}
		}
		instructions = kept
	}
	for i, instruction := range instructions {
		// A store's variable comes into scope after the store, so the debug table
		// is searched at the next instruction's pc, not the store's own.
		nextPc := endPc
		if i+1 < len(instructions) {
			nextPc = instructions[i+1].Pc
		}
		var previous, next *Instruction
		if i > 0 {
			previous = &instructions[i-1]
		}
		if i+1 < len(instructions) {
			next = &instructions[i+1]
		}
		if err := d.step(instruction, nextPc, previous, next); err != nil {
			return err
		}
	}
	return nil
}

// withoutNullChecks drops the null check javac writes for a qualifying
// instance - `outer.new Inner()`, `outer.super()`, the enclosing instance an
// inner class stores, `x::m` - as `dup; requireNonNull; pop` (`getClass` before
// Java 9). Source has no such statement: the construct it belongs to brings it
// back when compiled.
func withoutNullChecks(instructions []Instruction, pool []*Constant) []Instruction {
	out := make([]Instruction, 0, len(instructions))
	for i := 0; i < len(instructions); i++ {
		// A bound method reference `x::m` checks its receiver the same way, but is
		// written back as a lambda, which checks nothing: that one stays a
		// statement.
		if instructions[i].Mnemonic == "dup" && i+2 < len(instructions) && instructions[i+2].Mnemonic == "pop" &&
			(i+3 >= len(instructions) || instructions[i+3].Mnemonic != "invokedynamic") {
			call := instructions[i+1]
			if call.Mnemonic == "invokestatic" || call.Mnemonic == "invokevirtual" {
				target, ok := PoolMemberRef(pool, uint16(call.Arg))
				check := ok && ((target.Owner == "java/util/Objects" && target.Name == "requireNonNull" &&
					target.Descriptor == "(Ljava/lang/Object;)Ljava/lang/Object;") ||
					(target.Owner == "java/lang/Object" && target.Name == "getClass" &&
						target.Descriptor == "()Ljava/lang/Class;"))
				if check {
					i += 2
					continue
				}
			}
		}
		out = append(out, instructions[i])
	}
	return out
}

func isOneOf(base string, prefixes string, suffix string) bool {
	return len(base) == len(suffix)+1 && strings.HasSuffix(base, suffix) &&
		strings.IndexByte(prefixes, base[0]) >= 0
}

func (d *bodyDecompiler) step(
	instruction Instruction, nextPc int, previous, next *Instruction,
) error {
	mnemonic, pc := instruction.Mnemonic, instruction.Pc
	d.pc = pc + 1
	pool := d.classFile.Pool
	// A pre-increment used as a value waits for the load right after it
	// (prefixedAt): anything else stepped first would leave it out (#96).
	if d.prefixedAt != 0 && d.prefixedAt != pc+1 {
		return bail("an increment whose load does not follow it")
	}

	// Constants.
	switch {
	case mnemonic == "nop":
		return nil
	case mnemonic == "aconst_null":
		d.push(primary("null", "java.lang.Object"))
		return nil
	case strings.HasPrefix(mnemonic, "iconst_"):
		value := 0
		if mnemonic == "iconst_m1" {
			value = -1
		} else {
			value, _ = strconv.Atoi(mnemonic[7:])
		}
		d.push(intLiteral(value))
		return nil
	case strings.HasPrefix(mnemonic, "lconst_"):
		d.push(primary(mnemonic[7:]+"L", "long"))
		return nil
	case strings.HasPrefix(mnemonic, "fconst_"):
		value, _ := strconv.ParseFloat(mnemonic[7:], 32)
		d.push(primary(JavaFloatText(float32(value))+"f", "float"))
		return nil
	case strings.HasPrefix(mnemonic, "dconst_"):
		value, _ := strconv.ParseFloat(mnemonic[7:], 64)
		d.push(primary(JavaDoubleText(value), "double"))
		return nil
	case mnemonic == "bipush" || mnemonic == "sipush":
		d.push(intLiteral(instruction.Arg))
		return nil
	case mnemonic == "ldc" || mnemonic == "ldc_w" || mnemonic == "ldc2_w":
		constant, err := constantExpr(pool, uint16(instruction.Arg), d.scope())
		if err != nil {
			return err
		}
		d.push(constant)
		return nil
	}

	// Loads and stores.
	base := opBase(mnemonic)
	// The monitor of a `synchronized` lives in a synthetic local: source never
	// named it, and reading it back is part of the release, not a statement.
	if mnemonic == "monitorexit" {
		_, err := d.pop()
		return err
	}
	if isOneOf(base, "ilfda", "load") {
		slot := slotOf(instruction)
		if base == "aload" && slices.Contains(d.monitorSlots, slot) {
			d.push(primary("null", "java.lang.Object"))
			return nil
		}
		if base == "aload" && slot == 0 && !d.isStatic {
			d.push(primary("this", d.self()))
			return nil
		}
		target, err := d.local(slot, pc, primitiveOfPrefix[base[0]], false)
		if err != nil {
			return err
		}
		target.Reads++
		if d.prefixedAt == pc+1 {
			d.prefixedAt = 0
			d.push(expr{Text: d.prefixed, Prec: precUnary, Type: target.Type, Effects: true})
			return nil
		}
		d.push(primary(target.Name, target.Type))
		return nil
	}
	if isOneOf(base, "ilfda", "store") {
		// `this` is final in source; a class file may still store over slot 0.
		if !d.isStatic && slotOf(instruction) == 0 {
			return bail("the method assigns to `this`")
		}
		value, err := d.pop()
		if err != nil {
			return err
		}
		// `istore` is what a boolean, char, byte and short are stored with too;
		// when the value knows which one it is, that is the variable's type. A
		// condition javac materialized as `1`/`0` does *not* know: `int x = c ? 1
		// : 0` and `boolean b = c` compile to the same store, so it starts as an
		// int and a use that needs a boolean narrows it (as for a literal).
		fallback := primitiveOfPrefix[base[0]]
		if base == "astore" || (erasedToInt[value.Type] && value.AsInt == "") {
			fallback = value.Type
		}
		// A conditional whose arms differ in type has none this could declare
		// a variable with; only a debug table can say what source wrote.
		if value.Untyped {
			fallback = ""
		}
		// `null` is of every reference type: stored into a variable this store
		// and the variable's flow to one read, it does not begin another one.
		// A variable that has only ever held `null` is of no type yet when the
		// first real value comes: javac chose the overloads, returns and fields
		// its reads go to by the declared type, so a use says what it is, not
		// the value (`Object o = null; o = "s"; use(o)` called `use(Object)`).
		if base == "astore" {
			if existing, ok := d.locals[slotOf(instruction)]; ok && !existing.Authoritative && !primitiveTypeNames[existing.Type] {
				// The same variable, when this store and the variable's flow to a
				// read together; otherwise the slot may be a dead variable's, or
				// another arm's own.
				same := d.sharesReadOrCopies(existing, slotOf(instruction), pc)
				switch {
				case value.Text == "null" && same:
					fallback = existing.Type
				// `Object` is every reference type's bound: a variable that holds
				// one and takes another is an Object, and source declared it so
				// (or the Object it held would not have gone in). The other way
				// round, a variable typed by one arm's value is an Object once the
				// other arm stores one - if nothing has read it as the narrower
				// type yet.
				case existing.Type == "java.lang.Object" && fallback != "" && !onlyNull(existing) && same:
					fallback = existing.Type
				case fallback == "java.lang.Object" && value.Text != "null" && existing.Reads == 0 && same && !d.isOpen(value):
					if err := d.retype(existing, fallback); err != nil {
						return err
					}
				case value.Untyped && existing.Type == "java.lang.Object" && (same || onlyNull(existing)):
					// Whatever the arms' bound is, an Object holds it.
					fallback = existing.Type
				case existing.Type == "java.lang.Object" && (fallback != "java.lang.Object" || d.isOpen(value)) && fallback != "" &&
					onlyNull(existing) && !existing.Open && (same || existing.Reads == 0):
					// The value says what it is, not what the variable was
					// declared: `println(o)` took the `Object` overload where
					// the value is a `char[]`, and a `checkcast` is the value's
					// own. An array is written back all the same - only an
					// array type can be indexed or asked its length - but as a
					// type an `Object` a use asks for still widens.
					switch {
					case strings.HasSuffix(fallback, "]"):
						if err := d.retype(existing, fallback); err != nil {
							return err
						}
						existing.Tentative = true
					default:
						existing.Open = true
						if existing.Asked == "" && value.Cast {
							existing.Asked = fallback
						}
						fallback = existing.Type
					}
				// A type a use asked for holds what the use passed it; another
				// value is one more reason to wait for the uses to agree.
				case existing.Tentative && fallback == existing.Type && same:
					fallback = existing.Type
				case existing.Tentative && fallback != "" && !primitiveTypeNames[fallback] && same && d.isOpen(value):
					fallback = existing.Type
				// Two reference types with a bound this cannot compute: one
				// variable, its type open until a use says. The reads so far were
				// bare names, which read the same whatever it turns out to be; a
				// checkcast on a value says what the value is, not the variable.
				case fallback != "" && fallback != existing.Type && existing.Type != "java.lang.Object" && value.Text != "null" &&
					!primitiveTypeNames[fallback] && !strings.HasSuffix(fallback, "]") && !strings.HasSuffix(existing.Type, "]") && same:
					// A use before this store already said: a member called on
					// it names the class exactly, an argument or return a bound.
					switch {
					case existing.Owner != "":
						if err := d.settle(existing, typeName(existing.Owner, d.scope()), false); err != nil {
							return err
						}
					case existing.Asked != "":
						if err := d.settle(existing, existing.Asked, true); err != nil {
							return err
						}
					default:
						if err := d.retype(existing, "java.lang.Object"); err != nil {
							return err
						}
						existing.Open = true
						existing.Tentative = false
					}
					fallback = existing.Type
				}
			}
		}
		// A `1`/`0` - or a condition javac materialized as one - stored into a
		// variable that is a boolean is a boolean: `w = !w` in a loop is the
		// same variable, and splitting it would leave every earlier read on a
		// stale one. Where the slot really was reused for an int, the int's
		// first use as a number says so. A variable the debug table typed needs
		// none of this: in its range the table's type wins, and past it the
		// slot is free.
		if fallback == "int" && erasedBoolean(value) {
			if existing, ok := d.locals[slotOf(instruction)]; ok && existing.Type == "boolean" && !existing.Authoritative {
				fallback = "boolean"
			}
		}
		// The same for a char, byte or short: a literal that fits is one of
		// theirs. And the other way round - a variable that has only held such
		// literals, and was never read, takes the type of the first value that
		// knows its own: `c = 'a'` in one arm and `c = s.charAt(0)` in the other
		// are one variable, whichever arm comes first.
		if fallback == "int" && isIntegerText(value.Text) {
			if existing, ok := d.locals[slotOf(instruction)]; ok && !existing.Authoritative &&
				literalFits(value.Text, existing.Type) {
				fallback = existing.Type
			}
		}
		if erasedToInt[fallback] && !erasedBoolean(value) {
			if existing, ok := d.locals[slotOf(instruction)]; ok && !existing.Authoritative &&
				existing.Type == "int" && existing.Reads == 0 && len(existing.Writes) > 0 && allLiteralsFit(existing, fallback) {
				if err := d.retype(existing, fallback); err != nil {
					return err
				}
				existing.Guessed = fallback != "boolean"
			}
		}
		// A variable still in use is not split: a store of a different type
		// into one this store and its earlier ones flow to a read together is
		// the same variable. A char, byte or short stored into an int widens
		// as it would in source; an int stored into a guessed char, byte or
		// short says the guess was wrong, and the variable an int all along.
		if existing, ok := d.locals[slotOf(instruction)]; ok && !existing.Authoritative && existing.Origin == nil &&
			fallback != "" && fallback != existing.Type && d.sharesReadOrCopies(existing, slotOf(instruction), pc) {
			switch {
			case existing.Type == "int" && erasedToInt[fallback] && fallback != "boolean":
				fallback = "int"
			case existing.Guessed && fallback == "int":
				if err := d.retype(existing, "int"); err != nil {
					return err
				}
				existing.Guessed = false
				fallback = "int"
			default:
				return bail("a variable that holds values of different types")
			}
		}
		// A value that is an int and nothing else - a call that returns one, an
		// arithmetic result, a parameter - makes the variable one: not a `1`/`0`
		// a boolean was erased to, and not another variable whose own type is
		// still open.
		source, isLocal := d.byName[value.Text]
		if base == "istore" && value.Type == "int" && !erasedBoolean(value) &&
			(!isLocal || source.Authoritative) {
			target, err := d.local(slotOf(instruction), nextPc, fallback, true)
			if err != nil {
				return err
			}
			target.Numeric = true
		}
		// And one that is a boolean and nothing else makes it one.
		if base == "istore" && value.Type == "boolean" && !erasedBoolean(value) {
			target, err := d.local(slotOf(instruction), nextPc, fallback, true)
			if err != nil {
				return err
			}
			target.Proven = true
		}
		if d.assignAsValue {
			d.assignAsValue = false
			return d.storeAsValue(slotOf(instruction), nextPc, value, fallback)
		}
		return d.store(slotOf(instruction), nextPc, value, fallback)
	}
	if base == "iinc" {
		target, err := d.local(instruction.Arg, pc, "int", false)
		if err != nil {
			return err
		}
		if err := d.usedAsNumber(primary(target.Name, target.Type)); err != nil {
			return err
		}
		// javac increments a char, byte or short through an add and a narrowing
		// conversion; `iinc` is an int's, and a guessed narrower type was wrong.
		if erasedToInt[target.Type] && target.Type != "boolean" && !target.Authoritative {
			if !target.Guessed {
				return bail("a variable used as both an int and a %s", target.Type)
			}
			if err := d.retype(target, "int"); err != nil {
				return err
			}
			target.Guessed = false
		}
		delta := instruction.Arg2
		// The old value being on the stack is what `i++` leaves: javac pushes the
		// variable and increments it behind the value. That is the top of the
		// stack and nothing else - a value under it was computed before the
		// increment, and in `f(i++, i)` it is written to its left, so it still
		// reads the old one. Any other shape needs the increment somewhere source
		// could not have put it.
		onStack := false
		for _, value := range d.stack {
			if reads(withoutLiterals(value.Text), target.Name) {
				onStack = true
			}
		}
		if onStack {
			// The load right before the increment is what put that value there; a
			// `dup` of the same read would leave two of it, and only one of them
			// can carry the `++`.
			loaded := previous != nil && strings.HasPrefix(previous.Mnemonic, "iload") &&
				slotOf(*previous) == instruction.Arg
			top := len(d.stack) - 1
			if (delta != 1 && delta != -1) || top < 0 || d.stack[top].Text != target.Name || !loaded {
				// `--i` used as a value is the increment and then a load of the
				// variable, which is what the expression reads. The read already on
				// the stack was computed before, and is written to its left, so it
				// still reads the old value.
				if (delta == 1 || delta == -1) && next != nil && opBase(next.Mnemonic) == "iload" &&
					slotOf(*next) == instruction.Arg {
					d.prefixedAt, d.prefixed = next.Pc+1, "++"+target.Name
					if delta == -1 {
						d.prefixed = "--" + target.Name
					}
					return nil
				}
				return bail("an increment of a variable that is already on the stack")
			}
			suffix := "++"
			if delta == -1 {
				suffix = "--"
			}
			d.stack[top] = expr{
				Text:    target.Name + suffix,
				Prec:    precPrimary,
				Type:    d.stack[top].Type,
				Effects: true,
			}
			return nil
		}
		switch {
		case delta == 1:
			d.emit(target.Name + "++;")
		case delta == -1:
			d.emit(target.Name + "--;")
		case delta < 0:
			d.emit(fmt.Sprintf("%s -= %d;", target.Name, -delta))
		default:
			d.emit(fmt.Sprintf("%s += %d;", target.Name, delta))
		}
		return nil
	}

	// Arithmetic, bitwise and conversions.
	if operator, ok := binaryOps[mnemonic[1:]]; ok && strings.IndexByte("ilfd", mnemonic[0]) >= 0 {
		right, err := d.pop()
		if err != nil {
			return err
		}
		left, err := d.pop()
		if err != nil {
			return err
		}
		// `|`, `&` and `^` are the only ones a boolean takes, and there the `1`
		// and `0` javac wrote are `true` and `false` - `b | 1` is not Java. But
		// `(a > b) ^ true` and `((a > b) ? 1 : 0) ^ 1` compile to the same
		// thing, and only what consumes the result knows which one source
		// wrote: where every operand is a boolean javac erased, the value
		// carries the int form as well, the way a materialized boolean does.
		if len(operator.operator) == 1 && strings.ContainsAny(operator.operator, "|&^") {
			var err error
			if left, err = d.provenBoolean(left, right); err != nil {
				return err
			}
			if right, err = d.provenBoolean(right, left); err != nil {
				return err
			}
			if l, r, ok := booleanOperands(left, right); ok {
				asBool := binaryExpr(l, operator.operator, r, operator.prec, "boolean")
				if erasedBoolean(left) && erasedBoolean(right) {
					asBool.AsInt = binaryExpr(numeric(left), operator.operator, numeric(right),
						operator.prec, "int").Text
				}
				d.push(asBool)
				return nil
			}
		}
		if left, err = d.asNumber(left); err != nil {
			return err
		}
		if right, err = d.asNumber(right); err != nil {
			return err
		}
		d.push(binaryExpr(left, operator.operator, right,
			operator.prec, primitiveOfPrefix[mnemonic[0]]))
		return nil
	}
	if isOneOf(mnemonic, "ilfd", "neg") {
		value, err := d.pop()
		if err != nil {
			return err
		}
		if value, err = d.asNumber(value); err != nil {
			return err
		}
		// A unary operand needs the parens too: `-(-a)` is not `--a`.
		d.push(expr{Text: "-" + at(value, precUnary+1), Prec: precUnary, Type: primitiveOfPrefix[mnemonic[0]]})
		return nil
	}
	if conversion, ok := conversions[mnemonic]; ok {
		value, err := d.pop()
		if err != nil {
			return err
		}
		if value, err = d.asNumber(value); err != nil {
			return err
		}
		inner := value
		d.push(expr{Text: "(" + conversion + ") " + at(value, precUnary), Prec: precUnary, Type: conversion, Inner: &inner})
		return nil
	}

	// Fields.
	if mnemonic == "getstatic" || mnemonic == "getfield" {
		field, ok := PoolMemberRef(pool, uint16(instruction.Arg))
		if !ok {
			return bail("bad field reference")
		}
		fieldType := descriptorSourceType(field.Descriptor, d.scope())
		if mnemonic == "getstatic" {
			ref, err := d.staticRef(field.Owner, field.Name, false)
			if err != nil {
				return err
			}
			value := primary(ref, fieldType)
			value.Raw, value.Unchecked, _, _ = d.rawSource(field.Owner, field.Name, field.Descriptor, true)
			// Only javac's own flag turns an `if` back into an `assert`; a
			// field source wrote under that name is source's, whatever it is
			// called.
			value.AssertionFlag = d.isAssertionFlag(field)
			if value.AssertionFlag {
				d.readAssertionFlag = true
			}
			d.push(value)
			return nil
		}
		target, err := d.popShared()
		if err != nil {
			return err
		}
		// Written nested, the instance an inner class was created against is
		// read the way source wrote it: the field that holds it is not
		// declared there. Only javac's own field - synthetic, of the enclosing
		// type - is read that way; one source wrote under the same name is
		// source's.
		if enclosing, ok := enclosingField(d.classFile); d.classFile.DeclaredNested && ok &&
			target.Text == "this" && field.Name == enclosing.Name && field.Owner == d.classFile.ThisClass {
			outer := typeName(d.classFile.ThisClass[:strings.LastIndex(d.classFile.ThisClass, "$")], d.scope())
			d.push(expr{Text: outer + ".this", Prec: precPrimary, Type: outer})
			return nil
		}
		// Read through the instance of a class around this one, the instance
		// that class was created against is the one of the class around it:
		// `Outer.Inner.this.this$0` is `Outer.this` - where the text is written
		// inside Outer.
		if cut := strings.LastIndex(field.Owner, "$"); cut > 0 && strings.HasPrefix(field.Name, "this$") &&
			target.Text == typeName(field.Owner, d.scope())+".this" {
			name := field.Owner[:cut]
			if owner, ok := SiblingClass(d.classFile.Siblings, field.Owner); ok && d.writtenInside(name) {
				if enclosing, ok := enclosingField(owner); ok && field.Name == enclosing.Name {
					outer := typeName(name, d.scope())
					d.push(expr{Text: outer + ".this", Prec: precPrimary, Type: outer})
					return nil
				}
			}
		}
		// A variable whose type is still open is of the class the field read
		// from it belongs to.
		if entry, ok := d.byName[target.Text]; ok && (entry.Open || entry.Tentative) {
			if err := d.settle(entry, typeName(field.Owner, d.scope()), false); err != nil {
				return err
			}
			target = primary(entry.Name, entry.Type)
		}
		read := primary(at(d.qualified(target, field.Owner, field.Name, ""), precPrimary)+"."+field.Name, fieldType)
		read.ReadOf = target.Shared
		read.Raw, read.Unchecked, _, _ = d.rawSource(field.Owner, field.Name, field.Descriptor, false)
		read.Raw = read.Raw || d.rawSynthetic(field)
		d.push(read)
		return nil
	}
	if mnemonic == "putstatic" || mnemonic == "putfield" {
		field, ok := PoolMemberRef(pool, uint16(instruction.Arg))
		if !ok {
			return bail("bad field reference")
		}
		// An enum's constants are built in its `<clinit>`, one `new` and one
		// store each; source writes them as the constant list, and writing the
		// stores back assigns a `static final` field - which is no more legal
		// than instantiating the enum.
		// `$VALUES = $values()` is the array javac keeps the constants in, and
		// the method it fills it from: neither is source's.
		// `$assertionsDisabled = !C.class.desiredAssertionStatus()` is the flag
		// behind every `assert`, which this phase writes back as the assert
		// itself; the field is javac's, in an enum or anywhere else.
		if mnemonic == "putstatic" && field.Owner == d.classFile.ThisClass &&
			(d.generatedField(field.Name) || (isEnumDeclaration(d.classFile) && generatedFields[field.Name])) {
			if _, err := d.pop(); err != nil {
				return err
			}
			return nil
		}
		enumConstant := false
		if mnemonic == "putstatic" && field.Owner == d.classFile.ThisClass && isEnumDeclaration(d.classFile) {
			for _, declared := range d.classFile.Fields {
				if declared.Name == field.Name && declared.Flags&accEnum != 0 {
					enumConstant = true
				}
			}
		}
		value, err := d.pop()
		if err != nil {
			return err
		}
		// An enum's constants are built in its `<clinit>`, one `new` and one
		// store each. Source writes them as the constant list, with the
		// arguments javac put after the name and the ordinal it generates.
		if enumConstant {
			arguments, ok := d.enumArguments[value.Text]
			if !ok {
				return bail("an enum constant's construction")
			}
			var lines []methodLine
			if d.classFile.marks != nil {
				if line, ok := lineAt(d.lineTable, instruction.Pc); ok {
					lines = append(lines, methodLine{d.lineMethod, line})
				}
				// What the code since the constant before created: its body.
				for pc, written := range d.writtenLines {
					if pc > d.enumLinesFrom && pc <= instruction.Pc+1 {
						lines = append(lines, written...)
					}
				}
				slices.SortFunc(lines, compareMethodLines)
				lines = slices.Compact(lines)
				d.enumLinesFrom = instruction.Pc + 1
			}
			d.classFile.builtEnumConstants = append(d.classFile.builtEnumConstants,
				builtEnumConstant{Name: field.Name, Arguments: arguments, Body: d.enumBodies[value.Text], Lines: lines})
			return nil
		}
		fieldType := descriptorSourceType(field.Descriptor, d.scope())
		var target string
		if mnemonic == "putstatic" {
			ref, err := d.staticRef(field.Owner, field.Name, true)
			if err != nil {
				return err
			}
			target = ref
		}
		if mnemonic == "putfield" {
			receiver, err := d.popShared()
			if err != nil {
				return err
			}
			target = at(d.qualified(receiver, field.Owner, field.Name, ""), precPrimary) + "." + field.Name
			if receiver.Shared != 0 {
				return d.compoundAssign(target, receiver.Shared, value, fieldType)
			}
		}
		assigned, err := d.coerceInto(value, fieldType)
		if err != nil {
			return err
		}
		// An assignment the stack still wants stays where the value was, as the
		// expression it is.
		if d.assignFieldAsValue {
			d.assignFieldAsValue = false
			d.push(expr{Text: target + " = " + assigned, Prec: precAssign, Type: fieldType, Effects: true})
			return nil
		}
		if d.postfix(target, value, fieldType) {
			return nil
		}
		// The assignment is a statement here, so it runs *before* everything the
		// stack already holds - and any of those that reads a field, an array or a
		// call could see it. `arr[idx++]`, `p.x + (q.x = 1)` and `f() + (n = 1)`
		// all need the assignment to stay an expression, which this phase does not
		// write. Textual identity is not enough: `q` may be `p`.
		for _, stacked := range d.stack {
			if observesWrites(stacked, d.names) {
				return bail("an assignment with a value that could see it on the stack")
			}
		}
		d.emit(target + " = " + assigned + ";")
		return nil
	}

	// Arrays.
	if mnemonic == "arraylength" {
		array, err := d.pop()
		if err != nil {
			return err
		}
		if err := d.usedAsArray(&array); err != nil {
			return err
		}
		d.push(primary(at(array, precPrimary)+".length", "int"))
		return nil
	}
	if isOneOf(mnemonic, "ilfdabcs", "aload") {
		index, err := d.popShared()
		if err != nil {
			return err
		}
		array, err := d.popShared()
		if err != nil {
			return err
		}
		if err := d.usedAsNumber(index); err != nil {
			return err
		}
		if err := d.usedAsArray(&array); err != nil {
			return err
		}
		read := primary(at(array, precPrimary)+"["+coerce(index, "int")+"]", elementType(array.Type, mnemonic[0]))
		if array.Shared != 0 && array.Shared == index.Shared {
			read.ReadOf = array.Shared
		}
		d.push(read)
		return nil
	}
	if isOneOf(mnemonic, "ilfdabcs", "astore") {
		value, err := d.pop()
		if err != nil {
			return err
		}
		index, err := d.popShared()
		if err != nil {
			return err
		}
		array, err := d.popRaw()
		if err != nil {
			return err
		}
		if array.Init != nil {
			return d.fillArray(array.Init, index, value)
		}
		if err := d.usedAsArray(&array); err != nil {
			return err
		}
		element := elementType(array.Type, mnemonic[0])
		if err := d.usedAsNumber(index); err != nil {
			return err
		}
		target := at(array, precPrimary) + "[" + coerce(index, "int") + "]"
		if array.Shared != 0 || index.Shared != 0 {
			if array.Shared != index.Shared {
				return bail("dup of a non-trivial value")
			}
			return d.compoundAssign(target, array.Shared, value, element)
		}
		assigned, err := d.coerceInto(value, element)
		if err != nil {
			return err
		}
		// An assignment the stack still wants stays where the value was.
		if d.assignFieldAsValue {
			d.assignFieldAsValue = false
			d.push(expr{Text: target + " = " + assigned, Prec: precAssign, Type: element, Effects: true})
			return nil
		}
		// The same as a field: the store runs before what the stack holds, and an
		// array read on it may be this element under another name.
		for _, stacked := range d.stack {
			if observesWrites(stacked, d.names) {
				return bail("an assignment with a value that could see it on the stack")
			}
		}
		d.emit(target + " = " + assigned + ";")
		return nil
	}
	if mnemonic == "newarray" {
		length, err := d.pop()
		if err != nil {
			return err
		}
		if err := d.usedAsNumber(length); err != nil {
			return err
		}
		element := instruction.Operand
		d.push(expr{
			Text: "new " + element + "[" + numeric(length).Text + "]",
			Prec: precPrimary,
			Type: element + "[]",
			Init: d.arrayInitOf("new "+element+"[]", element, numeric(length)),
		})
		return nil
	}
	if mnemonic == "anewarray" {
		element := typeName(orDefault(PoolClassName(pool, uint16(instruction.Arg))), d.scope())
		length, err := d.pop()
		if err != nil {
			return err
		}
		if err := d.usedAsNumber(length); err != nil {
			return err
		}
		// The element type may itself be an array: the new dimension goes first,
		// so `new String[n][]`, never `new String[][n]`.
		base := strings.ReplaceAll(element, "[]", "")
		rest := strings.Repeat("[]", (len(element)-len(base))/2)
		d.push(expr{
			Text: "new " + base + "[" + numeric(length).Text + "]" + rest,
			Prec: precPrimary,
			Type: element + "[]",
			Init: d.arrayInitOf("new "+base+"[]"+rest, element, numeric(length)),
		})
		return nil
	}
	if mnemonic == "multianewarray" {
		typ := typeName(PoolClassName(pool, uint16(instruction.Arg)), d.scope())
		rank := strings.Count(typ, "[]")
		sizes := make([]string, instruction.Arg2)
		for i := instruction.Arg2 - 1; i >= 0; i-- {
			size, err := d.pop()
			if err != nil {
				return err
			}
			if err := d.usedAsNumber(size); err != nil {
				return err
			}
			sizes[i] = numeric(size).Text
		}
		if len(sizes) > rank {
			return bail("multianewarray rank mismatch")
		}
		element := typ[:len(typ)-rank*2]
		dimensions := ""
		for _, size := range sizes {
			dimensions += "[" + size + "]"
		}
		d.push(primary("new "+element+dimensions+strings.Repeat("[]", rank-len(sizes)), typ))
		return nil
	}

	// Casts.
	if mnemonic == "checkcast" {
		typ := typeName(orDefault(PoolClassName(pool, uint16(instruction.Arg))), d.scope())
		value, err := d.pop()
		if err != nil {
			return err
		}
		// A lambda cast to anything but its own interface is the intersection
		// cast source wrote - `(Comparator<String> & Serializable) (a, b) ->
		// ..` - and the marker alone is not a functional interface, so casting
		// to it would not compile. Which of the two source wrote first, and so
		// what the cast erases to, the bytecode does not say: it is no cast
		// whose type is sure.
		if value.Lambda && typ != value.Type {
			text := "(" + value.Type + " & " + typ + ") " + at(value, precUnary)
			d.push(expr{Text: text, Prec: precUnary, Type: typ})
			return nil
		}
		operand := at(value, precUnary)
		if value.Polymorphic && value.Prec == precPrimary {
			operand = "(" + sourceTypeText("java.lang.Object", d.scope()) + ") " + operand
		}
		d.push(expr{Text: "(" + typ + ") " + operand, Prec: precUnary, Type: typ, Cast: true})
		return nil
	}
	if mnemonic == "instanceof" {
		typ := typeName(orDefault(PoolClassName(pool, uint16(instruction.Arg))), d.scope())
		value, err := d.pop()
		if err != nil {
			return err
		}
		text := at(value, precRel+1) + " instanceof " + typ
		d.push(expr{
			Text: text, Prec: precRel, Type: "boolean",
			Pattern: &patternTest{Type: typ, Operand: value.Text, Term: text},
		})
		return nil
	}

	// Object creation. `new` leaves a reference that is not a value yet: only
	// the constructor call makes one, and javac dups it first so the call can
	// consume a copy and leave the object behind.
	if mnemonic == "new" {
		name := PoolClassName(pool, uint16(instruction.Arg))
		if name == "" {
			name = "java/lang/Object"
		}
		d.pendingCount++
		d.push(expr{
			Text:    "",
			Prec:    precPrimary,
			Type:    typeName(name, d.scope()),
			Pending: d.pendingCount,
		})
		return nil
	}
	if invokes[mnemonic] {
		target, ok := PoolMemberRef(pool, uint16(instruction.Arg))
		if !ok {
			return bail("bad method reference")
		}
		if target.Name == "<init>" {
			return d.construct(target)
		}
		// A bridge calls the method it bridges to with invokespecial where the
		// class inherits it: `super.accept(s)` would skip an override in a
		// subclass, whose own bridge javac wrote and the text does not.
		if mnemonic == "invokespecial" && d.bridge {
			mnemonic = "invokevirtual"
		}
		// A call of javac's accessor is the access it makes: a field's is written
		// here, a method's is the call of the method from here on.
		superOf := ""
		if mnemonic == "invokestatic" && accessorName.MatchString(target.Name) {
			if op, ref, around, ok := d.accessor(target); ok {
				// The instance the accessor is handed, where it takes one, is its
				// first parameter, of the class around.
				outer := typeName(around, d.scope())
				first := len(d.stack) - len(parameterSlots(target.Descriptor, true))
				instance := op != "getstatic" && op != "putstatic" && op != "invokestatic"
				switch {
				case instance && (first < 0 || first >= len(d.stack)):
				case op == "invokespecial" || (op == "getfield" || op == "putfield") && ref.Owner != around:
					// Through `super`, of the class around's superclass on its
					// instance: `Outer.super.m()`, `Outer.super.f` - a field the
					// class around hides with one of its own. The instance is
					// `Outer.this`, or in an anonymous class the chain of
					// enclosing instances that reads it (`this.this$0`). On one
					// read some other way there is no `super` to write, and the
					// accessor is not declared in the text.
					instance := d.stack[first]
					if instance.Text != outer+".this" && (!enclosingChain.MatchString(instance.Text) || instance.Type != outer) ||
						ref.Interface {
						return bail("a `super` access through javac's accessor, on an instance not written as the class around's")
					}
					if op != "invokespecial" {
						return d.accessField(target, op, ref, outer+".super")
					}
					target, mnemonic, superOf = ref, op, outer
				default:
					// An instance of a narrower type - a subclass hiding the field,
					// or one a private method or field is not a member of - is
					// cast to the class around, which the accessor took it as.
					if instance && d.stack[first].Type != outer {
						d.stack[first] = expr{Text: "(" + outer + ") " + at(d.stack[first], precUnary), Prec: precUnary, Type: outer}
					}
					if !strings.HasPrefix(op, "invoke") {
						return d.accessField(target, op, ref, "")
					}
					target, mnemonic = ref, op
				}
			}
		}
		args, err := d.callArguments(target.Owner, target.Name, target.Descriptor, mnemonic != "invokestatic")
		if err != nil {
			return err
		}
		// javac erases the members a class with type parameters declares where
		// it reaches them through a raw type of it (rawSource's erasable),
		// what a method returns too, as the text names the receiver (namedRaw)
		// or source did; so does a call that takes an argument by unchecked
		// conversion: a class with type parameters either returns is raw.
		rawReceiver, rawInSource := false, false
		if mnemonic != "invokestatic" && superOf == "" && len(d.stack) > 0 {
			receiver := d.stack[len(d.stack)-1]
			rawReceiver = receiver.Raw || d.namedRaw(receiver) && d.parameterized(d.internalOf(receiver.Type))
			rawInSource = receiver.Unchecked
		}
		callee := ""
		if superOf != "" {
			if _, err := d.pop(); err != nil {
				return err
			}
			callee = superOf + ".super." + target.Name
		} else if mnemonic == "invokestatic" {
			if callee, err = d.staticCallee(target.Owner, target.Name); err != nil {
				return err
			}
		} else if callee, err = d.receiverCallee(mnemonic, target, target.Interface); err != nil {
			return err
		}
		text := callee + "(" + strings.Join(args, ", ") + ")"
		typ := sourceTypeText(methodReturnType(target.Descriptor), d.scope())
		if typ == "void" {
			d.emit(text + ";")
			return nil
		}
		prec := precPrimary
		// A signature-polymorphic method declared to return Object takes the
		// return type of the descriptor at the call site from the cast around
		// it, where the value is not an Object. Without that cast the call
		// does not even compile where the value is used.
		polymorphic := signaturePolymorphic[target.Owner+"."+target.Name]
		cast := polymorphic && typ != "java.lang.Object"
		if cast {
			text = "(" + typ + ") " + text
			prec = precUnary
		}
		value := expr{Text: text, Prec: prec, Type: typ, Effects: true, Polymorphic: polymorphic, Cast: cast}
		raw, unchecked, castRaw, erasable := d.rawSource(target.Owner, target.Name, target.Descriptor, mnemonic == "invokestatic")
		value.Raw, value.Unchecked, value.CastRaw = raw, unchecked, castRaw
		rawReceiver = rawReceiver && erasable
		if returned := target.Descriptor[strings.LastIndexByte(target.Descriptor, ')')+1:]; (rawReceiver || d.unchecked) &&
			strings.HasPrefix(returned, "L") && d.parameterized(returned[1:len(returned)-1]) {
			value.Raw, value.Unchecked = true, value.Unchecked || rawReceiver && rawInSource || d.uncheckedInSource
		}
		d.push(value)
		return nil
	}

	if mnemonic == "invokedynamic" {
		return d.dynamic(uint16(instruction.Arg))
	}

	// Stack shuffling. A dup of anything but a name or an array being filled in
	// would duplicate the expression itself (`new int[2][0] = 1;`), so only
	// those cases are taken; the rest waits for a later phase.
	if dups[mnemonic] {
		// How many values the copy is of, and how far down it goes: `dup2` is one
		// long or double, or two of anything else, and the `_xN` says how many
		// values it is pushed under.
		wide := func(value expr) bool { return value.Type == "long" || value.Type == "double" }
		// A `dup` straight into a store is an assignment source used as a value:
		// `while ((line = read()) != null)`. Nothing is written twice - the store
		// stays where it is and becomes the expression - so the guards below,
		// which are about writing a value's text once per copy, do not apply.
		if next != nil && (mnemonic == "dup" && singleSlotStore.MatchString(next.Mnemonic) ||
			mnemonic == "dup2" && wideStore.MatchString(next.Mnemonic)) {
			d.assignAsValue = true
			return nil
		}
		// A receiver copied for a read-modify-write - `dup; getfield` - or an
		// array and index copied for one - `dup2; iaload` - that cannot be
		// written twice is not written twice: both copies carry one mark, and
		// only the compound assignment's read and write may take them.
		if next != nil && (mnemonic == "dup" && next.Mnemonic == "getfield" ||
			mnemonic == "dup2" && isOneOf(next.Mnemonic, "ilfdabcs", "aload")) {
			count := 1
			if mnemonic == "dup2" {
				count = 2
			}
			if len(d.stack) < count {
				return bail("stack underflow")
			}
			copies := append([]expr(nil), d.stack[len(d.stack)-count:]...)
			shareable := count == 1 || !wide(copies[len(copies)-1])
			needed := false
			for _, value := range copies {
				needed = needed || checkDuplicable(value) != nil
			}
			if shareable && needed {
				d.sharedIDs++
				for i := range copies {
					copies[i].Shared = d.sharedIDs
				}
				d.stack = append(d.stack[:len(d.stack)-count], copies...)
				d.stack = append(d.stack, copies...)
				return nil
			}
		}
		// The same for a field: `dup_x1; putfield` keeps the value under the
		// receiver, `dup; putstatic` keeps it in place (`dup2` for a long).
		if next != nil && ((mnemonic == "dup_x1" || mnemonic == "dup2_x1") && next.Mnemonic == "putfield" ||
			(mnemonic == "dup" || mnemonic == "dup2") && next.Mnemonic == "putstatic" ||
			(mnemonic == "dup_x2" || mnemonic == "dup2_x2") && isOneOf(next.Mnemonic, "ilfdabcs", "astore")) {
			d.assignFieldAsValue = true
			return nil
		}
		// popRaw, because the copy being duplicated is the array literal that is
		// still being filled in, which pop rejects as incomplete.
		top, err := d.popRaw()
		if err != nil {
			return err
		}
		taken := []expr{top}
		if strings.HasPrefix(mnemonic, "dup2") && !wide(top) {
			second, err := d.popRaw()
			if err != nil {
				return err
			}
			taken = append([]expr{second}, taken...)
		}
		depth := 0
		if strings.HasSuffix(mnemonic, "_x1") {
			depth = 1
		} else if strings.HasSuffix(mnemonic, "_x2") {
			depth = 2
		}
		var under []expr
		for left := depth; left > 0; {
			value, err := d.popRaw()
			if err != nil {
				return err
			}
			under = append([]expr{value}, under...)
			if wide(value) {
				left -= 2
			} else {
				left--
			}
		}
		// Only what is *copied* has to be re-readable; a value the copy is pushed
		// under is popped and pushed back untouched.
		for _, value := range taken {
			if err := checkDuplicable(value); err != nil {
				return err
			}
		}
		if len(taken) == 1 && depth <= 1 {
			d.dupIDs++
			taken[0].Dup = d.dupIDs
		}
		for _, value := range taken {
			d.push(value)
		}
		for _, value := range under {
			d.push(value)
		}
		for _, value := range taken {
			d.push(value)
		}
		return nil
	}
	if mnemonic == "pop" || mnemonic == "pop2" {
		value, err := d.pop()
		if err != nil {
			return err
		}
		// `pop2` drops one long or double, or two of anything else - and two of
		// anything else is a shape this phase does not produce.
		if mnemonic == "pop2" && value.Type != "long" && value.Type != "double" {
			return bail("pop2 of two values")
		}
		// The value of a call is what is being dropped, not the call itself. Only a
		// call or an assignment is a statement in Java, though: a dropped
		// concatenation would have to keep the calls inside it, and `"a" + f();` is
		// not something to write. An assignment is dropped where an accessor made
		// it (`access$002(this$0, v)`).
		if value.Effects {
			if value.Prec != precPrimary && value.Prec != precAssign {
				return bail("a dropped value that is not a statement")
			}
			d.emit(value.Text + ";")
		}
		return nil
	}

	// Comparisons. `lcmp` and the float ones have no source form: they only exist
	// to feed the branch that follows, which is what was written.
	if mnemonic == "lcmp" || (len(mnemonic) == 5 && strings.HasPrefix(mnemonic[1:], "cmp") &&
		(mnemonic[0] == 'f' || mnemonic[0] == 'd') && (mnemonic[4] == 'l' || mnemonic[4] == 'g')) {
		right, err := d.pop()
		if err != nil {
			return err
		}
		left, err := d.pop()
		if err != nil {
			return err
		}
		onNaN := 0
		if mnemonic != "lcmp" {
			onNaN = 1
			if mnemonic[4] == 'l' {
				onNaN = -1
			}
		}
		d.push(expr{Prec: precPrimary, Type: "int", Compared: &comparedPair{Left: left, Right: right, OnNaN: onNaN}})
		return nil
	}

	// Returns.
	if mnemonic == "athrow" {
		value, err := d.pop()
		if err != nil {
			return err
		}
		// A variable thrown has to be declared the exception it is - the
		// `throws` clause checks it - which a use can only have said as a
		// supertype: the type its values have is it. Inside a `try` that is
		// not enough: narrowing it can leave a `catch` beside it unreachable,
		// which is a compile error, and which type source wrote is then gone.
		if entry, ok := d.byName[value.Text]; ok && (entry.Open || entry.Tentative) {
			held := d.heldType(entry)
			if held == "" || len(d.activeTries) > 0 {
				return bail("a thrown variable whose type no use says")
			}
			if err := d.settle(entry, held, false); err != nil {
				return err
			}
		}
		d.emit("throw " + value.Text + ";")
		return nil
	}
	if mnemonic == "return" {
		d.emit("return;")
		return nil
	}
	if isOneOf(mnemonic, "ilfda", "return") {
		value, err := d.pop()
		if err != nil {
			return err
		}
		returned, err := d.coerceInto(value, d.returnType)
		if err != nil {
			return err
		}
		d.emit("return " + returned + ";")
		return nil
	}

	return bail("unsupported instruction %s", mnemonic)
}

func elementType(arrayType string, prefix byte) string {
	if strings.HasSuffix(arrayType, "[]") {
		return arrayType[:len(arrayType)-2]
	}
	return primitiveOfPrefix[prefix]
}

func orDefault(name string) string {
	if name == "" {
		return "java/lang/Object"
	}
	return name
}

// --- declarations --------------------------------------------------------------------

func accessModifiers(flags uint16) []string {
	switch {
	case flags&accPublic != 0:
		return []string{"public"}
	case flags&accProtected != 0:
		return []string{"protected"}
	case flags&accPrivate != 0:
		return []string{"private"}
	}
	return nil
}

func simpleClassName(internal string) string {
	// A nested class keeps its `$` name: it is a legal Java identifier, and
	// restoring the nesting needs the whole enclosing file (a later phase).
	if slash := strings.LastIndex(internal, "/"); slash >= 0 {
		return internal[slash+1:]
	}
	return internal
}

// constantValue reads the ConstantValue (JVMS 4.7.2) a `static final` field must
// be initialized to. On an instance field the JVM ignores the attribute and
// javac assigns the value in the constructor instead, so writing it back would
// be the assignment twice - and on a `final` field the second one does not
// compile.
func constantValue(field Member, classFile *ClassFile) (expr, bool) {
	if field.Flags&accStatic == 0 {
		return expr{}, false
	}
	attribute, ok := FindAttribute(field.Attributes, "ConstantValue")
	if !ok || len(attribute.Bytes) < 2 {
		return expr{}, false
	}
	value, err := constantExpr(classFile.Pool, binary.BigEndian.Uint16(attribute.Bytes), scopeOf(classFile))
	if err != nil {
		return expr{}, false
	}
	return value, true
}

func fieldSource(field Member, classFile *ClassFile, keepFinal bool, initialized map[string]string) string {
	fieldType := descriptorSourceType(field.Descriptor, scopeOf(classFile))
	modifiers := accessModifiers(field.Flags)
	if field.Flags&accStatic != 0 {
		modifiers = append(modifiers, "static")
	}
	if field.Flags&accFinal != 0 {
		modifiers = append(modifiers, "final")
	}
	if field.Flags&accTransient != 0 {
		modifiers = append(modifiers, "transient")
	}
	if field.Flags&accVolatile != 0 {
		modifiers = append(modifiers, "volatile")
	}
	initializer := ""
	hasValue := false
	if value, ok := constantValue(field, classFile); ok {
		initializer = " = " + coerce(value, fieldType)
		hasValue = true
	} else if value, ok := initialized[field.Name]; ok {
		initializer = " = " + value
		hasValue = true
	}
	// A blank `static final` is only legal when something assigns it; when the
	// static initializer could not be reconstructed, nothing does.
	shown := modifiers
	if !keepFinal && !hasValue {
		shown = nil
		for _, m := range modifiers {
			if m != "final" {
				shown = append(shown, m)
			}
		}
	}
	notes := annotationsOf(field.Attributes, classFile)
	fieldType = notes.typed(fieldType, field.Descriptor, targetField, 0, notes.decl)
	declaration := strings.Join(append(shown, fieldType), " ") + " " + field.Name + initializer + ";"
	return strings.Join(append(notes.front(), declaration), "\n")
}

func methodModifiers(method Member, classFile *ClassFile) []string {
	isInterface := classFile.Flags&accInterface != 0
	isStatic := method.Flags&accStatic != 0
	isAbstract := method.Flags&accAbstract != 0
	modifiers := accessModifiers(method.Flags)
	if isAbstract {
		modifiers = append(modifiers, "abstract")
	}
	if isStatic {
		modifiers = append(modifiers, "static")
	}
	if method.Flags&accFinal != 0 {
		modifiers = append(modifiers, "final")
	}
	if method.Flags&accSynchronized != 0 {
		modifiers = append(modifiers, "synchronized")
	}
	if method.Flags&accNative != 0 {
		modifiers = append(modifiers, "native")
	}
	if isInterface && !isStatic && !isAbstract && method.Flags&accPrivate == 0 {
		modifiers = append(modifiers, "default")
	}
	return modifiers
}

// parameterNames are the names source gave the parameters of a method, as
// `javac -parameters` records them (the MethodParameters attribute, JVMS
// 4.7.24): one per parameter of the descriptor, or nil. A class file holds any
// string for a name, so a method is only believed when every name is one
// source can write and no two are the same. One that is the first word a
// class is written by is not taken, and that parameter keeps the name it had:
// `org.acme.Util.of()` is a call on the parameter in a method that has one
// called `org`.
func parameterNames(method Member, classFile *ClassFile) []string {
	pool := classFile.Pool
	attribute, ok := FindAttribute(method.Attributes, "MethodParameters")
	count := len(descriptorParameters(method.Descriptor))
	if !ok || count == 0 || len(attribute.Bytes) != 1+4*count || int(attribute.Bytes[0]) != count {
		return nil
	}
	names, seen := make([]string, count), map[string]bool{}
	for i := range names {
		name := PoolUtf8(pool, uint16(attribute.Bytes[1+4*i])<<8|uint16(attribute.Bytes[2+4*i]))
		if !sourceName(name) || seen[name] {
			return nil
		}
		names[i], seen[name] = name, true
	}
	for i, name := range names {
		if !classFile.qualifiers()[name] {
			continue
		}
		names[i] = "arg" + strconv.Itoa(i)
		if seen[names[i]] {
			return nil
		}
	}
	return names
}

// qualifiers are the first words of the names the text of a class may write
// a class by: the first package of each class it names, the simple name of
// one without a package, and `java`, which any text may name a class by. The
// classes written inside its methods - the anonymous ones, and theirs - are
// part of that text.
func (classFile *ClassFile) qualifiers() map[string]bool {
	if classFile.roots != nil {
		return classFile.roots
	}
	classes := map[string]bool{}
	namedClasses(classFile, classes)
	classFile.roots = map[string]bool{"java": true}
	for class := range classes {
		first, _, _ := strings.Cut(class, ".")
		classFile.roots[first] = true
	}
	for name := range InnerClassFlags(classFile) {
		if !strings.HasPrefix(name, classFile.ThisClass+"$") {
			continue
		}
		if inner, ok := SiblingClass(classFile.Siblings, name); ok {
			maps.Copy(classFile.roots, inner.qualifiers())
		}
	}
	return classFile.roots
}

// buildLocals seeds the parameter (and `this`) slots, named from the debug table
// when there is one, and from what `-parameters` recorded when there is not.
func buildLocals(method Member, classFile *ClassFile, localTable []localEntry, isStatic bool, self typeScope) map[int]*local {
	locals := map[int]*local{}
	recorded := parameterNames(method, classFile)
	// The constructor of an anonymous class is javac's, and what is read back
	// of it is told apart by the names its parameters have here.
	if method.Name == "<init>" && !writableTypeName(classFile.ThisClass) {
		recorded = nil
	}
	for index, parameter := range parameterSlots(method.Descriptor, isStatic) {
		// The descriptor says what a parameter's type is.
		entry := &local{
			Name: "arg" + strconv.Itoa(index), Type: parameter.Type,
			Declared: true, Authoritative: true, StoreBlocks: map[int]bool{},
		}
		if recorded != nil {
			entry.Name = recorded[index]
		}
		for i := range localTable {
			if scoped := &localTable[i]; scoped.Slot == parameter.Slot && scoped.StartPc == 0 {
				entry.Name = scoped.Name
				entry.Origin = scoped
				if scoped.Type != "" {
					entry.Type = scoped.Type
				}
				break
			}
		}
		entry.Type = sourceTypeText(entry.Type, self)
		locals[parameter.Slot] = entry
	}
	return locals
}

func parameterList(method Member, locals map[int]*local, isStatic bool, dropLeading int, notes *annotationSet) string {
	slots := parameterSlots(method.Descriptor, isStatic)
	descriptors := descriptorParameters(method.Descriptor)
	if dropLeading > 0 && dropLeading <= len(slots) {
		slots = slots[dropLeading:]
	}
	parameters := make([]string, 0, len(slots))
	for offset, parameter := range slots {
		index := offset + dropLeading
		name := "arg" + strconv.Itoa(index)
		typ := parameter.Type
		if entry, ok := locals[parameter.Slot]; ok {
			name, typ = entry.Name, entry.Type
		}
		if index < len(descriptors) {
			typ = notes.typed(typ, descriptors[index], targetParameter, index, notes.params[index])
		}
		if method.Flags&accVarargs != 0 && offset == len(slots)-1 && strings.HasSuffix(typ, "[]") {
			typ = typ[:len(typ)-2] + "..."
		}
		parameters = append(parameters, notes.parameter(index)+typ+" "+name)
	}
	return strings.Join(parameters, ", ")
}

// bailComment renders the disassembly of a body this phase cannot reconstruct,
// or of the part of one (what names which).
func bailComment(instructions []Instruction, reason, what string) []string {
	lines := []string{"/* cappu: " + reason + "; " + what + ":"}
	for _, instruction := range instructions {
		operand := ""
		if instruction.Operand != "" {
			operand = " " + instruction.Operand
		}
		texts := []string{fmt.Sprintf("%d: %s%s", instruction.Pc, instruction.Mnemonic, operand)}
		for _, extra := range instruction.ExtraLines {
			texts = append(texts, strings.TrimSpace(extra))
		}
		for _, text := range texts {
			// A string constant may contain the comment terminator.
			lines = append(lines, " * "+strings.ReplaceAll(text, "*/", "* /"))
		}
	}
	return append(lines, " */")
}

// generatedConstructor reports the `<init>()` javac writes when a class declares
// no constructor: the sole constructor, carrying the class' own access, whose
// body is nothing but the implicit `super()` call. Java puts exactly that back,
// so it is not source - but a declared no-arg constructor that merely looks like
// it (one of several, or `private` on a package-private class) has to stay, or
// the class' API changes.
func generatedConstructor(classFile *ClassFile) *Member {
	var only *Member
	count := 0
	for i := range classFile.Methods {
		if classFile.Methods[i].Name == "<init>" {
			count++
			only = &classFile.Methods[i]
		}
	}
	if count != 1 {
		return nil
	}
	// The one javac writes throws nothing: one that says it does is source's,
	// and a caller compiles against it.
	if len(ReadThrownExceptions(*only, classFile.Pool)) > 0 {
		return nil
	}
	if isEnumDeclaration(classFile) {
		return generatedEnumConstructor(classFile, only)
	}
	// Nor does it declare a type parameter, which is all a signature could
	// say of a constructor without parameters. (An enum's always has one: it
	// leaves out the two parameters javac adds.)
	if SignatureOf(only.Attributes, classFile.Pool) != "" {
		return nil
	}
	// Written nested, an inner class's constructor takes the instance it is
	// created against, which is javac's parameter and not source's.
	descriptor := "()V"
	if classFile.DeclaredInner {
		descriptor = "(L" + enclosingOf(classFile.ThisClass) + ";)V"
	}
	if only.Descriptor != descriptor {
		return nil
	}
	const access = accPublic | accProtected | accPrivate
	if only.Flags&access != classFile.Flags&access {
		return nil
	}
	// The one javac writes carries no annotation: one that does is source's.
	if len(methodAnnotations(*only, classFile).front()) > 0 {
		return nil
	}
	code, err := ReadCode(*only, classFile.Pool)
	if err != nil || code == nil || len(code.Exceptions) > 0 {
		return nil
	}
	instructions, err := DecodeInstructions(classFile, code.Code)
	if err != nil {
		return nil
	}
	// javac's store of that instance comes first, where the class reads it.
	if enclosing, ok := enclosingField(classFile); ok && classFile.DeclaredInner && len(instructions) == 6 &&
		instructions[0].Mnemonic == "aload_0" && instructions[1].Mnemonic == "aload_1" &&
		instructions[2].Mnemonic == "putfield" {
		stored, ok := PoolMemberRef(classFile.Pool, uint16(instructions[2].Arg))
		if !ok || stored.Owner != classFile.ThisClass || stored.Name != enclosing.Name {
			return nil
		}
		instructions = instructions[3:]
	}
	if len(instructions) != 3 {
		return nil
	}
	if instructions[0].Mnemonic != "aload_0" || instructions[1].Mnemonic != "invokespecial" ||
		instructions[2].Mnemonic != "return" {
		return nil
	}
	target, ok := PoolMemberRef(classFile.Pool, uint16(instructions[1].Arg))
	superClass := classFile.SuperClass
	if superClass == "" {
		superClass = "java/lang/Object"
	}
	if ok && target.Name == "<init>" && target.Descriptor == "()V" && target.Owner == superClass {
		return only
	}
	return nil
}

// generatedEnumConstructor is generatedConstructor for an enum, whose
// constructor is always private and takes the name and the ordinal javac
// passes every constant: the one it writes hands those two on and returns.
func generatedEnumConstructor(classFile *ClassFile, only *Member) *Member {
	if only.Descriptor != "(Ljava/lang/String;I)V" || len(methodAnnotations(*only, classFile).front()) > 0 {
		return nil
	}
	code, err := ReadCode(*only, classFile.Pool)
	if err != nil || code == nil || len(code.Exceptions) > 0 {
		return nil
	}
	instructions, err := DecodeInstructions(classFile, code.Code)
	if err != nil || len(instructions) != 5 {
		return nil
	}
	for index, mnemonic := range []string{"aload_0", "aload_1", "iload_2", "invokespecial", "return"} {
		if instructions[index].Mnemonic != mnemonic {
			return nil
		}
	}
	target, ok := PoolMemberRef(classFile.Pool, uint16(instructions[3].Arg))
	if ok && target.Name == "<init>" && target.Descriptor == "(Ljava/lang/String;I)V" && target.Owner == "java/lang/Enum" {
		return only
	}
	return nil
}

// defaultValue is a value of type that compiles, for a chain call this phase
// cannot rebuild.
func defaultValue(typ string) string {
	switch typ {
	case "boolean":
		return "false"
	case "int", "long", "float", "double", "byte", "char", "short":
		return "(" + typ + ") 0"
	}
	return "(" + typ + ") null"
}

// chainCallStub is the `super(...)`/`this(...)` a constructor that gave up still
// has to make: without it the class does not compile when the superclass has no
// no-arg constructor. The arguments are placeholders - the body throws before
// anything can observe them - but their types come from the real descriptor.
func chainCallStub(instructions []Instruction, classFile *ClassFile) string {
	if isEnumDeclaration(classFile) {
		return "" // generated, never source
	}
	superClass := classFile.SuperClass
	if superClass == "" {
		superClass = "java/lang/Object"
	}
	for _, instruction := range instructions {
		if instruction.Mnemonic != "invokespecial" {
			continue
		}
		target, ok := PoolMemberRef(classFile.Pool, uint16(instruction.Arg))
		if !ok || target.Name != "<init>" {
			continue
		}
		isSuper := target.Owner == superClass
		// `new Foo()` in an argument is an invokespecial too; the chain call is
		// the one on this class or its superclass.
		if !isSuper && target.Owner != classFile.ThisClass {
			continue
		}
		params := parameterSlots(target.Descriptor, true)
		// An inner superclass's constructor takes its enclosing instance first,
		// which only a qualifier can pass: `((Outer) null).super(...)`. A
		// `this(...)` keeps it, as construct does.
		qualifier := ""
		if cut := strings.LastIndexByte(target.Owner, '$'); isSuper && cut > 0 && len(params) > 0 &&
			sourceTypeText(params[0].Type, scopeOf(classFile)) == typeName(target.Owner[:cut], scopeOf(classFile)) {
			if access, ok := InnerClassFlags(classFile)[target.Owner]; ok && access&accStatic == 0 {
				qualifier = "((" + sourceTypeText(params[0].Type, scopeOf(classFile)) + ") null)."
				params = params[1:]
			}
		}
		if len(params) == 0 && qualifier == "" {
			return "" // the implicit super(), regenerated
		}
		args := make([]string, len(params))
		for i, parameter := range params {
			args[i] = defaultValue(sourceTypeText(parameter.Type, scopeOf(classFile)))
		}
		keyword := "this"
		if isSuper {
			keyword = qualifier + "super"
		}
		return keyword + "(" + strings.Join(args, ", ") + ");"
	}
	return ""
}

// methodSource renders one member; reconstructed is false when the body is the
// bail-out rendering rather than reconstructed code.
// renameReserved gives another name to every local that carries one the text
// around this method already uses - a value the enclosing `new` captured. The
// names here are this phase's own invention, so renaming one costs nothing,
// where reading the wrong variable would cost everything.
func renameReserved(locals map[int]*local, reserved map[string]bool) {
	if len(reserved) == 0 {
		return
	}
	taken := map[string]bool{}
	for _, one := range locals {
		taken[one.Name] = true
	}
	for _, one := range locals {
		if !reserved[one.Name] {
			continue
		}
		for n := 2; ; n++ {
			candidate := one.Name + "_" + strconv.Itoa(n)
			if !taken[candidate] && !reserved[candidate] {
				delete(taken, one.Name)
				one.Name, taken[candidate] = candidate, true
				break
			}
		}
	}
}

// methodSource writes one method. `reserved` are names the text around it
// already uses for something else - the values an anonymous class captured,
// which its body reads by the name the `new` was handed - so the locals here
// take other ones.
func methodSource(method Member, classFile *ClassFile, reserved map[string]bool) (lines []string, reconstructed bool, err error) {
	front, lines, reconstructed, err := methodParts(method, classFile, reserved)
	return append(front, lines...), reconstructed, err
}

// methodParts is methodSource with what stands in front of the method - its
// annotations - apart from the method itself, whose first line is its head.
func methodParts(method Member, classFile *ClassFile, reserved map[string]bool) (front, lines []string, reconstructed bool, err error) {
	isStatic := method.Flags&accStatic != 0
	scope := scopeOf(classFile)
	code, err := ReadCode(method, classFile.Pool)
	if err != nil {
		return nil, nil, false, err
	}
	var localTable []localEntry
	if code != nil {
		localTable = readLocalVariables(code, classFile.Pool)
	}
	// A pass over the body changes its locals, so every pass starts from new ones.
	methodLocals := func() map[int]*local {
		locals := buildLocals(method, classFile, localTable, isStatic, scope)
		renameReserved(locals, reserved)
		// A record's canonical constructor has to name its parameters after the
		// components - Java checks that, and a class file without a debug table
		// does not carry the names.
		if components := recordComponents(classFile); components != nil && method.Name == "<init>" &&
			method.Descriptor == canonicalDescriptor(components) {
			for index, slot := range parameterSlots(method.Descriptor, isStatic) {
				if entry, ok := locals[slot.Slot]; ok && index < len(components) {
					entry.Name = components[index].Name
				}
			}
		}
		return locals
	}
	locals := methodLocals()

	head := "static"
	if method.Name != "<clinit>" {
		notes := methodAnnotations(method, classFile)
		parts := methodModifiers(method, classFile)
		if method.Name == "<init>" {
			// Every enum constructor starts with the generated name and
			// ordinal; source declares neither.
			dropLeading := 0
			if isEnumDeclaration(classFile) {
				dropLeading = 2
			}
			// The instance an inner class is created against comes first and
			// is javac's, not source's.
			if classFile.DeclaredInner {
				dropLeading = 1
			}
			parts = append(parts, simpleClassName(classFile.ThisClass)+
				"("+parameterList(method, locals, isStatic, dropLeading, notes)+")")
		} else {
			returned := method.Descriptor[strings.LastIndex(method.Descriptor, ")")+1:]
			parts = append(parts,
				notes.typed(sourceTypeText(methodReturnType(method.Descriptor), scope), returned, targetReturn, 0, notes.decl),
				method.Name+"("+parameterList(method, locals, isStatic, 0, notes)+")")
		}
		head = strings.Join(parts, " ")
		var thrown []string
		for index, name := range ReadThrownExceptions(method, classFile.Pool) {
			thrown = append(thrown, notes.typed(typeName(name, scope), "L"+name+";", targetThrows, index, nil))
		}
		if len(thrown) > 0 {
			head += " throws " + strings.Join(thrown, ", ")
		}
		// An element of an annotation type says what it defaults to.
		if value, problem, ok := annotationDefault(method, classFile); ok && code == nil {
			if problem == "" {
				head += " default " + value
			} else {
				notes.notes = append(notes.notes, problem)
			}
		}
		front = notes.front()
	}

	if code == nil {
		return front, []string{head + ";"}, true, nil
	}
	if classFile.outline {
		return front, []string{head + " {", outlineBody, "}"}, true, nil
	}

	instructions, err := DecodeInstructions(classFile, code.Code)
	if err != nil {
		return nil, nil, false, err
	}
	var marks *bodyLines
	if classFile.marks != nil {
		marks = &bodyLines{method: classFile.marks.id(MethodKey{classFile.ThisClass, method.Name, method.Descriptor})}
	}
	body, reached, chainCall, err := decompileBody(classFile, code, instructions, locals, localTable, method, isStatic, marks, nil)
	reconstructed = true
	// A null argument to a method of a call's result is written with the
	// receiver cast to its raw class, where the whole body comes out that way.
	// It may then lean on what the receiver's type arguments said, or on names
	// javac made up, which the refusal had kept out of the text: it is held to
	// what a body written around a part is held to, or the refusal stands.
	var reason *notDecompilable
	if errors.As(err, &reason) && reason.reason == nullArgumentOfACall {
		classFile.rawReceivers = true
		raw, rawReached, rawChain, rawErr := decompileBody(classFile, code, instructions, methodLocals(), localTable, method, isStatic, marks, nil)
		classFile.rawReceivers = false
		if rawErr == nil {
			body, reached, chainCall, err = raw, rawReached, rawChain, nil
		}
	}
	if err != nil {
		if !errors.As(err, &reason) {
			return nil, nil, false, err
		}
		reconstructed = false
		partial, ok := writtenAround(reason, func(cuts map[regionCut]string) ([]string, error) {
			body, _, chained, err := decompileBody(classFile, code, instructions, methodLocals(), localTable, method, isStatic, marks, cuts)
			// A constructor whose part holds its chain call is left without one,
			// which only the implicit super() can stand in for.
			if err == nil && method.Name == "<init>" && chained == "" && chainCallStub(instructions, classFile) != "" {
				return nil, &notDecompilable{reason: reason.reason}
			}
			return body, err
		})
		if ok {
			return front, closeBody(head, partial, code, marks), false, nil
		}
		// A constructor that gave up keeps its chain call: without it the class
		// does not compile when the superclass has no no-arg constructor.
		chained := ""
		if len(reached) > 0 && chainCall != "" && reached[0] == chainCall {
			chained = reached[0]
		} else if method.Name == "<init>" {
			chained = chainCallStub(instructions, classFile)
		}
		body = nil
		if chained != "" {
			body = append(body, chained)
		}
		body = append(body, bailComment(instructions, reason.reason, "the bytecode is")...)
		// A static initializer has to be able to complete normally, so the bare
		// throw that marks every other unreconstructed body would not compile
		// here - but a class whose static state was never set has to fail where
		// it is used, not run on with the fields at their defaults.
		thrown := `throw new UnsupportedOperationException("cappu: not decompiled");`
		if method.Name == "<clinit>" {
			thrown = "if (true) " + thrown
		}
		// Every line of a body not written is where it throws, and so is every
		// line of the code it creates.
		if marks != nil {
			var all []methodLine
			for _, entry := range readLineNumbers(code) {
				all = append(all, methodLine{marks.method, entry.Line})
			}
			all = append(all, madeLines(classFile, instructions, classFile.marks, 0)...)
			slices.SortFunc(all, compareMethodLines)
			thrown = lineMarker(slices.Compact(all)) + thrown
		}
		body = append(body, thrown)
		marks = nil
	}
	return front, closeBody(head, body, code, marks), reconstructed, nil
}

// closeBody puts a written body between the head of its method and the brace
// that closes it, each line led by the source lines it holds when they are
// marked.
func closeBody(head string, body []string, code *Code, marks *bodyLines) []string {
	closing := "}"
	if marks != nil {
		perLine, after := attributeLines(readLineNumbers(code), *marks)
		for i, lines := range perLine {
			body[i] = lineMarker(lines) + body[i]
		}
		closing = lineMarker(after) + closing
	}
	return append(append([]string{head + " {"}, body...), closing)
}

func decompileBody(
	classFile *ClassFile,
	code *Code,
	instructions []Instruction,
	locals map[int]*local,
	localTable []localEntry,
	method Member,
	isStatic bool,
	lines *bodyLines,
	cuts map[regionCut]string,
) (body []string, reached []string, chained string, err error) {
	d := &bodyDecompiler{
		classFile:   classFile,
		locals:      locals,
		localTable:  localTable,
		returnType:  sourceTypeText(methodReturnType(method.Descriptor), scopeOf(classFile)),
		throws:      ReadThrownExceptions(method, classFile.Pool),
		bridge:      method.Flags&accBridge != 0,
		isStatic:    isStatic,
		names:       map[string]bool{},
		byName:      map[string]*local{},
		visited:     map[int]bool{},
		activeTries: map[*tryRegion]bool{},
		skip:        map[int]int{},
		innerFlags:  InnerClassFlags(classFile),
		bootstraps:  ReadBootstrapMethods(classFile),
		inlining:    map[string]bool{},
		typeErasures: typeErasures(
			SignatureOf(classFile.Attributes, classFile.Pool), SignatureOf(method.Attributes, classFile.Pool)),
		cuts: cuts,
	}
	if lines != nil {
		d.lineMethod = lines.method
	}
	if lines != nil {
		d.lineTable = readLineNumbers(code)
	}
	d.current = &d.statements
	// Written nested, an inner class's constructor has no parameter for the
	// instance it is created against - the head leaves javac's out - and the
	// body reads that instance as source does.
	if method.Name == "<init>" && classFile.DeclaredInner {
		cut := strings.LastIndex(classFile.ThisClass, "$")
		outer := typeName(classFile.ThisClass[:cut], scopeOf(classFile))
		if first, ok := locals[1]; ok && cut > 0 && first.Type == outer {
			first.Name = outer + ".this"
		}
	}
	for _, parameter := range locals {
		d.names[parameter.Name] = true
		d.byName[parameter.Name] = parameter
	}
	if err := d.run(instructions, code.Exceptions); err != nil {
		return nil, flattenStatements(d.statements), d.chained, err
	}
	if err := d.settleLinks(); err != nil {
		return nil, flattenStatements(d.statements), d.chained, err
	}
	// A variable every use asked for as an `Object` was declared one: javac
	// chose those overloads, returns and fields by the declaration, and the
	// value's own type would resolve them differently.
	for _, entry := range d.byName {
		if entry.AskedObject && !entry.Authoritative && !entry.Pinned && entry.Asked == "" && entry.Owner == "" &&
			!primitiveTypeNames[entry.Type] && entry.Type != "java.lang.Object" {
			if err := d.retype(entry, "java.lang.Object"); err != nil {
				return nil, flattenStatements(d.statements), d.chained, err
			}
		}
	}
	// A variable whose type stayed open was read only where any type reads the
	// same - compared with null, in a conditional's arm an Object takes, in a
	// `synchronized` - and an Object it is then: every value it holds is one,
	// and no overload, return or field asked for more.
	for _, entry := range d.byName {
		if entry.Open {
			if err := d.settle(entry, "", true); err != nil {
				return nil, flattenStatements(d.statements), d.chained, err
			}
		}
	}
	body = withHoisted(flattenStatements(d.hoisted), flattenStatements(d.statements), d.chained)
	if lines != nil {
		pcs, uptos := linePcs(body, d.statements)
		*lines = bodyLines{method: lines.method, pcs: pcs, uptos: uptos, written: d.writtenLines, instructions: instructions}
	}
	// Every void method ends in a `return` javac inserted; source does not.
	if len(body) > 0 && body[len(body)-1] == "return;" {
		body = body[:len(body)-1]
		if lines != nil {
			lines.pcs, lines.uptos = lines.pcs[:len(body)], lines.uptos[:len(body)]
		}
	}
	// A body that read javac's assertion flag and still names it is a shape the
	// `assert` was not written back from. That field is javac's and this file
	// does not declare it, so the body would not compile - and a body that does
	// not compile is not a reconstruction. A field source happens to call the
	// same thing is not javac's and keeps its reads.
	if d.readAssertionFlag {
		for _, line := range body {
			if strings.Contains(line, "$assertionsDisabled") {
				return nil, nil, "", bail("an assert this phase cannot write back")
			}
		}
	}
	if len(cuts) > 0 || classFile.rawReceivers {
		if err := d.writtenInPart(body); err != nil {
			return nil, nil, "", err
		}
	}
	// Only a body that is written passes what it passes: one refused whole
	// after all has no lambda in the text.
	classFile.passesLambda = classFile.passesLambda || d.lambdaArgument
	// An interface declares no static initializer, only its fields'.
	if method.Name == "<clinit>" && classFile.Flags&accInterface != 0 {
		classFile.initializers = initializedFields(classFile, d.statements)
	}
	return body, flattenStatements(d.statements), d.chained, nil
}

// initializedField is a static field and the value its initializer gives it,
// and the lines of the body that held it.
type initializedField struct {
	name, value string
	lines       []string
}

// initializedFields are the static fields of classFile statements assign and
// the values, when they are nothing but assignments of them, at most one of
// each, in the order the fields are declared: the initializers source wrote,
// as javac compiled them, and runs them in that order. Each statement is a
// line of the body. A condition javac tests for nothing right before a
// constant boolean is stored is what it left of `ON && false` (`if (ON) {}`,
// then `false`) or `ON || true`: the condition is still read, and the field
// is no constant variable.
func initializedFields(classFile *ClassFile, statements []stmt) []initializedField {
	if n := len(statements); n > 0 && statements[n-1].Text == "return;" && statements[n-1].Nested == nil {
		statements = statements[:n-1]
	}
	var fields []initializedField
	next := 0
	for i := 0; i < len(statements); i++ {
		var lines []string
		condition, opens := strings.CutPrefix(statements[i].Text, "if (")
		condition, closes := strings.CutSuffix(condition, ") {")
		tested := opens && closes
		if tested {
			if i+3 >= len(statements) || statements[i].Nested != nil || statements[i+1].Nested == nil ||
				len(*statements[i+1].Nested) != 0 || statements[i+2].Text != "}" || statements[i+2].Nested != nil {
				return nil
			}
			lines = []string{statements[i].Text, statements[i+2].Text}
			i += 3
		}
		one := statements[i]
		name, value, ok := strings.Cut(one.Text, " = ")
		if !ok || one.Nested != nil || !strings.HasSuffix(value, ";") {
			return nil
		}
		value = strings.TrimSuffix(value, ";")
		if tested {
			if !noSpaceText.MatchString(condition) {
				condition = "(" + condition + ")"
			}
			switch value {
			case "false":
				value = condition + " && false"
			case "true":
				value = condition + " || true"
			default:
				return nil
			}
		}
		for next < len(classFile.Fields) && (classFile.Fields[next].Name != name || classFile.Fields[next].Flags&accStatic == 0) {
			next++
		}
		if next == len(classFile.Fields) {
			return nil
		}
		fields = append(fields, initializedField{name, value, append(lines, one.Text)})
		next++
	}
	return fields
}

// initializers are the initializers of the fields an interface's `<clinit>`
// assigns, by field name, out of its body as closeBody wrote it: one line per
// statement, the last ones before the closing brace. Each takes the marks of
// the lines its statements held, and the last one those of the brace too,
// which javac gives no line of its own but another compiler may.
func initializers(classFile *ClassFile, body []string) map[string]string {
	values := map[string]string{}
	at := len(body) - 1
	for _, one := range classFile.initializers {
		at -= len(one.lines)
	}
	for i, one := range classFile.initializers {
		marked := ""
		for _, line := range one.lines {
			marked += strings.TrimSuffix(body[at], line)
			at++
		}
		if i == len(classFile.initializers)-1 {
			marked += strings.TrimSuffix(body[len(body)-1], "}")
		}
		value := one.value
		// javac folds what it can of an initializer - `DEBUG ? f() : 0` is
		// `0` - and a constant written as the initializer makes the field a
		// constant variable (JLS 4.12.4), whose reads javac inlines: they no
		// longer initialize the interface, and what its other initializers do
		// happens later or not at all. A conditional on `true` whose other arm
		// is a cast null is no constant expression, and compiles the same.
		field := classFile.Fields[slices.IndexFunc(classFile.Fields, func(field Member) bool {
			return field.Name == one.name && field.Flags&accStatic != 0
		})]
		if box, ok := constantBoxes[field.Descriptor]; ok && value != "null" && namesNothing(value) {
			folded := value
			if !noSpaceText.MatchString(folded) && !isConstantText(folded) {
				folded = "(" + folded + ")"
			}
			value = "true ? " + folded + " : (" + typeName(box, scopeOf(classFile)) + ") null"
		}
		values[one.name] = marked + value
	}
	return values
}

// namesNothing reports whether text names nothing but literals and primitive
// types: a constant expression, what javac leaves of one it folded part of
// (`(DEBUG ? f() : 2) + 1` is `2 + 1`).
func namesNothing(text string) bool {
	for _, name := range javaName.FindAllString(literalsText.ReplaceAllString(text, " "), -1) {
		if name != "true" && name != "false" && !primitiveTypeNames[name] {
			return false
		}
	}
	return true
}

var (
	// literalsText matches the literals in a value: strings, characters,
	// numbers and the non-finite constants written for them (nonFinite).
	literalsText = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|(?:java\.lang\.)?(?:Float|Double)\.(?:NaN|POSITIVE_INFINITY|NEGATIVE_INFINITY)|\b\d[\w.]*`)
	javaName     = regexp.MustCompile(`[A-Za-z_$][\w$]*`)
)

// constantBoxes are the types of a field that may be a constant variable, by
// descriptor, each with a reference type that may hold its value.
var constantBoxes = map[string]string{
	"Z": "java/lang/Boolean", "B": "java/lang/Byte", "C": "java/lang/Character", "S": "java/lang/Short",
	"I": "java/lang/Integer", "J": "java/lang/Long", "F": "java/lang/Float", "D": "java/lang/Double",
	"Ljava/lang/String;": "java/lang/String",
}

// generatedFields are the fields javac writes for itself, and regenerates from
// source.
var generatedFields = map[string]bool{"$VALUES": true, "$assertionsDisabled": true}

// generatedField reports the assertion flag javac adds to a class that asserts,
// by the name it gives it and the synthetic flag it marks it with - a field
// source wrote under that name is still source's.
func (d *bodyDecompiler) generatedField(name string) bool {
	if name != "$assertionsDisabled" {
		return false
	}
	for _, declared := range d.classFile.Fields {
		if declared.Name == name {
			return declared.Flags&accSynthetic != 0
		}
	}
	return false
}

// recordComponent is one component of a record: its name and its type, in
// declaration order.
type decompiledRecordComponent struct {
	Name string
	Type string
	// Descriptor is the raw one, which is what a generated member is recognised by.
	Descriptor string
	// Attributes are the component's own: its annotations.
	Attributes []Attribute
}

// recordComponents are the components of a record (JVMS 4.7.30), which is what
// its header declares - and what says which of its members javac generated.
func recordComponents(classFile *ClassFile) []decompiledRecordComponent {
	if classFile.SuperClass != "java/lang/Record" {
		return nil
	}
	attribute, ok := FindAttribute(classFile.Attributes, "Record")
	if !ok || len(attribute.Bytes) < 2 {
		return nil
	}
	b := attribute.Bytes
	be := binary.BigEndian
	count := int(be.Uint16(b))
	at := 2
	components := make([]decompiledRecordComponent, 0, count)
	for i := 0; i < count; i++ {
		if at+6 > len(b) {
			return nil
		}
		name := PoolUtf8(classFile.Pool, be.Uint16(b[at:]))
		descriptor := PoolUtf8(classFile.Pool, be.Uint16(b[at+2:]))
		attributes := int(be.Uint16(b[at+4:]))
		at += 6
		// Each component carries attributes of its own (a signature,
		// annotations), which are laid out like any other.
		var own []Attribute
		for j := 0; j < attributes; j++ {
			if at+6 > len(b) {
				return nil
			}
			end := at + 6 + int(be.Uint32(b[at+2:]))
			if end > len(b) {
				return nil
			}
			own = append(own, Attribute{Name: PoolUtf8(classFile.Pool, be.Uint16(b[at:])), Bytes: b[at+6 : end]})
			at = end
		}
		if name == "" || descriptor == "" {
			return nil
		}
		components = append(components, decompiledRecordComponent{
			Name:       name,
			Type:       descriptorSourceType(descriptor, scopeOf(classFile)),
			Descriptor: descriptor,
			Attributes: own,
		})
	}
	return components
}

// canonicalIsVarargs reports a record whose canonical constructor is variable
// arity, which is what a `T... xs` component in the header compiles to.
func canonicalIsVarargs(classFile *ClassFile, components []decompiledRecordComponent) bool {
	descriptor := canonicalDescriptor(components)
	for _, method := range classFile.Methods {
		if method.Name == "<init>" && method.Descriptor == descriptor {
			return method.Flags&accVarargs != 0
		}
	}
	return false
}

// canonicalDescriptor is the descriptor of a record's canonical constructor.
func canonicalDescriptor(components []decompiledRecordComponent) string {
	descriptor := "("
	for _, one := range components {
		descriptor += one.Descriptor
	}
	return descriptor + ")V"
}

// isGeneratedRecordMember reports whether method is one javac writes for a
// record: the accessor of a component, the canonical constructor that only
// stores them, or one of the three `ObjectMethods` members. A record may declare
// any of those itself, and then the body is not what javac generates.
func isGeneratedRecordMember(method Member, classFile *ClassFile, components []decompiledRecordComponent) bool {
	if method.Name == "equals" || method.Name == "hashCode" || method.Name == "toString" {
		code, err := ReadCode(method, classFile.Pool)
		if err != nil || code == nil {
			return false
		}
		instructions, err := DecodeInstructions(classFile, code.Code)
		if err != nil {
			return false
		}
		for _, one := range instructions {
			if one.Mnemonic != "invokedynamic" {
				continue
			}
			entry := PoolAt(classFile.Pool, uint16(one.Arg))
			if entry == nil || entry.Tag != TagInvokeDynamic {
				return false
			}
			bootstraps := ReadBootstrapMethods(classFile)
			if int(entry.Bootstrap) >= len(bootstraps) {
				return false
			}
			handle := PoolAt(classFile.Pool, bootstraps[entry.Bootstrap].HandleIndex)
			if handle == nil || handle.Tag != TagMethodHandle {
				return false
			}
			factory, ok := PoolMemberRef(classFile.Pool, handle.RefIndex)
			return ok && factory.Owner == "java/lang/runtime/ObjectMethods"
		}
		return false
	}
	body := func() []Instruction {
		code, err := ReadCode(method, classFile.Pool)
		if err != nil || code == nil {
			return nil
		}
		instructions, err := DecodeInstructions(classFile, code.Code)
		if err != nil {
			return nil
		}
		return instructions
	}
	// fieldOf is the field a `getfield`/`putfield` names, when it is this class'.
	fieldOf := func(instruction Instruction) string {
		field, ok := PoolMemberRef(classFile.Pool, uint16(instruction.Arg))
		if !ok || field.Owner != classFile.ThisClass {
			return ""
		}
		return field.Name + field.Descriptor
	}
	for _, component := range components {
		if component.Name != method.Name || method.Descriptor != "()"+component.Descriptor {
			continue
		}
		// An accessor javac wrote reads *that* component and returns it, and
		// nothing else: one that reads another one, or does anything more, is the
		// source's.
		kept := body()
		return len(kept) == 3 && kept[0].Mnemonic == "aload_0" && kept[1].Mnemonic == "getfield" &&
			fieldOf(kept[1]) == component.Name+component.Descriptor &&
			returnMnemonic.MatchString(kept[2].Mnemonic) &&
			recordAccessorIsTheHeaders(method, classFile, component)
	}
	if method.Name == "<init>" && method.Descriptor == canonicalDescriptor(components) {
		// One whose annotations are not the header's is source's too.
		if !recordConstructorIsTheHeaders(method, classFile, components) {
			return false
		}
		// The canonical constructor javac writes chains to `Record` and stores
		// each component into its own field, in order, from its own parameter -
		// one that source wrote does more, or does it differently, and has to stay.
		kept := body()
		if len(kept) != 2+len(components)*3+1 {
			return false
		}
		if kept[0].Mnemonic != "aload_0" || kept[1].Mnemonic != "invokespecial" {
			return false
		}
		chained, ok := PoolMemberRef(classFile.Pool, uint16(kept[1].Arg))
		if !ok || chained.Owner != "java/lang/Record" || chained.Name != "<init>" {
			return false
		}
		slot := 1
		for index, one := range components {
			load, read, store := kept[2+index*3], kept[3+index*3], kept[4+index*3]
			if load.Mnemonic != "aload_0" || !loadMnemonic.MatchString(read.Mnemonic) ||
				slotOf(read) != slot || store.Mnemonic != "putfield" ||
				fieldOf(store) != one.Name+one.Descriptor {
				return false
			}
			if one.Descriptor == "J" || one.Descriptor == "D" {
				slot += 2
			} else {
				slot++
			}
		}
		return kept[len(kept)-1].Mnemonic == "return"
	}
	return false
}

var (
	returnMnemonic = regexp.MustCompile(`^[ilfda]?return$`)
	loadMnemonic   = regexp.MustCompile(`^[ilfda]load(?:_\d)?$`)
)

// isEnumDeclaration reports an enum type. ACC_ENUM is also set on the anonymous
// subclass javac writes for an enum constant with a body - which is a plain
// class, not an enum declaration: it extends the enum type, and `enum X extends
// Y` is not Java.
func isEnumDeclaration(classFile *ClassFile) bool {
	return classFile.Flags&accEnum != 0 && classFile.SuperClass == "java/lang/Enum"
}

// enumConstants are the constants of an enum, in declaration order, as the body
// must open.
func enumConstants(classFile *ClassFile) []string {
	self := "L" + classFile.ThisClass + ";"
	// What the `<clinit>` built, when it was reconstructed: `RED(1, "r")` is
	// the constant list source wrote, and the constructor takes those.
	built := map[string]builtEnumConstant{}
	for _, one := range classFile.builtEnumConstants {
		built[one.Name] = one
	}
	var out []string
	// A line several constants are built on is the first one's: a later marker
	// would take it over.
	taken := map[methodLine]bool{}
	for _, field := range classFile.Fields {
		if field.Flags&accEnum == 0 || field.Descriptor != self {
			continue
		}
		constant, ok := built[field.Name]
		text := annotationsOf(field.Attributes, classFile).inline() + field.Name
		if ok && len(constant.Arguments) > 0 {
			text += "(" + strings.Join(constant.Arguments, ", ") + ")"
		}
		if ok && constant.Body != "" {
			text += " {\n" + constant.Body + "}"
		}
		if ok && classFile.marks != nil {
			var own []methodLine
			for _, line := range constant.Lines {
				if !taken[line] {
					own = append(own, line)
					taken[line] = true
				}
			}
			text = lineMarker(own) + text
		}
		out = append(out, text)
	}
	return out
}

// isGeneratedEnumMember reports `values` and `valueOf`, which javac generates for
// every enum; writing them out is a compile error ("already defined"), so they
// are not source. The two leading constructor parameters are dropped for the
// same reason (see parameterList).
func isGeneratedEnumMember(method Member, classFile *ClassFile) bool {
	if !isEnumDeclaration(classFile) {
		return false
	}
	self := "L" + classFile.ThisClass + ";"
	return (method.Name == "values" && method.Descriptor == "()["+self) ||
		(method.Name == "valueOf" && method.Descriptor == "(Ljava/lang/String;)"+self)
}

// isPermittedElsewhere reports a class a supertype of its own permits, while
// being neither final nor sealed itself - which is what `non-sealed` says. The
// supertype is read beside this file; without it there is nothing to go on.
func isPermittedElsewhere(classFile *ClassFile) bool {
	if classFile.Siblings == nil || classFile.Flags&accFinal != 0 || classFile.Flags&accEnum != 0 {
		return false
	}
	supertypes := append([]string{}, classFile.Interfaces...)
	if classFile.SuperClass != "" {
		supertypes = append(supertypes, classFile.SuperClass)
	}
	for _, name := range supertypes {
		parent, ok := SiblingClass(classFile.Siblings, name)
		if !ok {
			continue
		}
		for _, permitted := range PermittedSubclasses(parent) {
			if permitted == classFile.ThisClass {
				return true
			}
		}
	}
	return false
}

// hiddenPermits are the private classes the `permits` clause of a top-level
// class would have to name or name through - `Outer.Hidden`, or
// `Outer.Hidden.Sub` - which its header cannot: a private member is only
// visible in the body. inside reports that every permitted subclass is
// declared in that body, where source needs no clause at all.
func hiddenPermits(classFile *ClassFile) (hidden map[string]bool, inside bool) {
	if classFile.DeclaredNested || strings.Contains(simpleClassName(classFile.ThisClass), "$") {
		return nil, false
	}
	innerFlags := InnerClassFlags(classFile)
	hidden, inside = map[string]bool{}, true
	for _, one := range PermittedSubclasses(classFile) {
		if !strings.HasPrefix(one, classFile.ThisClass+"$") {
			inside = false
			continue
		}
		for name := one; name != classFile.ThisClass; name = enclosingOf(name) {
			if innerFlags[name]&accPrivate != 0 {
				hidden[name] = true
			}
		}
	}
	return hidden, inside
}

// writableTypeName reports a binary name source could have written: an
// anonymous or local class is named after the method it sits in, which is not
// a name a `permits` clause can hold.
func writableTypeName(binaryName string) bool {
	for _, part := range strings.Split(binaryName, "$") {
		if part == "" || (part[0] >= '0' && part[0] <= '9') {
			return false
		}
	}
	return true
}

func classHead(classFile *ClassFile, components []decompiledRecordComponent, notes *annotationSet) string {
	isInterface := classFile.Flags&accInterface != 0
	isAnnotation := classFile.Flags&accAnnotation != 0
	isEnum := isEnumDeclaration(classFile)
	scope := scopeOf(classFile)
	keyword := "class"
	switch {
	case isAnnotation:
		keyword = "@interface"
	case isInterface:
		keyword = "interface"
	case isEnum:
		keyword = "enum"
	}
	head := accessModifiers(classFile.Flags)
	if !isInterface && !isEnum && classFile.Flags&accFinal != 0 {
		head = append(head, "final")
	}
	// An enum carrying constant bodies is ACC_ABSTRACT, but `abstract enum` is
	// not something Java lets you write.
	if !isInterface && !isEnum && classFile.Flags&accAbstract != 0 {
		head = append(head, "abstract")
	}
	// A sealed type names what it permits; javac keeps that list in an
	// attribute of its own, in the order source wrote it. An enum carrying
	// constant bodies is sealed over those bodies, which source does not write
	// - `sealed enum` is not Java, and a body has no name to permit.
	permits := PermittedSubclasses(classFile)
	if isEnum || isAnnotation {
		permits = nil
	}
	for _, one := range permits {
		if !writableTypeName(one) {
			permits = nil
			break
		}
	}
	// The header of a top-level class cannot name a private class nested in
	// it, nor one nested in such a class, so source left the clause out there,
	// and javac permits the subclasses the file declares. Where those are all
	// the attribute lists, leaving it out says the same; where another file
	// declares one, the clause has to stand (see hiddenPermits).
	namesPermits := len(permits) > 0
	if hidden, inside := hiddenPermits(classFile); len(hidden) > 0 && inside {
		namesPermits = false
	}
	if len(permits) > 0 {
		head = append(head, "sealed")
	} else if isPermittedElsewhere(classFile) {
		// A permitted subclass that neither closes the hierarchy nor is final
		// has to say so: Java takes no silence there.
		head = append(head, "non-sealed")
	}
	// A generic class declares its type parameters, or a use that names type
	// arguments has nothing to apply them to.
	name := simpleClassName(classFile.ThisClass)
	alone := strings.Contains(name, "$") && !classFile.DeclaredNested
	if parameters, ok := classTypeParameters(SignatureOf(classFile.Attributes, classFile.Pool), scope, alone); ok {
		name += parameters
	}
	head = append(head, keyword, name)
	if components != nil {
		// A record declares its state in the header, and `final` is implicit.
		head = head[:0]
		head = append(head, accessModifiers(classFile.Flags)...)
		var declared []string
		for index, one := range components {
			own := recordComponentAnnotations(classFile, one)
			typ := own.typed(sourceTypeText(one.Type, scopeOf(classFile)), one.Descriptor, targetField, 0, own.decl)
			// A variable arity component is one of a variable arity canonical
			// constructor, and the other way around.
			if index == len(components)-1 && strings.HasSuffix(typ, "[]") && canonicalIsVarargs(classFile, components) {
				typ = typ[:len(typ)-2] + "..."
			}
			declared = append(declared, own.inline()+typ+" "+one.Name)
		}
		head = append(head, "record",
			simpleClassName(classFile.ThisClass)+"("+strings.Join(declared, ", ")+")")
	}
	// The implicit supertypes are not written in source.
	implicit := map[string]bool{"java/lang/Object": true, "java/lang/Enum": true, "java/lang/Record": true}
	if !isInterface && classFile.SuperClass != "" && !implicit[classFile.SuperClass] {
		head = append(head, "extends",
			notes.typed(typeName(classFile.SuperClass, scope), "L"+classFile.SuperClass+";", targetSupertype, superclassIndex, nil))
	}
	var interfaces []string
	for index, name := range classFile.Interfaces {
		if name != "java/lang/annotation/Annotation" {
			interfaces = append(interfaces, notes.typed(typeName(name, scope), "L"+name+";", targetSupertype, index, nil))
		}
	}
	if len(interfaces) > 0 {
		if isInterface {
			head = append(head, "extends")
		} else {
			head = append(head, "implements")
		}
		head = append(head, strings.Join(interfaces, ", "))
	}
	if namesPermits {
		var named []string
		for _, one := range permits {
			named = append(named, typeName(one, scope))
		}
		head = append(head, "permits", strings.Join(named, ", "))
	}
	return strings.Join(head, " ") + " {"
}

// --- entry points --------------------------------------------------------------------

// DecompileClass renders one class as (unformatted) Java source.
func DecompileClass(classFile *ClassFile) (string, error) {
	classFile.written, classFile.around = &[]*ClassFile{classFile}, nil
	text, _, err := decompileClassAt(classFile, 0)
	if err != nil {
		return "", err
	}
	return withSimpleNames(text, classFile), nil
}

// NestedClasses names the classes a class declares, in the order their names
// sort. An anonymous or local class is left out: javac named it for the place
// it was written, which is not a name source could write, and it is read back
// where it was written instead.
func NestedClasses(classFile *ClassFile) []string {
	var names []string
	for name := range InnerClassFlags(classFile) {
		if !strings.HasPrefix(name, classFile.ThisClass+"$") {
			continue
		}
		simple := name[len(classFile.ThisClass)+1:]
		if simple == "" || strings.Contains(simple, "$") || (simple[0] >= '0' && simple[0] <= '9') {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// NestedDepth bounds how far a file follows the classes it declares. A class
// file javac wrote cannot nest without end; one that was edited could.
const NestedDepth = 8

// decompileClassAt also reports how many lines stand in front of the head of
// the class: its annotations.
func decompileClassAt(classFile *ClassFile, depth int) (string, int, error) {
	var lines []string
	packageName := ""
	if slash := strings.LastIndex(classFile.ThisClass, "/"); slash > 0 {
		packageName = strings.ReplaceAll(classFile.ThisClass[:slash], "/", ".")
	}
	notes := annotationsOf(classFile.Attributes, classFile)
	// A package-info.class only carries the package's annotations, and its name
	// is not an identifier - the package declaration and what stands in front
	// of it is the whole source.
	if simpleClassName(classFile.ThisClass) == "package-info" {
		if packageName == "" {
			return "", 0, nil
		}
		return strings.Join(append(notes.front(), "package "+packageName+";"), "\n") + "\n", 0, nil
	}
	if packageName != "" {
		lines = append(lines, "package "+packageName+";", "")
	}
	// Methods first: whether the static initializer came back decides how the
	// static fields have to be declared.
	generated := generatedConstructor(classFile)
	components := recordComponents(classFile)
	var bodies [][]string
	var initialized map[string]string
	staticInitializerLost := false
	for i := range classFile.Methods {
		method := classFile.Methods[i]
		// An outline is of what source declared, which no bridge is.
		if method.Flags&(accSynthetic|accBridge) != 0 && (classFile.outline || !writtenBridge(method, classFile)) ||
			isGeneratedEnumMember(method, classFile) ||
			generated != nil && &classFile.Methods[i] == generated ||
			// A record's accessors, its canonical constructor and the three
			// members `ObjectMethods` builds are the header, written out.
			components != nil && isGeneratedRecordMember(method, classFile, components) {
			continue
		}
		// An outline is of what a class declares; a static initializer has no
		// signature to show.
		if classFile.outline && method.Name == "<clinit>" {
			continue
		}
		body, reconstructed, err := methodSource(method, classFile, nil)
		if err != nil {
			return "", 0, err
		}
		if !reconstructed && method.Name == "<clinit>" {
			staticInitializerLost = true
		}
		if reconstructed && method.Name == "<clinit>" && classFile.initializers != nil {
			initialized = initializers(classFile, body)
			continue
		}
		// A static initializer left empty held nothing but what javac
		// generates - an enum's constants and the array it keeps them in.
		if method.Name == "<clinit>" && reconstructed && len(body) == 2 {
			continue
		}
		bodies = append(bodies, body)
	}

	head := classHead(classFile, components, notes)
	front := notes.front()
	lines = append(append(lines, front...), head)
	if isEnumDeclaration(classFile) {
		// An enum body opens with its constant list; even an empty one needs
		// the `;` before any member. How the constants are constructed lives in
		// <clinit>, which this phase does not reconstruct.
		lines = append(lines, strings.Join(enumConstants(classFile), ", ")+";")
	}
	for _, field := range classFile.Fields {
		// Enum constants are the constant list above, not fields. A synthetic
		// field is kept - the captured outer instance (`this$0`) and captured
		// locals (`val$x`) are referenced by real method bodies - except the two
		// javac generates on its own, which would clash with the ones it
		// regenerates.
		if field.Flags&accEnum != 0 || (field.Flags&accSynthetic != 0 && generatedFields[field.Name]) {
			continue
		}
		// Written inside the class that declares it, an inner class is handed
		// the instance it was created against, and javac writes the field that
		// holds it again from the declaration.
		if enclosing, ok := enclosingField(classFile); classFile.DeclaredNested && ok && field.Name == enclosing.Name {
			continue
		}
		// A record's components are its state: declaring the fields again is not
		// something Java lets you write.
		isComponent := false
		for _, one := range components {
			if one.Name == field.Name {
				isComponent = true
			}
		}
		if isComponent {
			continue
		}
		keepFinal := !staticInitializerLost || field.Flags&accStatic == 0
		lines = append(lines, fieldSource(field, classFile, keepFinal, initialized))
	}
	for _, body := range bodies {
		lines = append(append(lines, ""), body...)
	}
	// A file that names `Outer.Inner` has to declare it.
	if classFile.Siblings != nil && depth < NestedDepth {
		for _, name := range NestedClasses(classFile) {
			nested, ok := SiblingClass(classFile.Siblings, name)
			if !ok {
				continue
			}
			nested.Siblings, nested.DeclaredNested, nested.outline = classFile.Siblings, true, classFile.outline
			nested.marks = classFile.marks
			classFile.writes(nested)
			nested.DeclaredInner = InnerClassFlags(classFile)[name]&accStatic == 0
			// A class file cannot say `private` or `protected` of itself: the
			// access source wrote is the one recorded here.
			// One the header of the file's class has to name in its `permits`
			// cannot be private, and keeps the package access of its own flags.
			nested.widened = classFile.widened
			if hidden, inside := hiddenPermits(classFile); len(hidden) > 0 && !inside {
				nested.widened = hidden
			}
			if !nested.widened[name] {
				const access = accPublic | accProtected | accPrivate
				nested.Flags = nested.Flags&^access | InnerClassFlags(classFile)[name]&access
			}
			text, head, err := decompileClassAt(nested, depth+1)
			if err != nil {
				return "", 0, err
			}
			declared := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
			for len(declared) > 0 && (strings.HasPrefix(declared[0], "package ") || declared[0] == "") {
				declared = declared[1:]
			}
			if len(declared) <= head {
				continue
			}
			simple := name[strings.LastIndex(name, "$")+1:]
			declared[head] = nestedDeclaration(declared[head], simpleClassName(name), simple,
				InnerClassFlags(classFile)[name])
			renameConstructors(declared, simpleClassName(name), simple)
			lines = append(append(lines, ""), declared...)
		}
	}
	lines = append(lines, "}")
	return strings.Join(lines, "\n") + "\n", len(front), nil
}

// storesOnlyTheEnclosingInstance reports a constructor that has done nothing
// so far but store the instance it was created against - javac's own
// statement, which it writes again from a nested declaration.
func storesOnlyTheEnclosingInstance(d *bodyDecompiler) bool {
	enclosing, ok := enclosingField(d.classFile)
	if !ok {
		return false
	}
	want := "this." + enclosing.Name + " = "
	for _, one := range flattenStatements(d.statements) {
		if !strings.HasPrefix(strings.TrimSpace(one), want) {
			return false
		}
	}
	return len(d.statements) > 0
}

// enclosingOf names the class a nested one is declared in, empty for a class
// that is not nested.
func enclosingOf(binaryName string) string {
	at := strings.LastIndex(binaryName, "$")
	if at < 0 {
		return ""
	}
	return binaryName[:at]
}

// enclosingField is the field javac gives an inner class to hold the instance
// it was created against: synthetic, named `this$N`, and of the type of the
// class around it. A field source wrote under that name is none of those
// together.
func enclosingField(classFile *ClassFile) (Member, bool) {
	at := strings.LastIndex(classFile.ThisClass, "$")
	if at < 0 {
		return Member{}, false
	}
	enclosing := "L" + classFile.ThisClass[:at] + ";"
	for _, field := range classFile.Fields {
		if field.Flags&accSynthetic != 0 && strings.HasPrefix(field.Name, "this$") &&
			field.Descriptor == enclosing {
			return field, true
		}
	}
	return Member{}, false
}

// nestedDeclaration rewrites a declaration for the file that declares it: the
// name loses the class it is nested in, and a class says `static`, which
// nothing else in its own text does. An interface, an enum and a record are
// static by being nested and say nothing.
func nestedDeclaration(declaration, binary, simple string, access uint16) string {
	// The keyword stands in front of the name; what follows the name may hold
	// anything, an annotation's string that says `class ` included.
	modifiers := max(strings.Index(declaration, binary), 0)
	declaration = strings.Replace(declaration, binary, simple, 1)
	// An inner class says nothing; a static nested class says `static`, which
	// nothing in its own text does. An interface, an enum and a record are
	// static by being nested and say nothing either.
	at := strings.Index(declaration[:modifiers], "class ")
	if access&accStatic == 0 || at < 0 || strings.Contains(declaration[:at], "static") {
		return declaration
	}
	return declaration[:at] + "static " + declaration[at:]
}

// renameConstructors gives a nested class's constructors the name the file
// declares it under: a constructor is named for its class, and in the class
// file that name carries the class it is nested in.
func renameConstructors(body []string, binary, simple string) {
	declaration := regexp.MustCompile(`^(\s*(?:[a-z]+ )*)` + regexp.QuoteMeta(binary) + `\(`)
	for i, line := range body {
		body[i] = declaration.ReplaceAllString(line, "${1}"+simple+"(")
	}
}

// Decompile renders one class file's bytes as Java source. The text is
// unformatted: callers pass it through the formatter.
func Decompile(b []byte) (string, error) { return DecompileWith(b, nil) }

// DecompileWith is Decompile with the classes javac generated beside this one
// to hand - a caller that knows where the bytes came from can read them, and
// some shapes only that answers.
func DecompileWith(b []byte, siblings Siblings) (string, error) {
	classFile, err := ReadClassFile(b)
	if err != nil {
		return "", err
	}
	classFile.Siblings = siblings
	// A module descriptor carries no members: rendering it as a class would
	// print a plausible-looking empty type, so it is read as what it declares.
	if classFile.Flags&accModule != 0 {
		return decompileModule(classFile)
	}
	return DecompileClass(classFile)
}
