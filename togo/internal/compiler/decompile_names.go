package compiler

import (
	"sort"
	"strings"
)

// The decompiler writes every class by its qualified name, which is always
// right and hard to read (#72). This pass over the finished text writes the
// simple name instead, and the import that makes it mean the same class,
// wherever nothing in the file could make it mean anything else:
//
//   - another class of that simple name the file names too,
//   - anything else the file calls that - a variable, a field, a type
//     parameter, a class it declares - which is every other place the bare
//     word stands in the text,
//   - a member class or a field of that name a class of the file inherits,
//     which is in scope in its body and stands in front of an import. Those
//     are not in the text: they are read from the supertypes, in the class
//     files beside this one and in the table of the JDK's (jdknames.go). A
//     supertype neither has says nothing, and then every name stays qualified.
//
// A class of java.lang is imported by name as well. It needs no import, but
// without one a class of the file's own package stands in front of it, and
// which classes that package has is more than the class files at hand say.

// writes records that the text of the file holds the body of other too, so
// that what is in scope there is looked at as well, and that other's text sits
// inside this class's (around).
func (classFile *ClassFile) writes(other *ClassFile) {
	other.written, other.around = classFile.written, classFile
	if classFile.written != nil {
		*classFile.written = append(*classFile.written, other)
	}
}

// memberClasses are the classes a class declares, by simple name, with the
// access InnerClasses records for each. One javac named for the place it was
// written - an anonymous or a local class - has no name to inherit.
func memberClasses(classFile *ClassFile) map[string]uint16 {
	members := map[string]uint16{}
	for name, flags := range InnerClassFlags(classFile) {
		if !strings.HasPrefix(name, classFile.ThisClass+"$") {
			continue
		}
		simple := name[len(classFile.ThisClass)+1:]
		if simple == "" || strings.Contains(simple, "$") || (simple[0] >= '0' && simple[0] <= '9') {
			continue
		}
		members[simple] = flags
	}
	return members
}

// handedDown adds the names of the member classes and fields the class called
// name hands to a class that extends it, its own and the ones it inherits. It
// reports false for a class that cannot be read, or that extends one: the
// table of the JDK's is not read for a class file of a release after the ones
// it was written from, whose JDK may hand down more, nor for a class the JDK
// of the class file's release does not have, a library's there
// (`javax.xml.bind` after 10). major is the version of the class file that is
// asking.
func handedDown(name string, major uint16, siblings Siblings, names, seen map[string]bool) bool {
	if name == "" || name == "java/lang/Object" || seen[name] {
		return true
	}
	seen[name] = true
	if read, ok := SiblingClass(siblings, name); ok {
		// A private member is not inherited; one with package access is by a
		// class of the same package, which this does not tell apart.
		for _, field := range read.Fields {
			if field.Flags&accPrivate == 0 {
				names[field.Name] = true
			}
		}
		for simple, flags := range memberClasses(read) {
			if flags&accPrivate == 0 {
				names[simple] = true
			}
		}
		return inherited(read, major, siblings, names, seen)
	}
	entry, ok := jdkNames()[name]
	if !ok || int(major)-44 > jdkNamesNewest() || !inReleases(entry.in, jdkRelease(major)) {
		return false
	}
	for _, one := range entry.names {
		names[one] = true
	}
	for _, super := range entry.supersIn(jdkRelease(major)) {
		if !handedDown(super, major, siblings, names, seen) {
			return false
		}
	}
	return true
}

// inherited is handedDown for what a class takes from the classes it extends
// and implements, without what it declares itself.
func inherited(classFile *ClassFile, major uint16, siblings Siblings, names, seen map[string]bool) bool {
	if !handedDown(classFile.SuperClass, major, siblings, names, seen) {
		return false
	}
	for _, one := range classFile.Interfaces {
		if !handedDown(one, major, siblings, names, seen) {
			return false
		}
	}
	return true
}

