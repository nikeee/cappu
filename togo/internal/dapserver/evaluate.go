package dapserver

// The expression evaluator behind `evaluate` (watch, hover, debug console),
// breakpoint conditions and logpoints. An expression is parsed with cappu's
// Java parser and walked against the suspended program: names are the frame's
// locals, the fields of `this` and of the enclosing classes, and the classes
// the frame's source file can name; values are read with the JDWP calls of the
// variables view; methods run in the debuggee (invoke.go). Types are the
// runtime types of the values, not the static types javac would see: an
// overload is picked as javac picks one, but by the arguments' runtime types.
//
// Not evaluated: assignments and ++/--, `new`, lambdas, method references,
// switch expressions, class literals, text blocks, varargs calls and array
// types in casts and instanceof. All callers hold s.mu.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/dap"
	"github.com/nikeee/cappu/internal/jdwp"
)

func (s *Session) onEvaluate(raw json.RawMessage) (any, error) {
	var args dap.EvaluateArguments
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil, errNotLaunched
	}
	frame, ok := s.frame(args.FrameID)
	if !ok {
		return nil, errors.New("an expression is evaluated in a stack frame of a stopped thread")
	}
	o, err := s.evaluate(frame, args.Expression, args.Context == "hover")
	if err != nil {
		return nil, err
	}
	if o.v.Tag == jdwp.TagVoid {
		return dap.EvaluateResponseBody{Result: "void", Type: "void"}, nil
	}
	// An object shows its own type and expands like one in the variables view.
	signature := o.sig
	if o.v.Object && o.v.ObjectID != 0 {
		_, typeID, err := jdwp.ObjectReferenceType(s.client, o.v.ObjectID)
		if err != nil {
			return nil, err
		}
		signature = s.classSignature(typeID)
	}
	if args.Context != "hover" {
		s.summaryThread = frame.threadID
		defer func() { s.summaryThread = 0 }()
	}
	v := s.variable("", signature, o.v)
	return dap.EvaluateResponseBody{
		Result:             v.Value,
		Type:               v.Type,
		VariablesReference: v.VariablesReference,
		IndexedVariables:   v.IndexedVariables,
	}, nil
}

// operand is what a (sub)expression evaluates to: a value, or a type when the
// expression names a class (the left side of a static member).
type operand struct {
	v jdwp.Value
	// sig is the declared type of the variable or method the value came from,
	// "" when there is none (a literal, a computed value).
	sig string

	isType  bool
	typeID  uint64
	typeTag byte
}

type evaluator struct {
	s     *Session
	frame frameHandle
	// noInvoke forbids running code in the debuggee: evaluating for a hover
	// must have no side effects.
	noInvoke bool
	source   string // what the nodes' positions are offsets in
	imports  []sourceImport
	imported bool
}

// unresolvedError is a name that is no variable, field or class. A qualified
// class name fails this way segment by segment until it names a class.
type unresolvedError struct{ name string }

func (e *unresolvedError) Error() string { return "cannot resolve " + e.name }

// plain keeps an unresolved name from being completed by an enclosing
// expression that is no part of the name.
func plain(err error) error {
	var unresolved *unresolvedError
	if errors.As(err, &unresolved) {
		return errors.New(err.Error())
	}
	return err
}

const expressionPrefix = "class C{Object v="

// parseExpression parses a Java expression with the compiler's parser, as the
// initializer of a field.
func parseExpression(text string) (init *compiler.Node, source string, err error) {
	if strings.TrimSpace(text) == "" {
		return nil, "", errors.New("empty expression")
	}
	source = expressionPrefix + text + "\n;}"
	file := compiler.ParseSourceFile("", source).AsSourceFile()
	if len(file.ParseDiagnostics) > 0 {
		return nil, "", fmt.Errorf("not a Java expression: %s", file.ParseDiagnostics[0].MessageText)
	}
	invalid := errors.New("not a Java expression")
	if len(file.Statements.Nodes) != 1 || file.Statements.Nodes[0].Kind != compiler.ClassDeclaration {
		return nil, "", invalid
	}
	members := file.Statements.Nodes[0].AsClassDeclaration().Members.Nodes
	if len(members) != 1 || members[0].Kind != compiler.FieldDeclaration {
		return nil, "", invalid
	}
	declarators := members[0].AsFieldDeclaration().Declarators.Nodes
	if len(declarators) != 1 {
		return nil, "", invalid
	}
	init = declarators[0].AsVariableDeclarator().Initializer
	if init == nil || source[compiler.SkipTrivia(source, init.End):] != ";}" {
		return nil, "", invalid
	}
	return init, source, nil
}

// evaluate evaluates a Java expression in a frame.
func (s *Session) evaluate(frame frameHandle, text string, noInvoke bool) (operand, error) {
	if s.timedOut[frame.threadID] {
		return operand{}, errStillRunning
	}
	node, source, err := parseExpression(text)
	if err != nil {
		return operand{}, err
	}
	e := &evaluator{s: s, frame: frame, noInvoke: noInvoke, source: source}
	return e.value(node)
}

// value evaluates an expression that has to be a value.
func (e *evaluator) value(n *compiler.Node) (operand, error) {
	o, err := e.target(n)
	if err != nil {
		return operand{}, plain(err)
	}
	if o.isType {
		return operand{}, fmt.Errorf("%s is a type, not a value", SignatureToType(e.s.classSignature(o.typeID)))
	}
	return o, nil
}

// target evaluates an expression that may also name a type.
func (e *evaluator) target(n *compiler.Node) (operand, error) {
	switch n.Kind {
	case compiler.Identifier:
		name := n.AsIdentifier().Text
		if o, ok, err := e.variable(name); err != nil || ok {
			return o, err
		}
		if t, ok := e.typeNamed(name); ok {
			return t, nil
		}
		return operand{}, &unresolvedError{name}
	case compiler.PropertyAccessExpression:
		d := n.AsPropertyAccessExpression()
		if d.Name == nil || d.Name.Kind != compiler.Identifier {
			return operand{}, errors.New("unsupported member access")
		}
		name := d.Name.AsIdentifier().Text
		left, err := e.target(d.Expression)
		var unresolved *unresolvedError
		if errors.As(err, &unresolved) {
			qualified := unresolved.name + "." + name
			if t, ok := e.typeBySignature("L" + strings.ReplaceAll(qualified, ".", "/") + ";"); ok {
				return t, nil
			}
			return operand{}, &unresolvedError{qualified}
		}
		if err != nil {
			return operand{}, err
		}
		if left.isType {
			return e.staticMember(left, name)
		}
		return e.member(left, name)
	}
	return e.expression(n)
}

