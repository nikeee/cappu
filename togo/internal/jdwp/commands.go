package jdwp

// Typed wrappers over the JDWP commands cappu's debugger issues. Each builds the
// command body with a Writer (ID widths from the negotiated IDSizes) and parses
// the reply with a Reader. Locations and values have their own codecs because
// several commands embed them. Port of src/jdwp/commands.ts.

import "math"

type Location struct {
	TypeTag  byte
	ClassID  uint64
	MethodID uint64
	Index    uint64
}

type Frame struct {
	FrameID  uint64
	Location Location
}

type MethodInfo struct {
	MethodID  uint64
	Name      string
	Signature string
	ModBits   int32
}

type LineTableEntry struct {
	LineCodeIndex uint64
	LineNumber    int32
}

type LineTable struct {
	Start uint64
	End   uint64
	Lines []LineTableEntry
}

type ClassInfo struct {
	RefTypeTag byte
	TypeID     uint64
	Status     int32
}

// LoadedClass is one entry of VirtualMachine.AllClasses.
type LoadedClass struct {
	RefTypeTag byte
	TypeID     uint64
	Signature  string
	Status     int32
}

type VariableSlot struct {
	CodeIndex uint64
	Name      string
	Signature string
	Length    int32
	Slot      int32
}

// Value is a decoded JDWP tagged value. Object is true for reference types
// (the ObjectID is then meaningful); otherwise the primitive payload is in the
// field matching Tag.
type Value struct {
	Tag      byte
	Object   bool
	ObjectID uint64
	Int      int64
	Float    float64
	Bool     bool
}

func writeLocation(w *Writer, s IDSizes, loc Location) {
	w.U1(loc.TypeTag).ID(loc.ClassID, s.ReferenceTypeID).ID(loc.MethodID, s.MethodID).U8(loc.Index)
}

func readLocation(r *Reader, s IDSizes) Location {
	return Location{
		TypeTag:  r.U1(),
		ClassID:  r.ID(s.ReferenceTypeID),
		MethodID: r.ID(s.MethodID),
		Index:    r.U8(),
	}
}

func isObjectTag(tag byte) bool {
	switch tag {
	case TagArray, TagObject, TagString, TagThread:
		return true
	}
	return false
}

// ReadValue reads a JDWP tagged value: leading tag byte then the implied width.
func ReadValue(r *Reader, s IDSizes) Value {
	return readUntagged(r, s, r.U1())
}

// WriteValue writes a JDWP tagged value.
func WriteValue(w *Writer, s IDSizes, v Value) {
	w.U1(v.Tag)
	writeUntagged(w, s, v)
}

// writeUntagged writes a value's payload without the tag byte; the receiver
// knows the width from the field or array component it is for.
func writeUntagged(w *Writer, s IDSizes, v Value) {
	if v.Object {
		w.ID(v.ObjectID, s.ObjectID)
		return
	}
	switch v.Tag {
	case TagBoolean:
		w.Bool(v.Bool)
	case TagByte:
		w.U1(byte(v.Int))
	case TagChar, TagShort:
		w.U2(uint16(v.Int))
	case TagInt:
		w.I4(int32(v.Int))
	case TagLong:
		w.U8(uint64(v.Int))
	case TagFloat:
		w.U4(math.Float32bits(float32(v.Float)))
	case TagDouble:
		w.U8(math.Float64bits(v.Float))
	}
}

// readUntagged reads the payload of a value whose tag is already known.
func readUntagged(r *Reader, s IDSizes, tag byte) Value {
	if isObjectTag(tag) {
		return Value{Tag: tag, Object: true, ObjectID: r.ID(s.ObjectID)}
	}
	switch tag {
	case TagBoolean:
		return Value{Tag: tag, Bool: r.Bool()}
	case TagByte:
		return Value{Tag: tag, Int: int64(int8(r.U1()))}
	case TagChar:
		return Value{Tag: tag, Int: int64(r.U2())}
	case TagShort:
		return Value{Tag: tag, Int: int64(int16(r.U2()))}
	case TagInt:
		return Value{Tag: tag, Int: int64(r.I4())}
	case TagLong:
		return Value{Tag: tag, Int: int64(r.U8())}
	case TagFloat:
		return Value{Tag: tag, Float: float64(math.Float32frombits(r.U4()))}
	case TagDouble:
		return Value{Tag: tag, Float: math.Float64frombits(r.U8())}
	case TagVoid:
		return Value{Tag: tag}
	default:
		return Value{Tag: tag, Object: true, ObjectID: r.ID(s.ObjectID)}
	}
}

