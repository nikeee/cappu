package dapserver

// The variables view: a frame's locals and `this`, the static fields of its
// class, the fields of an object and the elements of an array, plus assigning
// to them. Every expandable value gets a variablesReference of its own that
// names what to read when the client expands it; they all die with the stop
// (clearStopState). All callers hold s.mu.

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/dap"
	"github.com/nikeee/cappu/internal/jdwp"
)

type varKind int

const (
	varLocals  varKind = iota // a frame's `this` and locals
	varStatics                // the static fields of a frame's class
	varObject                 // the instance fields of an object
	varArray                  // the elements of an array
)

// varNode is what a variablesReference stands for.
type varNode struct {
	kind     varKind
	frameID  int    // varLocals, varStatics
	objectID uint64 // varObject, varArray
	// threadID is the thread of the frame the object was reached from
	// (varObject, varArray), see Session.summaryThread.
	threadID uint64
}

func (s *Session) newVarRef(n varNode) int {
	ref := s.nextVarRef
	s.nextVarRef++
	s.varNodes[ref] = n
	return ref
}

// variable is the DAP variable for a value held by a local, field or array
// element with the given declared signature. An object or array gets a
// variablesReference to expand it by; a string is shown whole and has none.
func (s *Session) variable(name, signature string, v jdwp.Value) dap.Variable {
	out := dap.Variable{Name: name, Type: SignatureToType(signature), Value: s.renderValue(v)}
	if !v.Object || v.ObjectID == 0 || v.Tag == jdwp.TagString {
		return out
	}
	if v.Tag == jdwp.TagArray {
		length, _ := jdwp.ArrayLength(s.client, v.ObjectID)
		out.IndexedVariables = int(length)
		out.VariablesReference = s.newVarRef(varNode{kind: varArray, objectID: v.ObjectID, threadID: s.summaryThread})
		return out
	}
	out.VariablesReference = s.newVarRef(varNode{kind: varObject, objectID: v.ObjectID, threadID: s.summaryThread})
	return out
}

// visibleSlots are the locals in scope at the frame's code index, without the
// slot javac records for `this` (shown from StackFrame.ThisObject instead, and
// not assignable). It fails when the class was compiled without a
// LocalVariableTable.
func (s *Session) visibleSlots(frame frameHandle) ([]jdwp.VariableSlot, error) {
	slots, err := jdwp.MethodVariableTable(s.client, frame.location.ClassID, frame.location.MethodID)
	if err != nil {
		return nil, err
	}
	var visible []jdwp.VariableSlot
	for _, sl := range slots {
		if sl.Name == "this" {
			continue
		}
		if frame.location.Index >= sl.CodeIndex && frame.location.Index < sl.CodeIndex+uint64(sl.Length) {
			visible = append(visible, sl)
		}
	}
	return visible, nil
}

// localVariables is `this` (in an instance frame) followed by the locals.
func (s *Session) localVariables(frame frameHandle) ([]dap.Variable, error) {
	vars := []dap.Variable{}
	if this, err := jdwp.StackFrameThisObject(s.client, frame.threadID, frame.frameID); err == nil && this.ObjectID != 0 {
		vars = append(vars, s.variable("this", s.classSignature(frame.location.ClassID), this))
		frame = s.freshFrame(frame) // the summary of `this` may have run its size()
	}
	visible, err := s.visibleSlots(frame)
	if err != nil || len(visible) == 0 {
		return vars, nil
	}
	reqSlots := make([]jdwp.Slot, len(visible))
	for i, sl := range visible {
		reqSlots[i] = jdwp.Slot{Slot: sl.Slot, SigByte: SignatureTagByte(sl.Signature)}
	}
	values, err := jdwp.StackFrameGetValues(s.client, frame.threadID, frame.frameID, reqSlots)
	if err != nil {
		return nil, err
	}
	for i, sl := range visible {
		vars = append(vars, s.variable(sl.Name, sl.Signature, values[i]))
	}
	return vars, nil
}

func fieldIDs(fields []jdwp.FieldInfo) []uint64 {
	ids := make([]uint64, len(fields))
	for i, f := range fields {
		ids[i] = f.FieldID
	}
	return ids
}

