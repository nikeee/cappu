package compiler

import (
	"encoding/binary"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// LineMap maps a line of the source a class was compiled from, as its
// LineNumberTable numbers it, to the 1-based line of the decompiled text that
// holds the statement it compiled to. A stack frame, a breakpoint and a step
// all speak the former; the text the debugger shows speaks the latter.
type LineMap map[int]int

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

// classLines are the source lines of every method of a class.
func classLines(classFile *ClassFile) []int {
	var out []int
	for _, method := range classFile.Methods {
		out = append(out, methodLines(method, classFile)...)
	}
	return out
}

// methodLines are the source lines of a method's code.
func methodLines(method Member, classFile *ClassFile) []int {
	code, err := ReadCode(method, classFile.Pool)
	if err != nil || code == nil {
		return nil
	}
	var out []int
	for _, entry := range readLineNumbers(code) {
		out = append(out, entry.Line)
	}
	return out
}

// noteWritten records lines of code that is not this method's - a lambda's
// body, an anonymous class - as written where the instruction run last
// creates it. Which code an instruction creates is a fact about the
// instruction, so a speculative run that is undone leaves nothing wrong here.
func (d *bodyDecompiler) noteWritten(lines []int) {
	if d.writtenLines == nil {
		d.writtenLines = map[int][]int{}
	}
	d.writtenLines[d.pc] = append(d.writtenLines[d.pc], lines...)
}

// bodyLines is where the lines of a decompiled body came from: the stmt.Pc
// and stmt.Upto of each (zero for one no instruction wrote), the lines of the
// code written into the body (bodyDecompiler.writtenLines), and the
// instructions of the method.
type bodyLines struct {
	pcs          []int
	uptos        []int
	written      map[int][]int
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
func attributeLines(table []lineEntry, lines bodyLines) ([][]int, []int) {
	perLine := make([][]int, len(lines.pcs))
	var closing []int
	assigned := map[int]bool{}
	for i, pc := range lines.pcs {
		if pc == 0 {
			continue
		}
		if line, ok := lineAt(table, pc-1); ok && !assigned[line] {
			perLine[i] = append(perLine[i], line)
			assigned[line] = true
		}
		for _, entry := range table {
			if entry.StartPc >= pc && entry.StartPc < lines.uptos[i] && !assigned[entry.Line] &&
				!onlyJumps(table, entry, lines.instructions) {
				perLine[i] = append(perLine[i], entry.Line)
				assigned[entry.Line] = true
			}
		}
	}
	rest := append([]lineEntry(nil), table...)
	for pc, written := range lines.written {
		for _, line := range written {
			rest = append(rest, lineEntry{StartPc: pc - 1, Line: line})
		}
	}
	slices.SortStableFunc(rest, func(a, b lineEntry) int {
		if a.StartPc != b.StartPc {
			return a.StartPc - b.StartPc
		}
		return a.Line - b.Line
	})
	for _, entry := range rest {
		if assigned[entry.Line] {
			continue
		}
		assigned[entry.Line] = true
		at := -1
		jumps := onlyJumps(table, entry, lines.instructions)
		for i, pc := range lines.pcs {
			switch {
			case pc == 0:
			case jumps && pc-1 < entry.StartPc && (at < 0 || pc > lines.pcs[at]):
				at = i
			case !jumps && pc-1 >= entry.StartPc && (at < 0 || pc < lines.pcs[at]):
				at = i
			}
		}
		if at < 0 {
			closing = append(closing, entry.Line)
			continue
		}
		perLine[at] = append(perLine[at], entry.Line)
	}
	for _, one := range perLine {
		slices.Sort(one)
	}
	slices.Sort(closing)
	return perLine, closing
}

// onlyJumps reports whether the code of entry, up to the next row of table,
// only jumps or throws what a local holds: a `break`, a `continue`, the jump
// back of a loop, the rethrow that ends a `finally`. A row that lambda or
// anonymous class lines were added as is none.
func onlyJumps(table []lineEntry, entry lineEntry, instructions []Instruction) bool {
	if !slices.Contains(table, entry) {
		return false
	}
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
// that a formatter keeps it in front of the statement it lays out.
func lineMarker(lines []int) string {
	if len(lines) == 0 {
		return ""
	}
	texts := make([]string, len(lines))
	for i, line := range lines {
		texts[i] = strconv.Itoa(line)
	}
	return "/*@" + strings.Join(texts, ",") + "*/"
}

// weakLineMarker is lineMarker for lines that map here only where no other
// marker names them.
func weakLineMarker(lines []int) string {
	return strings.Replace(lineMarker(lines), "/*@", "/*@~", 1)
}

var lineMarkerNumbers = regexp.MustCompile(`/\*@(~?)([0-9,]+)\*/`)

// ExtractLineMarkers takes the markers DecompileMarked wrote out of text - laid
// out by a formatter or not - and says which line each now marks. A marker
// with code after it on its line marks that line; one with nothing after it -
// alone on a line, as a formatter leaves one in front of a `}`, or behind a
// `case` label the formatter moved it onto - marks the next line that holds
// code. What is left of a line is what the text holds without the markers.
func ExtractLineMarkers(text string) (string, LineMap) {
	lines, weak := LineMap{}, LineMap{}
	var out []string
	var pending, pendingWeak []string
	for _, line := range strings.Split(text, "\n") {
		literals := literalText.FindAllStringIndex(line, -1)
		type found struct {
			numbers []string
			weak    bool
			at      int // where in what is left of the line it stood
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
			markers = append(markers, found{strings.Split(line[at[4]:at[5]], ","), at[3] > at[2], kept.Len()})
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
				if marker.weak {
					pendingWeak = append(pendingWeak, marker.numbers...)
				} else {
					pending = append(pending, marker.numbers...)
				}
			}
			continue
		}
		mark(lines, pending, len(out)+1)
		mark(weak, pendingWeak, len(out)+1)
		pending, pendingWeak = nil, nil
		for _, marker := range markers {
			switch {
			case strings.TrimSpace(rest[min(marker.at, len(rest)):]) == "" && marker.weak:
				pendingWeak = append(pendingWeak, marker.numbers...)
			case strings.TrimSpace(rest[min(marker.at, len(rest)):]) == "":
				pending = append(pending, marker.numbers...)
			case marker.weak:
				mark(weak, marker.numbers, len(out)+1)
			default:
				mark(lines, marker.numbers, len(out)+1)
			}
		}
		out = append(out, rest)
	}
	for line, at := range weak {
		if _, taken := lines[line]; !taken {
			lines[line] = at
		}
	}
	return strings.Join(out, "\n"), lines
}

func mark(lines LineMap, numbers []string, at int) {
	for _, number := range numbers {
		line, err := strconv.Atoi(number)
		if _, taken := lines[line]; err == nil && !taken {
			lines[line] = at
		}
	}
}

// DecompileMarked is DecompileWith with every statement led by a comment
// naming the source lines it was compiled from, for a caller that lays the
// text out before ExtractLineMarkers reads them back.
func DecompileMarked(b []byte, siblings Siblings) (string, error) {
	classFile, err := ReadClassFile(b)
	if err != nil {
		return "", err
	}
	classFile.Siblings = siblings
	if classFile.Flags&accModule != 0 {
		return decompileModule(classFile)
	}
	classFile.markLines = true
	return DecompileClass(classFile)
}

// DecompileMapped is DecompileWith with the LineMap of the text it returns.
func DecompileMapped(b []byte, siblings Siblings) (string, LineMap, error) {
	marked, err := DecompileMarked(b, siblings)
	if err != nil {
		return "", nil, err
	}
	text, lines := ExtractLineMarkers(marked)
	return text, lines, nil
}