func (e *evaluator) expression(n *compiler.Node) (operand, error) {
	switch n.Kind {
	case compiler.ParenthesizedExpression:
		return e.value(n.AsParenthesizedExpression().Expression)
	case compiler.NumericLiteral:
		return numericLiteral(n)
	case compiler.CharacterLiteral:
		units := utf16.Encode([]rune(n.AsLiteralExpression().Value))
		if len(units) != 1 {
			return operand{}, errors.New("a char literal holds one character")
		}
		return primitive(jdwp.TagChar, int64(units[0]), 0), nil
	case compiler.StringLiteral:
		return e.newString(n.AsLiteralExpression().Value)
	case compiler.TrueKeyword, compiler.FalseKeyword:
		return boolean(n.Kind == compiler.TrueKeyword), nil
	case compiler.NullKeyword:
		return operand{v: jdwp.Value{Tag: jdwp.TagObject, Object: true}}, nil
	case compiler.ThisExpression:
		if n.AsThisExpression().Qualifier != nil {
			return operand{}, errors.New("the debugger does not evaluate a qualified this")
		}
		e.frame = e.s.freshFrame(e.frame)
		this, err := jdwp.StackFrameThisObject(e.s.client, e.frame.threadID, e.frame.frameID)
		if err != nil {
			return operand{}, err
		}
		if this.ObjectID == 0 {
			return operand{}, errors.New("there is no this in a static method")
		}
		return operand{v: this, sig: e.s.classSignature(e.frame.location.ClassID)}, nil
	case compiler.ElementAccessExpression:
		return e.element(n.AsElementAccessExpression())
	case compiler.CallExpression:
		return e.call(n.AsCallExpression())
	case compiler.PrefixUnaryExpression:
		return e.unary(n.AsPrefixUnaryExpression())
	case compiler.BinaryExpression:
		return e.binary(n.AsBinaryExpression())
	case compiler.ConditionalExpression:
		d := n.AsConditionalExpression()
		condition, err := e.truth(d.Condition)
		if err != nil {
			return operand{}, err
		}
		if condition {
			return e.value(d.WhenTrue)
		}
		return e.value(d.WhenFalse)
	case compiler.InstanceofExpression:
		return e.instanceOf(n.AsInstanceofExpression())
	case compiler.CastExpression:
		return e.cast(n.AsCastExpression())
	}
	return operand{}, errors.New("the debugger does not evaluate this kind of expression")
}

// --- Literals and primitives --------------------------------------------------

func primitive(tag byte, i int64, f float64) operand {
	return operand{v: jdwp.Value{Tag: tag, Int: i, Float: f}, sig: string(tag)}
}

func boolean(b bool) operand {
	return operand{v: jdwp.Value{Tag: jdwp.TagBoolean, Bool: b}, sig: "Z"}
}

func numericLiteral(n *compiler.Node) (operand, error) {
	if c := compiler.FoldConstant(n); c != nil {
		if c.Kind == compiler.ConstLong {
			return primitive(jdwp.TagLong, c.Int, 0), nil
		}
		return primitive(jdwp.TagInt, c.Int, 0), nil
	}
	text := strings.ReplaceAll(n.AsLiteralExpression().Value, "_", "")
	tag, bits := jdwp.TagDouble, 64
	if strings.HasSuffix(text, "f") || strings.HasSuffix(text, "F") {
		tag, bits = jdwp.TagFloat, 32
	}
	f, err := strconv.ParseFloat(strings.TrimRight(text, "fFdD"), bits)
	if err != nil {
		return operand{}, fmt.Errorf("%s is not a number", text)
	}
	return primitive(tag, 0, f), nil
}

// newString creates a java.lang.String in the debuggee.
func (e *evaluator) newString(text string) (operand, error) {
	id, err := jdwp.CreateString(e.s.client, text)
	if err != nil {
		return operand{}, err
	}
	e.s.pin(id)
	return operand{v: jdwp.Value{Tag: jdwp.TagString, Object: true, ObjectID: id}, sig: "Ljava/lang/String;"}, nil
}

// unboxed is the primitive in a java.lang.Integer and its like; every other
// value is returned as it is.
func (e *evaluator) unboxed(o operand) operand {
	if !o.v.Object || o.v.ObjectID == 0 || o.v.Tag != jdwp.TagObject {
		return o
	}
	_, typeID, err := jdwp.ObjectReferenceType(e.s.client, o.v.ObjectID)
	if err != nil || !boxedTypes[e.s.classSignature(typeID)] {
		return o
	}
	if v, ok := e.s.declaredFieldValue(o.v.ObjectID, typeID, "value"); ok {
		return operand{v: v, sig: string(v.Tag)}
	}
	return o
}

// numericRank orders the numeric types by widening; char and the small
// integers are ints in arithmetic.
var numericRank = map[byte]int{
	jdwp.TagByte: 1, jdwp.TagShort: 2, jdwp.TagChar: 2, jdwp.TagInt: 3,
	jdwp.TagLong: 4, jdwp.TagFloat: 5, jdwp.TagDouble: 6,
}

func isNumeric(o operand) bool { return !o.v.Object && numericRank[o.v.Tag] != 0 }

func isFloating(tag byte) bool { return tag == jdwp.TagFloat || tag == jdwp.TagDouble }

// asFloat and asInt read a numeric value as the wider type.
func asFloat(v jdwp.Value) float64 {
	if isFloating(v.Tag) {
		return v.Float
	}
	return float64(v.Int)
}

func asInt(v jdwp.Value) int64 {
	if isFloating(v.Tag) {
		return javaFloatToInt(v.Float, math.MinInt64, math.MaxInt64)
	}
	return v.Int
}

// javaFloatToInt is Java's narrowing of a floating-point value: NaN is 0 and
// the range saturates.
func javaFloatToInt(f float64, lowest, highest int64) int64 {
	switch {
	case math.IsNaN(f):
		return 0
	case f <= float64(lowest):
		return lowest
	case f >= float64(highest):
		return highest
	}
	return int64(f)
}