// namedClasses are the classes a class file names, each as the text writes
// the top-level class it belongs to: `java.util.Map` for `java/util/Map$Entry`.
// A class without a package is written by its simple name, and listed as that.
// A `$` ends the top-level name only before a member class (typeScope.member),
// and none does of a class that says it is top-level (typeScope.topLevel), as
// sourceTypeText writes it.
func namedClasses(classFile *ClassFile, into map[string]bool) {
	scope := scopeOf(classFile)
	add := func(internal string) {
		slash := strings.LastIndexByte(internal, '/')
		simple := internal[slash+1:]
		if strings.Contains(simple, "$") && scope.topLevel(strings.ReplaceAll(internal, "/", ".")) {
			into[strings.ReplaceAll(internal, "/", ".")] = true
			return
		}
		for at := 0; at < len(simple); at++ {
			if simple[at] != '$' {
				continue
			}
			end := len(simple)
			if next := strings.IndexByte(simple[at+1:], '$'); next >= 0 {
				end = at + 1 + next
			}
			if scope.member(strings.ReplaceAll(internal[:slash+1], "/", ".") + simple[:end]) {
				simple = simple[:at]
				break
			}
		}
		if simple != "" {
			into[strings.ReplaceAll(internal[:slash+1], "/", ".")+simple] = true
		}
	}
	// Every `Lname;` of a descriptor or a signature: in a member's, a call's,
	// an annotation's. It follows what ends the type before it, a primitive
	// one too.
	inDescriptor := func(text string) {
		for at := 0; at < len(text); at++ {
			if text[at] != 'L' || (at > 0 && !strings.ContainsRune("([;<:>)*+-^BCDFIJSZ", rune(text[at-1]))) {
				continue
			}
			end := strings.IndexAny(text[at:], ";<")
			if end < 0 {
				return
			}
			add(text[at+1 : at+end])
			at += end
		}
	}
	// A string of the program is not a descriptor, whatever it looks like.
	texts := map[int]bool{}
	for _, entry := range classFile.Pool {
		if entry != nil && entry.Tag == TagString {
			texts[int(entry.Index)] = true
		}
	}
	for index, entry := range classFile.Pool {
		if entry == nil {
			continue
		}
		switch entry.Tag {
		case TagClass:
			if name := PoolUtf8(classFile.Pool, entry.Index); strings.HasPrefix(name, "[") {
				inDescriptor(name)
			} else {
				add(name)
			}
		case TagUtf8:
			if !texts[index] && entry.Text != "" && strings.ContainsRune("(L[<", rune(entry.Text[0])) {
				inDescriptor(entry.Text)
			}
		}
	}
	for _, one := range classFile.castSignatures {
		inDescriptor(one)
	}
}

// javaToken is one token of Java text: a name (a keyword is one too), or
// anything else - a separator, an operator character, a literal, which is
// written `0` whatever it holds.
type javaToken struct {
	text       string
	start, end int
	name       bool
}

// javaTokens reads the tokens of Java text. Comments are left out.
func javaTokens(text string) []javaToken {
	var tokens []javaToken
	isNameByte := func(c byte) bool {
		return c == '_' || c == '$' || c >= 0x80 || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	for at := 0; at < len(text); {
		start, c := at, text[at]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			at++
			continue
		case strings.HasPrefix(text[at:], "/*"):
			end := strings.Index(text[at+2:], "*/")
			if end < 0 {
				return tokens
			}
			at += end + 4
			continue
		case strings.HasPrefix(text[at:], "//"):
			end := strings.IndexByte(text[at:], '\n')
			if end < 0 {
				return tokens
			}
			at += end
			continue
		case strings.HasPrefix(text[at:], `"""`):
			at += 3
			for at < len(text) && !strings.HasPrefix(text[at:], `"""`) {
				if text[at] == '\\' {
					at++
				}
				at++
			}
			at = min(at+3, len(text))
			tokens = append(tokens, javaToken{text: "0", start: start, end: at})
		case c == '"' || c == '\'':
			at++
			for at < len(text) && text[at] != c {
				if text[at] == '\\' {
					at++
				}
				at++
			}
			at = min(at+1, len(text))
			tokens = append(tokens, javaToken{text: "0", start: start, end: at})
		case c >= '0' && c <= '9', c == '.' && at+1 < len(text) && text[at+1] >= '0' && text[at+1] <= '9':
			// A number with its fraction, exponent and suffix. The sign of an
			// exponent belongs to it; in a hexadecimal number `e` is a digit
			// and only `p` starts one.
			hex := strings.HasPrefix(text[at:], "0x") || strings.HasPrefix(text[at:], "0X")
			for at < len(text) {
				signed := (text[at] == '+' || text[at] == '-') && at > start &&
					(strings.IndexByte("pP", text[at-1]) >= 0 || (!hex && strings.IndexByte("eE", text[at-1]) >= 0))
				if !isNameByte(text[at]) && text[at] != '.' && !signed {
					break
				}
				at++
			}
			tokens = append(tokens, javaToken{text: "0", start: start, end: at})
		case isNameByte(c):
			for at < len(text) && isNameByte(text[at]) {
				at++
			}
			tokens = append(tokens, javaToken{text: text[start:at], start: start, end: at, name: true})
		case strings.HasPrefix(text[at:], "..."):
			at += 3
			tokens = append(tokens, javaToken{text: "...", start: start, end: at})
		default:
			at++
			tokens = append(tokens, javaToken{text: string(c), start: start, end: at})
		}
	}
	return tokens
}

// declaresType are the keywords a type's own name follows.
var declaresType = map[string]bool{"class": true, "interface": true, "enum": true, "record": true}

