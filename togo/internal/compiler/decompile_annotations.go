package compiler

// `cappu decompile`: annotations (nikeee/cappu#71). A class file keeps the
// annotations of a declaration in attributes beside it (JVMS 4.7.16 to
// 4.7.22); this file reads them and writes them back as source.
//
// The rule of the decompiler holds here too: refuse, not guess. An annotation
// that cannot be written - one whose bytes do not parse, one of a class source
// cannot name, a type annotation on a type this phase does not write (a type
// argument, a type parameter) - is left out and a `/* cappu: ... */` note says
// so in its place, so what is written always compiles and nothing is lost
// without a word.

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// writtenAnnotation is one annotation as source writes it. Note is set instead
// when it cannot be written, and says why.
type writtenAnnotation struct {
	// Descriptor is the annotation's type as the class file names it.
	Descriptor string
	Text       string
	Note       string
}

// note is the comment that stands where something was left out. Whatever it
// quotes may hold the comment terminator.
func note(text string) string {
	return "/* cappu: " + strings.ReplaceAll(text, "*/", "* /") + " */"
}

func (a writtenAnnotation) source() string {
	if a.Note != "" {
		return note(a.Note)
	}
	return a.Text
}

// annotationReader reads the `annotation` and `element_value` structures
// (JVMS 4.7.16) and renders them. An error means the bytes ended early, and
// nothing after that point can be read; problem is set when what was read
// cannot be written as source, which costs only the annotation it is in.
type annotationReader struct {
	c       *cursor
	pool    []*Constant
	self    string
	problem string
	// depth counts the values being read inside one another. javac nests a
	// handful; bytes that nest without end would otherwise run out of stack.
	depth int
}

// annotationDepth bounds how deep element values may nest.
const annotationDepth = 64

// sourceName reports a name source can write: an identifier that is no
// reserved word. A class file takes any string for a name.
func sourceName(name string) bool {
	_, reserved := textToKeyword[name]
	return isJavaIdentifier(name) && !reserved && name != "_"
}

func newAnnotationReader(b []byte, classFile *ClassFile) *annotationReader {
	return &annotationReader{c: &cursor{b: b}, pool: classFile.Pool, self: selfOf(classFile)}
}

func (r *annotationReader) refuse(format string, a ...any) {
	if r.problem == "" {
		r.problem = fmt.Sprintf(format, a...)
	}
}

// className renders the class a field descriptor names. A local or anonymous
// class has no name source could write.
func (r *annotationReader) className(descriptor string) string {
	if len(descriptor) < 3 || descriptor[0] != 'L' || descriptor[len(descriptor)-1] != ';' {
		r.refuse("%q names no class", descriptor)
		return "?"
	}
	internal := descriptor[1 : len(descriptor)-1]
	if !writableTypeName(internal) {
		r.refuse("%q is a class source cannot name", internal)
	}
	for _, part := range strings.FieldsFunc(internal, func(c rune) bool { return c == '/' || c == '$' }) {
		if !sourceName(part) {
			r.refuse("%q is a class source cannot name", internal)
		}
	}
	return typeName(internal, r.self)
}

// classLiteral renders the `X.class` a return descriptor stands for: a class,
// a primitive, an array of either, or `void`.
func (r *annotationReader) classLiteral(descriptor string) string {
	element := strings.TrimLeft(descriptor, "[")
	switch {
	case len(element) == 1 && descriptorPrimitives[element[0]] != "" && (element != "V" || element == descriptor):
	case len(element) >= 3 && element[0] == 'L' && element[len(element)-1] == ';':
		r.className(element)
	default:
		r.refuse("a class literal of %q", descriptor)
		return "void.class"
	}
	text, _ := DescriptorType(descriptor, 0)
	return sourceTypeText(text, r.self) + ".class"
}