func (s *Session) fieldVariables(fields []jdwp.FieldInfo, values []jdwp.Value) []dap.Variable {
	vars := make([]dap.Variable, len(fields))
	for i, f := range fields {
		vars[i] = s.variable(f.Name, f.Signature, values[i])
	}
	return vars
}

// staticVariables are the static fields the frame's class declares.
func (s *Session) staticVariables(frame frameHandle) ([]dap.Variable, error) {
	fields := s.staticFields(frame.location.ClassID)
	if len(fields) == 0 {
		return []dap.Variable{}, nil
	}
	values, err := jdwp.ReferenceTypeGetValues(s.client, frame.location.ClassID, fieldIDs(fields))
	if err != nil {
		return nil, err
	}
	return s.fieldVariables(fields, values), nil
}

// objectVariables are the instance fields of an object, its class's own first,
// then the inherited ones.
func (s *Session) objectVariables(objectID uint64) ([]dap.Variable, error) {
	_, typeID, err := jdwp.ObjectReferenceType(s.client, objectID)
	if err != nil {
		return nil, err
	}
	fields := s.instanceFields(typeID)
	if len(fields) == 0 {
		return []dap.Variable{}, nil
	}
	values, err := jdwp.ObjectGetValues(s.client, objectID, fieldIDs(fields))
	if err != nil {
		return nil, err
	}
	return s.fieldVariables(fields, values), nil
}

// arrayVariables are count elements of an array from index start, named by
// their index; a count of 0 means all the rest. A client pages a large array
// with these (it knows the length from indexedVariables).
func (s *Session) arrayVariables(arrayID uint64, start, count int) ([]dap.Variable, error) {
	length, err := jdwp.ArrayLength(s.client, arrayID)
	if err != nil {
		return nil, err
	}
	if start < 0 || start >= int(length) {
		return []dap.Variable{}, nil
	}
	if count <= 0 || count > int(length)-start {
		count = int(length) - start
	}
	values, err := jdwp.ArrayGetValues(s.client, arrayID, int32(start), int32(count))
	if err != nil {
		return nil, err
	}
	_, typeID, err := jdwp.ObjectReferenceType(s.client, arrayID)
	if err != nil {
		return nil, err
	}
	component := strings.TrimPrefix(s.classSignature(typeID), "[")
	vars := make([]dap.Variable, len(values))
	for i, v := range values {
		vars[i] = s.variable(strconv.Itoa(start+i), component, v)
	}
	return vars, nil
}

// --- Fields -----------------------------------------------------------------

// declaredFields are the fields a type declares itself.
func (s *Session) declaredFields(classID uint64) []jdwp.FieldInfo {
	if f, ok := s.fieldsCache[classID]; ok {
		return f
	}
	fields, _ := jdwp.ReferenceTypeFields(s.client, classID)
	s.fieldsCache[classID] = fields
	return fields
}

// superclass is the direct superclass of a class; 0 for java.lang.Object and
// for a type that is no class.
func (s *Session) superclass(classID uint64) uint64 {
	if id, ok := s.superCache[classID]; ok {
		return id
	}
	id, _ := jdwp.ClassSuperclass(s.client, classID)
	s.superCache[classID] = id
	return id
}

// instanceFields are the instance fields of a class: declared and inherited.
// An inherited field hidden by one of the same name further down is named with
// its class, "x (app.Base)", so every name stands for one field.
func (s *Session) instanceFields(classID uint64) []jdwp.FieldInfo {
	var out []jdwp.FieldInfo
	seen := map[string]bool{}
	for id := classID; id != 0; id = s.superclass(id) {
		for _, f := range s.declaredFields(id) {
			if f.ModBits&jdwp.ModBitStatic != 0 {
				continue
			}
			if seen[f.Name] {
				f.Name = fmt.Sprintf("%s (%s)", f.Name, SignatureToType(s.classSignature(id)))
			}
			seen[f.Name] = true
			out = append(out, f)
		}
	}
	return out
}

func (s *Session) staticFields(classID uint64) []jdwp.FieldInfo {
	var out []jdwp.FieldInfo
	for _, f := range s.declaredFields(classID) {
		if f.ModBits&jdwp.ModBitStatic != 0 {
			out = append(out, f)
		}
	}
	return out
}

