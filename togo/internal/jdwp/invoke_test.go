package jdwp

import "testing"

// An instance invocation names the object, the thread, the declaring class and
// the method, then the tagged arguments and the single-threaded option; its
// reply is the returned value followed by the thrown exception.
func TestObjectInvokeMethod(t *testing.T) {
	c := replyTo(t, 9, 6, func(r *Reader) {
		if r.ID(8) != 0x1 || r.ID(8) != 0x2 || r.ID(8) != 0x3 || r.ID(8) != 0x4 {
			t.Error("object, thread, class or method id")
		}
		if n := r.I4(); n != 1 {
			t.Errorf("%d arguments", n)
		}
		if tag, v := r.U1(), r.I4(); tag != TagInt || v != 5 {
			t.Errorf("argument %c %d", tag, v)
		}
		if options := r.I4(); options != InvokeSingleThreaded {
			t.Errorf("options %d", options)
		}
	}, func(w *Writer) {
		w.U1(TagInt).I4(25)
		w.U1(TagObject).ID(0, 8)
	})
	ch, err := ObjectInvokeMethod(c, 0x1, 0x2, 0x3, 0x4, []Value{{Tag: TagInt, Int: 5}})
	if err != nil {
		t.Fatal(err)
	}
	reply := <-ch
	if reply.Err != nil {
		t.Fatal(reply.Err)
	}
	if v, exception := DecodeInvokeReply(reply.Data, c.IDSizes); v.Tag != TagInt || v.Int != 25 || exception != 0 {
		t.Fatalf("value %+v exception %x", v, exception)
	}
}

// A static invocation goes to ClassType or, for an interface's static method,
// to InterfaceType; a thrown exception comes back as an object id.
func TestStaticInvokeMethod(t *testing.T) {
	for _, tc := range []struct{ tag, set, cmd byte }{{TypeTagClass, 3, 3}, {TypeTagInterface, 5, 1}} {
		c := replyTo(t, tc.set, tc.cmd, func(r *Reader) {
			if r.ID(8) != 0x3 || r.ID(8) != 0x2 || r.ID(8) != 0x4 || r.I4() != 0 || r.I4() != InvokeSingleThreaded {
				t.Error("class, thread, method, argument count or options")
			}
		}, func(w *Writer) {
			w.U1(TagVoid)
			w.U1(TagObject).ID(0x99, 8)
		})
		ch, err := StaticInvokeMethod(c, tc.tag, 0x3, 0x2, 0x4, nil)
		if err != nil {
			t.Fatal(err)
		}
		reply := <-ch
		if v, exception := DecodeInvokeReply(reply.Data, c.IDSizes); reply.Err != nil || v.Tag != TagVoid || exception != 0x99 {
			t.Fatalf("value %+v exception %x err %v", v, exception, reply.Err)
		}
	}
}

// An exception request filters by an ExceptionOnly modifier: no class (every
// exception), then the caught and uncaught flags.
func TestEventRequestSetExceptionOnly(t *testing.T) {
	c := replyTo(t, 15, 1, func(r *Reader) {
		if r.U1() != EKException || r.U1() != SuspendAll || r.I4() != 1 {
			t.Error("event kind, suspend policy or modifier count")
		}
		if r.U1() != ModExceptionOnly || r.ID(8) != 0 || r.Bool() || !r.Bool() {
			t.Error("ExceptionOnly modifier")
		}
	}, func(w *Writer) { w.I4(9) })
	id, err := EventRequestSet(c, EKException, SuspendAll, []Modifier{{Kind: ModExceptionOnly, Uncaught: true}})
	if err != nil || id != 9 {
		t.Fatalf("id %d err %v", id, err)
	}
}

func TestReferenceTypeInterfacesThreadResumeAndCollection(t *testing.T) {
	c := replyTo(t, 2, 10, func(r *Reader) { r.ID(8) }, func(w *Writer) { w.I4(2).ID(0x20, 8).ID(0x21, 8) })
	if got, err := ReferenceTypeInterfaces(c, 0x10); err != nil || len(got) != 2 || got[0] != 0x20 || got[1] != 0x21 {
		t.Fatalf("got %v err %v", got, err)
	}
	c = replyTo(t, 11, 3, func(r *Reader) {
		if r.ID(8) != 0x7 {
			t.Error("thread id")
		}
	}, func(*Writer) {})
	if err := ThreadResume(c, 0x7); err != nil {
		t.Fatal(err)
	}
	c = replyTo(t, 11, 2, func(r *Reader) {
		if r.ID(8) != 0x7 {
			t.Error("thread id")
		}
	}, func(*Writer) {})
	if err := ThreadSuspend(c, 0x7); err != nil {
		t.Fatal(err)
	}
	for disabled, cmd := range map[bool]byte{true: 7, false: 8} {
		c = replyTo(t, 9, cmd, func(r *Reader) {
			if r.ID(8) != 0x5 {
				t.Error("object id")
			}
		}, func(*Writer) {})
		if err := SetCollection(c, 0x5, disabled); err != nil {
			t.Fatal(err)
		}
	}
}

// An exception event carries the throw location, the tagged exception object
// and the catch location.
func TestDecodeCompositeException(t *testing.T) {
	w := &Writer{}
	w.U1(SuspendAll).I4(1)
	w.U1(EKException).I4(3).ID(0x7, 8)
	writeLocation(w, sizes8, Location{TypeTag: TypeTagClass, ClassID: 0x10, MethodID: 0x20, Index: 4})
	w.U1(TagObject).ID(0x55, 8)
	writeLocation(w, sizes8, Location{})
	comp := DecodeComposite(w.Buffer(), sizes8)
	if len(comp.Events) != 1 {
		t.Fatalf("events %+v", comp.Events)
	}
	ev := comp.Events[0]
	if ev.Kind != EKException || ev.RequestID != 3 || ev.Thread != 0x7 || ev.Location.Index != 4 || ev.Exception != 0x55 || ev.CatchLocation.ClassID != 0 {
		t.Fatalf("event %+v", ev)
	}
}