// --- VirtualMachine ---------------------------------------------------------

func VMResumeCmd(c *Client) error  { _, err := c.Send(CSVirtualMachine, VMResume, nil); return err }
func VMSuspendCmd(c *Client) error { _, err := c.Send(CSVirtualMachine, VMSuspend, nil); return err }
func VMDisposeCmd(c *Client) error { _, err := c.Send(CSVirtualMachine, VMDispose, nil); return err }

func VMExitCmd(c *Client, code int32) error {
	w := &Writer{}
	w.I4(code)
	_, err := c.Send(CSVirtualMachine, VMExit, w.Buffer())
	return err
}

// VirtualMachineVersion is the Java version of the VM (its java.version, as a
// JDK's release file has it), from VirtualMachine.Version.
func VirtualMachineVersion(c *Client) (string, error) {
	data, err := c.Send(CSVirtualMachine, VMVersion, nil)
	if err != nil {
		return "", err
	}
	r := NewReader(data)
	_ = r.String() // description
	_ = r.I4()     // JDWP major
	_ = r.I4()     // JDWP minor
	return r.String(), nil
}

// ClassPaths is the VM's working directory (user.dir), against which a
// relative entry resolves, and its class path, from VirtualMachine.ClassPaths.
func ClassPaths(c *Client) (baseDir string, classPath []string, err error) {
	data, err := c.Send(CSVirtualMachine, VMClassPaths, nil)
	if err != nil {
		return "", nil, err
	}
	r := NewReader(data)
	baseDir = r.String()
	n := int(r.U4())
	for range n {
		classPath = append(classPath, r.String())
	}
	return baseDir, classPath, nil
}

func AllThreads(c *Client) ([]uint64, error) {
	data, err := c.Send(CSVirtualMachine, VMAllThreads, nil)
	if err != nil {
		return nil, err
	}
	r := NewReader(data)
	n := int(r.U4())
	ids := make([]uint64, n)
	for i := range n {
		ids[i] = r.ID(c.IDSizes.ObjectID)
	}
	return ids, nil
}

func ClassesBySignature(c *Client, signature string) ([]ClassInfo, error) {
	w := &Writer{}
	w.String(signature)
	data, err := c.Send(CSVirtualMachine, VMClassesBySignature, w.Buffer())
	if err != nil {
		return nil, err
	}
	r := NewReader(data)
	n := int(r.U4())
	out := make([]ClassInfo, n)
	for i := range n {
		out[i] = ClassInfo{RefTypeTag: r.U1(), TypeID: r.ID(c.IDSizes.ReferenceTypeID), Status: r.I4()}
	}
	return out, nil
}

// AllClasses lists every class the VM has loaded.
func AllClasses(c *Client) ([]LoadedClass, error) {
	data, err := c.Send(CSVirtualMachine, VMAllClasses, nil)
	if err != nil {
		return nil, err
	}
	r := NewReader(data)
	n := int(r.U4())
	out := make([]LoadedClass, n)
	for i := range n {
		out[i] = LoadedClass{
			RefTypeTag: r.U1(),
			TypeID:     r.ID(c.IDSizes.ReferenceTypeID),
			Signature:  r.String(),
			Status:     r.I4(),
		}
	}
	return out, nil
}

// --- ThreadReference --------------------------------------------------------

func ThreadName(c *Client, threadID uint64) (string, error) {
	w := &Writer{}
	w.ID(threadID, c.IDSizes.ObjectID)
	data, err := c.Send(CSThreadReference, TRName, w.Buffer())
	if err != nil {
		return "", err
	}
	return NewReader(data).String(), nil
}

// ThreadFrameCount is the depth of a suspended thread's stack.
func ThreadFrameCount(c *Client, threadID uint64) (int32, error) {
	w := &Writer{}
	w.ID(threadID, c.IDSizes.ObjectID)
	data, err := c.Send(CSThreadReference, TRFrameCount, w.Buffer())
	if err != nil {
		return 0, err
	}
	return NewReader(data).I4(), nil
}

