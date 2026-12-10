package compiler

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// A complete class-file reader (JVMS chapter 4): every constant-pool tag is
// retained and attribute bodies are kept as raw bytes, decoded on demand. This
// is the input side of `cappu decompile` (nikeee/cappu#43).
//
// Distinct from classfile_reader.go, which parses the same format down to the
// bare minimum a resolution stub needs (Utf8 + Class entries, every attribute
// body skipped) and is load-bearing for the LSP classpath.
//
// Port of src/compiler/classfile.ts.

// ErrNotClassFile is returned for input that is not a class file at all.
var ErrNotClassFile = errors.New("not a class file")

// ConstantTag names a constant-pool entry kind.
type ConstantTag string

const (
	TagUtf8               ConstantTag = "utf8"
	TagInt                ConstantTag = "int"
	TagFloat              ConstantTag = "float"
	TagLong               ConstantTag = "long"
	TagDouble             ConstantTag = "double"
	TagClass              ConstantTag = "class"
	TagString             ConstantTag = "string"
	TagFieldref           ConstantTag = "fieldref"
	TagMethodref          ConstantTag = "methodref"
	TagInterfaceMethodref ConstantTag = "interfaceMethodref"
	TagNameAndType        ConstantTag = "nameAndType"
	TagMethodHandle       ConstantTag = "methodHandle"
	TagMethodType         ConstantTag = "methodType"
	TagDynamic            ConstantTag = "dynamic"
	TagInvokeDynamic      ConstantTag = "invokeDynamic"
	TagModule             ConstantTag = "module"
	TagPackage            ConstantTag = "package"
)

// Constant is one constant-pool entry; only the fields its tag defines are set.
type Constant struct {
	Tag ConstantTag

	Text        string  // utf8
	Int         int32   // int
	Long        int64   // long
	Float       float32 // float
	Double      float64 // double
	Index       uint16  // class/string/methodType/module/package: name or value index
	ClassIndex  uint16  // fieldref/methodref/interfaceMethodref
	NameAndType uint16  // fieldref/methodref/interfaceMethodref/dynamic/invokeDynamic
	NameIndex   uint16  // nameAndType
	DescIndex   uint16  // nameAndType
	RefKind     uint8   // methodHandle
	RefIndex    uint16  // methodHandle
	Bootstrap   uint16  // dynamic/invokeDynamic
}

// Attribute is one attribute, with its body left undecoded.
type Attribute struct {
	Name  string
	Bytes []byte
}

// Member is one field or method.
type Member struct {
	Flags      uint16
	Name       string
	Descriptor string
	Attributes []Attribute
}

