package services

// Run lenses (nikeee/cappu#92): above a main method the class that runs it,
// above a test class and a test method what `cappu test --class` / `--method`
// selects. Found in the syntax, for top-level and member types (a local or
// anonymous class has no name to run by); only the test methods a test class
// inherits need the program, to resolve its superclass.

import (
	"strings"

	"github.com/nikeee/cappu/internal/compiler"
)

// RunLensEntry is a lens that starts a main class or tests.
type RunLensEntry struct {
	Name *compiler.Node // the declaration's name node
	// Class is the class's binary name (com.app.Outer$Inner), as java and
	// `cappu test --class` take it.
	Class string
	// Method is the test method; empty for a test class and a main method.
	Method string
	// Test marks a test class or method; otherwise Class has a main method.
	Test bool
}

// testAnnotations are JUnit's annotations that make a method a test.
var testAnnotations = map[string]bool{"Test": true, "ParameterizedTest": true, "RepeatedTest": true, "TestFactory": true, "TestTemplate": true}

var (
	testFactoryAnnotation = map[string]bool{"TestFactory": true}
	nestedAnnotation      = map[string]bool{"Nested": true}
)

// GetRunLenses returns the run lenses of a source file, in source order.
func GetRunLenses(program *compiler.Program, sourceFile *compiler.Node) []RunLensEntry {
	data := sourceFile.AsSourceFile()
	prefix := filePackage(data)
	if prefix != "" {
		prefix += "."
	}
	var out []RunLensEntry
	// placed: decl stands where JUnit can run it as a test class (see
	// testClassPlace)
	var visit func(decl *compiler.Node, class string, placed bool)
	visit = func(decl *compiler.Node, class string, placed bool) {
		test := placed && isTestClass(program, decl)
		if test {
			out = append(out, RunLensEntry{Name: declName(decl), Class: class, Test: true})
		}
		for _, m := range declMembers(decl) {
			switch {
			case isTypeDeclaration(m):
				if name := typeName(m); name != "" {
					visit(m, class+"$"+name, placed && testClassPlace(decl, m))
				}
			case m.Kind != compiler.MethodDeclaration:
			case isMainMethod(m, decl):
				out = append(out, RunLensEntry{Name: declName(m), Class: class})
			case test && isTestMethod(m):
				out = append(out, RunLensEntry{Name: declName(m), Class: class, Method: declName(m).AsIdentifier().Text, Test: true})
			}
		}
	}
	for _, decl := range data.Statements.Nodes {
		if name := typeName(decl); isTypeDeclaration(decl) && name != "" {
			visit(decl, prefix+name, true)
		}
	}
	return out
}

// typeName is a type declaration's name, empty while it is not typed yet
// (nothing in such a type can be run by name).
func typeName(decl *compiler.Node) string {
	if name := declName(decl); name != nil {
		return name.AsIdentifier().Text
	}
	return ""
}

// annotatedWith reports whether mods carry an annotation named in names,
// simple or qualified.
func annotatedWith(mods *compiler.NodeArray, names map[string]bool) bool {
	if mods == nil {
		return false
	}
	for _, m := range mods.Nodes {
		if m.Kind == compiler.Annotation {
			name := compiler.EntityNameToString(m.AsAnnotation().TypeName)
			if names[name[strings.LastIndex(name, ".")+1:]] {
				return true
			}
		}
	}
	return false
}

func returnsVoid(md *compiler.MethodDeclarationData) bool {
	rt := md.ReturnType
	return rt != nil && rt.Kind == compiler.PrimitiveType && rt.AsPrimitiveType().Keyword == compiler.VoidKeyword
}