func ThreadFrames(c *Client, threadID uint64, start, length int32) ([]Frame, error) {
	w := &Writer{}
	w.ID(threadID, c.IDSizes.ObjectID).I4(start).I4(length)
	data, err := c.Send(CSThreadReference, TRFrames, w.Buffer())
	if err != nil {
		return nil, err
	}
	r := NewReader(data)
	n := int(r.U4())
	frames := make([]Frame, n)
	for i := range n {
		frames[i] = Frame{FrameID: r.ID(c.IDSizes.FrameID), Location: readLocation(r, c.IDSizes)}
	}
	return frames, nil
}

// --- ReferenceType / Method -------------------------------------------------

func ReferenceTypeSignature(c *Client, classID uint64) (string, error) {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID)
	data, err := c.Send(CSReferenceType, RTSignature, w.Buffer())
	if err != nil {
		return "", err
	}
	return NewReader(data).String(), nil
}

// ReferenceTypeSourceFile is the class's SourceFile attribute ("M.java"); it
// fails with ABSENT_INFORMATION when the class was compiled without one.
func ReferenceTypeSourceFile(c *Client, classID uint64) (string, error) {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID)
	data, err := c.Send(CSReferenceType, RTSourceFile, w.Buffer())
	if err != nil {
		return "", err
	}
	return NewReader(data).String(), nil
}

func ReferenceTypeMethods(c *Client, classID uint64) ([]MethodInfo, error) {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID)
	data, err := c.Send(CSReferenceType, RTMethods, w.Buffer())
	if err != nil {
		return nil, err
	}
	r := NewReader(data)
	n := int(r.U4())
	methods := make([]MethodInfo, n)
	for i := range n {
		methods[i] = MethodInfo{
			MethodID:  r.ID(c.IDSizes.MethodID),
			Name:      r.String(),
			Signature: r.String(),
			ModBits:   r.I4(),
		}
	}
	return methods, nil
}

func MethodVariableTable(c *Client, classID, methodID uint64) ([]VariableSlot, error) {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID).ID(methodID, c.IDSizes.MethodID)
	data, err := c.Send(CSMethod, MVariableTable, w.Buffer())
	if err != nil {
		return nil, err
	}
	r := NewReader(data)
	r.U4() // argCnt (unused: visibility is by code-index range, not arg count)
	n := int(r.U4())
	slots := make([]VariableSlot, n)
	for i := range n {
		slots[i] = VariableSlot{
			CodeIndex: r.U8(),
			Name:      r.String(),
			Signature: r.String(),
			Length:    r.I4(),
			Slot:      r.I4(),
		}
	}
	return slots, nil
}

func MethodLineTableCmd(c *Client, classID, methodID uint64) (LineTable, error) {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID).ID(methodID, c.IDSizes.MethodID)
	data, err := c.Send(CSMethod, MLineTable, w.Buffer())
	if err != nil {
		return LineTable{}, err
	}
	r := NewReader(data)
	lt := LineTable{Start: r.U8(), End: r.U8()}
	n := int(r.U4())
	lt.Lines = make([]LineTableEntry, n)
	for i := range n {
		lt.Lines[i] = LineTableEntry{LineCodeIndex: r.U8(), LineNumber: r.I4()}
	}
	return lt, nil
}

// --- EventRequest -----------------------------------------------------------

// Modifier is one EventRequest.Set modifier; the wire payload depends on Kind
// (Count, ClassMatch, SourceNameMatch, LocationOnly, ExceptionOnly or Step).
// ExceptionOnly reports every exception class; Caught and Uncaught choose
// which throws.
type Modifier struct {
	Kind      byte
	Count     int32
	Pattern   string
	Location  Location
	ThreadID  uint64
	StepSize  int32
	StepDepth int32
	Caught    bool
	Uncaught  bool
}

func writeModifier(w *Writer, s IDSizes, m Modifier) {
	w.U1(m.Kind)
	switch m.Kind {
	case ModCount:
		w.I4(m.Count)
	case ModClassMatch, ModClassExclude, ModSourceNameMatch:
		w.String(m.Pattern)
	case ModLocationOnly:
		writeLocation(w, s, m.Location)
	case ModExceptionOnly:
		w.ID(0, s.ReferenceTypeID).Bool(m.Caught).Bool(m.Uncaught)
	case ModStep:
		w.ID(m.ThreadID, s.ObjectID).I4(m.StepSize).I4(m.StepDepth)
	}
}