// convertPrimitive converts a numeric value to the primitive type with that
// tag, like a cast does.
func convertPrimitive(v jdwp.Value, tag byte) jdwp.Value {
	out := jdwp.Value{Tag: tag}
	switch tag {
	case jdwp.TagDouble:
		out.Float = asFloat(v)
	case jdwp.TagFloat:
		out.Float = float64(float32(asFloat(v)))
	case jdwp.TagLong:
		out.Int = asInt(v)
	default:
		i := v.Int
		if isFloating(v.Tag) {
			i = javaFloatToInt(v.Float, math.MinInt32, math.MaxInt32)
		}
		switch tag {
		case jdwp.TagInt:
			out.Int = int64(int32(i))
		case jdwp.TagShort:
			out.Int = int64(int16(i))
		case jdwp.TagByte:
			out.Int = int64(int8(i))
		case jdwp.TagChar:
			out.Int = int64(uint16(i))
		}
	}
	return out
}

// --- Operators --------------------------------------------------------------

func (e *evaluator) truth(n *compiler.Node) (bool, error) {
	o, err := e.value(n)
	if err != nil {
		return false, err
	}
	return e.asBool(o)
}

func (e *evaluator) asBool(o operand) (bool, error) {
	if o = e.unboxed(o); o.v.Object || o.v.Tag != jdwp.TagBoolean {
		return false, fmt.Errorf("%s is not a boolean", e.typeName(o))
	}
	return o.v.Bool, nil
}

func (e *evaluator) unary(d *compiler.PrefixUnaryExpressionData) (operand, error) {
	o, err := e.value(d.Operand)
	if err != nil {
		return operand{}, err
	}
	o = e.unboxed(o)
	if d.Operator == compiler.ExclamationToken {
		b, err := e.asBool(o)
		return boolean(!b), err
	}
	if !isNumeric(o) {
		return operand{}, fmt.Errorf("%s is not a number", e.typeName(o))
	}
	tag := promoted(o.v.Tag, jdwp.TagInt)
	v := convertPrimitive(o.v, tag)
	switch d.Operator {
	case compiler.PlusToken:
	case compiler.MinusToken:
		v.Int, v.Float = -v.Int, -v.Float
	case compiler.TildeToken:
		if isFloating(tag) {
			return operand{}, errors.New("~ needs an integer")
		}
		v.Int = ^v.Int
	default:
		return operand{}, errors.New("the debugger does not evaluate ++ and --")
	}
	return operand{v: convertPrimitive(v, tag), sig: string(tag)}, nil
}

// promoted is the type of an arithmetic operation on two numeric types.
func promoted(a, b byte) byte {
	for _, tag := range []byte{jdwp.TagDouble, jdwp.TagFloat, jdwp.TagLong} {
		if a == tag || b == tag {
			return tag
		}
	}
	return jdwp.TagInt
}

func (e *evaluator) binary(d *compiler.BinaryExpressionData) (operand, error) {
	op := d.OperatorToken
	if op == compiler.AmpersandAmpersandToken || op == compiler.BarBarToken {
		left, err := e.truth(d.Left)
		if err != nil || left == (op == compiler.BarBarToken) {
			return boolean(left), err
		}
		right, err := e.truth(d.Right)
		return boolean(right), err
	}
	left, err := e.value(d.Left)
	if err != nil {
		return operand{}, err
	}
	right, err := e.value(d.Right)
	if err != nil {
		return operand{}, err
	}
	if op == compiler.PlusToken && (isString(left) || isString(right)) {
		a, err := e.text(left)
		if err != nil {
			return operand{}, err
		}
		b, err := e.text(right)
		if err != nil {
			return operand{}, err
		}
		return e.newString(a + b)
	}
	if (op == compiler.EqualsEqualsToken || op == compiler.ExclamationEqualsToken) && left.v.Object && right.v.Object {
		// Two references: the same object. A JDWP object id stands for one object.
		return boolean((left.v.ObjectID == right.v.ObjectID) == (op == compiler.EqualsEqualsToken)), nil
	}
	left, right = e.unboxed(left), e.unboxed(right)
	if !left.v.Object && !right.v.Object && left.v.Tag == jdwp.TagBoolean && right.v.Tag == jdwp.TagBoolean {
		a, b := left.v.Bool, right.v.Bool
		switch op {
		case compiler.EqualsEqualsToken:
			return boolean(a == b), nil
		case compiler.ExclamationEqualsToken, compiler.CaretToken:
			return boolean(a != b), nil
		case compiler.AmpersandToken:
			return boolean(a && b), nil
		case compiler.BarToken:
			return boolean(a || b), nil
		}
	}
	if !isNumeric(left) || !isNumeric(right) {
		return operand{}, fmt.Errorf("this operator cannot be applied to %s and %s", e.typeName(left), e.typeName(right))
	}
	return arithmetic(op, left.v, right.v)
}

// arithmetic applies a binary operator to two numbers with Java's promotion,
// wrapping and shift rules.
func arithmetic(op compiler.SyntaxKind, left, right jdwp.Value) (operand, error) {
	unsupported := errors.New("the debugger does not evaluate this operator")
	switch op {
	case compiler.LessThanLessThanToken, compiler.GreaterThanGreaterThanToken, compiler.GreaterThanGreaterThanGreaterThanToken:
		// A shift has the type of its left operand; the distance is taken
		// modulo the width.
		tag := promoted(left.Tag, jdwp.TagInt)
		if isFloating(tag) || isFloating(right.Tag) {
			return operand{}, errors.New("a shift needs integers")
		}
		a := convertPrimitive(left, tag).Int
		distance := uint(right.Int) & 31
		if tag == jdwp.TagLong {
			distance = uint(right.Int) & 63
		}
		switch {
		case op == compiler.LessThanLessThanToken:
			a <<= distance
		case op == compiler.GreaterThanGreaterThanToken:
			a >>= distance
		case tag == jdwp.TagLong:
			a = int64(uint64(a) >> distance)
		default:
			a = int64(uint32(a) >> distance)
		}
		return operand{v: convertPrimitive(jdwp.Value{Tag: tag, Int: a}, tag), sig: string(tag)}, nil
	}
	tag := promoted(left.Tag, right.Tag)
	if isFloating(tag) {
		a, b := asFloat(left), asFloat(right)
		if tag == jdwp.TagFloat {
			a, b = float64(float32(a)), float64(float32(b))
		}
		var f float64
		switch op {
		case compiler.PlusToken:
			f = a + b
		case compiler.MinusToken:
			f = a - b
		case compiler.AsteriskToken:
			f = a * b
		case compiler.SlashToken:
			f = a / b
		case compiler.PercentToken:
			f = math.Mod(a, b)
		case compiler.LessThanToken:
			return boolean(a < b), nil
		case compiler.LessThanEqualsToken:
			return boolean(a <= b), nil
		case compiler.GreaterThanToken:
			return boolean(a > b), nil
		case compiler.GreaterThanEqualsToken:
			return boolean(a >= b), nil
		case compiler.EqualsEqualsToken:
			return boolean(a == b), nil
		case compiler.ExclamationEqualsToken:
			return boolean(a != b), nil
		default:
			return operand{}, unsupported
		}
		return operand{v: convertPrimitive(jdwp.Value{Tag: jdwp.TagDouble, Float: f}, tag), sig: string(tag)}, nil
	}
	a, b := convertPrimitive(left, tag).Int, convertPrimitive(right, tag).Int
	var i int64
	switch op {
	case compiler.PlusToken:
		i = a + b
	case compiler.MinusToken:
		i = a - b
	case compiler.AsteriskToken:
		i = a * b
	case compiler.SlashToken, compiler.PercentToken:
		if b == 0 {
			return operand{}, errors.New("java.lang.ArithmeticException: / by zero")
		}
		if b == -1 {
			// Go panics on MinInt64 / -1; Java wraps.
			if i = -a; op == compiler.PercentToken {
				i = 0
			}
		} else if i = a / b; op == compiler.PercentToken {
			i = a % b
		}
	case compiler.AmpersandToken:
		i = a & b
	case compiler.BarToken:
		i = a | b
	case compiler.CaretToken:
		i = a ^ b
	case compiler.LessThanToken:
		return boolean(a < b), nil
	case compiler.LessThanEqualsToken:
		return boolean(a <= b), nil
	case compiler.GreaterThanToken:
		return boolean(a > b), nil
	case compiler.GreaterThanEqualsToken:
		return boolean(a >= b), nil
	case compiler.EqualsEqualsToken:
		return boolean(a == b), nil
	case compiler.ExclamationEqualsToken:
		return boolean(a != b), nil
	default:
		return operand{}, unsupported
	}
	return operand{v: convertPrimitive(jdwp.Value{Tag: tag, Int: i}, tag), sig: string(tag)}, nil
}

