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
// annotated as one, has a body (an interface's default method does), is
// neither private nor static, and is void but for a @TestFactory, which
// returns its tests.
func isTestMethod(method *compiler.Node) bool {
	md := method.AsMethodDeclaration()
	if !annotatedWith(md.Modifiers, testAnnotations) || md.Body == nil ||
		hasKeyword(md.Modifiers, compiler.PrivateKeyword) || hasKeyword(md.Modifiers, compiler.StaticKeyword) {
		return false
	}
	return returnsVoid(md) != annotatedWith(md.Modifiers, testFactoryAnnotation)
}

// methodShape is a method's name and parameter types as written, without
// qualifiers and type arguments (assertAll(List, int[])): an override has
// the shape of the method it overrides, unless that one's parameter is a
// type variable of its class.
func methodShape(method *compiler.Node) string {
	md := method.AsMethodDeclaration()
	var params []string
	for _, p := range nodesOf(md.Parameters) {
		pd := p.AsParameter()
		shape := typeShape(pd.Type) + strings.Repeat("[]", pd.ArrayRankAfterName)
		if pd.IsVarArgs {
			shape += "[]"
		}
		params = append(params, shape)
	}
	return md.Name.AsIdentifier().Text + "(" + strings.Join(params, ", ") + ")"
}

func typeShape(t *compiler.Node) string {
	switch {
	case t == nil:
		return ""
	case t.Kind == compiler.ArrayType:
		return typeShape(t.AsArrayType().ElementType) + "[]"
	case t.Kind == compiler.TypeReference:
		name := compiler.EntityNameToString(t.AsTypeReference().TypeName)
		return name[strings.LastIndex(name, ".")+1:]
	case t.Kind == compiler.PrimitiveType:
		return compiler.TokenToString(t.AsPrimitiveType().Keyword)
	}
	return ""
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
	if hasTestMethods(program, decl, map[*compiler.Node]bool{}, map[string]bool{}) {
		return true
	}
	for _, m := range declMembers(decl) {
		if isTypeDeclaration(m) && annotatedWith(declModifiers(m), nestedAnnotation) && testClassPlace(decl, m) && isTestClass(program, m) {
			return true
		}
	}
	return false
}

// hasTestMethods reports whether a class or interface declares a test
// method, or inherits one from a supertype declared in source (a class
// file's stub carries no annotations), that the subtypes walked so far do
// not override: overridden holds the shapes of their methods. JUnit runs an
// override without @Test as no test. The superclass comes before the
// interfaces, so a class's method also overrides an interface's default.
func hasTestMethods(program *compiler.Program, decl *compiler.Node, seen map[*compiler.Node]bool, overridden map[string]bool) bool {
	if seen[decl] {
		return false
	}
	seen[decl] = true
	members := declMembers(decl)
	for _, m := range members {
		if m.Kind == compiler.MethodDeclaration && isTestMethod(m) && !overridden[methodShape(m)] {
			return true
		}
	}
	for _, m := range members {
		if m.Kind == compiler.MethodDeclaration {
			overridden[methodShape(m)] = true
		}
	}
	for _, ref := range superTypeNodes(decl) {
		if ref.Kind != compiler.TypeReference {
			continue
		}
		super := compiler.ResolveTypeEntityName(ref.AsTypeReference().TypeName, decl, program)
		if super == nil {
			continue
		}
		if d := symbolDeclaration(super); d != nil && (d.Kind == compiler.ClassDeclaration || d.Kind == compiler.InterfaceDeclaration) &&
			hasTestMethods(program, d, seen, overridden) {
			return true
		}
	}
	return false
}
