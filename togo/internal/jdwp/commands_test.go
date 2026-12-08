package jdwp

import (
	"math"
	"net"
	"testing"
)

// replyTo answers one expected command with body and fails the test on any
// other, handing the command's request body to check.
func replyTo(t *testing.T, set, cmd byte, check func(r *Reader), body func(w *Writer)) *Client {
	t.Helper()
	return fakeJVM(t, func(conn net.Conn, id uint32, gotSet, gotCmd byte, data []byte) {
		if gotSet != set || gotCmd != cmd {
			t.Errorf("command %d.%d, want %d.%d", gotSet, gotCmd, set, cmd)
		}
		r := NewReader(data)
		check(r)
		if r.Remaining() != 0 {
			t.Errorf("command %d.%d: %d unread request bytes", set, cmd, r.Remaining())
		}
		w := &Writer{}
		body(w)
		_, _ = conn.Write(replyPacket(id, 0, w.Buffer()))
	})
}

func TestAllClasses(t *testing.T) {
	c := replyTo(t, 1, 3, func(*Reader) {}, func(w *Writer) {
		w.I4(2)
		w.U1(TypeTagClass).ID(0x10, 8).String("Lapp/M;").I4(7)
		w.U1(TypeTagInterface).ID(0x11, 8).String("Lapp/M$Op;").I4(1)
	})
	got, err := AllClasses(c)
	if err != nil {
		t.Fatal(err)
	}
	want := []LoadedClass{
		{RefTypeTag: TypeTagClass, TypeID: 0x10, Signature: "Lapp/M;", Status: 7},
		{RefTypeTag: TypeTagInterface, TypeID: 0x11, Signature: "Lapp/M$Op;", Status: 1},
	}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v", got)
	}
}

func TestThreadFrameCount(t *testing.T) {
	c := replyTo(t, 11, 7, func(r *Reader) {
		if id := r.ID(8); id != 0x7 {
			t.Errorf("thread id %x", id)
		}
	}, func(w *Writer) { w.I4(42) })
	if got, err := ThreadFrameCount(c, 0x7); err != nil || got != 42 {
		t.Fatalf("got %d err %v", got, err)
	}
}

func TestThreadSuspendCount(t *testing.T) {
	c := replyTo(t, 11, 12, func(r *Reader) {
		if id := r.ID(8); id != 0x7 {
			t.Errorf("thread id %x", id)
		}
	}, func(w *Writer) { w.I4(2) })
	if got, err := ThreadSuspendCount(c, 0x7); err != nil || got != 2 {
		t.Fatalf("got %d err %v", got, err)
	}
}

// A step request carries its class filters as ClassExclude modifiers (kind 6,
// a class name pattern) after the Step modifier.
func TestEventRequestSetStepWithClassExclude(t *testing.T) {
	c := replyTo(t, 15, 1, func(r *Reader) {
		if kind, policy, n := r.U1(), r.U1(), r.I4(); kind != EKSingleStep || policy != SuspendAll || n != 2 {
			t.Errorf("kind %d policy %d modifiers %d", kind, policy, n)
		}
		if mod, thread, size, depth := r.U1(), r.ID(8), r.I4(), r.I4(); mod != 10 || thread != 0x7 || size != StepSizeLine || depth != StepDepthIn {
			t.Errorf("step modifier %d thread %x size %d depth %d", mod, thread, size, depth)
		}
		if mod, pattern := r.U1(), r.String(); mod != 6 || pattern != "java.*" {
			t.Errorf("modifier %d pattern %q", mod, pattern)
		}
	}, func(w *Writer) { w.I4(9) })
	id, err := EventRequestSet(c, EKSingleStep, SuspendAll, []Modifier{
		{Kind: ModStep, ThreadID: 0x7, StepSize: StepSizeLine, StepDepth: StepDepthIn},
		{Kind: ModClassExclude, Pattern: "java.*"},
	})
	if err != nil || id != 9 {
		t.Fatalf("got %d err %v", id, err)
	}
}