// declaredFieldValue reads the instance field of an object that classID itself
// declares under that name (a subclass may hide it with one of its own).
func (s *Session) declaredFieldValue(objectID, classID uint64, name string) (jdwp.Value, bool) {
	for _, f := range s.declaredFields(classID) {
		if f.Name != name || f.ModBits&jdwp.ModBitStatic != 0 {
			continue
		}
		values, err := jdwp.ObjectGetValues(s.client, objectID, []uint64{f.FieldID})
		if err != nil || len(values) != 1 {
			return jdwp.Value{}, false
		}
		return values[0], true
	}
	return jdwp.Value{}, false
}

// --- Rendering --------------------------------------------------------------

func (s *Session) renderValue(v jdwp.Value) string {
	if v.Object {
		switch {
		case v.ObjectID == 0:
			return "null"
		case v.Tag == jdwp.TagString:
			str, _ := jdwp.StringValue(s.client, v.ObjectID)
			return strconv.Quote(str)
		case v.Tag == jdwp.TagArray:
			return s.arraySummary(v.ObjectID)
		}
		return s.objectSummary(v.ObjectID)
	}
	switch v.Tag {
	case jdwp.TagBoolean:
		return strconv.FormatBool(v.Bool)
	case jdwp.TagChar:
		return renderChar(uint16(v.Int))
	case jdwp.TagFloat:
		return compiler.JavaFloatText(float32(v.Float))
	case jdwp.TagDouble:
		return compiler.JavaDoubleText(v.Float)
	default:
		return strconv.FormatInt(v.Int, 10)
	}
}

// charEscapes are the Java escapes of a char literal.
var charEscapes = map[uint16]string{
	'\b': `\b`, '\t': `\t`, '\n': `\n`, '\f': `\f`, '\r': `\r`, '\'': `\'`, '\\': `\\`,
}

// renderChar shows a char as a Java literal. A char is one UTF-16 unit:
// control characters and the halves of a surrogate pair have no glyph of their
// own and show as \uXXXX.
func renderChar(c uint16) string {
	if esc, ok := charEscapes[c]; ok {
		return "'" + esc + "'"
	}
	if r := rune(c); strconv.IsPrint(r) {
		return "'" + string(r) + "'"
	}
	return fmt.Sprintf("'\\u%04X'", c)
}

// parseChar reads the inside of a Java char literal: one character, an escape
// or \uXXXX.
func parseChar(text string) (uint16, bool) {
	for c, esc := range charEscapes {
		if text == esc {
			return c, true
		}
	}
	switch {
	case text == `\0`:
		return 0, true
	case text == `\"`:
		return '"', true
	case len(text) == 6 && strings.HasPrefix(text, `\u`):
		n, err := strconv.ParseUint(text[2:], 16, 16)
		return uint16(n), err == nil
	}
	runes := []rune(text)
	if len(runes) != 1 || runes[0] > math.MaxUint16 || runes[0] == '\\' || runes[0] == '\'' {
		return 0, false
	}
	return uint16(runes[0]), true
}

// arraySummary shows an array as its type with the length in it: "int[3]",
// "java.lang.String[2][]".
func (s *Session) arraySummary(arrayID uint64) string {
	_, typeID, err := jdwp.ObjectReferenceType(s.client, arrayID)
	if err != nil {
		return fmt.Sprintf("array@%x", arrayID)
	}
	length, _ := jdwp.ArrayLength(s.client, arrayID)
	component := SignatureToType(strings.TrimPrefix(s.classSignature(typeID), "["))
	base := strings.TrimRight(component, "[]")
	return fmt.Sprintf("%s[%d]%s", base, length, component[len(base):])
}

// boxedTypes hold their primitive in a field named "value".
var boxedTypes = map[string]bool{
	"Ljava/lang/Boolean;": true, "Ljava/lang/Byte;": true, "Ljava/lang/Character;": true,
	"Ljava/lang/Short;": true, "Ljava/lang/Integer;": true, "Ljava/lang/Long;": true,
	"Ljava/lang/Float;": true, "Ljava/lang/Double;": true,
}

