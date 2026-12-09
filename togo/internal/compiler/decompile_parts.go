package compiler

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// regionCut names a statement of a body by the block it begins at and its
// kind: "loop", "try <end pc>", "finally", "synchronized", "switch" or "if".
// Several may begin at one block - a loop and the `try` at the top of its
// body, a `try` and one inside it - and the kind tells them apart.
type regionCut struct {
	Start int
	Kind  string
}

// maxCuts is how many statements of one body may be left as bytecode before
// the body is refused whole.
const maxCuts = 8

// writtenAround writes a body refused whole again, with the statement the
// refusal came out of left as its bytecode - and again with the statement the
// next refusal came out of as well, until a pass gets through (#76). A refusal
// no statement took, one a statement already left out raises again, or more
// than maxCuts of them leave the body refused.
func writtenAround(refused *notDecompilable, pass func(cuts map[regionCut]string) ([]string, error)) ([]string, bool) {
	cuts := map[regionCut]string{}
	for refused.cut != nil && len(cuts) < maxCuts {
		if _, seen := cuts[*refused.cut]; seen {
			return nil, false
		}
		cuts[*refused.cut] = refused.reason
		body, err := pass(cuts)
		if err == nil {
			return body, true
		}
		if !errors.As(err, &refused) {
			return nil, false
		}
	}
	return nil, false
}

// statementAt writes the statement of kind that begins at at with write, and
// notes a refusal from inside it as this statement's - unless a statement
// inside it took the refusal first, or a speculation that may still be undone
// is under way. A statement an earlier pass refused is written as its
// bytecode instead (cutAt). An empty kind is no statement, and writes alone.
func (d *bodyDecompiler) statementAt(at, stop int, kind string, write func() (int, error)) (int, error) {
	if kind == "" {
		return write()
	}
	if reason, ok := d.cuts[regionCut{at, kind}]; ok && d.speculating == 0 {
		return d.cutAt(at, stop, kind, reason)
	}
	next, err := write()
	var refused *notDecompilable
	if err != nil && d.speculating == 0 && errors.As(err, &refused) && refused.cut == nil {
		refused.cut = &regionCut{at, kind}
	}
	return next, err
}

// cutAt writes the statement that begins at at as its bytecode in a comment
// and a throw, for the reason an earlier pass refused it, and reports where
// the code after it begins. The rest of the body is written around it, which
// holds only when it is one statement (cutRegion), entered with nothing on
// the stack, no variable read after it is one it stores first
// (storesStayInside), no `try` around it catches the throw (caughtAround), and
// none rethrows what it caught where the part's own throws would widen that
// (rethrownAround). Otherwise the refusal stands, and the statement around
// this one takes it.
func (d *bodyDecompiler) cutAt(at, stop int, kind, reason string) (int, error) {
	stands := &notDecompilable{reason: reason}
	if len(d.stack) > 0 {
		return 0, stands
	}
	region, follow, ok := d.cutRegion(at, stop, kind)
	if !ok || !d.storesStayInside(at, region) || d.caughtAround(region) || d.rethrownAround(at) {
		return 0, stands
	}
	var instructions []Instruction
	pcs := map[int]bool{}
	leaves := false
	for _, start := range slices.Sorted(maps.Keys(region)) {
		b := d.blocks[start]
		instructions = append(instructions, b.Instructions...)
		for _, one := range b.Instructions {
			pcs[one.Pc] = true
		}
		for _, successor := range b.Successors {
			leaves = leaves || !region[successor]
		}
		d.visited[start] = true
	}
	for _, line := range bailComment(instructions, reason, "the bytecode of this part is") {
		*d.current = append(*d.current, stmt{Text: line})
	}
	// Every line of the part is where it throws.
	d.pc = at + 1
	var lines []methodLine
	for _, entry := range d.lineTable {
		if pcs[entry.StartPc] {
			lines = append(lines, methodLine{d.lineMethod, entry.Line})
		}
	}
	if marks := d.classFile.marks; marks != nil {
		lines = append(lines, madeLines(d.classFile, instructions, marks, 0)...)
	}
	if len(lines) > 0 {
		d.noteWritten(lines)
	}
	// A statement that went on to anything has to be one the code after it can
	// follow - javac refuses code after a bare `throw` - and one that did not
	// has to stay one nothing follows: a method that returns a value would
	// otherwise run off its end.
	// The part throws an unchecked exception, so a `try` around it whose body
	// threw a checked one only here would catch what nothing in it throws,
	// and javac refuses that clause (`exception X is never thrown`). A throw
	// of each class it catches in an `if (false)` counts for javac and
	// compiles to nothing, so it takes no line of the part.
	seen := map[string]bool{}
	for _, try := range d.regions {
		if !d.activeTries[try] || !try.covers(at) {
			continue
		}
		for _, c := range try.Clauses {
			for _, typ := range c.Types {
				if !seen[typ] {
					seen[typ] = true
					*d.current = append(*d.current, stmt{Text: "if (false) throw (" + typ + ") null;"})
				}
			}
		}
	}
	thrown := `throw new UnsupportedOperationException("cappu: part not decompiled");`
	if leaves {
		thrown = "if (true) " + thrown
	}
	d.emit(thrown)
	return follow, nil
}