func isString(o operand) bool {
	return o.v.Object && (o.v.Tag == jdwp.TagString || o.sig == "Ljava/lang/String;")
}

// text is a value as string concatenation shows it. An object other than a
// string or a boxed primitive is asked with toString().
func (e *evaluator) text(o operand) (string, error) {
	if o = e.unboxed(o); !o.v.Object {
		if o.v.Tag == jdwp.TagChar {
			return string(utf16.Decode([]uint16{uint16(o.v.Int)})), nil
		}
		return e.s.renderValue(o.v), nil
	}
	if o.v.ObjectID == 0 {
		return "null", nil
	}
	if o.v.Tag != jdwp.TagString {
		str, err := e.invokeNamed(o, "toString", nil)
		if err != nil {
			return "", err
		}
		if o = str; o.v.ObjectID == 0 {
			return "null", nil
		}
	}
	return jdwp.StringValue(e.s.client, o.v.ObjectID)
}

// typeName names the type of a value for a message.
func (e *evaluator) typeName(o operand) string {
	if sig := e.runtimeSignature(o); sig != "" {
		return SignatureToType(sig)
	}
	return "null"
}

// runtimeSignature is the signature of a value's own type, "" for null.
func (e *evaluator) runtimeSignature(o operand) string {
	if !o.v.Object {
		return string(o.v.Tag)
	}
	if o.v.ObjectID == 0 {
		return ""
	}
	_, typeID, err := jdwp.ObjectReferenceType(e.s.client, o.v.ObjectID)
	if err != nil {
		return ""
	}
	return e.s.classSignature(typeID)
}

// --- Names ----------------------------------------------------------------------

// variable resolves a simple name to a local of the frame, a field of `this`
// or of the frame's class, a local captured by a local or anonymous class, or
// a field of an enclosing class. ok is false when the name is none of them.
func (e *evaluator) variable(name string) (o operand, ok bool, err error) {
	s := e.s
	e.frame = s.freshFrame(e.frame)
	// A class without a LocalVariableTable has no named locals.
	visible, _ := s.visibleSlots(e.frame)
	for _, sl := range visible {
		if sl.Name != name {
			continue
		}
		values, err := jdwp.StackFrameGetValues(s.client, e.frame.threadID, e.frame.frameID,
			[]jdwp.Slot{{Slot: sl.Slot, SigByte: SignatureTagByte(sl.Signature)}})
		if err != nil {
			return operand{}, false, fmt.Errorf("cannot read %s: %w", name, err)
		}
		return operand{v: values[0], sig: sl.Signature}, true, nil
	}
	this, err := jdwp.StackFrameThisObject(s.client, e.frame.threadID, e.frame.frameID)
	if err != nil {
		return operand{}, false, err
	}
	classID := e.frame.location.ClassID
	if o, ok := e.field(this.ObjectID, classID, name); ok {
		return o, true, nil
	}
	// A local or anonymous class keeps the locals it captured in val$ fields
	// and its enclosing instance in this$0.
	for object, depth := this.ObjectID, 0; object != 0 && depth < 8; depth++ {
		if o, ok := e.field(object, classID, "val$"+name); ok {
			return o, true, nil
		}
		outerValue, _ := s.enclosingInstance(object, classID)
		outer := outerValue.ObjectID
		if outer == 0 {
			break
		}
		if _, classID, err = jdwp.ObjectReferenceType(s.client, outer); err != nil {
			return operand{}, false, err
		}
		if o, ok := e.field(outer, classID, name); ok {
			return o, true, nil
		}
		object = outer
	}
	// The static fields of the classes the frame's class is nested in.
	for sig := outerSignature(s.classSignature(e.frame.location.ClassID)); sig != ""; sig = outerSignature(sig) {
		if t, ok := e.typeBySignature(sig); ok {
			if o, ok := e.field(0, t.typeID, name); ok {
				return o, true, nil
			}
		}
	}
	return operand{}, false, nil
}

// enclosingInstance is the instance of the class around an inner, local or
// anonymous class that an object of it keeps in its this$ field, with the
// signature of that class; ObjectID 0 when there is none.
func (s *Session) enclosingInstance(objectID, classID uint64) (jdwp.Value, string) {
	var outer jdwp.Value
	var signature string
	for _, f := range s.declaredFields(classID) {
		if strings.HasPrefix(f.Name, "this$") {
			if v, ok := s.declaredFieldValue(objectID, classID, f.Name); ok {
				outer, signature = v, f.Signature
			}
		}
	}
	return outer, signature
}