// withSimpleNames rewrites the text of a decompiled file - the class at its
// top and every class written inside it - to name classes simply.
func withSimpleNames(text string, top *ClassFile) string {
	// A package-info is its package declaration and nothing else.
	if simpleClassName(top.ThisClass) == "package-info" {
		return text
	}
	written := []*ClassFile{top}
	if top.written != nil {
		written = *top.written
	}
	// What is in scope in a body of the file without being in its text.
	scoped, seen := map[string]bool{}, map[string]bool{}
	candidates := map[string]bool{}
	for _, one := range written {
		// Each class is asked on its own: what one of them reads is the same
		// class for the next.
		clear(seen)
		if !inherited(one, top.Major, top.Siblings, scoped, seen) {
			return text
		}
		// What it declares itself is in scope as well, and is not in a text
		// that holds one member of it.
		for _, field := range one.Fields {
			scoped[field.Name] = true
		}
		for simple := range memberClasses(one) {
			scoped[simple] = true
		}
		namedClasses(one, candidates)
	}
	ownPackage, own := "", top.ThisClass
	if slash := strings.LastIndex(top.ThisClass, "/"); slash >= 0 {
		ownPackage, own = strings.ReplaceAll(top.ThisClass[:slash], "/", "."), top.ThisClass[slash+1:]
		// Standing on its own, a nested class is declared by its binary name.
		candidates[ownPackage+"."+own] = true
	}

	// A name that is a class and the package of another one - javac writes no
	// such thing, another compiler or an obfuscator may, and so does a text in
	// an annotation that looks like a descriptor - is not one the text can be
	// read by: neither is written simply.
	packages := map[string]bool{}
	for class := range candidates {
		for cut := strings.LastIndexByte(class, '.'); cut >= 0; cut = strings.LastIndexByte(class[:cut], '.') {
			packages[class[:cut]] = true
		}
	}

	type use struct {
		start, end int
		class      string
	}
	var uses []use
	// bare are the words that stand on their own in the text: whatever they
	// name, a class written that simply would be taken for it.
	bare := map[string]bool{}
	bySimple := map[string]map[string]bool{}
	roots := map[string]bool{}
	// The imports follow the package declaration, which is the first line of
	// a file that has one and names no class.
	head := 0
	if ownPackage != "" {
		head = strings.Index(text, "\n") + 1
	}
	tokens := javaTokens(text[head:])
	for i := 0; i < len(tokens); i++ {
		if !tokens[i].name || (i > 0 && tokens[i-1].text == ".") {
			continue
		}
		first := i
		qualified, matched := tokens[i].text, false
		for i+2 < len(tokens) && tokens[i+1].text == "." && tokens[i+2].name {
			i += 2
			qualified += "." + tokens[i].text
			// The shortest name that is a class: Java reads a class in front
			// of a package of the same name too.
			if candidates[qualified] {
				if packages[qualified] {
					break
				}
				uses = append(uses, use{head + tokens[first].start, head + tokens[i].end, qualified})
				simple := tokens[i].text
				if bySimple[simple] == nil {
					bySimple[simple] = map[string]bool{}
				}
				bySimple[simple][qualified] = true
				roots[tokens[first].text] = true
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		// The class of the file is declared under its own name, and so are
		// its constructors: `class Own`, `Own(`.
		word := tokens[first].text
		if word == own && ((first > 0 && declaresType[tokens[first-1].text]) ||
			(i+1 < len(tokens) && tokens[i+1].text == "(")) {
			continue
		}
		bare[word] = true
	}

	simpleOf := map[string]string{}
	var imports []string
	for simple, classes := range bySimple {
		if len(classes) != 1 || bare[simple] || scoped[simple] || roots[simple] {
			continue
		}
		for class := range classes {
			root, _, _ := strings.Cut(class, ".")
			if bare[root] || scoped[root] {
				continue
			}
			pkg := class[:len(class)-len(simple)-1]
			// The name the file declares its own class under is that class.
			if simple == own && pkg != ownPackage {
				continue
			}
			if pkg != ownPackage {
				imports = append(imports, class)
			}
			simpleOf[class] = simple
		}
	}
	if len(simpleOf) == 0 {
		return text
	}

	var out strings.Builder
	out.WriteString(text[:head])
	at := head
	if len(imports) > 0 {
		sort.Strings(imports)
		if ownPackage != "" {
			out.WriteString("\n")
		}
		for _, one := range imports {
			out.WriteString("import " + one + ";\n")
		}
		if ownPackage == "" {
			out.WriteString("\n")
		}
	}
	for _, one := range uses {
		simple, ok := simpleOf[one.class]
		if !ok {
			continue
		}
		out.WriteString(text[at:one.start])
		out.WriteString(simple)
		at = one.end
	}
	out.WriteString(text[at:])
	return out.String()
}