// cutRegion is the statement of kind that begins at at, as the blocks it is
// made of, and where the code after it begins (exitBlock: nowhere). Its blocks
// are ones at dominates, short of those the statements around it go on to.
// A loop ends where findLoops says; any other statement at the first block
// after it in the layout that the statement goes on to and nothing else it
// dominates comes back from: javac lays a statement out whole before the next
// one.
//
// The statement may go on to one place only, aside from the headers of the
// loops around it: that is a `continue` to a test the loop still has. Any
// other second way out is a `break` or a `continue` source wrote inside it,
// which may be what makes the code after the statement around it reachable -
// left out, javac would refuse that code.
func (d *bodyDecompiler) cutRegion(at, stop int, kind string) (map[int]bool, int, bool) {
	guarded := append([]monitorRegion{}, d.monitors...)
	for _, one := range d.finallys {
		for _, piece := range one.Ranges {
			guarded = append(guarded, monitorRegion{StartPc: piece[0], EndPc: piece[1], HandlerPc: one.HandlerPc})
		}
	}
	graph := withExceptionEdges(d.blocks, d.regions, guarded)
	dominated := dominators(graph, d.entryPc)
	// Where the statements being written around this one go on to, and the
	// handlers they write, are theirs.
	outer := map[int]bool{stop: true}
	headers := map[int]bool{}
	for _, entered := range d.active {
		outer[entered.Loop.Header], outer[entered.ContinueTarget], outer[entered.Loop.Follow] = true, true, true
		headers[entered.Loop.Header] = true
	}
	for _, entered := range d.switches {
		outer[entered.Follow] = true
	}
	for _, one := range d.finallyStops {
		outer[one] = true
	}
	for region := range d.activeTries {
		for _, c := range region.Clauses {
			outer[c.HandlerPc] = true
		}
	}
	for region := range d.activeFinallys {
		outer[region.HandlerPc] = true
	}
	var loopBody map[int]bool
	if n := len(d.active); n > 0 {
		loopBody = d.active[n-1].Loop.Body
	}
	within := map[int]bool{at: true}
	queue := []int{at}
	for len(queue) > 0 {
		from := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, next := range graph[from].Successors {
			if within[next] || outer[next] || graph[next] == nil || !dominated[next][at] || d.visited[next] ||
				loopBody != nil && !loopBody[next] {
				continue
			}
			within[next] = true
			queue = append(queue, next)
		}
	}
	// part as the statement: what it goes on to (-1 for nothing), if it goes
	// on to one place and nothing it dominates outside it comes back in.
	goesOn := func(part map[int]bool) (int, bool) {
		continuation := -1
		for start := range part {
			for _, next := range d.blocks[start].Successors {
				if part[next] || headers[next] || next == continuation {
					continue
				}
				if continuation >= 0 {
					return 0, false
				}
				continuation = next
			}
			// A handler outside it is a statement's around it.
			for _, next := range graph[start].Successors {
				if !part[next] && within[next] && next != continuation {
					return 0, false
				}
			}
		}
		for start := range within {
			if part[start] {
				continue
			}
			for _, next := range graph[start].Successors {
				if part[next] {
					return 0, false
				}
			}
		}
		return continuation, true
	}
	if l := d.loops[at]; kind == "loop" && l != nil {
		part := map[int]bool{at: true}
		queue := []int{at}
		for len(queue) > 0 {
			from := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			for _, next := range graph[from].Successors {
				if within[next] && !part[next] && next != l.Follow {
					part[next] = true
					queue = append(queue, next)
				}
			}
		}
		if continuation, ok := goesOn(part); ok && (continuation < 0 || continuation == l.Follow) {
			return part, l.Follow, true
		}
		return nil, 0, false
	}
	// The block that enters a monitor goes on into the body of the
	// `synchronized`, which the statement is not over before.
	least := at
	if kind == "synchronized" {
		least = d.blocks[at].Successors[0]
	}
	for _, follow := range append(slices.Sorted(maps.Keys(within)), exitBlock) {
		if follow <= least && follow != exitBlock {
			continue
		}
		part := map[int]bool{}
		for start := range within {
			if start >= at && (follow == exitBlock || start < follow) {
				part[start] = true
			}
		}
		continuation, ok := goesOn(part)
		switch {
		case !ok:
		case follow != exitBlock && continuation == follow:
			return part, follow, true
		case follow == exitBlock && continuation < 0:
			return part, exitBlock, true
		case follow == exitBlock && !within[continuation]:
			return part, continuation, true
		}
	}
	return nil, 0, false
}