// constant renders a `const_value_index`. The tag says what the element's type
// is, which the pool entry alone does not: javac keeps a boolean, a char, a
// byte and a short as an int.
func (r *annotationReader) constant(tag byte, index uint16) string {
	wrong := func() string {
		r.refuse("a constant that is not the '%c' its tag says", tag)
		return "0"
	}
	entry := PoolAt(r.pool, index)
	if entry == nil {
		return wrong()
	}
	switch tag {
	case 'B', 'C', 'I', 'S', 'Z':
		if entry.Tag != TagInt {
			return wrong()
		}
		value := int(entry.Int)
		switch {
		case tag == 'Z' && value == 0:
			return "false"
		case tag == 'Z' && value == 1:
			return "true"
		case tag == 'C' && value >= 0 && value <= 0xffff:
			return coerce(intLiteral(value), "char")
		case tag == 'I', tag == 'B' && value >= -128 && value <= 127, tag == 'S' && value >= -32768 && value <= 32767:
			return strconv.Itoa(value)
		}
		return wrong()
	case 's':
		if entry.Tag != TagUtf8 {
			return wrong()
		}
		return `"` + javaStringText(entry.Text) + `"`
	}
	if want := map[byte]ConstantTag{'J': TagLong, 'F': TagFloat, 'D': TagDouble}[tag]; entry.Tag != want {
		return wrong()
	}
	value, err := constantExpr(r.pool, index, r.self)
	if err != nil {
		return wrong()
	}
	return value.Text
}

// elementValue reads one `element_value`, of any of its kinds.
func (r *annotationReader) elementValue() (string, error) {
	if r.depth >= annotationDepth {
		return "", errors.New("element values nested too deep")
	}
	r.depth++
	defer func() { r.depth-- }()
	tag, err := r.c.u1()
	if err != nil {
		return "", err
	}
	switch tag {
	case 'B', 'C', 'D', 'F', 'I', 'J', 'S', 'Z', 's':
		index, err := r.c.u2()
		if err != nil {
			return "", err
		}
		return r.constant(tag, index), nil
	case 'e':
		typeIndex, err := r.c.u2()
		if err != nil {
			return "", err
		}
		nameIndex, err := r.c.u2()
		if err != nil {
			return "", err
		}
		name := PoolUtf8(r.pool, nameIndex)
		if !sourceName(name) {
			r.refuse("an enum constant named %q", name)
		}
		return r.className(PoolUtf8(r.pool, typeIndex)) + "." + name, nil
	case 'c':
		index, err := r.c.u2()
		if err != nil {
			return "", err
		}
		return r.classLiteral(PoolUtf8(r.pool, index)), nil
	case '@':
		_, text, err := r.annotation()
		return text, err
	case '[':
		count, err := r.c.u2()
		if err != nil {
			return "", err
		}
		values := make([]string, 0, count)
		for i := 0; i < int(count); i++ {
			value, err := r.elementValue()
			if err != nil {
				return "", err
			}
			values = append(values, value)
		}
		return "{" + strings.Join(values, ", ") + "}", nil
	}
	// Where a value of an unknown kind ends is not something its bytes say.
	return "", fmt.Errorf("an element value of kind %q", tag)
}

// annotation reads one `annotation` and reports its type's descriptor and its
// source text.
func (r *annotationReader) annotation() (descriptor, text string, err error) {
	typeIndex, err := r.c.u2()
	if err != nil {
		return "", "", err
	}
	pairs, err := r.c.u2()
	if err != nil {
		return "", "", err
	}
	descriptor = PoolUtf8(r.pool, typeIndex)
	text = "@" + r.className(descriptor)
	elements := make([]string, 0, pairs)
	name, value := "", ""
	for i := 0; i < int(pairs); i++ {
		nameIndex, err := r.c.u2()
		if err != nil {
			return "", "", err
		}
		name = PoolUtf8(r.pool, nameIndex)
		if !sourceName(name) {
			r.refuse("an element named %q", name)
		}
		if value, err = r.elementValue(); err != nil {
			return "", "", err
		}
		elements = append(elements, name+" = "+value)
	}
	switch {
	case pairs == 1 && name == "value":
		text += "(" + value + ")"
	case pairs > 0:
		text += "(" + strings.Join(elements, ", ") + ")"
	}
	return descriptor, text, nil
}