// ClassFile is a parsed class file.
type ClassFile struct {
	Minor uint16
	Major uint16
	// Pool is 1-based; index 0 and the second slot of long/double entries are nil.
	Pool       []*Constant
	Flags      uint16
	ThisClass  string
	SuperClass string
	Interfaces []string
	Fields     []Member
	Methods    []Member
	Attributes []Attribute
	// builtEnumConstants are the constants an enum's `<clinit>` built, filled
	// in when that body is decompiled: the constant list needs the arguments
	// source wrote, which are only in there.
	builtEnumConstants []builtEnumConstant
	// passesLambda is set once a body of the class that is written passes a
	// lambda or a method reference as it is (lambdaArgument): an anonymous
	// class written in a body around a part passes it in that body.
	passesLambda bool
	// initializers are the fields an interface's `<clinit>` assigns and the
	// values, when it does nothing else: an interface declares no static
	// initializer, only the fields' (initializedFields).
	initializers []initializedField
	// Siblings reads the classes javac generated beside this one - the
	// synthetic `Outer$1` an enum switch keeps its map in, for one. Reading a
	// class file never sets it; a caller that knows where the bytes came from
	// does, and the decompiler asks only when a shape needs the answer.
	Siblings Siblings
	// Inlined is set while this class is being written inside the body that
	// creates it - an anonymous class read back as the `new` source wrote.
	// What it was handed is rewritten by that pass, so a value it passes on to
	// an anonymous class of its own may name a field of its own; standing on
	// its own, there is no such pass.
	Inlined bool
	// DeclaredNested is set while this class is being written inside the class
	// that declares it, where source names it `Outer.Inner` and a reference to
	// itself converts like any other nested name. Standing on its own it is
	// declared as `Outer$Inner` and has to keep saying so.
	DeclaredNested bool
	// DeclaredInner is set with DeclaredNested for a class the InnerClasses
	// attribute marks as inner: it is handed the instance it was created
	// against, whether it holds that instance itself or inherits the field
	// from the class it extends.
	DeclaredInner bool
	// outline is set by DecompileOutline: every body is left out, so that the
	// text is the declarations only.
	outline bool
	// marks is set by DecompileMarked: every statement carries the source
	// lines it was compiled from, for a line mapping, and this numbers the
	// methods they are of - one table for the class and every class written
	// inside it.
	marks *lineMethods
	// rawReceivers is set by methodParts around the pass that writes a null
	// argument to a method of a call's result with the receiver cast to its
	// raw class (callArguments).
	rawReceivers bool
	// nested are the classes InnerClasses lists, by their binary names with
	// `.` between the packages (scopeOf), once read, and the member classes
	// a generic parameter of a method read beside names, which a cast of
	// castSignatures may write (learnNesting).
	nested map[string]bool
	// nestedClasses are what nestedClass found out about the classes it was
	// asked of, by the same names: whether each is nested, and whether that is
	// known.
	nestedClasses map[string][2]bool
	// castSignatures are the generic types of casts the text may write that the
	// class file need not name itself (the type arguments of a parameter of a
	// class read beside, callArguments): namedClasses reads them too, so that
	// the file imports their classes.
	castSignatures []string
	// written are the classes whose bodies the file being written holds: the
	// class at its top, the ones it declares and the anonymous ones read back
	// where they were created. All of them share the list.
	written *[]*ClassFile
	// around is the class whose text holds this one's, set with written: the
	// class that declares it, or the one whose body creates it. The class at
	// the top of the file has none.
	around *ClassFile
	// roots is what qualifiers read, kept.
	roots map[string]bool
	// widened are the private classes of the file being written that are
	// declared with package access instead, because the `permits` clause of
	// the class at its top has to name them.
	widened map[string]bool
}

// Siblings reports the bytes of the class with that binary name, and whether
// there is one to read.
type Siblings func(binaryName string) ([]byte, bool)

// SiblingsBeside is a resolver for the classes javac wrote next to this one: a
// nested or synthetic class of `Outer` is `Outer$..` in the same directory. A
// class from another package is read from where its own name puts it, under
// the root this file's package implies - a directory may hold two classes of
// the same simple name.
func SiblingsBeside(file string, ofClass string) Siblings {
	dir := filepath.Dir(file)
	root := dir
	if slash := strings.LastIndex(ofClass, "/"); slash >= 0 {
		root = strings.TrimSuffix(dir, string(filepath.Separator)+filepath.FromSlash(ofClass[:slash]))
	}
	pkg := ""
	if slash := strings.LastIndex(ofClass, "/"); slash >= 0 {
		pkg = ofClass[:slash+1]
	}
	return func(binaryName string) ([]byte, bool) {
		// A class of the same package is the one right beside the file - which
		// is also where it is when the file is named without the directories
		// of its package, `cappu decompile Foo.class` from inside them.
		if strings.HasPrefix(binaryName, pkg) && !strings.Contains(binaryName[len(pkg):], "/") {
			if b, err := os.ReadFile(filepath.Join(dir, binaryName[len(pkg):]+".class")); err == nil {
				return b, true
			}
		}
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(binaryName)+".class"))
		return b, err == nil
	}
}

// RunDecompile handles `cappu decompile`: reconstruct Java source from .class
// files, or print their bytecode in `javap -c -p` layout with --disasm (#43).
// Port of src/cli/decompile.ts.