// catchesAPart are the types of a `catch` that takes the throw a part is
// written as.
var catchesAPart = []string{
	"java/lang/UnsupportedOperationException", "java/lang/RuntimeException", "java/lang/Exception", "java/lang/Throwable",
}

// caughtAround reports whether a `try` being written around region has a
// clause that catches the throw a part is written as - the catch-all of a
// `finally` that does not let it pass among them, which is written as one
// that catches Throwable. The program would go on in that clause, where the
// original never went, with no word of it. A `finally` that rethrows, and a
// `synchronized`, let it pass - unless the `finally` ends the program first
// (exitsTheProgram), so the throw never gets out.
func (d *bodyDecompiler) caughtAround(region map[int]bool) bool {
	scope := d.scope()
	starts := slices.Collect(maps.Keys(region))
	for try := range d.activeTries {
		if !slices.ContainsFunc(starts, try.covers) {
			continue
		}
		for _, c := range try.Clauses {
			for _, caught := range catchesAPart {
				if slices.Contains(c.Types, typeName(caught, scope)) {
					return true
				}
			}
		}
	}
	for finally := range d.activeFinallys {
		if slices.ContainsFunc(starts, finally.protects) && d.exitsTheProgram(finally.Body) {
			return true
		}
	}
	return false
}

// exitsTheProgram reports whether instructions call System.exit,
// Runtime.exit or Runtime.halt, which end the program where they run - or a
// method that does, followed up to exitCalls calls deep (#96). A call past
// that may exit too, and so may an abstract method, which whatever class the
// call reaches implements: either refuses the cut, which is loud. The methods
// followed are the ones the call may run (calledMethods); an override of a
// concrete one is not. A call into a class the siblings do not read is taken
// to return, and so is one into the JDK's (jdkClass) other than the class's
// own and those nested with it: the JDK seldom ends the program but through
// the three above, and where the siblings read it (the JDK sweep, a
// debugger's JDK sources) its call chains only run into the bound and refuse
// more. The same holds for an abstract method of the JDK's, though a class
// that implements it may exit.
func (d *bodyDecompiler) exitsTheProgram(instructions []Instruction) bool {
	return exits(d.classFile, instructions, exitCalls, map[MemberRef]bool{}, map[string]*ClassFile{})
}

// exitCalls is how many calls deep exitsTheProgram follows.
const exitCalls = 4

// exits is exitsTheProgram for the instructions of a method of classFile.
// seen are the methods already followed, read the classes the siblings were
// asked for, nil for one they do not have.
func exits(classFile *ClassFile, instructions []Instruction, depth int, seen map[MemberRef]bool, read map[string]*ClassFile) bool {
	for _, one := range instructions {
		if !invokes[one.Mnemonic] {
			continue
		}
		target, ok := PoolMemberRef(classFile.Pool, uint16(one.Arg))
		if !ok {
			continue
		}
		if target.Owner == "java/lang/System" && target.Name == "exit" ||
			target.Owner == "java/lang/Runtime" && (target.Name == "exit" || target.Name == "halt") {
			return true
		}
		for _, called := range calledMethods(classFile, target, read) {
			// Which methods a call reaches depends on the caller (followedClass),
			// so what is followed once is the method, not the call.
			method := MemberRef{Owner: called.declaring.ThisClass, Name: called.method.Name, Descriptor: called.method.Descriptor}
			if seen[method] {
				continue
			}
			seen[method] = true
			if depth == 0 || called.method.Flags&accAbstract != 0 {
				return true
			}
			code, err := ReadCode(called.method, called.declaring.Pool)
			if err != nil || code == nil {
				continue
			}
			body, err := DecodeInstructions(called.declaring, code.Code)
			if err != nil || exits(called.declaring, body, depth-1, seen, read) {
				return true
			}
		}
	}
	return false
}