// written reads one annotation that stands on its own, as an entry of an
// attribute's table does.
func (r *annotationReader) written() (writtenAnnotation, error) {
	r.problem = ""
	descriptor, text, err := r.annotation()
	if err != nil {
		return writtenAnnotation{}, err
	}
	one := writtenAnnotation{Descriptor: descriptor, Text: text}
	if r.problem != "" {
		one.Note = "an annotation not written back: " + r.problem
	}
	return one, nil
}

// list reads count annotations. When the bytes end early, what was read up to
// there is still reported.
func (r *annotationReader) list(count int) ([]writtenAnnotation, error) {
	var out []writtenAnnotation
	for i := 0; i < count; i++ {
		one, err := r.written()
		if err != nil {
			return out, err
		}
		out = append(out, one)
	}
	return out, nil
}

// annotationsIn reads a RuntimeVisibleAnnotations or RuntimeInvisibleAnnotations
// attribute (JVMS 4.7.16, 4.7.17).
func annotationsIn(attributes []Attribute, name string, classFile *ClassFile) []writtenAnnotation {
	attribute, ok := FindAttribute(attributes, name)
	if !ok {
		return nil
	}
	r := newAnnotationReader(attribute.Bytes, classFile)
	count, err := r.c.u2()
	var out []writtenAnnotation
	if err == nil {
		out, err = r.list(int(count))
	}
	if err != nil {
		out = append(out, writtenAnnotation{Note: "annotations not written back: " + name + " does not parse (" + err.Error() + ")"})
	}
	return out
}

// The targets of a type annotation this phase reads (JVMS 4.7.20.1): the ones
// a declaration carries. Those inside a method body sit in its Code attribute.
const (
	targetClassTypeParameter  = 0x00
	targetMethodTypeParameter = 0x01
	targetSupertype           = 0x10
	targetClassBound          = 0x11
	targetMethodBound         = 0x12
	targetField               = 0x13
	targetReturn              = 0x14
	targetReceiver            = 0x15
	targetParameter           = 0x16
	targetThrows              = 0x17

	// The kinds of step in a type path (JVMS 4.7.20.2) that lead into an array
	// and into a nested type; the other two lead into type arguments.
	pathArray = 0
	pathInner = 1

	// superclassIndex is the supertype index that means the superclass.
	superclassIndex = 65535
)

// typeAnnotation is one annotation on a type a declaration uses.
type typeAnnotation struct {
	writtenAnnotation
	Target byte
	// Index says which parameter, supertype or thrown type, for the targets
	// that have several; -1 when that cannot be told.
	Index int
	// Path is the kind of each step from the whole type to the annotated part.
	Path []byte
	used bool
}

// where names the place a type annotation was on, for the note that says it
// was left out.
func (a typeAnnotation) where() string {
	for _, kind := range a.Path {
		if kind != pathArray && kind != pathInner {
			return "a type argument"
		}
	}
	switch a.Target {
	case targetClassTypeParameter, targetMethodTypeParameter:
		return "a type parameter"
	case targetClassBound, targetMethodBound:
		return "the bound of a type parameter"
	case targetSupertype:
		return "a supertype"
	case targetField:
		return "the type of the field"
	case targetReturn:
		return "the return type"
	case targetReceiver:
		return "the receiver"
	case targetParameter:
		return "the type of a parameter"
	case targetThrows:
		return "a thrown type"
	}
	return "a type"
}