// objectSummary shows an object by what is worth knowing at a glance: a boxed
// primitive by its value, an enum constant by its name, a java.util collection
// or map by its size; anything else as Type@id. It reads fields; the only code
// it ever runs in the debuggee is the size() of the JDK classes in
// sizeInvocable.
func (s *Session) objectSummary(objectID uint64) string {
	_, typeID, err := jdwp.ObjectReferenceType(s.client, objectID)
	if err != nil {
		return fmt.Sprintf("object@%x", objectID)
	}
	signature := s.classSignature(typeID)
	typeName := SignatureToType(signature)
	if boxedTypes[signature] {
		if v, ok := s.declaredFieldValue(objectID, typeID, "value"); ok {
			return s.renderValue(v)
		}
	}
	for id := s.superclass(typeID); id != 0; id = s.superclass(id) {
		switch s.classSignature(id) {
		case "Ljava/lang/Enum;":
			// Read Enum's own field: the enum may declare a "name" itself.
			if v, ok := s.declaredFieldValue(objectID, id, "name"); ok && v.Tag == jdwp.TagString && v.ObjectID != 0 {
				name, _ := jdwp.StringValue(s.client, v.ObjectID)
				return name
			}
		case "Ljava/util/AbstractCollection;", "Ljava/util/AbstractMap;":
			if size, ok := s.collectionSize(objectID, typeID); ok {
				return fmt.Sprintf("%s (size=%d)", typeName, size)
			}
		}
	}
	if size, ok := s.invokedSize(objectID, typeID, signature); ok {
		return fmt.Sprintf("%s (size=%d)", typeName, size)
	}
	return fmt.Sprintf("%s@%x", typeName, objectID)
}

// sizeInvocable are JDK collections and maps that keep their size where
// collectionSize does not find it, and whose size() is safe to run for a mere
// summary: it takes no lock (the other threads are suspended, one of them
// could hold it for good) and calls nothing but the JDK's own code. That
// rules out the wrappers of java.util.Collections (unmodifiable, synchronized,
// checked), which call the collection they wrap, and the blocking queues. The
// classes are matched by their exact name, so a subclass of the program with
// a size() of its own is not among them. The collections of List.of, Set.of
// and Map.of (java.util.ImmutableCollections) are matched by prefix.
var sizeInvocable = map[string]bool{
	"Ljava/util/ArrayDeque;":                       true,
	"Ljava/util/Arrays$ArrayList;":                 true,
	"Ljava/util/Collections$EmptyList;":            true,
	"Ljava/util/Collections$EmptySet;":             true,
	"Ljava/util/Collections$EmptyMap;":             true,
	"Ljava/util/Collections$SingletonList;":        true,
	"Ljava/util/Collections$SingletonSet;":         true,
	"Ljava/util/Collections$SingletonMap;":         true,
	"Ljava/util/HashMap$KeySet;":                   true,
	"Ljava/util/HashMap$Values;":                   true,
	"Ljava/util/HashMap$EntrySet;":                 true,
	"Ljava/util/LinkedHashMap$LinkedKeySet;":       true,
	"Ljava/util/LinkedHashMap$LinkedValues;":       true,
	"Ljava/util/LinkedHashMap$LinkedEntrySet;":     true,
	"Ljava/util/concurrent/ConcurrentHashMap;":     true,
	"Ljava/util/concurrent/ConcurrentLinkedQueue;": true,
	"Ljava/util/concurrent/ConcurrentLinkedDeque;": true,
	"Ljava/util/concurrent/CopyOnWriteArrayList;":  true,
	"Ljava/util/concurrent/CopyOnWriteArraySet;":   true,
}

// invokedSize asks one of the sizeInvocable collections for its size() on
// summaryThread. ok is false when the class is none of them, when there is no
// thread to run it on, and when the call fails.
func (s *Session) invokedSize(objectID, typeID uint64, signature string) (size int64, ok bool) {
	thread := s.summaryThread
	if thread == 0 || !s.eventThreads[thread] || s.timedOut[thread] {
		return 0, false
	}
	if !sizeInvocable[signature] && !strings.HasPrefix(signature, "Ljava/util/ImmutableCollections$") {
		return 0, false
	}
	for _, t := range s.typeChain(typeID, false) {
		for _, m := range s.classMethods(t.typeID) {
			if m.Name != "size" || m.Signature != "()I" {
				continue
			}
			v, err := s.invoke(thread, func() (<-chan jdwp.Reply, error) {
				return jdwp.ObjectInvokeMethod(s.client, objectID, thread, t.typeID, m.MethodID, nil)
			})
			return v.Int, err == nil
		}
	}
	return 0, false
}