// calledMethod is a method and the class that declares it.
type calledMethod struct {
	declaring *ClassFile
	method    Member
}

// calledMethods are the methods a call from classFile may run, of the classes
// followedClass reads: the one the named class or the first of its
// superclasses declares - a static method is called through the class source
// named, which may only inherit it - or else every default or abstract one
// their interfaces declare. The JVM runs the most specific of those; following
// a less specific one as well is only louder.
func calledMethods(classFile *ClassFile, target MemberRef, read map[string]*ClassFile) []calledMethod {
	declared := func(owner string) (*ClassFile, *Member) {
		declaring, ok := followedClass(classFile, owner, read)
		if !ok {
			return nil, nil
		}
		for i, method := range declaring.Methods {
			if method.Name == target.Name && method.Descriptor == target.Descriptor {
				return declaring, &declaring.Methods[i]
			}
		}
		return declaring, nil
	}
	tried := map[string]bool{}
	var interfaces []string
	for owner := target.Owner; owner != "" && !tried[owner]; {
		tried[owner] = true
		declaring, method := declared(owner)
		if method != nil {
			return []calledMethod{{declaring, *method}}
		}
		if declaring == nil {
			break
		}
		interfaces = append(interfaces, declaring.Interfaces...)
		owner = declaring.SuperClass
	}
	var called []calledMethod
	for len(interfaces) > 0 {
		owner := interfaces[0]
		interfaces = interfaces[1:]
		if tried[owner] {
			continue
		}
		tried[owner] = true
		declaring, method := declared(owner)
		if declaring == nil {
			continue
		}
		if method != nil && method.Flags&(accStatic|accPrivate) == 0 {
			called = append(called, calledMethod{declaring, *method})
		}
		interfaces = append(interfaces, declaring.Interfaces...)
	}
	return called
}

// followedClass reads the class called owner for exits, through the siblings
// of classFile - one of the JDK's only if it is classFile's own top-level
// class or one nested in it, which a `$` name of the JDK's always is.
func followedClass(classFile *ClassFile, owner string, read map[string]*ClassFile) (*ClassFile, bool) {
	if owner == classFile.ThisClass {
		return classFile, true
	}
	if top, _, _ := strings.Cut(classFile.ThisClass, "$"); jdkClass(owner) && owner != top && !strings.HasPrefix(owner, top+"$") {
		return nil, false
	}
	found, ok := read[owner]
	if !ok {
		found, _ = SiblingClass(classFile.Siblings, owner)
		read[owner] = found
	}
	return found, found != nil
}

// jdkClass reports whether the class of that internal name is the JDK's: of a
// package under java/, jdk/ or sun/, or of one the JDK's table lists in its
// newest release, which are the public ones of javax. and org. too. Others
// under javax/ or com/sun/ may be a library's, as is one of a package the JDK
// has dropped (`javax.annotation`, JAXB, CORBA).
func jdkClass(name string) bool {
	if strings.HasPrefix(name, "java/") || strings.HasPrefix(name, "jdk/") || strings.HasPrefix(name, "sun/") {
		return true
	}
	return jdkPackages()[name[:strings.LastIndexByte(name, '/')+1]]
}

// jdkPackages are the packages the JDK's table lists in its newest release,
// each with its `/`.
var jdkPackages = sync.OnceValue(func() map[string]bool {
	packages := map[string]bool{}
	for name, entry := range jdkNames() {
		if inReleases(entry.in, jdkNamesNewest()) {
			packages[name[:strings.LastIndexByte(name, '/')+1]] = true
		}
	}
	return packages
})

