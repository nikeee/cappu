package dapserver

// Running a method of the debuggee for the debugger (JDWP InvokeMethod). The
// thread it runs on leaves its suspension for that, with all that follows:
//
//   - Only a thread that an event suspended can do it (eventThreads).
//   - The other threads stay suspended (INVOKE_SINGLE_THREADED), so the method
//     may wait forever for a lock one of them holds. The wait is bounded; an
//     invocation that is given up on cannot be cancelled and still returns
//     some time, maybe after the client resumed the program (lateReturn).
//   - Events the method causes arrive while the session's mutex is held for
//     the wait, and it does not return before they are handled (a class it
//     loads suspends the VM), so the wait handles them itself.
//   - Exactly one suspension may hold the thread: the invocation takes one
//     off. But every event that suspends the VM adds one to every thread, and
//     when two threads hit breakpoints at once, the second event's is on top
//     of the first's, maybe only after the invocation began. With it the
//     method never starts, or stops half way. So the suspensions of all other
//     events are taken off the thread for the call, as their events are known
//     (Session.held) or come in (invocationEvents), and put back after it.
//     Those events themselves wait until the call is over (during a stop,
//     until the stop ends): answering one would resume the VM, and with it
//     the thread once more.
//   - The thread's frame ids are dead afterwards (freshFrame).
//   - An object that only the debugger knows (the method's result) can be
//     collected by the next invocation, so it is pinned until the resume.
//
// All callers hold s.mu.

import (
	"errors"
	"fmt"
	"time"

	"github.com/nikeee/cappu/internal/jdwp"
)

// invokeTimeout is how long an invoked method has to return.
var invokeTimeout = 5 * time.Second

// errStillRunning refuses to work with a thread that runs a method the
// debugger gave up waiting for: it is not suspended.
var errStillRunning = errors.New("an earlier call on this thread has not returned yet")

// inInvocation reports whether the thread runs a method for the debugger.
func (s *Session) inInvocation(thread uint64) bool {
	return s.invoking[thread] > 0 || s.timedOut[thread]
}

// anyInvocation reports whether any thread runs a method for the debugger.
func (s *Session) anyInvocation() bool {
	for _, n := range s.invoking {
		if n > 0 {
			return true
		}
	}
	return len(s.timedOut) > 0
}

// invoke waits for the invocation that start begins on the thread and returns
// what the method returned. An exception it threw is the error.
func (s *Session) invoke(thread uint64, start func() (<-chan jdwp.Reply, error)) (jdwp.Value, error) {
	switch {
	case s.timedOut[thread]:
		return jdwp.Value{}, errStillRunning
	case !s.eventThreads[thread]:
		return jdwp.Value{}, errors.New("methods can only be called on a thread that stopped at a breakpoint, a step or an exception")
	}
	s.invoking[thread]++
	defer func() { s.invoking[thread]-- }()
	// The suspensions taken off the thread, and the events at the head of the
	// queue that wait for the call to end.
	w := &invocation{thread: thread}
	for range s.held - 1 {
		w.takeOff(s)
	}
	s.invocationEvents(w)
	ch, err := start()
	if err != nil {
		s.suspend(thread, w.removed)
		return jdwp.Value{}, err
	}
	s.frameGen[thread]++
	timer := time.NewTimer(invokeTimeout)
	defer timer.Stop()
	for {
		select {
		case reply := <-ch:
			s.suspend(thread, w.removed)
			return s.invokeResult(reply)
		case <-s.evNotify:
			s.invocationEvents(w)
		case <-timer.C:
			select {
			case reply := <-ch: // it returned while events were handled
				s.suspend(thread, w.removed)
				return s.invokeResult(reply)
			default:
			}
			s.timedOut[thread] = true
			go s.lateReturn(thread, ch)
			return jdwp.Value{}, fmt.Errorf("the call did not return within %s (it may wait for a lock that a suspended thread holds); the thread keeps running it", invokeTimeout)
		}
	}
}

// invocation is the state of one wait for an invoked method.
type invocation struct {
	thread   uint64
	removed  int // suspensions taken off the thread, to put back
	deferred int // events at the head of the queue that wait for its end
}

func (w *invocation) takeOff(s *Session) {
	if jdwp.ThreadResume(s.client, w.thread) == nil {
		w.removed++
	}
}

// invocationEvents handles the queued events that an invoking thread caused,
// which its method waits for. Every other event that suspended the VM stays
// queued until the call is over (and, during a stop, until its end); its
// suspension is taken off the thread.
func (s *Session) invocationEvents(w *invocation) {
	s.handleQueued(&w.deferred, func(comp jdwp.Composite) bool {
		if s.ofInvocation(comp) {
			return false
		}
		if comp.SuspendPolicy == jdwp.SuspendAll {
			w.takeOff(s)
		}
		return true
	})
}

// ofInvocation reports whether a composite can be handled while a method is
// invoked: it suspended nothing, or all its events are of invoking threads.
func (s *Session) ofInvocation(comp jdwp.Composite) bool {
	if comp.SuspendPolicy == jdwp.SuspendNone {
		return true
	}
	for _, ev := range comp.Events {
		if !s.inInvocation(ev.Thread) {
			return false
		}
	}
	return true
}