// outerSignature is the signature of the class a nested class is declared in,
// "" for a top-level class.
func outerSignature(signature string) string {
	i := strings.LastIndex(signature, "$")
	if i < 0 {
		return ""
	}
	return signature[:i] + ";"
}

// field reads the field with that name that classID declares or inherits: an
// instance field of the object (0: none, only static fields are found) or a
// static one.
func (e *evaluator) field(objectID, classID uint64, name string) (operand, bool) {
	s := e.s
	for _, t := range s.typeChain(classID, false) {
		for _, f := range s.declaredFields(t.typeID) {
			if f.Name != name {
				continue
			}
			var values []jdwp.Value
			var err error
			switch {
			case f.ModBits&jdwp.ModBitStatic != 0:
				values, err = jdwp.ReferenceTypeGetValues(s.client, t.typeID, []uint64{f.FieldID})
			case objectID != 0:
				values, err = jdwp.ObjectGetValues(s.client, objectID, []uint64{f.FieldID})
			default:
				continue
			}
			if err == nil && len(values) == 1 {
				return operand{v: values[0], sig: f.Signature}, true
			}
		}
	}
	return operand{}, false
}

// member is `value.name`: the length of an array or a field of an object. A
// field is looked up from the value's declared type when it is known, like
// javac does (a subclass can hide it), else from its runtime type. A declared
// type that lacks the field can be an erased type variable (the Object that
// List.get returns): the runtime type is asked then too, but not when a class
// on the way hides a field of that name of another, as the type argument that
// tells which one javac reads is not known.
func (e *evaluator) member(left operand, name string) (operand, error) {
	s := e.s
	switch {
	case !left.v.Object:
		return operand{}, fmt.Errorf("%s has no fields", e.typeName(left))
	case left.v.ObjectID == 0:
		return operand{}, fmt.Errorf("cannot read %s of null", name)
	case left.v.Tag == jdwp.TagArray:
		if name != "length" {
			return operand{}, fmt.Errorf("an array has no field %s", name)
		}
		length, err := jdwp.ArrayLength(s.client, left.v.ObjectID)
		return primitive(jdwp.TagInt, int64(length), 0), err
	}
	_, typeID, err := jdwp.ObjectReferenceType(s.client, left.v.ObjectID)
	if err != nil {
		return operand{}, err
	}
	start := typeID
	for id := typeID; id != 0 && left.sig != ""; id = s.superclass(id) {
		if s.classSignature(id) == left.sig {
			start = id
		}
	}
	if o, ok := e.field(left.v.ObjectID, start, name); ok {
		return o, nil
	}
	if start != typeID {
		var declaring []uint64
		for id := typeID; id != start && id != 0; id = s.superclass(id) {
			// A private field of a superclass is not inherited: it hides nothing.
			// Skipped even for code in the superclass's nest, which javac lets
			// read it: deliberate, the same rule hasMethod has for methods.
			if slices.ContainsFunc(s.declaredFields(id), func(f jdwp.FieldInfo) bool {
				return f.Name == name && (id == typeID || f.ModBits&jdwp.ModBitPrivate == 0)
			}) {
				declaring = append(declaring, id)
			}
		}
		if len(declaring) > 1 {
			return operand{}, fmt.Errorf("%s hides field %s of %s, and which one javac reads depends on an erased type argument: cast the value to the type meant",
				SignatureToType(s.classSignature(declaring[0])), name, SignatureToType(s.classSignature(declaring[1])))
		}
		from := typeID
		if len(declaring) == 1 {
			from = declaring[0] // not a private field of a class below it
		}
		if o, ok := e.field(left.v.ObjectID, from, name); ok {
			return o, nil
		}
	}
	return operand{}, fmt.Errorf("%s has no field %s", SignatureToType(s.classSignature(typeID)), name)
}

// staticMember is `Type.name`: a static field or a nested type.
func (e *evaluator) staticMember(t operand, name string) (operand, error) {
	if o, ok := e.field(0, t.typeID, name); ok {
		return o, nil
	}
	signature := e.s.classSignature(t.typeID)
	if nested, ok := e.typeBySignature(strings.TrimSuffix(signature, ";") + "$" + name + ";"); ok {
		return nested, nil
	}
	return operand{}, fmt.Errorf("%s has no static field %s", SignatureToType(signature), name)
}

func (e *evaluator) element(d *compiler.ElementAccessExpressionData) (operand, error) {
	array, err := e.value(d.Expression)
	if err != nil {
		return operand{}, err
	}
	index, err := e.value(d.ArgumentExpression)
	if err != nil {
		return operand{}, err
	}
	index = e.unboxed(index)
	switch {
	case !array.v.Object || array.v.Tag != jdwp.TagArray:
		return operand{}, fmt.Errorf("%s is not an array", e.typeName(array))
	case array.v.ObjectID == 0:
		return operand{}, errors.New("cannot index null")
	case !isNumeric(index) || numericRank[index.v.Tag] > numericRank[jdwp.TagInt]:
		return operand{}, fmt.Errorf("an array index is an int, not %s", e.typeName(index))
	}
	length, err := jdwp.ArrayLength(e.s.client, array.v.ObjectID)
	if err != nil {
		return operand{}, err
	}
	if index.v.Int < 0 || index.v.Int >= int64(length) {
		return operand{}, fmt.Errorf("java.lang.ArrayIndexOutOfBoundsException: Index %d out of bounds for length %d", index.v.Int, length)
	}
	values, err := jdwp.ArrayGetValues(e.s.client, array.v.ObjectID, int32(index.v.Int), 1)
	if err != nil {
		return operand{}, err
	}
	return operand{v: values[0], sig: strings.TrimPrefix(e.runtimeSignature(array), "[")}, nil
}

// --- Types ----------------------------------------------------------------------

// typeBySignature finds a loaded class. A class the program has not loaded
// yet cannot be named: loading it would run its initializer.
func (e *evaluator) typeBySignature(signature string) (operand, bool) {
	classes, err := jdwp.ClassesBySignature(e.s.client, signature)
	if err != nil || len(classes) == 0 {
		return operand{}, false
	}
	return operand{isType: true, typeID: classes[0].TypeID, typeTag: classes[0].RefTypeTag}, true
}

// sourceImport is an import of the frame's source file, with slashes: a class
// ("java/util/List") or, on demand, a package or class ("java/util").
type sourceImport struct {
	name     string
	onDemand bool
}