func EventRequestSet(c *Client, eventKind, suspendPolicy byte, modifiers []Modifier) (int32, error) {
	w := &Writer{}
	w.U1(eventKind).U1(suspendPolicy).I4(int32(len(modifiers)))
	for _, m := range modifiers {
		writeModifier(w, c.IDSizes, m)
	}
	data, err := c.Send(CSEventRequest, ERSet, w.Buffer())
	if err != nil {
		return 0, err
	}
	return NewReader(data).I4(), nil
}

func EventRequestClear(c *Client, eventKind byte, requestID int32) error {
	w := &Writer{}
	w.U1(eventKind).I4(requestID)
	_, err := c.Send(CSEventRequest, ERClear, w.Buffer())
	return err
}

// --- StackFrame / values ----------------------------------------------------

type Slot struct {
	Slot    int32
	SigByte byte
}

func StackFrameGetValues(c *Client, threadID, frameID uint64, slots []Slot) ([]Value, error) {
	w := &Writer{}
	w.ID(threadID, c.IDSizes.ObjectID).ID(frameID, c.IDSizes.FrameID).I4(int32(len(slots)))
	for _, s := range slots {
		w.I4(s.Slot).U1(s.SigByte)
	}
	data, err := c.Send(CSStackFrame, SFGetValues, w.Buffer())
	if err != nil {
		return nil, err
	}
	r := NewReader(data)
	n := int(r.U4())
	values := make([]Value, n)
	for i := range n {
		values[i] = ReadValue(r, c.IDSizes)
	}
	return values, nil
}

// SlotValue is one local to assign with StackFrame.SetValues.
type SlotValue struct {
	Slot  int32
	Value Value
}

func StackFrameSetValues(c *Client, threadID, frameID uint64, values []SlotValue) error {
	w := &Writer{}
	w.ID(threadID, c.IDSizes.ObjectID).ID(frameID, c.IDSizes.FrameID).I4(int32(len(values)))
	for _, v := range values {
		w.I4(v.Slot)
		WriteValue(w, c.IDSizes, v.Value)
	}
	_, err := c.Send(CSStackFrame, SFSetValues, w.Buffer())
	return err
}

// StackFrameThisObject is the frame's `this`; its ObjectID is 0 in a static or
// native frame.
func StackFrameThisObject(c *Client, threadID, frameID uint64) (Value, error) {
	w := &Writer{}
	w.ID(threadID, c.IDSizes.ObjectID).ID(frameID, c.IDSizes.FrameID)
	data, err := c.Send(CSStackFrame, SFThisObject, w.Buffer())
	if err != nil {
		return Value{}, err
	}
	return ReadValue(NewReader(data), c.IDSizes), nil
}

// --- Fields, objects and arrays ---------------------------------------------

type FieldInfo struct {
	FieldID   uint64
	Name      string
	Signature string
	ModBits   int32
}

// FieldValue is one field to assign. The wire value is untagged, so Value.Tag
// must be the tag of the field's own signature.
type FieldValue struct {
	FieldID uint64
	Value   Value
}

// ReferenceTypeFields lists the fields the type declares itself (none of the
// inherited ones).
func ReferenceTypeFields(c *Client, classID uint64) ([]FieldInfo, error) {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID)
	data, err := c.Send(CSReferenceType, RTFields, w.Buffer())
	if err != nil {
		return nil, err
	}
	r := NewReader(data)
	n := int(r.U4())
	fields := make([]FieldInfo, n)
	for i := range n {
		fields[i] = FieldInfo{
			FieldID:   r.ID(c.IDSizes.FieldID),
			Name:      r.String(),
			Signature: r.String(),
			ModBits:   r.I4(),
		}
	}
	return fields, nil
}

func writeFieldIDs(w *Writer, s IDSizes, fieldIDs []uint64) {
	w.I4(int32(len(fieldIDs)))
	for _, id := range fieldIDs {
		w.ID(id, s.FieldID)
	}
}

func readValues(data []byte, s IDSizes) []Value {
	r := NewReader(data)
	n := int(r.U4())
	values := make([]Value, n)
	for i := range n {
		values[i] = ReadValue(r, s)
	}
	return values
}