// collectionSize reads the element count of a java.util collection or map from
// the fields of its java.util classes (a subclass may have a "size" of its
// own): an int "size" or "elementCount" (Vector), the array behind List.of, or
// the map behind a HashSet or TreeSet. ok is false for an implementation that
// keeps its count some other way.
func (s *Session) collectionSize(objectID, typeID uint64) (size int64, ok bool) {
	for id := typeID; id != 0; id = s.superclass(id) {
		signature := s.classSignature(id)
		if !strings.HasPrefix(signature, "Ljava/util/") {
			continue
		}
		for _, name := range []string{"size", "elementCount"} {
			if v, ok := s.declaredFieldValue(objectID, id, name); ok && v.Tag == jdwp.TagInt {
				return v.Int, true
			}
		}
		if signature == "Ljava/util/ImmutableCollections$ListN;" {
			if v, ok := s.declaredFieldValue(objectID, id, "elements"); ok && v.Tag == jdwp.TagArray && v.ObjectID != 0 {
				if length, err := jdwp.ArrayLength(s.client, v.ObjectID); err == nil {
					return int64(length), true
				}
			}
		}
		// A HashSet or TreeSet is as big as the map behind it. Only these two:
		// the "m" of a TreeMap range view is the whole map, not the view.
		name, ok := map[string]string{"Ljava/util/HashSet;": "map", "Ljava/util/TreeSet;": "m"}[signature]
		if !ok {
			continue
		}
		if v, ok := s.declaredFieldValue(objectID, id, name); ok && v.Object && v.ObjectID != 0 {
			_, mapType, err := jdwp.ObjectReferenceType(s.client, v.ObjectID)
			if mapSignature := s.classSignature(mapType); err == nil &&
				(mapSignature == "Ljava/util/HashMap;" || mapSignature == "Ljava/util/LinkedHashMap;" || mapSignature == "Ljava/util/TreeMap;") {
				return s.collectionSize(v.ObjectID, mapType)
			}
		}
	}
	return 0, false
}

// --- setVariable ------------------------------------------------------------

// stringAssignable are the declared types a java.lang.String can be stored in.
var stringAssignable = map[string]bool{
	"Ljava/lang/String;": true, "Ljava/lang/Object;": true, "Ljava/lang/CharSequence;": true,
	"Ljava/lang/Comparable;": true, "Ljava/io/Serializable;": true,
}

// parseValue turns the text a user typed into a value for a variable with the
// given signature: a Java literal for a primitive, and for an object `null` or
// a string literal (the string is created in the VM).
func (s *Session) parseValue(text, signature string) (jdwp.Value, error) {
	text = strings.TrimSpace(text)
	tag := SignatureTagByte(signature)
	invalid := fmt.Errorf("%s is not a valid %s", text, SignatureToType(signature))
	switch tag {
	case jdwp.TagBoolean:
		b, err := strconv.ParseBool(text)
		if err != nil || (text != "true" && text != "false") {
			return jdwp.Value{}, invalid
		}
		return jdwp.Value{Tag: tag, Bool: b}, nil
	case jdwp.TagChar:
		if len(text) >= 3 && text[0] == '\'' && text[len(text)-1] == '\'' {
			c, ok := parseChar(text[1 : len(text)-1])
			if !ok {
				return jdwp.Value{}, invalid
			}
			return jdwp.Value{Tag: tag, Int: int64(c)}, nil
		}
		n, err := strconv.ParseUint(text, 0, 16)
		if err != nil {
			return jdwp.Value{}, invalid
		}
		return jdwp.Value{Tag: tag, Int: int64(n)}, nil
	case jdwp.TagByte, jdwp.TagShort, jdwp.TagInt, jdwp.TagLong:
		bits := map[byte]int{jdwp.TagByte: 8, jdwp.TagShort: 16, jdwp.TagInt: 32, jdwp.TagLong: 64}[tag]
		if tag == jdwp.TagLong {
			text = strings.TrimRight(text, "lL")
		}
		n, err := strconv.ParseInt(text, 0, bits)
		if err != nil {
			return jdwp.Value{}, invalid
		}
		return jdwp.Value{Tag: tag, Int: n}, nil
	case jdwp.TagFloat, jdwp.TagDouble:
		bits := 64
		if tag == jdwp.TagFloat {
			bits = 32
		}
		f, err := strconv.ParseFloat(strings.TrimRight(text, "fFdD"), bits)
		if err != nil {
			return jdwp.Value{}, invalid
		}
		return jdwp.Value{Tag: tag, Float: f}, nil
	case jdwp.TagObject, jdwp.TagArray:
		if text == "null" {
			return jdwp.Value{Tag: tag, Object: true}, nil
		}
		if tag == jdwp.TagObject && strings.HasPrefix(text, `"`) {
			// The VM does not check the type of an assigned object, so a string
			// may only go where the declared type takes one.
			if !stringAssignable[signature] {
				return jdwp.Value{}, fmt.Errorf("a string cannot be assigned to a %s", SignatureToType(signature))
			}
			str, err := strconv.Unquote(text)
			if err != nil {
				return jdwp.Value{}, fmt.Errorf("%s is not a valid string literal", text)
			}
			id, err := jdwp.CreateString(s.client, str)
			if err != nil {
				return jdwp.Value{}, err
			}
			return jdwp.Value{Tag: jdwp.TagString, Object: true, ObjectID: id}, nil
		}
		return jdwp.Value{}, errors.New("an object can only be set to null or a string literal")
	}
	return jdwp.Value{}, invalid
}