// sourceImports reads the imports of the source file the frame's class was
// compiled from, with the parser. None when the source is not found.
func (e *evaluator) sourceImports() []sourceImport {
	if e.imported {
		return e.imports
	}
	e.imported = true
	classID := e.frame.location.ClassID
	path := e.s.sourcePathForClass(classID, SignatureToType(e.s.classSignature(classID)))
	data, err := os.ReadFile(path)
	if path == "" || err != nil {
		return nil
	}
	for _, n := range compiler.ParseSourceFile("", string(data)).AsSourceFile().Imports.Nodes {
		if d := n.AsImportDeclaration(); !d.IsStatic && d.Name != nil {
			name := strings.ReplaceAll(compiler.EntityNameToString(d.Name), ".", "/")
			e.imports = append(e.imports, sourceImport{name: name, onDemand: d.IsOnDemand})
		}
	}
	return e.imports
}

// typeNamed resolves a simple class name the way the frame's source does: a
// class nested in the frame's class or in one around it, a class of its
// package, an imported class, a class of java.lang.
func (e *evaluator) typeNamed(name string) (operand, bool) {
	own := strings.TrimSuffix(e.s.classSignature(e.frame.location.ClassID), ";")
	var candidates []string
	for outer := own; ; outer = outer[:strings.LastIndex(outer, "$")] {
		candidates = append(candidates, outer+"$"+name)
		if !strings.Contains(outer, "$") {
			break
		}
	}
	// own starts with the L of a signature; a class of the default package
	// has no slash after it.
	candidates = append(candidates, own[:max(strings.LastIndex(own, "/"), 0)+1]+name)
	imports := e.sourceImports()
	for _, i := range imports {
		if !i.onDemand && strings.HasSuffix(i.name, "/"+name) {
			candidates = append(candidates, "L"+i.name)
		}
	}
	for _, i := range imports {
		if i.onDemand {
			candidates = append(candidates, "L"+i.name+"/"+name, "L"+i.name+"$"+name)
		}
	}
	candidates = append(candidates, "Ljava/lang/"+name)
	for _, c := range candidates {
		if t, ok := e.typeBySignature(c + ";"); ok {
			return t, true
		}
	}
	return operand{}, false
}

// primitiveTags are the primitive types a cast can name.
var primitiveTags = map[string]byte{
	"byte": jdwp.TagByte, "short": jdwp.TagShort, "char": jdwp.TagChar, "int": jdwp.TagInt,
	"long": jdwp.TagLong, "float": jdwp.TagFloat, "double": jdwp.TagDouble, "boolean": jdwp.TagBoolean,
}

// typeNode resolves the class a type in the expression names, simple or
// qualified, without its type arguments.
func (e *evaluator) typeNode(n *compiler.Node) (operand, error) {
	text := e.typeText(n)
	if strings.Contains(text, "[") {
		return operand{}, errors.New("the debugger does not evaluate array types")
	}
	parts := strings.Split(text, ".")
	t, ok := e.typeNamed(parts[0])
	for _, part := range parts[1:] {
		if !ok {
			break
		}
		t, ok = e.typeBySignature(strings.TrimSuffix(e.s.classSignature(t.typeID), ";") + "$" + part + ";")
	}
	if !ok {
		t, ok = e.typeBySignature("L" + strings.ReplaceAll(text, ".", "/") + ";")
	}
	if !ok {
		return operand{}, fmt.Errorf("cannot resolve the type %s (a class that is not loaded yet cannot be named)", text)
	}
	return t, nil
}

// typeText is a type as written, without type arguments and blanks.
func (e *evaluator) typeText(n *compiler.Node) string {
	text := e.source[n.Pos:n.End]
	if i := strings.Index(text, "<"); i >= 0 {
		text = text[:i] + text[strings.LastIndex(text, ">")+1:]
	}
	return strings.Join(strings.Fields(text), "")
}

func (e *evaluator) instanceOf(d *compiler.InstanceofExpressionData) (operand, error) {
	if d.Type == nil || d.Name != nil || d.Pattern != nil {
		return operand{}, errors.New("the debugger does not evaluate instanceof patterns")
	}
	o, err := e.value(d.Expression)
	if err != nil {
		return operand{}, err
	}
	if !o.v.Object {
		return operand{}, fmt.Errorf("instanceof needs an object, not %s", e.typeName(o))
	}
	t, err := e.typeNode(d.Type)
	if err != nil || o.v.ObjectID == 0 {
		return boolean(false), err
	}
	_, typeID, err := jdwp.ObjectReferenceType(e.s.client, o.v.ObjectID)
	if err != nil {
		return operand{}, err
	}
	return boolean(e.s.instanceOf(typeID, e.s.classSignature(t.typeID))), nil
}

func (e *evaluator) cast(d *compiler.CastExpressionData) (operand, error) {
	o, err := e.value(d.Expression)
	if err != nil {
		return operand{}, err
	}
	if tag, ok := primitiveTags[e.typeText(d.Type)]; ok {
		o = e.unboxed(o)
		if tag == jdwp.TagBoolean {
			_, err := e.asBool(o)
			return o, err
		}
		if !isNumeric(o) {
			return operand{}, fmt.Errorf("%s cannot be cast to a number", e.typeName(o))
		}
		return operand{v: convertPrimitive(o.v, tag), sig: string(tag)}, nil
	}
	t, err := e.typeNode(d.Type)
	if err != nil {
		return operand{}, err
	}
	signature := e.s.classSignature(t.typeID)
	if !o.v.Object {
		return operand{}, fmt.Errorf("%s cannot be cast to %s", e.typeName(o), SignatureToType(signature))
	}
	if o.v.ObjectID != 0 {
		_, typeID, err := jdwp.ObjectReferenceType(e.s.client, o.v.ObjectID)
		if err != nil {
			return operand{}, err
		}
		if !e.s.instanceOf(typeID, signature) {
			return operand{}, fmt.Errorf("java.lang.ClassCastException: %s cannot be cast to %s", e.typeName(o), SignatureToType(signature))
		}
	}
	return operand{v: o.v, sig: signature}, nil
}

// --- Method calls -----------------------------------------------------------

func (e *evaluator) call(d *compiler.CallExpressionData) (operand, error) {
	if e.noInvoke {
		return operand{}, errors.New("methods are not called for a hover")
	}
	var receiver operand
	var name string
	switch d.Expression.Kind {
	case compiler.Identifier:
		name = d.Expression.AsIdentifier().Text
		var err error
		if receiver, err = e.methodReceiver(name); err != nil {
			return operand{}, err
		}
	case compiler.PropertyAccessExpression:
		access := d.Expression.AsPropertyAccessExpression()
		if access.Name == nil || access.Name.Kind != compiler.Identifier {
			return operand{}, errors.New("unsupported method call")
		}
		name = access.Name.AsIdentifier().Text
		var err error
		if receiver, err = e.target(access.Expression); err != nil {
			return operand{}, plain(err)
		}
	default:
		return operand{}, errors.New("unsupported method call")
	}
	var args []operand
	if d.Arguments != nil {
		for _, a := range d.Arguments.Nodes {
			arg, err := e.value(a)
			if err != nil {
				return operand{}, err
			}
			args = append(args, arg)
		}
	}
	return e.invokeNamed(receiver, name, args)
}