// rethrownAround reports whether a `try` around pc has a clause that throws
// what it caught again as it is - `catch (IOException e) { ..; throw e; }` -
// which javac takes to throw only what the body can (JLS 11.2.2): a part's
// throw of the clause's class would widen that to the class, which is fine
// only where the method declares it, a try around the clause catches it or
// it is unchecked.
func (d *bodyDecompiler) rethrownAround(pc int) bool {
	for _, try := range d.regions {
		if !d.activeTries[try] || !try.covers(pc) {
			continue
		}
		for _, c := range try.Clauses {
			handler, ok := d.blocks[c.HandlerPc]
			if !ok || len(handler.Instructions) == 0 || opBase(handler.Instructions[0].Mnemonic) != "astore" {
				continue
			}
			passes := func(class string) bool {
				kind := d.throwableKind(class)
				if kind == "java/lang/RuntimeException" || kind == "java/lang/Error" {
					return true
				}
				for _, one := range d.throws {
					if one == "java/lang/Throwable" || one == class ||
						one == "java/lang/Exception" && (kind == "java/lang/Exception" || kind == "jdk") {
						return true
					}
				}
				for _, around := range d.regions {
					if around != try && d.activeTries[around] && around.covers(c.HandlerPc) &&
						slices.ContainsFunc(around.Clauses, func(c *clause) bool { return slices.Contains(c.Classes, class) }) {
						return true
					}
				}
				return false
			}
			if !slices.ContainsFunc(c.Classes, func(class string) bool { return !passes(class) }) {
				continue
			}
			if d.rethrows(c.HandlerPc, slotOf(handler.Instructions[0])) {
				return true
			}
		}
	}
	return false
}

// throwableKind is the first of Exception, RuntimeException, Error and
// Throwable among class and its superclasses, which says whether a throw of
// it must be declared: "jdk" for a class of the JDK the siblings do not read,
// which is an Exception or an Error, and "" for any other class they do not.
// A chain longer than any javac wrote goes nowhere.
func (d *bodyDecompiler) throwableKind(class string) string {
	for range 64 {
		switch class {
		case "java/lang/Exception", "java/lang/RuntimeException", "java/lang/Error", "java/lang/Throwable":
			return class
		}
		read, ok := SiblingClass(d.classFile.Siblings, class)
		if !ok {
			if jdkClass(class) {
				return "jdk"
			}
			return ""
		}
		class = read.SuperClass
	}
	return ""
}

// rethrows reports whether the code the handler at start leads to - through
// the handlers of the tries around each block too - throws the variable in
// slot before anything else is stored there, or hands it to a lambda or a
// local or anonymous class, whose body may throw it as precisely (captures).
func (d *bodyDecompiler) rethrows(start, slot int) bool {
	seen, next := map[int]bool{}, []int{start}
	for len(next) > 0 {
		at := next[0]
		next = next[1:]
		if seen[at] {
			continue
		}
		seen[at] = true
		b := d.blocks[at]
		stored := false
		for i, one := range b.Instructions {
			if at == start && i == 0 {
				continue
			}
			base := opBase(one.Mnemonic)
			if (base == "astore" || base == "istore" || base == "fstore") && slotOf(one) == slot ||
				(base == "lstore" || base == "dstore") && (slotOf(one) == slot || slotOf(one)+1 == slot) {
				stored = true
				break
			}
			if one.Mnemonic == "athrow" && i > 0 && opBase(b.Instructions[i-1].Mnemonic) == "aload" &&
				slotOf(b.Instructions[i-1]) == slot {
				return true
			}
			if base == "aload" && slotOf(one) == slot && d.captures(b.Instructions[i+1:]) {
				return true
			}
		}
		if stored {
			continue
		}
		next = append(next, b.Successors...)
		for _, try := range d.regions {
			if try.covers(at) {
				for _, c := range try.Clauses {
					next = append(next, c.HandlerPc)
				}
			}
		}
	}
	return false
}