func (r *annotationReader) typeAnnotation() (typeAnnotation, error) {
	target, err := r.c.u1()
	if err != nil {
		return typeAnnotation{}, err
	}
	one := typeAnnotation{Target: target}
	switch target {
	case targetClassTypeParameter, targetMethodTypeParameter, targetParameter:
		index, err := r.c.u1()
		if err != nil {
			return typeAnnotation{}, err
		}
		one.Index = int(index)
	case targetSupertype, targetThrows:
		index, err := r.c.u2()
		if err != nil {
			return typeAnnotation{}, err
		}
		one.Index = int(index)
	case targetClassBound, targetMethodBound:
		if _, err := r.c.u2(); err != nil {
			return typeAnnotation{}, err
		}
	case targetField, targetReturn, targetReceiver:
	default:
		// How long the target of another kind is, is not for this to say.
		return typeAnnotation{}, fmt.Errorf("a target of kind 0x%02x", target)
	}
	steps, err := r.c.u1()
	if err != nil {
		return typeAnnotation{}, err
	}
	for i := 0; i < int(steps); i++ {
		step, err := r.c.u2()
		if err != nil {
			return typeAnnotation{}, err
		}
		one.Path = append(one.Path, byte(step>>8))
	}
	one.writtenAnnotation, err = r.written()
	return one, err
}

// typeAnnotationsIn reads a RuntimeVisibleTypeAnnotations or
// RuntimeInvisibleTypeAnnotations attribute (JVMS 4.7.20, 4.7.21).
func typeAnnotationsIn(attributes []Attribute, name string, classFile *ClassFile) []typeAnnotation {
	attribute, ok := FindAttribute(attributes, name)
	if !ok {
		return nil
	}
	r := newAnnotationReader(attribute.Bytes, classFile)
	count, err := r.c.u2()
	var out []typeAnnotation
	for i := 0; err == nil && i < int(count); i++ {
		var one typeAnnotation
		if one, err = r.typeAnnotation(); err == nil {
			out = append(out, one)
		}
	}
	if err != nil {
		out = append(out, typeAnnotation{Index: -1, writtenAnnotation: writtenAnnotation{
			Note: "annotations not written back: " + name + " does not parse (" + err.Error() + ")",
		}})
	}
	return out
}

// annotationSet is everything a declaration's attributes say about its
// annotations. The declaration is written by asking it for each part - the
// type annotations of each type through typed, a parameter's through
// parameter - and for front last, which holds a note for whatever was not
// asked for.
type annotationSet struct {
	classFile *ClassFile
	// decl are the annotations on the declaration itself.
	decl  []writtenAnnotation
	types []typeAnnotation
	// params are the annotations of each parameter of a method, by its place
	// in the descriptor, and written which of them were asked for.
	params  [][]writtenAnnotation
	written []bool
	// varargs is the place of the parameter a varargs method writes with
	// `...`, -1 when there is none.
	varargs int
	notes   []string
	flags   map[string]uint16
}

// annotationsOf reads the annotations in the attributes of a class, a field,
// a method or a record component.
func annotationsOf(attributes []Attribute, classFile *ClassFile) *annotationSet {
	s := &annotationSet{classFile: classFile, varargs: -1}
	for _, name := range []string{"RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations"} {
		s.decl = append(s.decl, annotationsIn(attributes, name, classFile)...)
	}
	refuseRepeats(s.decl)
	// A class file older than the annotation, or `@deprecated` in a doc comment,
	// leaves only the attribute (JVMS 4.7.15). Beside the annotation it says the
	// same thing again.
	const deprecated = "Ljava/lang/Deprecated;"
	if _, ok := FindAttribute(attributes, "Deprecated"); ok &&
		!slices.ContainsFunc(s.decl, func(one writtenAnnotation) bool { return one.Descriptor == deprecated }) {
		s.decl = append(s.decl, writtenAnnotation{Descriptor: deprecated, Text: "@java.lang.Deprecated"})
	}
	for _, name := range []string{"RuntimeVisibleTypeAnnotations", "RuntimeInvisibleTypeAnnotations"} {
		s.types = append(s.types, typeAnnotationsIn(attributes, name, classFile)...)
	}
	return s
}

// refuseRepeats leaves out an annotation of a type the list already holds.
// Java takes the same annotation twice only where its type says it may repeat,
// and javac then writes one annotation of the container type instead - so two
// of one type are not something source said.
func refuseRepeats(list []writtenAnnotation) {
	seen := map[string]bool{}
	for i := range list {
		one := &list[i]
		if one.Note != "" {
			continue
		}
		if seen[one.Descriptor] {
			one.Note = "an annotation not written back: " + one.Text + " stands there twice"
		}
		seen[one.Descriptor] = true
	}
}