func TestReferenceTypeSourceFile(t *testing.T) {
	c := replyTo(t, 2, 7, func(r *Reader) {
		if id := r.ID(8); id != 0x10 {
			t.Errorf("class id %x", id)
		}
	}, func(w *Writer) { w.String("M.java") })
	if got, err := ReferenceTypeSourceFile(c, 0x10); err != nil || got != "M.java" {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestStackFrameThisObject(t *testing.T) {
	c := replyTo(t, 16, 3, func(r *Reader) {
		if th, fr := r.ID(8), r.ID(8); th != 1 || fr != 2 {
			t.Errorf("thread %d frame %d", th, fr)
		}
	}, func(w *Writer) { w.U1(TagObject).ID(0x99, 8) })
	v, err := StackFrameThisObject(c, 1, 2)
	if err != nil || !v.Object || v.ObjectID != 0x99 || v.Tag != TagObject {
		t.Fatalf("got %+v err %v", v, err)
	}
}

// StackFrame.SetValues carries tagged values: slot, tag, payload.
func TestStackFrameSetValues(t *testing.T) {
	c := replyTo(t, 16, 2, func(r *Reader) {
		if th, fr, n := r.ID(8), r.ID(8), r.I4(); th != 1 || fr != 2 || n != 3 {
			t.Errorf("thread %d frame %d count %d", th, fr, n)
		}
		if slot, tag, v := r.I4(), r.U1(), r.I4(); slot != 4 || tag != TagInt || v != -7 {
			t.Errorf("int slot %d tag %c value %d", slot, tag, v)
		}
		if slot, tag, v := r.I4(), r.U1(), r.ID(8); slot != 5 || tag != TagString || v != 0x42 {
			t.Errorf("string slot %d tag %c value %x", slot, tag, v)
		}
		if slot, tag, v := r.I4(), r.U1(), r.U4(); slot != 6 || tag != TagFloat || math.Float32frombits(v) != 1.5 {
			t.Errorf("float slot %d tag %c value %x", slot, tag, v)
		}
	}, func(*Writer) {})
	err := StackFrameSetValues(c, 1, 2, []SlotValue{
		{Slot: 4, Value: Value{Tag: TagInt, Int: -7}},
		{Slot: 5, Value: Value{Tag: TagString, Object: true, ObjectID: 0x42}},
		{Slot: 6, Value: Value{Tag: TagFloat, Float: 1.5}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestReferenceTypeFields(t *testing.T) {
	c := replyTo(t, 2, 4, func(r *Reader) { r.ID(8) }, func(w *Writer) {
		w.I4(2)
		w.ID(7, 8).String("x").String("I").I4(0)
		w.ID(8, 8).String("count").String("J").I4(ModBitStatic | 2)
	})
	got, err := ReferenceTypeFields(c, 0x10)
	if err != nil || len(got) != 2 ||
		got[0] != (FieldInfo{FieldID: 7, Name: "x", Signature: "I"}) ||
		got[1] != (FieldInfo{FieldID: 8, Name: "count", Signature: "J", ModBits: 10}) {
		t.Fatalf("got %+v err %v", got, err)
	}
}

// The two GetValues commands share a layout: an id, the field ids, and a reply
// of tagged values.
func TestFieldGetValues(t *testing.T) {
	check := func(r *Reader) {
		if id, n, a, b := r.ID(8), r.I4(), r.ID(8), r.ID(8); id != 0x10 || n != 2 || a != 7 || b != 8 {
			t.Errorf("request %x %d %d %d", id, n, a, b)
		}
	}
	body := func(w *Writer) {
		w.I4(2).U1(TagLong).U8(1<<40).U1(TagString).ID(0x55, 8)
	}
	want := func(got []Value, err error) {
		t.Helper()
		if err != nil || len(got) != 2 || got[0].Int != 1<<40 || got[1].Tag != TagString || got[1].ObjectID != 0x55 {
			t.Fatalf("got %+v err %v", got, err)
		}
	}
	want(ReferenceTypeGetValues(replyTo(t, 2, 6, check, body), 0x10, []uint64{7, 8}))
	want(ObjectGetValues(replyTo(t, 9, 2, check, body), 0x10, []uint64{7, 8}))
}

// ObjectReference.SetValues and ClassType.SetValues carry untagged values: the
// width comes from the field.
func TestFieldSetValues(t *testing.T) {
	check := func(r *Reader) {
		if id, n := r.ID(8), r.I4(); id != 0x10 || n != 4 {
			t.Errorf("request %x %d", id, n)
		}
		if f, v := r.ID(8), r.U1(); f != 1 || v != 1 {
			t.Errorf("boolean %d %d", f, v)
		}
		if f, v := r.ID(8), r.U2(); f != 2 || v != 'y' {
			t.Errorf("char %d %d", f, v)
		}
		if f, v := r.ID(8), r.U8(); f != 3 || math.Float64frombits(v) != 0.25 {
			t.Errorf("double %d %x", f, v)
		}
		if f, v := r.ID(8), r.ID(8); f != 4 || v != 0 {
			t.Errorf("null %d %x", f, v)
		}
	}
	values := []FieldValue{
		{FieldID: 1, Value: Value{Tag: TagBoolean, Bool: true}},
		{FieldID: 2, Value: Value{Tag: TagChar, Int: 'y'}},
		{FieldID: 3, Value: Value{Tag: TagDouble, Float: 0.25}},
		{FieldID: 4, Value: Value{Tag: TagObject, Object: true}},
	}
	if err := ObjectSetValues(replyTo(t, 9, 3, check, func(*Writer) {}), 0x10, values); err != nil {
		t.Fatal(err)
	}
	if err := ClassSetValues(replyTo(t, 3, 2, check, func(*Writer) {}), 0x10, values); err != nil {
		t.Fatal(err)
	}
}

func TestClassSuperclassAndObjectReferenceType(t *testing.T) {
	c := replyTo(t, 3, 1, func(r *Reader) { r.ID(8) }, func(w *Writer) { w.ID(0x20, 8) })
	if id, err := ClassSuperclass(c, 0x10); err != nil || id != 0x20 {
		t.Fatalf("superclass %x err %v", id, err)
	}
	c = replyTo(t, 9, 1, func(r *Reader) { r.ID(8) }, func(w *Writer) { w.U1(TypeTagArray).ID(0x30, 8) })
	if tag, id, err := ObjectReferenceType(c, 0x99); err != nil || tag != TypeTagArray || id != 0x30 {
		t.Fatalf("reference type %d %x err %v", tag, id, err)
	}
}

func TestArrayLength(t *testing.T) {
	c := replyTo(t, 13, 1, func(r *Reader) { r.ID(8) }, func(w *Writer) { w.I4(250) })
	if n, err := ArrayLength(c, 0x99); err != nil || n != 250 {
		t.Fatalf("length %d err %v", n, err)
	}
}

// An array region of primitives has one tag and bare values; one of objects
// tags every value.
func TestArrayGetValues(t *testing.T) {
	check := func(r *Reader) {
		if id, first, n := r.ID(8), r.I4(), r.I4(); id != 0x99 || first != 240 || n != 2 {
			t.Errorf("request %x %d %d", id, first, n)
		}
	}
	c := replyTo(t, 13, 2, check, func(w *Writer) { w.U1(TagInt).I4(2).I4(-1).I4(9) })
	got, err := ArrayGetValues(c, 0x99, 240, 2)
	if err != nil || len(got) != 2 || got[0] != (Value{Tag: TagInt, Int: -1}) || got[1].Int != 9 {
		t.Fatalf("ints %+v err %v", got, err)
	}
	c = replyTo(t, 13, 2, check, func(w *Writer) {
		w.U1(TagObject).I4(2).U1(TagString).ID(0x41, 8).U1(TagObject).ID(0, 8)
	})
	got, err = ArrayGetValues(c, 0x99, 240, 2)
	if err != nil || len(got) != 2 || got[0].Tag != TagString || got[0].ObjectID != 0x41 || !got[1].Object || got[1].ObjectID != 0 {
		t.Fatalf("objects %+v err %v", got, err)
	}
}

func TestCreateString(t *testing.T) {
	c := replyTo(t, 1, 11, func(r *Reader) {
		if s := r.String(); s != "yo" {
			t.Errorf("text %q", s)
		}
	}, func(w *Writer) { w.ID(0x77, 8) })
	if id, err := CreateString(c, "yo"); err != nil || id != 0x77 {
		t.Fatalf("id %x err %v", id, err)
	}
}

// WriteValue is the inverse of ReadValue for every primitive tag.
func TestWriteValueRoundTrip(t *testing.T) {
	for _, v := range []Value{
		{Tag: TagBoolean, Bool: true},
		{Tag: TagByte, Int: -128},
		{Tag: TagChar, Int: 0xffff},
		{Tag: TagShort, Int: -32768},
		{Tag: TagInt, Int: -2147483648},
		{Tag: TagLong, Int: -1 << 63},
		{Tag: TagFloat, Float: 2.5},
		{Tag: TagDouble, Float: -0.1},
		{Tag: TagString, Object: true, ObjectID: 0x1234},
		{Tag: TagArray, Object: true},
	} {
		w := &Writer{}
		WriteValue(w, sizes8, v)
		r := NewReader(w.Buffer())
		if got := ReadValue(r, sizes8); got != v || r.Remaining() != 0 {
			t.Errorf("round trip of %+v gave %+v (%d bytes left)", v, got, r.Remaining())
		}
	}
}