// isMainMethod reports whether method is `public static void main(String[])`,
// the entry point `cappu run` looks for (an interface's methods are public
// unless private).
func isMainMethod(method, owner *compiler.Node) bool {
	md := method.AsMethodDeclaration()
	public := hasKeyword(md.Modifiers, compiler.PublicKeyword) ||
		owner.Kind == compiler.InterfaceDeclaration && !hasKeyword(md.Modifiers, compiler.PrivateKeyword)
	if md.Name.AsIdentifier().Text != "main" || md.Parameters.Len() != 1 || md.Body == nil ||
		!hasKeyword(md.Modifiers, compiler.StaticKeyword) || !public || !returnsVoid(md) {
		return false
	}
	p := md.Parameters.Nodes[0].AsParameter()
	element := p.Type
	dims := p.ArrayRankAfterName
	if p.IsVarArgs {
		dims++
	}
	for element != nil && element.Kind == compiler.ArrayType {
		element = element.AsArrayType().ElementType
		dims++
	}
	if dims != 1 || element == nil || element.Kind != compiler.TypeReference || element.AsTypeReference().TypeArguments.Len() > 0 {
		return false
	}
	name := compiler.EntityNameToString(element.AsTypeReference().TypeName)
	return name == "String" || name == "java.lang.String"
}

// isTestMethod reports whether JUnit Jupiter runs method as a test: it is
// annotated as one, neither private nor static, and void but for a
// @TestFactory, which returns its tests.
func isTestMethod(method *compiler.Node) bool {
	md := method.AsMethodDeclaration()
	if !annotatedWith(md.Modifiers, testAnnotations) ||
		hasKeyword(md.Modifiers, compiler.PrivateKeyword) || hasKeyword(md.Modifiers, compiler.StaticKeyword) {
		return false
	}
	return returnsVoid(md) != annotatedWith(md.Modifiers, testFactoryAnnotation)
}

func isConcreteClass(decl *compiler.Node) bool {
	return decl.Kind == compiler.ClassDeclaration && !hasKeyword(decl.AsClassDeclaration().Modifiers, compiler.AbstractKeyword)
}

// testClassPlace reports whether JUnit Jupiter can run member, a type
// declared in outer (itself placed to be a test class), as a test class by
// where it stands: as a static member class that is neither private nor
// @Nested, or as an @Nested inner class, not private, of a concrete class.
func testClassPlace(outer, member *compiler.Node) bool {
	mods := declModifiers(member)
	if hasKeyword(mods, compiler.PrivateKeyword) {
		return false
	}
	nested := annotatedWith(mods, nestedAnnotation)
	if hasKeyword(mods, compiler.StaticKeyword) || outer.Kind == compiler.InterfaceDeclaration || outer.Kind == compiler.AnnotationTypeDeclaration {
		return !nested
	}
	return nested && isConcreteClass(outer)
}

// isTestClass reports whether JUnit runs decl, placed to be a test class, as
// one: a concrete class with a test method of its own or of a superclass, or
// with an @Nested class that is a test class.
func isTestClass(program *compiler.Program, decl *compiler.Node) bool {
	if !isConcreteClass(decl) {
		return false
	}
	if hasTestMethods(program, decl, map[*compiler.Node]bool{}) {
		return true
	}
	for _, m := range declMembers(decl) {
		if isTypeDeclaration(m) && annotatedWith(declModifiers(m), nestedAnnotation) && testClassPlace(decl, m) && isTestClass(program, m) {
			return true
		}
	}
	return false
}

// hasTestMethods reports whether a class declares a test method or inherits
// one from a superclass declared in source (a class file's stub carries no
// annotations).
func hasTestMethods(program *compiler.Program, class *compiler.Node, seen map[*compiler.Node]bool) bool {
	if seen[class] {
		return false
	}
	seen[class] = true
	for _, m := range declMembers(class) {
		if m.Kind == compiler.MethodDeclaration && isTestMethod(m) {
			return true
		}
	}
	extends := class.AsClassDeclaration().ExtendsType
	if extends == nil || extends.Kind != compiler.TypeReference {
		return false
	}
	super := compiler.ResolveTypeEntityName(extends.AsTypeReference().TypeName, class, program)
	if super == nil {
		return false
	}
	d := symbolDeclaration(super)
	return d != nil && d.Kind == compiler.ClassDeclaration && hasTestMethods(program, d, seen)
}