// take reports whether list holds text at a place not taken yet, and takes it.
func take(list []writtenAnnotation, taken []bool, text string) bool {
	for i, one := range list {
		if !taken[i] && one.Note == "" && one.Text == text {
			taken[i] = true
			return true
		}
	}
	return false
}

// typed writes the type annotations of one type of the declaration into its
// text: target and index say which type (JVMS 4.7.20.1), descriptor what it
// is. declared are the annotations in front of the declaration this is the
// type of. javac reads one of those that may also stand on a type as an
// annotation of the type too, so the class file holds it twice and source
// wrote it once.
//
// What has no place in the text - a step into a type argument, a type the
// text does not spell the way the descriptor does - stays unwritten, and
// front says so.
func (s *annotationSet) typed(text, descriptor string, target byte, index int, declared []writtenAnnotation) string {
	dimensions := len(descriptor) - len(strings.TrimLeft(descriptor, "["))
	base := text
	for i := 0; i < dimensions; i++ {
		if !strings.HasSuffix(base, "[]") {
			return text
		}
		base = base[:len(base)-2]
	}
	taken := make([]bool, len(declared))
	levels := make([][]string, dimensions)
	pieces := map[int][]string{}
	for i := range s.types {
		one := &s.types[i]
		if one.used || one.Note != "" || one.Target != target || one.Index != index {
			continue
		}
		depth := 0
		for depth < len(one.Path) && one.Path[depth] == pathArray {
			depth++
		}
		inner := 0
		for depth+inner < len(one.Path) && one.Path[depth+inner] == pathInner {
			inner++
		}
		switch {
		case depth > dimensions || depth+inner != len(one.Path) || (depth < dimensions && inner > 0):
			continue
		case depth < dimensions && target == targetParameter && index == s.varargs:
			// `String @A ... rest` is Java, but not Java cappu's own parser reads
			// yet, and what this writes has to go through the formatter.
			continue
		case depth < dimensions:
			// `String @A [] @B []`: @A is on the whole type, @B one array in.
			levels[depth] = append(levels[depth], one.Text)
		case inner == 0 && take(declared, taken, one.Text):
		default:
			piece, ok := s.piece(base, descriptor[dimensions:], inner)
			if !ok {
				continue
			}
			pieces[piece] = append(pieces[piece], one.Text)
		}
		one.used = true
	}
	if len(pieces) > 0 {
		// An annotation stands in front of the simple name it is on, behind
		// whatever qualifies that name: `java.lang.@A String`.
		names := strings.Split(base, ".")
		for at, annotations := range pieces {
			names[at] = strings.Join(annotations, " ") + " " + names[at]
		}
		base = strings.Join(names, ".")
	}
	for _, level := range levels {
		if len(level) > 0 {
			base += " " + strings.Join(level, " ") + " "
		}
		base += "[]"
	}
	return base
}

// piece reports which dot-separated part of a written type an annotation
// stands in front of. element is the type's descriptor without its array
// dimensions and inner the number of steps the path takes into nested types.
// Those steps start at the outermost part that may be annotated at all: a
// class nested `static` holds no instance of the one around it, so the path
// starts there, and only an inner class is a step further (JVMS 4.7.20.2).
// Which nesting is which is what the InnerClasses attribute says; without its
// word there is nothing to count from.
func (s *annotationSet) piece(base, element string, inner int) (int, bool) {
	if strings.ContainsAny(base, "<@ ") {
		return 0, false
	}
	written := strings.Count(base, ".") + 1
	if len(element) == 1 {
		return 0, inner == 0 && written == 1
	}
	if len(element) < 3 || element[0] != 'L' || element[len(element)-1] != ';' {
		return 0, false
	}
	internal := element[1 : len(element)-1]
	packages := strings.Count(internal, "/")
	chain := strings.Split(internal[strings.LastIndex(internal, "/")+1:], "$")
	if s.flags == nil {
		s.flags = InnerClassFlags(s.classFile)
	}
	first := 0
	name := internal[:strings.LastIndex(internal, "/")+1] + chain[0]
	for i := 1; i < len(chain); i++ {
		name += "$" + chain[i]
		flags, ok := s.flags[name]
		if !ok {
			return 0, false
		}
		if flags&accStatic != 0 {
			first = i
		}
	}
	at := first + inner
	switch {
	case at >= len(chain):
		return 0, false
	case written == packages+len(chain):
		return packages + at, true
	case written == packages+1:
		// The class this file declares under its binary name: one part.
		return packages, at == len(chain)-1
	}
	return 0, false
}