// methodReceiver is what an unqualified call of the named method is called
// on. Like javac, it takes the innermost class around the frame that has a
// method of that name, as names resolve to fields: `this`, an enclosing
// instance of an inner, local or anonymous class, or the class itself for a
// static frame or a class nested in it statically.
func (e *evaluator) methodReceiver(name string) (operand, error) {
	s := e.s
	e.frame = s.freshFrame(e.frame)
	this, err := jdwp.StackFrameThisObject(s.client, e.frame.threadID, e.frame.frameID)
	if err != nil {
		return operand{}, err
	}
	classID := e.frame.location.ClassID
	own := operand{v: this, sig: s.classSignature(classID)}
	if this.ObjectID == 0 {
		own = operand{isType: true, typeID: classID, typeTag: e.frame.location.TypeTag}
	}
	if s.hasMethod(classID, name) {
		return own, nil
	}
	// The enclosing class by its declaration, not by the enclosing instance's
	// runtime type: a subclass of it is no class around the frame.
	for object, depth := this.ObjectID, 0; object != 0 && depth < 8; depth++ {
		outer, signature := s.enclosingInstance(object, classID)
		if outer.ObjectID == 0 {
			break
		}
		t, ok := e.typeBySignature(signature)
		if !ok {
			break
		}
		if classID = t.typeID; s.hasMethod(classID, name) {
			return operand{v: outer, sig: signature}, nil
		}
		object = outer.ObjectID
	}
	for sig := outerSignature(s.classSignature(e.frame.location.ClassID)); sig != ""; sig = outerSignature(sig) {
		if t, ok := e.typeBySignature(sig); ok && s.hasMethod(t.typeID, name) {
			return t, nil
		}
	}
	return own, nil
}

// hasMethod reports whether a class declares or inherits a method with that
// name. A private method of a supertype is not inherited.
func (s *Session) hasMethod(classID uint64, name string) bool {
	for _, t := range s.typeChain(classID, false) {
		for _, m := range s.classMethods(t.typeID) {
			if m.Name == name && (t.typeID == classID || m.ModBits&jdwp.ModBitPrivate == 0) {
				return true
			}
		}
	}
	return false
}

// parameterSignatures splits the parameters of a method signature like
// "(ILjava/lang/String;[J)V" and returns them with the return type.
func parameterSignatures(signature string) (params []string, result string) {
	end := strings.Index(signature, ")")
	if !strings.HasPrefix(signature, "(") || end < 0 {
		return nil, ""
	}
	for rest := signature[1:end]; rest != ""; {
		n := 0
		for rest[n] == '[' {
			n++
		}
		if rest[n] == 'L' {
			n += strings.Index(rest[n:], ";")
		}
		params, rest = append(params, rest[:n+1]), rest[n+1:]
	}
	return params, signature[end+1:]
}

// invokeNamed calls the method with that name on the receiver (an object, or
// a type for a static method) whose parameters take the arguments. Overloads
// are looked for in two rounds, like javac does: first without boxing. Of the
// ones a round finds, the most specific is called (mostSpecific).
func (e *evaluator) invokeNamed(receiver operand, name string, args []operand) (operand, error) {
	s := e.s
	if e.noInvoke {
		return operand{}, errors.New("methods are not called for a hover")
	}
	classID, iface := receiver.typeID, receiver.typeTag == jdwp.TypeTagInterface
	if !receiver.isType {
		switch {
		case !receiver.v.Object:
			return operand{}, fmt.Errorf("%s has no methods", e.typeName(receiver))
		case receiver.v.ObjectID == 0:
			return operand{}, fmt.Errorf("cannot call %s() on null", name)
		}
		var err error
		if _, classID, err = jdwp.ObjectReferenceType(s.client, receiver.v.ObjectID); err != nil {
			return operand{}, err
		}
	}
	owner := SignatureToType(s.classSignature(classID))
	found, instance := false, false
	for _, boxing := range []bool{false, true} {
		var applicable []overload
		// By the parameters: an override takes the ones of the method it
		// overrides, and comes first in the type chain. One with a covariant
		// return type comes with a bridge method that javac makes, with the
		// parameters too, which calls it.
		seen := map[string]bool{}
		for _, t := range s.typeChain(classID, iface) {
			methods := slices.Clone(s.classMethods(t.typeID))
			slices.SortStableFunc(methods, func(a, b jdwp.MethodInfo) int {
				return cmp.Compare(a.ModBits&jdwp.ModBitBridge, b.ModBits&jdwp.ModBitBridge)
			})
			for _, m := range methods {
				params, result := parameterSignatures(m.Signature)
				key, _, _ := strings.Cut(m.Signature, ")")
				if m.Name != name || len(params) != len(args) || seen[key] {
					continue
				}
				seen[key] = true
				found = true
				if receiver.isType && m.ModBits&jdwp.ModBitStatic == 0 {
					instance = true
					continue
				}
				if _, ok := e.arguments(args, params, boxing, false); ok {
					applicable = append(applicable, overload{owner: t, method: m, params: params, result: result})
				}
			}
		}
		if len(applicable) == 0 {
			continue
		}
		o, err := e.mostSpecific(owner, applicable, args)
		if err != nil {
			return operand{}, err
		}
		values, ok := e.arguments(args, o.params, boxing, true)
		if !ok {
			return operand{}, fmt.Errorf("the arguments of %s.%s cannot be converted", owner, name)
		}
		thread := e.frame.threadID
		value, err := s.invoke(thread, func() (<-chan jdwp.Reply, error) {
			if o.method.ModBits&jdwp.ModBitStatic != 0 {
				tag := jdwp.TypeTagClass
				if o.owner.iface {
					tag = jdwp.TypeTagInterface
				}
				return jdwp.StaticInvokeMethod(s.client, tag, o.owner.typeID, thread, o.method.MethodID, values)
			}
			return jdwp.ObjectInvokeMethod(s.client, receiver.v.ObjectID, thread, o.owner.typeID, o.method.MethodID, values)
		})
		return operand{v: value, sig: o.result}, err
	}
	switch {
	case instance:
		return operand{}, fmt.Errorf("%s.%s() is not static: it needs an object to be called on", owner, name)
	case found:
		return operand{}, fmt.Errorf("no %s.%s that takes these arguments (varargs are not supported)", owner, name)
	}
	return operand{}, fmt.Errorf("%s has no method %s with %d parameter(s)", owner, name, len(args))
}