// lateReturn waits for an invocation that was given up on. When it returns
// the VM suspends the thread again, once. It should have what every thread
// has (Session.held): one suspension for each stop or pause in effect (the
// one the call was made for no more when a continue, or the resume that
// answered a logpoint, released it) and for each queued composite that
// suspended the VM, the ones whose suspensions the call took off included. A
// composite the VM sent that is not queued yet when the count is read is on
// the thread but not in what it should have: the thread is resumed once too
// often, and runs during the stop that composite may make.
func (s *Session) lateReturn(thread uint64, ch <-chan jdwp.Reply) {
	reply := <-ch
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.timedOut, thread)
	if reply.Err != nil {
		return
	}
	count, err := jdwp.ThreadSuspendCount(s.client, thread)
	if err != nil {
		return
	}
	want := int32(s.held + s.queuedSuspensions())
	for ; count < want; count++ {
		_ = jdwp.ThreadSuspend(s.client, thread)
	}
	for ; count > want; count-- {
		_ = jdwp.ThreadResume(s.client, thread)
	}
}

// queuedSuspensions counts the queued composites that suspended the VM.
func (s *Session) queuedSuspensions() int {
	s.evMu.Lock()
	defer s.evMu.Unlock()
	n := 0
	for _, data := range s.evQueue {
		if comp, ok := decodeEvent(data, s.client.IDSizes); ok && comp.SuspendPolicy == jdwp.SuspendAll {
			n++
		}
	}
	return n
}

// resumeVM takes one suspension off every thread: the answer to an event that
// suspended the VM, or the client's continue.
func (s *Session) resumeVM() error {
	if s.held > 0 {
		s.held--
	}
	return jdwp.VMResumeCmd(s.client)
}

// suspend puts back the suspensions an invocation took off the thread.
func (s *Session) suspend(thread uint64, count int) {
	for range count {
		_ = jdwp.ThreadSuspend(s.client, thread)
	}
}

func (s *Session) invokeResult(reply jdwp.Reply) (jdwp.Value, error) {
	if reply.Err != nil {
		return jdwp.Value{}, reply.Err
	}
	value, exception := jdwp.DecodeInvokeReply(reply.Data, s.client.IDSizes)
	if exception != 0 {
		return jdwp.Value{}, errors.New(s.throwableText(exception))
	}
	if value.Object && value.ObjectID != 0 {
		s.pin(value.ObjectID)
	}
	return value, nil
}

// pin keeps an object alive until the program is resumed (clearStopState).
func (s *Session) pin(objectID uint64) {
	if jdwp.SetCollection(s.client, objectID, true) == nil {
		s.pinned = append(s.pinned, objectID)
	}
}

// throwableText shows a Throwable as its toString would, "type: message",
// from its fields: no code runs for it.
func (s *Session) throwableText(objectID uint64) string {
	typeName, message := s.throwableParts(objectID)
	if message == "" {
		return typeName
	}
	return typeName + ": " + message
}

// throwableParts are the class name and the detail message of a Throwable.
func (s *Session) throwableParts(objectID uint64) (typeName, message string) {
	_, typeID, err := jdwp.ObjectReferenceType(s.client, objectID)
	if err != nil {
		return fmt.Sprintf("exception@%x", objectID), ""
	}
	typeName = SignatureToType(s.classSignature(typeID))
	for id := typeID; id != 0; id = s.superclass(id) {
		if s.classSignature(id) != "Ljava/lang/Throwable;" {
			continue
		}
		if v, ok := s.declaredFieldValue(objectID, id, "detailMessage"); ok && v.Tag == jdwp.TagString && v.ObjectID != 0 {
			message, _ = jdwp.StringValue(s.client, v.ObjectID)
		}
	}
	return typeName, message
}

// freshFrame is the frame with a frameID that is valid now: the one it has is
// dead when the thread ran a method since.
func (s *Session) freshFrame(f frameHandle) frameHandle {
	gen := s.frameGen[f.threadID]
	if f.gen == gen {
		return f
	}
	frames, err := jdwp.ThreadFrames(s.client, f.threadID, int32(f.depth), 1)
	if err != nil || len(frames) != 1 {
		return f // the thread runs (an invocation that timed out): reads fail
	}
	f.frameID, f.gen = frames[0].FrameID, gen
	return f
}

// frame is the frame a client's frameId stands for, usable for JDWP calls.
func (s *Session) frame(id int) (frameHandle, bool) {
	f, ok := s.frames[id]
	if !ok {
		return f, false
	}
	f = s.freshFrame(f)
	s.frames[id] = f
	return f, true
}

// chainType is one of the types an object of a class is an instance of.
type chainType struct {
	typeID uint64
	iface  bool
}

// typeChain are the types of a class: itself, its superclasses, then every
// interface they implement. For an interface: itself and what it extends.
func (s *Session) typeChain(classID uint64, iface bool) []chainType {
	key := chainType{classID, iface}
	if chain, ok := s.chains[key]; ok {
		return chain
	}
	var chain []chainType
	seen := map[uint64]bool{}
	if iface {
		chain, seen[classID] = append(chain, chainType{classID, true}), true
	} else {
		for id := classID; id != 0; id = s.superclass(id) {
			chain, seen[id] = append(chain, chainType{id, false}), true
		}
	}
	for i := 0; i < len(chain); i++ {
		ifaces, _ := jdwp.ReferenceTypeInterfaces(s.client, chain[i].typeID)
		for _, id := range ifaces {
			if !seen[id] {
				chain, seen[id] = append(chain, chainType{id, true}), true
			}
		}
	}
	s.chains[key] = chain
	return chain
}

// instanceOf reports whether an object of the class can be stored in a
// variable of the type with that signature.
func (s *Session) instanceOf(classID uint64, signature string) bool {
	for _, t := range s.typeChain(classID, false) {
		if s.classSignature(t.typeID) == signature {
			return true
		}
	}
	return false
}