func writeFieldValues(w *Writer, s IDSizes, values []FieldValue) {
	w.I4(int32(len(values)))
	for _, v := range values {
		w.ID(v.FieldID, s.FieldID)
		writeUntagged(w, s, v.Value)
	}
}

// ReferenceTypeGetValues reads static fields of the type.
func ReferenceTypeGetValues(c *Client, classID uint64, fieldIDs []uint64) ([]Value, error) {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID)
	writeFieldIDs(w, c.IDSizes, fieldIDs)
	data, err := c.Send(CSReferenceType, RTGetValues, w.Buffer())
	if err != nil {
		return nil, err
	}
	return readValues(data, c.IDSizes), nil
}

// ClassSuperclass is the class's direct superclass, 0 for java.lang.Object.
func ClassSuperclass(c *Client, classID uint64) (uint64, error) {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID)
	data, err := c.Send(CSClassType, CTSuperclass, w.Buffer())
	if err != nil {
		return 0, err
	}
	return NewReader(data).ID(c.IDSizes.ReferenceTypeID), nil
}

// ClassSetValues assigns static fields of the class.
func ClassSetValues(c *Client, classID uint64, values []FieldValue) error {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID)
	writeFieldValues(w, c.IDSizes, values)
	_, err := c.Send(CSClassType, CTSetValues, w.Buffer())
	return err
}

// ObjectReferenceType is the runtime type of an object.
func ObjectReferenceType(c *Client, objectID uint64) (refTypeTag byte, typeID uint64, err error) {
	w := &Writer{}
	w.ID(objectID, c.IDSizes.ObjectID)
	data, err := c.Send(CSObjectReference, ORReferenceType, w.Buffer())
	if err != nil {
		return 0, 0, err
	}
	r := NewReader(data)
	return r.U1(), r.ID(c.IDSizes.ReferenceTypeID), nil
}

// ObjectGetValues reads instance fields of an object.
func ObjectGetValues(c *Client, objectID uint64, fieldIDs []uint64) ([]Value, error) {
	w := &Writer{}
	w.ID(objectID, c.IDSizes.ObjectID)
	writeFieldIDs(w, c.IDSizes, fieldIDs)
	data, err := c.Send(CSObjectReference, ORGetValues, w.Buffer())
	if err != nil {
		return nil, err
	}
	return readValues(data, c.IDSizes), nil
}

// ObjectSetValues assigns instance fields of an object.
func ObjectSetValues(c *Client, objectID uint64, values []FieldValue) error {
	w := &Writer{}
	w.ID(objectID, c.IDSizes.ObjectID)
	writeFieldValues(w, c.IDSizes, values)
	_, err := c.Send(CSObjectReference, ORSetValues, w.Buffer())
	return err
}

func ArrayLength(c *Client, arrayID uint64) (int32, error) {
	w := &Writer{}
	w.ID(arrayID, c.IDSizes.ObjectID)
	data, err := c.Send(CSArrayReference, ARLength, w.Buffer())
	if err != nil {
		return 0, err
	}
	return NewReader(data).I4(), nil
}

// ArrayGetValues reads length elements from index first. The reply is an
// "arrayregion": one tag for the whole region, then the values, tagged each
// when they are objects and bare when they are primitives.
func ArrayGetValues(c *Client, arrayID uint64, first, length int32) ([]Value, error) {
	w := &Writer{}
	w.ID(arrayID, c.IDSizes.ObjectID).I4(first).I4(length)
	data, err := c.Send(CSArrayReference, ARGetValues, w.Buffer())
	if err != nil {
		return nil, err
	}
	r := NewReader(data)
	tag := r.U1()
	n := int(r.U4())
	values := make([]Value, n)
	for i := range n {
		if isObjectTag(tag) {
			values[i] = ReadValue(r, c.IDSizes)
		} else {
			values[i] = readUntagged(r, c.IDSizes, tag)
		}
	}
	return values, nil
}

// CreateString makes a java.lang.String in the VM and returns its object id.
func CreateString(c *Client, text string) (uint64, error) {
	w := &Writer{}
	w.String(text)
	data, err := c.Send(CSVirtualMachine, VMCreateString, w.Buffer())
	if err != nil {
		return 0, err
	}
	return NewReader(data).ID(c.IDSizes.ObjectID), nil
}

