package compiler

import (
	"encoding/binary"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// MethodKey names a method the way a stack frame does: the internal name of
// the class that declares it, its name and its descriptor.
type MethodKey struct {
	Class      string
	Name       string
	Descriptor string
}

// LineMap maps, per method, a line of the source the class was compiled from,
// as the method's LineNumberTable numbers it, to the 1-based line of the
// decompiled text that holds the statement it compiled to. A stack frame, a
// breakpoint and a step all speak the former; the text the debugger shows
// speaks the latter. A line javac compiled into several methods - a field
// initializer every constructor runs - has an entry in each, and the code of
// a lambda or an anonymous class is under its own method.
type LineMap map[MethodKey]map[int]int

// lineMethods numbers the methods a marked text names lines of: a marker
// names a method by its number, which keys says.
type lineMethods struct {
	keys []MethodKey
	ids  map[MethodKey]int
}

func (m *lineMethods) id(key MethodKey) int {
	if id, ok := m.ids[key]; ok {
		return id
	}
	m.ids[key] = len(m.keys)
	m.keys = append(m.keys, key)
	return m.ids[key]
}

// methodLine is a line of the source of one method, by its number in
// lineMethods.
type methodLine struct {
	Method int
	Line   int
}

func compareMethodLines(a, b methodLine) int {
	if a.Method != b.Method {
		return a.Method - b.Method
	}
	return a.Line - b.Line
}

// lineEntry is one row of a LineNumberTable (JVMS 4.7.12): the code from
// StartPc on is on Line, up to the next row's StartPc.
type lineEntry struct {
	StartPc int
	Line    int
}

// readLineNumbers decodes a method's LineNumberTable, sorted by pc. javac
// writes one unless told -g:none; a method may carry several.
func readLineNumbers(code *Code) []lineEntry {
	var out []lineEntry
	for _, attribute := range code.Attributes {
		if attribute.Name != "LineNumberTable" || len(attribute.Bytes) < 2 {
			continue
		}
		b := attribute.Bytes
		count := int(binary.BigEndian.Uint16(b))
		for i := range count {
			start := 2 + i*4
			if start+4 > len(b) {
				break
			}
			out = append(out, lineEntry{
				StartPc: int(binary.BigEndian.Uint16(b[start:])),
				Line:    int(binary.BigEndian.Uint16(b[start+2:])),
			})
		}
	}
	slices.SortStableFunc(out, func(a, b lineEntry) int { return a.StartPc - b.StartPc })
	return out
}

// classLines are the source lines of every method of a class, each under
// its own method - but for a bridge or another method javac made up, which
// the text leaves out: a breakpoint on their lines would bind there. A
// lambda's method is source's code.
func classLines(classFile *ClassFile, marks *lineMethods) []methodLine {
	var out []methodLine
	for _, method := range classFile.Methods {
		if method.Flags&accBridge != 0 || method.Flags&accSynthetic != 0 && !strings.HasPrefix(method.Name, "lambda$") {
			continue
		}
		out = append(out, methodLines(method, classFile, marks)...)
	}
	return out
}

// madeLines are the source lines of the code that instructions create and the
// text writes nowhere once they are left as bytecode: the lambdas of
// classFile, and the anonymous and local classes declared in it, each with
// what its own code creates in turn. A copy of a `finally` in a refused part
// creates what the `finally` written after it does, whose markers come later
// and win.
func madeLines(classFile *ClassFile, instructions []Instruction, marks *lineMethods, depth int) []methodLine {
	// A class file javac wrote cannot nest them without end, one edited could.
	if depth > 16 {
		return nil
	}
	bootstraps := ReadBootstrapMethods(classFile)
	var out []methodLine
	seen := map[string]bool{}
	for _, one := range instructions {
		key, lambda, nested := made(classFile, bootstraps, one)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		owner, methods := classFile, []Member{}
		if lambda != nil {
			out = append(out, methodLines(*lambda, classFile, marks)...)
			methods = append(methods, *lambda)
		} else {
			out = append(out, classLines(nested, marks)...)
			owner, methods = nested, nested.Methods
		}
		for _, method := range methods {
			code, err := ReadCode(method, owner.Pool)
			if err != nil || code == nil {
				continue
			}
			if body, err := DecodeInstructions(owner, code.Code); err == nil {
				out = append(out, madeLines(owner, body, marks, depth+1)...)
			}
		}
	}
	return out
}

// made is what one instruction creates whose code the text writes where it is
// created: the method of a lambda of classFile, or an anonymous or local class
// declared in it, which javac names for the method with a number. A top-level
// class may bear such a name too (`Made$1`), and says so (typeScope.topLevel,
// #96). key tells them apart, and is empty for anything else.
func made(classFile *ClassFile, bootstraps []BootstrapMethod, one Instruction) (string, *Member, *ClassFile) {
	switch one.Mnemonic {
	case "invokedynamic":
		entry := PoolAt(classFile.Pool, uint16(one.Arg))
		if entry == nil || entry.Tag != TagInvokeDynamic || int(entry.Bootstrap) >= len(bootstraps) {
			return "", nil, nil
		}
		for _, index := range bootstraps[entry.Bootstrap].ArgumentIndexes {
			handle := PoolAt(classFile.Pool, index)
			if handle == nil || handle.Tag != TagMethodHandle {
				continue
			}
			target, ok := PoolMemberRef(classFile.Pool, handle.RefIndex)
			if !ok || target.Owner != classFile.ThisClass || !strings.HasPrefix(target.Name, "lambda$") {
				continue
			}
			for i, method := range classFile.Methods {
				if method.Name == target.Name && method.Descriptor == target.Descriptor {
					return target.Name + target.Descriptor, &classFile.Methods[i], nil
				}
			}
		}
	case "new":
		name := PoolClassName(classFile.Pool, uint16(one.Arg))
		tail, ok := strings.CutPrefix(name, classFile.ThisClass+"$")
		if !ok || tail == "" || tail[0] < '0' || tail[0] > '9' || classFile.Siblings == nil {
			return "", nil, nil
		}
		if nestingScope(classFile).topLevel(strings.ReplaceAll(name, "/", ".")) {
			return "", nil, nil
		}
		if nested, ok := SiblingClass(classFile.Siblings, name); ok {
			return name, nil, nested
		}
	}
	return "", nil, nil
}

// methodLines are the source lines of a method's code.
func methodLines(method Member, classFile *ClassFile, marks *lineMethods) []methodLine {
	code, err := ReadCode(method, classFile.Pool)
	if err != nil || code == nil {
		return nil
	}
	id := marks.id(MethodKey{classFile.ThisClass, method.Name, method.Descriptor})
	var out []methodLine
	for _, entry := range readLineNumbers(code) {
		out = append(out, methodLine{id, entry.Line})
	}
	return out
}

// noteWritten records lines of code that is not this method's own statements
// - a lambda's body, an anonymous class, a part left as bytecode - as written
// where the instruction run last creates it. Which code an instruction
// creates is a fact about the instruction, so a speculative run that is
// undone leaves nothing wrong here.
func (d *bodyDecompiler) noteWritten(lines []methodLine) {
	if d.writtenLines == nil {
		d.writtenLines = map[int][]methodLine{}
	}
	d.writtenLines[d.pc] = append(d.writtenLines[d.pc], lines...)
}

// bodyLines is where the lines of a decompiled body came from: the method
// (its number in lineMethods), the stmt.Pc and stmt.Upto of each line (zero
// for one no instruction wrote), the lines of the code written into the body
// (bodyDecompiler.writtenLines), and the instructions of the method.
type bodyLines struct {
	method       int
	pcs          []int
	uptos        []int
	written      map[int][]methodLine
	instructions []Instruction
}

// linePcs is the stmt.Pc and stmt.Upto of every line of body, which
// withHoisted built from hoisted declarations (no pc) and statements: it ends
// in all of the statements but the first, and the first - a chained
// constructor call that declarations may follow - stands at the end of the
// declarations or among them.
func linePcs(body []string, statements []stmt) ([]int, []int) {
	flat := flattenStatementPcs(statements)
	pcs, uptos := make([]int, len(body)), make([]int, len(body))
	if len(flat) == 0 {
		return pcs, uptos
	}
	at := len(body) - len(flat) + 1
	for i, statement := range flat[1:] {
		pcs[at+i], uptos[at+i] = statement.Pc, statement.Upto
	}
	for i := range at {
		if body[i] == flat[0].Text {
			pcs[i], uptos[i] = flat[0].Pc, flat[0].Upto
			break
		}
	}
	return pcs, uptos
}

func flattenStatementPcs(statements []stmt) []stmt {
	var out []stmt
	for _, statement := range statements {
		if statement.Nested != nil {
			out = append(out, flattenStatementPcs(*statement.Nested)...)
			continue
		}
		out = append(out, statement)
	}
	return out
}

// attributeLines says which source lines map to each line of a body, and which
// to the `}` that closes it. A line goes to the first statement written at an
// instruction on it, a condition's statement written at each of its tests.
// One no statement was written on - part of an expression
// a later statement holds, a lambda's body - goes to the first statement
// written at or after the code it starts at, and failing that to the `}`,
// which is where javac puts the `return` it adds to a void method. A line
// whose code only jumps or rethrows, where no `break` or `continue` is
// written, goes to the statement written last before it, and failing that to
// the `}`: what comes after it runs later, often in another branch.
func attributeLines(table []lineEntry, lines bodyLines) ([][]methodLine, []methodLine) {
	perLine := make([][]methodLine, len(lines.pcs))
	var closing []methodLine
	assigned := map[methodLine]bool{}
	own := func(line int) methodLine { return methodLine{lines.method, line} }
	for i, pc := range lines.pcs {
		if pc == 0 {
			continue
		}
		if line, ok := lineAt(table, pc-1); ok && !assigned[own(line)] {
			perLine[i] = append(perLine[i], own(line))
			assigned[own(line)] = true
		}
		for _, entry := range table {
			if entry.StartPc >= pc && entry.StartPc < lines.uptos[i] && !assigned[own(entry.Line)] &&
				!onlyJumps(table, entry, lines.instructions) {
				perLine[i] = append(perLine[i], own(entry.Line))
				assigned[own(entry.Line)] = true
			}
		}
	}
	type row struct {
		startPc int
		line    methodLine
		jumps   bool
	}
	var rest []row
	for _, entry := range table {
		rest = append(rest, row{entry.StartPc, own(entry.Line), onlyJumps(table, entry, lines.instructions)})
	}
	for pc, written := range lines.written {
		for _, line := range written {
			rest = append(rest, row{pc - 1, line, false})
		}
	}
	slices.SortStableFunc(rest, func(a, b row) int {
		if a.startPc != b.startPc {
			return a.startPc - b.startPc
		}
		return compareMethodLines(a.line, b.line)
	})
	for _, entry := range rest {
		if assigned[entry.line] {
			continue
		}
		assigned[entry.line] = true
		at := -1
		for i, pc := range lines.pcs {
			switch {
			case pc == 0:
			case entry.jumps && pc-1 < entry.startPc && (at < 0 || pc > lines.pcs[at]):
				at = i
			case !entry.jumps && pc-1 >= entry.startPc && (at < 0 || pc < lines.pcs[at]):
				at = i
			}
		}
		if at < 0 {
			closing = append(closing, entry.line)
			continue
		}
		perLine[at] = append(perLine[at], entry.line)
	}
	for _, one := range perLine {
		slices.SortFunc(one, compareMethodLines)
	}
	slices.SortFunc(closing, compareMethodLines)
	return perLine, closing
}

// onlyJumps reports whether the code of entry, up to the next row of table,
// only jumps or throws what a local holds: a `break`, a `continue`, the jump
// back of a loop, the rethrow that ends a `finally`.
func onlyJumps(table []lineEntry, entry lineEntry, instructions []Instruction) bool {
	end := -1
	for _, next := range table {
		if next.StartPc > entry.StartPc && (end < 0 || next.StartPc < end) {
			end = next.StartPc
		}
	}
	found := false
	for i, one := range instructions {
		if one.Pc < entry.StartPc || end >= 0 && one.Pc >= end {
			continue
		}
		switch {
		case isGotoMnemonic(one.Mnemonic), one.Mnemonic == "athrow":
			found = true
		case strings.HasPrefix(one.Mnemonic, "aload") && i+1 < len(instructions) && instructions[i+1].Mnemonic == "athrow":
		default:
			return false
		}
	}
	return found
}

// lineAt is the line of the instruction at pc: the row starting last at or
// before it.
func lineAt(table []lineEntry, pc int) (int, bool) {
	line, found := 0, false
	for _, entry := range table {
		if entry.StartPc > pc {
			break
		}
		line, found = entry.Line, true
	}
	return line, found
}

// lineMarker is what DecompileMarked puts in front of a line: a comment, so
// that a formatter keeps it in front of the statement it lays out. It names
// each method by its number, then its lines: `/*@0:5,6;3:12*/`.
func lineMarker(lines []methodLine) string {
	if len(lines) == 0 {
		return ""
	}
	var text strings.Builder
	text.WriteString("/*@")
	for i, line := range lines {
		switch {
		case i == 0:
		case line.Method == lines[i-1].Method:
			text.WriteString(",")
			text.WriteString(strconv.Itoa(line.Line))
			continue
		default:
			text.WriteString(";")
		}
		text.WriteString(strconv.Itoa(line.Method) + ":" + strconv.Itoa(line.Line))
	}
	text.WriteString("*/")
	return text.String()
}

var lineMarkerNumbers = regexp.MustCompile(`/\*@([0-9]+:[0-9,]+(?:;[0-9]+:[0-9,]+)*)\*/`)

// ExtractLineMarkers takes the markers DecompileMarked wrote out of text - laid
// out by a formatter or not - and says which line each now marks, for the
// methods keys names. A marker with code after it on its line marks that
// line; one with nothing after it - alone on a line, as a formatter leaves one
// in front of a `}`, or behind a `case` label the formatter moved it onto -
// marks the next line that holds code. What is left of a line is what the
// text holds without the markers.
func ExtractLineMarkers(text string, keys []MethodKey) (string, LineMap) {
	lines := LineMap{}
	var out []string
	var pending []string
	for _, line := range strings.Split(text, "\n") {
		literals := literalText.FindAllStringIndex(line, -1)
		type found struct {
			groups string
			at     int // where in what is left of the line it stood
		}
		var markers []found
		var kept strings.Builder
		last := 0
		for _, at := range lineMarkerNumbers.FindAllStringSubmatchIndex(line, -1) {
			if slices.ContainsFunc(literals, func(literal []int) bool { return literal[0] < at[0] && at[0] < literal[1] }) {
				continue
			}
			kept.WriteString(line[last:at[0]])
			last = at[1]
			// The space a formatter puts after a marker, where one stands before it.
			if left := kept.String(); (strings.TrimSpace(left) == "" || strings.HasSuffix(left, " ")) && strings.HasPrefix(line[last:], " ") {
				last++
			}
			markers = append(markers, found{line[at[2]:at[3]], kept.Len()})
		}
		kept.WriteString(line[last:])
		rest := kept.String()
		if len(markers) > 0 {
			rest = strings.TrimRight(rest, " \t")
		}
		if strings.TrimSpace(rest) == "" {
			if len(markers) == 0 {
				out = append(out, line)
			}
			for _, marker := range markers {
				pending = append(pending, marker.groups)
			}
			continue
		}
		for _, groups := range pending {
			mark(lines, keys, groups, len(out)+1)
		}
		pending = nil
		for _, marker := range markers {
			if strings.TrimSpace(rest[min(marker.at, len(rest)):]) == "" {
				pending = append(pending, marker.groups)
			} else {
				mark(lines, keys, marker.groups, len(out)+1)
			}
		}
		out = append(out, rest)
	}
	return strings.Join(out, "\n"), lines
}

// mark notes the lines of groups, `0:5,6;3:12`, at the line at. A marker
// after one that took them takes them over: what notes the code of a lambda
// or an anonymous class where it is created comes before the markers of its
// own statements, which say more.
func mark(lines LineMap, keys []MethodKey, groups string, at int) {
	for _, group := range strings.Split(groups, ";") {
		method, numbers, _ := strings.Cut(group, ":")
		id, err := strconv.Atoi(method)
		if err != nil || id >= len(keys) {
			continue
		}
		for _, number := range strings.Split(numbers, ",") {
			line, err := strconv.Atoi(number)
			if err != nil {
				continue
			}
			if lines[keys[id]] == nil {
				lines[keys[id]] = map[int]int{}
			}
			lines[keys[id]][line] = at
		}
	}
}

// DecompileMarked is DecompileWith with every statement led by a comment
// naming the source lines it was compiled from, for a caller that lays the
// text out before ExtractLineMarkers reads them back. It also returns the
// methods the comments name by number.
func DecompileMarked(b []byte, siblings Siblings) (string, []MethodKey, error) {
	classFile, err := ReadClassFile(b)
	if err != nil {
		return "", nil, err
	}
	classFile.Siblings = siblings
	if classFile.Flags&accModule != 0 {
		text, err := decompileModule(classFile)
		return text, nil, err
	}
	classFile.marks = &lineMethods{ids: map[MethodKey]int{}}
	text, err := DecompileClass(classFile)
	return text, classFile.marks.keys, err
}

// DecompileMapped is DecompileWith with the LineMap of the text it returns.
func DecompileMapped(b []byte, siblings Siblings) (string, LineMap, error) {
	marked, keys, err := DecompileMarked(b, siblings)
	if err != nil {
		return "", nil, err
	}
	text, lines := ExtractLineMarkers(marked, keys)
	return text, lines, nil
}