// setVariable assigns a local of a frame, a static field of its class or an
// instance field of an object, and returns the variable as it is now.
func (s *Session) setVariable(node varNode, name, text string) (dap.Variable, error) {
	field := func(fields []jdwp.FieldInfo, set func(jdwp.FieldValue) error) (dap.Variable, error) {
		for _, f := range fields {
			if f.Name != name {
				continue
			}
			// The VM would write it, but compiled code may have the old value
			// inlined, and a boxed primitive's "value" is shared by the cache.
			if f.ModBits&jdwp.ModBitFinal != 0 {
				return dap.Variable{}, fmt.Errorf("%s is final", name)
			}
			v, err := s.parseValue(text, f.Signature)
			if err != nil {
				return dap.Variable{}, err
			}
			if err := set(jdwp.FieldValue{FieldID: f.FieldID, Value: v}); err != nil {
				return dap.Variable{}, err
			}
			return s.variable(name, f.Signature, v), nil
		}
		return dap.Variable{}, fmt.Errorf("no field %s", name)
	}
	switch node.kind {
	case varLocals:
		frame, ok := s.frame(node.frameID)
		if !ok {
			return dap.Variable{}, errors.New("unknown frame")
		}
		visible, err := s.visibleSlots(frame)
		if err != nil {
			return dap.Variable{}, err
		}
		for _, sl := range visible {
			if sl.Name != name {
				continue
			}
			v, err := s.parseValue(text, sl.Signature)
			if err != nil {
				return dap.Variable{}, err
			}
			err = jdwp.StackFrameSetValues(s.client, frame.threadID, frame.frameID, []jdwp.SlotValue{{Slot: sl.Slot, Value: v}})
			if err != nil {
				return dap.Variable{}, err
			}
			return s.variable(name, sl.Signature, v), nil
		}
		return dap.Variable{}, fmt.Errorf("no local %s that can be set", name)
	case varStatics:
		frame, ok := s.frames[node.frameID]
		if !ok {
			return dap.Variable{}, errors.New("unknown frame")
		}
		classID := frame.location.ClassID
		return field(s.staticFields(classID), func(v jdwp.FieldValue) error {
			return jdwp.ClassSetValues(s.client, classID, []jdwp.FieldValue{v})
		})
	case varObject:
		_, typeID, err := jdwp.ObjectReferenceType(s.client, node.objectID)
		if err != nil {
			return dap.Variable{}, err
		}
		return field(s.instanceFields(typeID), func(v jdwp.FieldValue) error {
			return jdwp.ObjectSetValues(s.client, node.objectID, []jdwp.FieldValue{v})
		})
	}
	return dap.Variable{}, errors.New("array elements cannot be set")
}