// parameter is what stands in front of the type of the parameter at that
// place in the descriptor.
func (s *annotationSet) parameter(index int) string {
	if index >= len(s.params) || len(s.params[index]) == 0 {
		return ""
	}
	s.written[index] = true
	var texts []string
	for _, one := range s.params[index] {
		texts = append(texts, one.source())
	}
	return strings.Join(texts, " ") + " "
}

// front is what stands in front of the declaration: its annotations, and a
// note for each one that found no place. It is asked for last.
func (s *annotationSet) front() []string {
	var out []string
	for _, one := range s.decl {
		out = append(out, one.source())
	}
	for _, one := range s.types {
		switch {
		case one.used:
		case one.Note != "":
			out = append(out, note(one.Note))
		default:
			out = append(out, note("a type annotation not written back: "+one.Text+" on "+one.where()))
		}
	}
	for index, list := range s.params {
		if len(list) > 0 && !s.written[index] {
			out = append(out, note("parameter annotations not written back: they are on a parameter source does not declare"))
		}
	}
	for _, one := range s.notes {
		out = append(out, note(one))
	}
	return out
}

// leftOut is a note for every annotation of a declaration source has no
// place for at all: an anonymous class's, whose declaration is the `new`.
func (s *annotationSet) leftOut() []string {
	var out []string
	for _, one := range s.decl {
		out = append(out, note("an annotation not written back: "+one.Text+" on an anonymous class"))
	}
	for _, one := range s.types {
		out = append(out, note("a type annotation not written back: "+one.Text+" on an anonymous class"))
	}
	return out
}

// inline is front on one line, for a declaration written inside another one's.
func (s *annotationSet) inline() string {
	front := s.front()
	if len(front) == 0 {
		return ""
	}
	return strings.Join(front, " ") + " "
}

// sourceParameters reports which parameters of a method's descriptor source
// declared, in order. javac adds parameters of its own to some constructors -
// an enum constant's name and ordinal, the instance an inner class is created
// against, the variables a local class captures - and leaves them out when it
// numbers the parameters for annotations. It reports false where the class
// file does not say which those are.
func sourceParameters(method Member, classFile *ClassFile) ([]int, bool) {
	parameters := descriptorParameters(method.Descriptor)
	from := func(first int) ([]int, bool) {
		var out []int
		for i := first; i < len(parameters); i++ {
			out = append(out, i)
		}
		return out, first <= len(parameters)
	}
	flags, nested := InnerClassFlags(classFile)[classFile.ThisClass]
	switch {
	case method.Name != "<init>":
		return from(0)
	case isEnumDeclaration(classFile):
		return from(2)
	case classFile.SuperClass == "java/lang/Record":
		return from(0)
	case !nested:
		// A class named like a nested one that does not say what it is - its
		// InnerClasses entry was stripped - may be handed anything.
		if strings.Contains(simpleClassName(classFile.ThisClass), "$") {
			return nil, false
		}
		return from(0)
	case !writableTypeName(classFile.ThisClass):
		// A local or anonymous class: what it captured comes after what source
		// declared, and only the MethodParameters attribute (JVMS 4.7.24) says
		// where one ends and the other begins.
		attribute, ok := FindAttribute(method.Attributes, "MethodParameters")
		if !ok || len(attribute.Bytes) != 1+4*len(parameters) || int(attribute.Bytes[0]) != len(parameters) {
			return nil, false
		}
		const accMandated = 0x8000
		var out []int
		for i := range parameters {
			access := uint16(attribute.Bytes[3+4*i])<<8 | uint16(attribute.Bytes[4+4*i])
			if access&(accSynthetic|accMandated) == 0 {
				out = append(out, i)
			}
		}
		return out, true
	case flags&accStatic != 0:
		return from(0)
	}
	// An inner member class: the instance it is created against comes first.
	if len(parameters) == 0 || parameters[0] != "L"+enclosingOf(classFile.ThisClass)+";" {
		return nil, false
	}
	return from(1)
}