// captures reports whether a value loaded just before code goes to a lambda or
// to a local or an anonymous class: what follows it is loads, the other
// values captured, up to an invokedynamic that is no string concatenation and
// takes it (as many values as its call site's parameters), or up to the
// constructor of a class javac named for the method it sits in, which keeps
// it (its last parameters are the values it captures, `val$` fields; one
// before them is an argument of its superclass's constructor).
func (d *bodyDecompiler) captures(code []Instruction) bool {
	pool := d.classFile.Pool
	loads := 0
	for _, one := range code {
		switch base := opBase(one.Mnemonic); {
		case base == "aload" || base == "iload" || base == "lload" || base == "fload" || base == "dload":
			loads++
		case one.Mnemonic == "invokedynamic":
			entry := PoolAt(pool, uint16(one.Arg))
			if entry == nil || entry.Tag != TagInvokeDynamic || int(entry.Bootstrap) >= len(d.bootstraps) {
				return true
			}
			handle := PoolAt(pool, d.bootstraps[entry.Bootstrap].HandleIndex)
			if handle == nil || handle.Tag != TagMethodHandle {
				return true
			}
			factory, ok := PoolMemberRef(pool, handle.RefIndex)
			if ok && factory.Owner == "java/lang/invoke/StringConcatFactory" {
				return false
			}
			_, site, ok := PoolNameAndType(pool, entry.NameAndType)
			return !ok || loads < len(descriptorParameters(site))
		case one.Mnemonic == "invokespecial":
			target, ok := PoolMemberRef(pool, uint16(one.Arg))
			cut := strings.LastIndexByte(target.Owner, '$')
			if !ok || target.Name != "<init>" || cut <= 0 || !namedForAMethod.MatchString(target.Owner[cut+1:]) {
				return false
			}
			created, ok := SiblingClass(d.classFile.Siblings, target.Owner)
			if !ok {
				return true
			}
			kept := 0
			for _, field := range created.Fields {
				if field.Flags&accSynthetic != 0 && strings.HasPrefix(field.Name, "val$") {
					kept++
				}
			}
			return loads < kept
		default:
			return false
		}
	}
	return false
}

// storesStayInside reports whether every value the region stores that is read
// after it goes to a variable that held one when the region began. The store
// is not written, and the read after it reads that variable, which the
// region assigned again. A variable the region is the first to store would be
// read with no declaration - or under the name of one before it whose slot it
// took over.
func (d *bodyDecompiler) storesStayInside(at int, region map[int]bool) bool {
	pcs := map[int]bool{}
	for start := range region {
		for _, one := range d.blocks[start].Instructions {
			pcs[one.Pc] = true
		}
	}
	for start := range region {
		for _, one := range d.blocks[start].Instructions {
			base := opBase(one.Mnemonic)
			if !isOneOf(base, "ilfda", "store") && base != "iinc" {
				continue
			}
			slot := slotOf(one)
			readAfter := false
			for read := range d.readsAfter(one.Pc, slot) {
				readAfter = readAfter || !pcs[read]
			}
			if !readAfter {
				continue
			}
			held, ok := d.locals[slot]
			if !ok || len(d.readsBeforeStore([]int{at}, slot)) == 0 || !holdsStore(held.Type, base) {
				return false
			}
		}
	}
	return true
}

// madeUpName is a name with a `$` in it, which is javac's: a local or an
// anonymous class, an accessor, a captured variable.
var madeUpName = regexp.MustCompile(`[\w$.]*\$[\w$.]*`)

// writtenInPart refuses a body written around a part that would not compile
// where the body refused whole did. A body written whole is held to what the
// rest of this phase holds it to; one written around a part may not add an
// error its refusal did not have. So it names nothing but the class itself by
// a `$` name - a local or an anonymous class has only its binary name, and an
// accessor javac wrote is not declared here; a class nested in one names not
// even itself (selfName) - and passes no lambda as it is:
// which of the callee's overloads takes it is javac's choice among overloads
// this file does not have. `doPrivileged` takes a PrivilegedAction and a
// PrivilegedExceptionAction, and a lambda fits both: one passed to it is
// written with its interface (lambdaOverloaded). One passed in the body of a
// lambda the body writes counts too, and in an anonymous class it writes, in
// a method, an initializer or a class of its own (passesLambda).
func (d *bodyDecompiler) writtenInPart(body []string) error {
	if d.lambdaArgument {
		return bail("a lambda passed as it is, in a body written around a part")
	}
	self, named := selfName(d.classFile)
	simple := self[strings.LastIndexByte(self, '.')+1:]
	for _, line := range body {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "/* cappu: ") || strings.HasPrefix(trimmed, "*") {
			continue // the bytecode of the part
		}
		for _, name := range madeUpName.FindAllString(withoutLiterals(line), -1) {
			if !named || name != self && name != simple && !strings.HasPrefix(name, self+".") && !strings.HasPrefix(name, simple+".") {
				return bail("a name javac made up, in a body written around a part")
			}
		}
	}
	return nil
}

// holdsStore reports whether a variable of type typ is what a store or an
// increment of the base mnemonic writes.
func holdsStore(typ, base string) bool {
	switch base[0] {
	case 'i':
		return typ == "int" || erasedToInt[typ]
	case 'l':
		return typ == "long"
	case 'f':
		return typ == "float"
	case 'd':
		return typ == "double"
	}
	return !primitiveTypeNames[typ]
}