func StringValue(c *Client, stringID uint64) (string, error) {
	w := &Writer{}
	w.ID(stringID, c.IDSizes.ObjectID)
	data, err := c.Send(CSStringReference, SRValue, w.Buffer())
	if err != nil {
		return "", err
	}
	return NewReader(data).String(), nil
}

// --- Method invocation ------------------------------------------------------

func writeInvoke(w *Writer, s IDSizes, methodID uint64, args []Value) {
	w.ID(methodID, s.MethodID).I4(int32(len(args)))
	for _, a := range args {
		WriteValue(w, s, a)
	}
	w.I4(InvokeSingleThreaded)
}

// ObjectInvokeMethod starts an instance method on a thread that an event
// suspended; only that thread runs. classID is the type that declares the
// method. The reply (DecodeInvokeReply) comes when the method returns, which
// it may never do: another, suspended thread can hold a lock it needs.
func ObjectInvokeMethod(c *Client, objectID, threadID, classID, methodID uint64, args []Value) (<-chan Reply, error) {
	w := &Writer{}
	w.ID(objectID, c.IDSizes.ObjectID).ID(threadID, c.IDSizes.ObjectID).ID(classID, c.IDSizes.ReferenceTypeID)
	writeInvoke(w, c.IDSizes, methodID, args)
	return c.SendAsync(CSObjectReference, ORInvokeMethod, w.Buffer())
}

// StaticInvokeMethod is ObjectInvokeMethod for a static method of a class or
// (refTypeTag TypeTagInterface) of an interface.
func StaticInvokeMethod(c *Client, refTypeTag byte, classID, threadID, methodID uint64, args []Value) (<-chan Reply, error) {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID).ID(threadID, c.IDSizes.ObjectID)
	writeInvoke(w, c.IDSizes, methodID, args)
	if refTypeTag == TypeTagInterface {
		return c.SendAsync(CSInterfaceType, ITInvokeMethod, w.Buffer())
	}
	return c.SendAsync(CSClassType, CTInvokeMethod, w.Buffer())
}

// DecodeInvokeReply reads an invocation's reply: the returned value, and the
// exception the method threw (0 when it returned).
func DecodeInvokeReply(data []byte, s IDSizes) (value Value, exception uint64) {
	r := NewReader(data)
	value = ReadValue(r, s)
	r.U1() // the tag of the exception object
	return value, r.ID(s.ObjectID)
}

// ThreadSuspend adds a suspension to a thread.
func ThreadSuspend(c *Client, threadID uint64) error {
	w := &Writer{}
	w.ID(threadID, c.IDSizes.ObjectID)
	_, err := c.Send(CSThreadReference, TRSuspend, w.Buffer())
	return err
}

// ThreadResume undoes one suspension of a thread.
func ThreadResume(c *Client, threadID uint64) error {
	w := &Writer{}
	w.ID(threadID, c.IDSizes.ObjectID)
	_, err := c.Send(CSThreadReference, TRResume, w.Buffer())
	return err
}

// ThreadSuspendCount is the number of suspensions a thread has.
func ThreadSuspendCount(c *Client, threadID uint64) (int32, error) {
	w := &Writer{}
	w.ID(threadID, c.IDSizes.ObjectID)
	data, err := c.Send(CSThreadReference, TRSuspendCount, w.Buffer())
	if err != nil {
		return 0, err
	}
	return NewReader(data).I4(), nil
}

// ReferenceTypeInterfaces are the interfaces a class implements or an
// interface extends directly.
func ReferenceTypeInterfaces(c *Client, classID uint64) ([]uint64, error) {
	w := &Writer{}
	w.ID(classID, c.IDSizes.ReferenceTypeID)
	data, err := c.Send(CSReferenceType, RTInterfaces, w.Buffer())
	if err != nil {
		return nil, err
	}
	r := NewReader(data)
	n := int(r.U4())
	ids := make([]uint64, n)
	for i := range n {
		ids[i] = r.ID(c.IDSizes.ReferenceTypeID)
	}
	return ids, nil
}

// SetCollection keeps the VM from collecting an object the debugger holds only
// by id (disabled), or lets it again.
func SetCollection(c *Client, objectID uint64, disabled bool) error {
	w := &Writer{}
	w.ID(objectID, c.IDSizes.ObjectID)
	cmd := OREnableCollection
	if disabled {
		cmd = ORDisableCollection
	}
	_, err := c.Send(CSObjectReference, cmd, w.Buffer())
	return err
}