// SiblingClass reads the class with that binary name and checks that it is the
// one asked for: a directory may hold a class of the same simple name from
// another package, whose body would be written back for this one's.
func SiblingClass(siblings Siblings, binaryName string) (*ClassFile, bool) {
	if siblings == nil || strings.ContainsAny(binaryName, `\`) || strings.Contains(binaryName, "..") {
		return nil, false
	}
	b, ok := siblings(binaryName)
	if !ok {
		return nil, false
	}
	read, err := ReadClassFile(b)
	if err != nil || read.ThisClass != binaryName {
		return nil, false
	}
	read.Siblings = siblings
	return read, true
}

// ExceptionEntry is one row of a Code attribute's exception table.
type ExceptionEntry struct {
	StartPc   uint16
	EndPc     uint16
	HandlerPc uint16
	// CatchType is the caught class' internal name, empty for a catch-all ("any").
	CatchType string
}

// Code is a decoded Code attribute (JVMS 4.7.3).
type Code struct {
	MaxStack   uint16
	MaxLocals  uint16
	Code       []byte
	Exceptions []ExceptionEntry
	Attributes []Attribute
}

// BootstrapMethod is one row of the BootstrapMethods attribute (JVMS 4.7.23).
type BootstrapMethod struct {
	// HandleIndex is the CONSTANT_MethodHandle index of the bootstrap method.
	HandleIndex     uint16
	ArgumentIndexes []uint16
}

// cursor reads big-endian class-file bytes.
type cursor struct {
	b  []byte
	at int
}

func (c *cursor) require(n int) error {
	if c.at+n > len(c.b) {
		return errors.New("truncated class file")
	}
	return nil
}

func (c *cursor) u1() (uint8, error) {
	if err := c.require(1); err != nil {
		return 0, err
	}
	v := c.b[c.at]
	c.at++
	return v, nil
}

func (c *cursor) u2() (uint16, error) {
	if err := c.require(2); err != nil {
		return 0, err
	}
	v := binary.BigEndian.Uint16(c.b[c.at:])
	c.at += 2
	return v, nil
}

func (c *cursor) u4() (uint32, error) {
	if err := c.require(4); err != nil {
		return 0, err
	}
	v := binary.BigEndian.Uint32(c.b[c.at:])
	c.at += 4
	return v, nil
}

func (c *cursor) slice(n int) ([]byte, error) {
	if n < 0 {
		return nil, errors.New("truncated class file")
	}
	if err := c.require(n); err != nil {
		return nil, err
	}
	out := c.b[c.at : c.at+n]
	c.at += n
	return out, nil
}

// decodeModifiedUTF8 decodes modified UTF-8 (JVMS 4.4.7): like UTF-8, except
// U+0000 is encoded as the two bytes c0 80 and supplementary characters appear
// as a surrogate pair of three-byte sequences. Decoded through UTF-16 code
// units, so both fall out.
func decodeModifiedUTF8(b []byte) string {
	units := make([]uint16, 0, len(b))
	for i := 0; i < len(b); {
		switch {
		case b[i] < 0x80:
			units = append(units, uint16(b[i]))
			i++
		case b[i]&0xe0 == 0xc0:
			if i+1 >= len(b) {
				return encodeUTF16(units)
			}
			units = append(units, uint16(b[i]&0x1f)<<6|uint16(b[i+1]&0x3f))
			i += 2
		default:
			if i+2 >= len(b) {
				return encodeUTF16(units)
			}
			units = append(units, uint16(b[i]&0x0f)<<12|uint16(b[i+1]&0x3f)<<6|uint16(b[i+2]&0x3f))
			i += 3
		}
	}
	return encodeUTF16(units)
}

func readConstantPool(c *cursor) ([]*Constant, error) {
	count, err := c.u2()
	if err != nil {
		return nil, err
	}
	pool := make([]*Constant, count)
	for i := 1; i < int(count); i++ {
		tag, err := c.u1()
		if err != nil {
			return nil, err
		}
		entry := &Constant{}
		switch tag {
		case 1:
			length, err := c.u2()
			if err != nil {
				return nil, err
			}
			body, err := c.slice(int(length))
			if err != nil {
				return nil, err
			}
			entry.Tag, entry.Text = TagUtf8, decodeModifiedUTF8(body)
		case 3:
			v, err := c.u4()
			if err != nil {
				return nil, err
			}
			entry.Tag, entry.Int = TagInt, int32(v)
		case 4:
			v, err := c.u4()
			if err != nil {
				return nil, err
			}
			entry.Tag, entry.Float = TagFloat, math.Float32frombits(v)
		case 5, 6:
			hi, err := c.u4()
			if err != nil {
				return nil, err
			}
			lo, err := c.u4()
			if err != nil {
				return nil, err
			}
			bits := uint64(hi)<<32 | uint64(lo)
			if tag == 5 {
				entry.Tag, entry.Long = TagLong, int64(bits)
			} else {
				entry.Tag, entry.Double = TagDouble, math.Float64frombits(bits)
			}
			pool[i] = entry
			i++ // longs and doubles take two pool slots
			continue
		case 7, 8, 16, 19, 20:
			index, err := c.u2()
			if err != nil {
				return nil, err
			}
			switch tag {
			case 7:
				entry.Tag = TagClass
			case 8:
				entry.Tag = TagString
			case 16:
				entry.Tag = TagMethodType
			case 19:
				entry.Tag = TagModule
			default:
				entry.Tag = TagPackage
			}
			entry.Index = index
		case 9, 10, 11:
			classIndex, err := c.u2()
			if err != nil {
				return nil, err
			}
			nameAndType, err := c.u2()
			if err != nil {
				return nil, err
			}
			switch tag {
			case 9:
				entry.Tag = TagFieldref
			case 10:
				entry.Tag = TagMethodref
			default:
				entry.Tag = TagInterfaceMethodref
			}
			entry.ClassIndex, entry.NameAndType = classIndex, nameAndType
		case 12:
			nameIndex, err := c.u2()
			if err != nil {
				return nil, err
			}
			descIndex, err := c.u2()
			if err != nil {
				return nil, err
			}
			entry.Tag, entry.NameIndex, entry.DescIndex = TagNameAndType, nameIndex, descIndex
		case 15:
			kind, err := c.u1()
			if err != nil {
				return nil, err
			}
			refIndex, err := c.u2()
			if err != nil {
				return nil, err
			}
			entry.Tag, entry.RefKind, entry.RefIndex = TagMethodHandle, kind, refIndex
		case 17, 18:
			bootstrap, err := c.u2()
			if err != nil {
				return nil, err
			}
			nameAndType, err := c.u2()
			if err != nil {
				return nil, err
			}
			if tag == 17 {
				entry.Tag = TagDynamic
			} else {
				entry.Tag = TagInvokeDynamic
			}
			entry.Bootstrap, entry.NameAndType = bootstrap, nameAndType
		default:
			return nil, fmt.Errorf("unknown constant pool tag %d", tag)
		}
		pool[i] = entry
	}
	return pool, nil
}

func readAttributeTable(c *cursor, pool []*Constant) ([]Attribute, error) {
	count, err := c.u2()
	if err != nil {
		return nil, err
	}
	attributes := make([]Attribute, 0, count)
	for i := 0; i < int(count); i++ {
		nameIndex, err := c.u2()
		if err != nil {
			return nil, err
		}
		length, err := c.u4()
		if err != nil {
			return nil, err
		}
		body, err := c.slice(int(length))
		if err != nil {
			return nil, err
		}
		attributes = append(attributes, Attribute{Name: PoolUtf8(pool, nameIndex), Bytes: body})
	}
	return attributes, nil
}

func readMemberTable(c *cursor, pool []*Constant) ([]Member, error) {
	count, err := c.u2()
	if err != nil {
		return nil, err
	}
	members := make([]Member, 0, count)
	for i := 0; i < int(count); i++ {
		flags, err := c.u2()
		if err != nil {
			return nil, err
		}
		nameIndex, err := c.u2()
		if err != nil {
			return nil, err
		}
		descIndex, err := c.u2()
		if err != nil {
			return nil, err
		}
		attributes, err := readAttributeTable(c, pool)
		if err != nil {
			return nil, err
		}
		members = append(members, Member{
			Flags:      flags,
			Name:       PoolUtf8(pool, nameIndex),
			Descriptor: PoolUtf8(pool, descIndex),
			Attributes: attributes,
		})
	}
	return members, nil
}

// ReadClassFile parses class file bytes.
func ReadClassFile(b []byte) (*ClassFile, error) {
	c := &cursor{b: b}
	magic, err := c.u4()
	if err != nil {
		return nil, err // a file shorter than the magic is truncated, not foreign
	}
	if magic != 0xcafebabe {
		return nil, ErrNotClassFile
	}
	minor, err := c.u2()
	if err != nil {
		return nil, err
	}
	major, err := c.u2()
	if err != nil {
		return nil, err
	}
	pool, err := readConstantPool(c)
	if err != nil {
		return nil, err
	}
	flags, err := c.u2()
	if err != nil {
		return nil, err
	}
	thisIndex, err := c.u2()
	if err != nil {
		return nil, err
	}
	thisClass := PoolClassName(pool, thisIndex)
	if thisClass == "" {
		return nil, errors.New("missing this_class")
	}
	superIndex, err := c.u2()
	if err != nil {
		return nil, err
	}
	superClass := ""
	if superIndex != 0 {
		superClass = PoolClassName(pool, superIndex)
	}
	interfaceCount, err := c.u2()
	if err != nil {
		return nil, err
	}
	var interfaces []string
	for i := 0; i < int(interfaceCount); i++ {
		index, err := c.u2()
		if err != nil {
			return nil, err
		}
		if name := PoolClassName(pool, index); name != "" {
			interfaces = append(interfaces, name)
		}
	}
	fields, err := readMemberTable(c, pool)
	if err != nil {
		return nil, err
	}
	methods, err := readMemberTable(c, pool)
	if err != nil {
		return nil, err
	}
	attributes, err := readAttributeTable(c, pool)
	if err != nil {
		return nil, err
	}
	return &ClassFile{
		Minor:      minor,
		Major:      major,
		Pool:       pool,
		Flags:      flags,
		ThisClass:  thisClass,
		SuperClass: superClass,
		Interfaces: interfaces,
		Fields:     fields,
		Methods:    methods,
		Attributes: attributes,
	}, nil
}

// --- constant pool accessors -----------------------------------------------------

// PoolAt returns the constant at an index, or nil.
func PoolAt(pool []*Constant, index uint16) *Constant {
	if int(index) >= len(pool) {
		return nil
	}
	return pool[index]
}

// PoolUtf8 returns the string behind a CONSTANT_Utf8 index, or "".
func PoolUtf8(pool []*Constant, index uint16) string {
	if entry := PoolAt(pool, index); entry != nil && entry.Tag == TagUtf8 {
		return entry.Text
	}
	return ""
}

// PoolClassName returns the internal name (`java/lang/String`) behind a
// CONSTANT_Class index, or "".
func PoolClassName(pool []*Constant, index uint16) string {
	if entry := PoolAt(pool, index); entry != nil && entry.Tag == TagClass {
		return PoolUtf8(pool, entry.Index)
	}
	return ""
}

// MemberRef is a resolved Fieldref/Methodref/InterfaceMethodref.
type MemberRef struct {
	Owner      string
	Name       string
	Descriptor string
	// Interface is set for an InterfaceMethodref: the owner is an interface.
	Interface bool
}

// PoolMemberRef resolves a Fieldref/Methodref/InterfaceMethodref index.
func PoolMemberRef(pool []*Constant, index uint16) (MemberRef, bool) {
	entry := PoolAt(pool, index)
	if entry == nil {
		return MemberRef{}, false
	}
	if entry.Tag != TagFieldref && entry.Tag != TagMethodref && entry.Tag != TagInterfaceMethodref {
		return MemberRef{}, false
	}
	name, descriptor, ok := PoolNameAndType(pool, entry.NameAndType)
	if !ok {
		return MemberRef{}, false
	}
	return MemberRef{
		Owner: PoolClassName(pool, entry.ClassIndex), Name: name, Descriptor: descriptor,
		Interface: entry.Tag == TagInterfaceMethodref,
	}, true
}

// PoolNameAndType resolves a CONSTANT_NameAndType index.
func PoolNameAndType(pool []*Constant, index uint16) (name, descriptor string, ok bool) {
	entry := PoolAt(pool, index)
	if entry == nil || entry.Tag != TagNameAndType {
		return "", "", false
	}
	return PoolUtf8(pool, entry.NameIndex), PoolUtf8(pool, entry.DescIndex), true
}

// --- attributes -------------------------------------------------------------------

// FindAttribute returns the named attribute, if present.
func FindAttribute(attributes []Attribute, name string) (Attribute, bool) {
	for _, a := range attributes {
		if a.Name == name {
			return a, true
		}
	}
	return Attribute{}, false
}

// InnerClassFlags reports the access flags of every nested class this file
// names, from its InnerClasses attribute (JVMS 4.7.6), keyed by binary name. It
// is what says whether `Outer$Inner` is `static`: an inner class's constructor
// takes the enclosing instance, which source cannot pass.
func InnerClassFlags(classFile *ClassFile) map[string]uint16 {
	flags := map[string]uint16{}
	attribute, ok := FindAttribute(classFile.Attributes, "InnerClasses")
	if !ok {
		return flags
	}
	c := &cursor{b: attribute.Bytes}
	count, err := c.u2()
	if err != nil {
		return flags
	}
	for i := 0; i < int(count); i++ {
		index, err := c.u2()
		if err != nil {
			return flags
		}
		if _, err := c.u2(); err != nil { // the enclosing class, which the name carries
			return flags
		}
		if _, err := c.u2(); err != nil { // the simple name, empty when anonymous
			return flags
		}
		access, err := c.u2()
		if err != nil {
			return flags
		}
		if inner := PoolClassName(classFile.Pool, index); inner != "" {
			flags[inner] = access
		}
	}
	return flags
}

// innerClass is what InnerClasses (JVMS 4.7.6) says of a nested class: the
// class it is a member of, none for a local or an anonymous class, and
// whether it has a name, which an anonymous class has not.
type innerClass struct {
	outer string
	named bool
}

// innerClasses reports every nested class this file names, by binary name,
// from its InnerClasses attribute: javac lists each with the classes around
// it.
func innerClasses(classFile *ClassFile) map[string]innerClass {
	out := map[string]innerClass{}
	attribute, ok := FindAttribute(classFile.Attributes, "InnerClasses")
	if !ok {
		return out
	}
	c := &cursor{b: attribute.Bytes}
	count, err := c.u2()
	if err != nil {
		return out
	}
	for i := 0; i < int(count); i++ {
		var entry [4]uint16 // the class, its outer class, its name, its flags
		for j := range entry {
			if entry[j], err = c.u2(); err != nil {
				return out
			}
		}
		if inner := PoolClassName(classFile.Pool, entry[0]); inner != "" {
			out[inner] = innerClass{outer: PoolClassName(classFile.Pool, entry[1]), named: entry[2] != 0}
		}
	}
	return out
}

// PermittedSubclasses reports the types a sealed class or interface permits,
// from its PermittedSubclasses attribute (JVMS 4.7.31), in the order the
// attribute lists them - which is the order source wrote the `permits` clause.
// A file with no such attribute is not sealed.
func PermittedSubclasses(classFile *ClassFile) []string {
	attribute, ok := FindAttribute(classFile.Attributes, "PermittedSubclasses")
	if !ok {
		return nil
	}
	c := &cursor{b: attribute.Bytes}
	count, err := c.u2()
	if err != nil {
		return nil
	}
	var names []string
	for i := 0; i < int(count); i++ {
		index, err := c.u2()
		if err != nil {
			return nil
		}
		if name := PoolClassName(classFile.Pool, index); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// ReadCode decodes a method's Code attribute (JVMS 4.7.3), when it has one.
func ReadCode(method Member, pool []*Constant) (*Code, error) {
	attribute, ok := FindAttribute(method.Attributes, "Code")
	if !ok {
		return nil, nil
	}
	c := &cursor{b: attribute.Bytes}
	maxStack, err := c.u2()
	if err != nil {
		return nil, err
	}
	maxLocals, err := c.u2()
	if err != nil {
		return nil, err
	}
	length, err := c.u4()
	if err != nil {
		return nil, err
	}
	code, err := c.slice(int(length))
	if err != nil {
		return nil, err
	}
	exceptionCount, err := c.u2()
	if err != nil {
		return nil, err
	}
	var exceptions []ExceptionEntry
	for i := 0; i < int(exceptionCount); i++ {
		startPc, err := c.u2()
		if err != nil {
			return nil, err
		}
		endPc, err := c.u2()
		if err != nil {
			return nil, err
		}
		handlerPc, err := c.u2()
		if err != nil {
			return nil, err
		}
		catchIndex, err := c.u2()
		if err != nil {
			return nil, err
		}
		catchType := ""
		if catchIndex != 0 {
			catchType = PoolClassName(pool, catchIndex)
		}
		exceptions = append(exceptions, ExceptionEntry{
			StartPc: startPc, EndPc: endPc, HandlerPc: handlerPc, CatchType: catchType,
		})
	}
	attributes, err := readAttributeTable(c, pool)
	if err != nil {
		return nil, err
	}
	return &Code{
		MaxStack:   maxStack,
		MaxLocals:  maxLocals,
		Code:       code,
		Exceptions: exceptions,
		Attributes: attributes,
	}, nil
}

// ReadThrownExceptions returns the `throws` clause (JVMS 4.7.5) as internal names.
func ReadThrownExceptions(member Member, pool []*Constant) []string {
	attribute, ok := FindAttribute(member.Attributes, "Exceptions")
	if !ok {
		return nil
	}
	c := &cursor{b: attribute.Bytes}
	count, err := c.u2()
	if err != nil {
		return nil
	}
	var names []string
	for i := 0; i < int(count); i++ {
		index, err := c.u2()
		if err != nil {
			return names
		}
		if name := PoolClassName(pool, index); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// ReadBootstrapMethods returns the BootstrapMethods table, the target of every
// invokedynamic in the class.
func ReadBootstrapMethods(classFile *ClassFile) []BootstrapMethod {
	attribute, ok := FindAttribute(classFile.Attributes, "BootstrapMethods")
	if !ok {
		return nil
	}
	c := &cursor{b: attribute.Bytes}
	count, err := c.u2()
	if err != nil {
		return nil
	}
	var methods []BootstrapMethod
	for i := 0; i < int(count); i++ {
		handleIndex, err := c.u2()
		if err != nil {
			return methods
		}
		argumentCount, err := c.u2()
		if err != nil {
			return methods
		}
		var arguments []uint16
		for a := 0; a < int(argumentCount); a++ {
			argument, err := c.u2()
			if err != nil {
				return methods
			}
			arguments = append(arguments, argument)
		}
		methods = append(methods, BootstrapMethod{HandleIndex: handleIndex, ArgumentIndexes: arguments})
	}
	return methods
}

// SourceFileName returns the source file from the SourceFile attribute (JVMS 4.7.10).
func SourceFileName(classFile *ClassFile) string {
	attribute, ok := FindAttribute(classFile.Attributes, "SourceFile")
	if !ok || len(attribute.Bytes) < 2 {
		return ""
	}
	return PoolUtf8(classFile.Pool, binary.BigEndian.Uint16(attribute.Bytes))
}

// SignatureOf returns the generic signature (JVMS 4.7.9) of a class or member.
func SignatureOf(attributes []Attribute, pool []*Constant) string {
	attribute, ok := FindAttribute(attributes, "Signature")
	if !ok || len(attribute.Bytes) < 2 {
		return ""
	}
	return PoolUtf8(pool, binary.BigEndian.Uint16(attribute.Bytes))
}

// encodeUTF16 turns UTF-16 code units into a string. A surrogate pair becomes
// the supplementary character it stands for; an UNPAIRED surrogate is written
// as its own three-byte (WTF-8) sequence, because Go's rune-to-string
// conversion would silently replace it with U+FFFD and the caller needs to see
// that the class file held one (disasm.go renders it as javap's "?").
func encodeUTF16(units []uint16) string {
	out := make([]byte, 0, len(units)+len(units)/2)
	for i := 0; i < len(units); i++ {
		u := units[i]
		if u >= 0xd800 && u <= 0xdbff && i+1 < len(units) && units[i+1] >= 0xdc00 && units[i+1] <= 0xdfff {
			out = utf8.AppendRune(out, ((rune(u)-0xd800)<<10|(rune(units[i+1])-0xdc00))+0x10000)
			i++
			continue
		}
		if u >= 0xd800 && u <= 0xdfff {
			out = append(out, byte(0xe0|u>>12), byte(0x80|(u>>6)&0x3f), byte(0x80|u&0x3f))
			continue
		}
		out = utf8.AppendRune(out, rune(u))
	}
	return string(out)
}

// internalToJava turns an internal class name into its external form.
func internalToJava(name string) string {
	return strings.ReplaceAll(name, "/", ".")
}