// methodAnnotations reads the annotations of a method or constructor,
// its parameters' included.
func methodAnnotations(method Member, classFile *ClassFile) *annotationSet {
	s := annotationsOf(method.Attributes, classFile)
	count := len(descriptorParameters(method.Descriptor))
	source, certain := sourceParameters(method, classFile)
	s.params, s.written = make([][]writtenAnnotation, count), make([]bool, count)
	if method.Flags&accVarargs != 0 {
		s.varargs = count - 1
	}
	// A type annotation counts the parameters source declared (JVMS 4.7.20.1).
	for i := range s.types {
		if one := &s.types[i]; one.Target == targetParameter {
			if certain && one.Index < len(source) {
				one.Index = source[one.Index]
			} else {
				one.Index = -1
			}
		}
	}
	for _, name := range []string{"RuntimeVisibleParameterAnnotations", "RuntimeInvisibleParameterAnnotations"} {
		attribute, ok := FindAttribute(method.Attributes, name)
		if !ok {
			continue
		}
		// JVMS 4.7.18: one table per parameter, each a list of annotations.
		r := newAnnotationReader(attribute.Bytes, classFile)
		tables, err := r.c.u1()
		var lists [][]writtenAnnotation
		filled := false
		for i := 0; err == nil && i < int(tables); i++ {
			var size uint16
			if size, err = r.c.u2(); err != nil {
				break
			}
			var list []writtenAnnotation
			list, err = r.list(int(size))
			lists = append(lists, list)
			filled = filled || len(list) > 0
		}
		// As many tables as the descriptor has parameters is what the format
		// asks for; as many as source declared is what javac writes. Any other
		// count says nothing about which parameter a table belongs to.
		var places []int
		switch {
		case err != nil:
			s.notes = append(s.notes, "parameter annotations not written back: "+name+" does not parse ("+err.Error()+")")
			continue
		case len(lists) == count:
			for i := range lists {
				places = append(places, i)
			}
		case certain && len(lists) == len(source):
			places = source
		case filled:
			s.notes = append(s.notes, fmt.Sprintf(
				"parameter annotations not written back: %s has %d entries for %d parameters", name, len(lists), count))
			// What source declared is then not what was assumed, and the type
			// annotations count the same parameters.
			for i := range s.types {
				if one := &s.types[i]; one.Target == targetParameter && count != len(source) {
					one.Index = -1
				}
			}
			continue
		default:
			continue
		}
		for i, list := range lists {
			s.params[places[i]] = append(s.params[places[i]], list...)
		}
	}
	for _, list := range s.params {
		refuseRepeats(list)
	}
	if method.Name == "<init>" {
		// `@A Foo() {}`: the type a constructor makes is written nowhere in its
		// declaration, so an annotation on it stands where the constructor's
		// own do - and one that is both is in the class file twice. For an
		// inner class the path steps into the nested type, which is still the
		// class itself: nothing else can be annotated there.
		taken := make([]bool, len(s.decl))
		for i := range s.types {
			one := &s.types[i]
			if one.Target != targetReturn || one.Note != "" ||
				slices.ContainsFunc(one.Path, func(kind byte) bool { return kind != pathInner }) {
				continue
			}
			one.used = true
			if !take(s.decl[:len(taken)], taken, one.Text) {
				s.decl = append(s.decl, one.writtenAnnotation)
			}
		}
	}
	return s
}