// overload is a method that takes the arguments of a call.
type overload struct {
	owner  chainType
	method jdwp.MethodInfo
	params []string
	result string
}

// mostSpecific picks the overload a call means among the ones that take its
// arguments, as javac does with the types the arguments have at runtime: the
// one whose parameters are those types, else the one whose parameter types
// are subtypes of every other one's. When that leaves several, the call is
// ambiguous: an error, not a guess.
func (e *evaluator) mostSpecific(owner string, applicable []overload, args []operand) (overload, error) {
	if len(applicable) == 1 {
		return applicable[0], nil
	}
	types := make([]string, len(args))
	for i, arg := range args {
		types[i] = e.runtimeSignature(arg)
	}
	for _, o := range applicable {
		if slices.Equal(o.params, types) {
			return o, nil
		}
	}
	var best []overload
	for _, o := range applicable {
		if !slices.ContainsFunc(applicable, func(other overload) bool { return !e.moreSpecific(o, other) }) {
			best = append(best, o)
		}
	}
	if len(best) == 1 {
		return best[0], nil
	}
	var names []string
	for _, o := range applicable {
		params := make([]string, len(o.params))
		for i, p := range o.params {
			params[i] = SignatureToType(p)
		}
		names = append(names, fmt.Sprintf("%s.%s(%s)", owner, o.method.Name, strings.Join(params, ", ")))
	}
	return overload{}, fmt.Errorf("the call is ambiguous: %s all take these arguments", strings.Join(names, ", "))
}

// moreSpecific reports whether every parameter type of a is one of b's.
func (e *evaluator) moreSpecific(a, b overload) bool {
	for i := range a.params {
		if !e.subtype(a.params[i], b.params[i]) {
			return false
		}
	}
	return true
}

// subtype reports whether a value of the type with signature a can be stored
// in a variable of type b without boxing: a primitive by widening, a
// reference by its class. A class the program has not loaded counts as no
// subtype.
func (e *evaluator) subtype(a, b string) bool {
	reference := func(sig string) bool { return sig[0] == 'L' || sig[0] == '[' }
	switch {
	case a == b:
		return true
	case !reference(a) || !reference(b):
		// Widening: to a higher rank, and never to char.
		return !reference(a) && !reference(b) && numericRank[a[0]] != 0 &&
			numericRank[a[0]] < numericRank[b[0]] && b[0] != jdwp.TagChar
	case b == "Ljava/lang/Object;":
		return true
	case a[0] == '[' && b[0] == '[':
		// An array of references is one of a supertype of its elements.
		return reference(a[1:]) && reference(b[1:]) && e.subtype(a[1:], b[1:])
	case a[0] == '[':
		return b == "Ljava/lang/Cloneable;" || b == "Ljava/io/Serializable;"
	case b[0] == '[':
		return false
	}
	t, ok := e.typeBySignature(a)
	return ok && e.s.instanceOf(t.typeID, b)
}

// arguments converts the arguments to the parameters' types; ok is false when
// one does not fit. Without convert it only checks that they fit.
func (e *evaluator) arguments(args []operand, params []string, boxing, convert bool) ([]jdwp.Value, bool) {
	values := make([]jdwp.Value, len(args))
	for i, arg := range args {
		v, ok := e.argument(arg, params[i], boxing, convert)
		if !ok {
			return nil, false
		}
		values[i] = v
	}
	return values, true
}

// boxClasses are the wrapper classes by the tag of their primitive.
var boxClasses = map[byte]string{
	jdwp.TagBoolean: "Ljava/lang/Boolean;", jdwp.TagByte: "Ljava/lang/Byte;", jdwp.TagChar: "Ljava/lang/Character;",
	jdwp.TagShort: "Ljava/lang/Short;", jdwp.TagInt: "Ljava/lang/Integer;", jdwp.TagLong: "Ljava/lang/Long;",
	jdwp.TagFloat: "Ljava/lang/Float;", jdwp.TagDouble: "Ljava/lang/Double;",
}

// argument converts one argument to a parameter's type. The VM does not check
// the type of an object it is handed, so the check here is all there is: a
// wrong object would corrupt the heap. Boxing calls valueOf in the program,
// which a check without convert leaves out.
func (e *evaluator) argument(arg operand, param string, boxing, convert bool) (jdwp.Value, bool) {
	s := e.s
	if len(param) == 1 { // a primitive
		if boxing {
			arg = e.unboxed(arg)
		}
		switch {
		case arg.v.Object:
			return jdwp.Value{}, false
		case arg.v.Tag == param[0]:
			return arg.v, true
		case !isNumeric(arg) || numericRank[param[0]] == 0:
			return jdwp.Value{}, false
		}
		// Widening: to a higher rank, and never to char.
		if numericRank[arg.v.Tag] >= numericRank[param[0]] || param[0] == jdwp.TagChar {
			return jdwp.Value{}, false
		}
		return convertPrimitive(arg.v, param[0]), true
	}
	if !arg.v.Object {
		if !boxing {
			return jdwp.Value{}, false
		}
		box, ok := e.typeBySignature(boxClasses[arg.v.Tag])
		if !ok || !s.instanceOf(box.typeID, param) {
			return jdwp.Value{}, false
		}
		if !convert {
			return jdwp.Value{}, true
		}
		boxed, err := e.invokeNamed(box, "valueOf", []operand{arg})
		return boxed.v, err == nil
	}
	if arg.v.ObjectID == 0 {
		return jdwp.Value{Tag: param[0], Object: true}, true
	}
	_, typeID, err := jdwp.ObjectReferenceType(s.client, arg.v.ObjectID)
	if err != nil {
		return jdwp.Value{}, false
	}
	signature := s.classSignature(typeID)
	if strings.HasPrefix(signature, "[") {
		switch param {
		case signature, "Ljava/lang/Object;", "Ljava/lang/Cloneable;", "Ljava/io/Serializable;":
			return arg.v, true
		}
		// An array of objects is an Object[].
		return arg.v, param == "[Ljava/lang/Object;" && len(signature) > 2
	}
	return arg.v, s.instanceOf(typeID, param)
}