// recordComponentAnnotations reads the annotations the header of a record
// writes on one component. javac hands an annotation written there on to
// whatever it applies to - the component itself, its field, the accessor and
// the parameter of the canonical constructor it generates - and writes none
// of those where it does not apply. A record's field has no other declaration
// than the component, so whatever the field carries was written in the header
// too.
func recordComponentAnnotations(classFile *ClassFile, component decompiledRecordComponent) *annotationSet {
	s := annotationsOf(component.Attributes, classFile)
	for _, field := range classFile.Fields {
		if field.Name != component.Name || field.Descriptor != component.Descriptor {
			continue
		}
		of := annotationsOf(field.Attributes, classFile)
		// The field's come first, in the order it has them: that is the order
		// source wrote, as far as the class file still says.
		own := s.decl
		s.decl = of.decl
		for _, one := range own {
			if !slices.Contains(s.decl, one) {
				s.decl = append(s.decl, one)
			}
		}
		for _, one := range of.types {
			if !slices.ContainsFunc(s.types, one.same) {
				s.types = append(s.types, one)
			}
		}
	}
	return s
}

// same reports the same annotation on the same part of a type, whatever
// declaration the type belongs to.
func (a typeAnnotation) same(other typeAnnotation) bool {
	return a.writtenAnnotation == other.writtenAnnotation && slices.Equal(a.Path, other.Path)
}

// handedOn reports whether a member javac may have generated for a record
// component - its accessor, or its parameter of the canonical constructor -
// carries exactly the annotations of the header. Only then does leaving the
// member out and letting javac generate it give the same annotations again:
// one the header does not have would be lost, and one the member lacks would
// be gained wherever the annotation happens to apply. Such a member is
// written out instead, with what it carries.
func (s *annotationSet) handedOn(decl []writtenAnnotation, types []typeAnnotation) bool {
	if len(decl) != len(s.decl) || len(types) != len(s.types) {
		return false
	}
	for _, one := range decl {
		if !slices.Contains(s.decl, one) {
			return false
		}
	}
	for _, one := range types {
		if !slices.ContainsFunc(s.types, one.same) {
			return false
		}
	}
	return true
}

// recordAccessorIsTheHeaders reports whether a component's accessor carries
// what the header hands on to it and nothing else.
func recordAccessorIsTheHeaders(method Member, classFile *ClassFile, component decompiledRecordComponent) bool {
	of := methodAnnotations(method, classFile)
	for _, one := range of.types {
		if one.Target != targetReturn {
			return false
		}
	}
	return recordComponentAnnotations(classFile, component).handedOn(of.decl, of.types)
}

// recordConstructorIsTheHeaders is recordAccessorIsTheHeaders for the
// canonical constructor and each of its parameters.
func recordConstructorIsTheHeaders(method Member, classFile *ClassFile, components []decompiledRecordComponent) bool {
	of := methodAnnotations(method, classFile)
	if len(of.decl) > 0 || len(of.notes) > 0 || len(of.params) != len(components) {
		return false
	}
	for _, one := range of.types {
		if one.Target != targetParameter || one.Index < 0 {
			return false
		}
	}
	for index, component := range components {
		var types []typeAnnotation
		for _, one := range of.types {
			if one.Index == index {
				types = append(types, one)
			}
		}
		if !recordComponentAnnotations(classFile, component).handedOn(of.params[index], types) {
			return false
		}
	}
	return true
}

// annotationDefault is the value an element of an annotation type defaults to
// (JVMS 4.7.22), as source writes it behind `default`. ok is false for a
// method that has none, and problem says why one cannot be written.
func annotationDefault(method Member, classFile *ClassFile) (value, problem string, ok bool) {
	attribute, ok := FindAttribute(method.Attributes, "AnnotationDefault")
	if !ok {
		return "", "", false
	}
	r := newAnnotationReader(attribute.Bytes, classFile)
	value, err := r.elementValue()
	switch {
	case err != nil:
		problem = "a default not written back: AnnotationDefault does not parse (" + err.Error() + ")"
	case r.problem != "":
		problem = "a default not written back: " + r.problem
	}
	return value, problem, true
}
