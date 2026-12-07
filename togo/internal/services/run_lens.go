package services

// Run lenses (nikeee/cappu#92): above a main method the class that runs it,
// above a test class and a test method what `cappu test --class` / `--method`
// selects. Found in the syntax alone, for top-level and member types (a
// local or anonymous class has no name to run by).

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

// GetRunLenses returns the run lenses of a source file, in source order.
func GetRunLenses(sourceFile *compiler.Node) []RunLensEntry {
	data := sourceFile.AsSourceFile()
	prefix := filePackage(data)
	if prefix != "" {
		prefix += "."
	}
	var out []RunLensEntry
	var visit func(decl *compiler.Node, class string)
	visit = func(decl *compiler.Node, class string) {
		if isTestClass(decl) {
			out = append(out, RunLensEntry{Name: declName(decl), Class: class, Test: true})
		}
		for _, m := range declMembers(decl) {
			switch {
			case isTypeDeclaration(m):
				if name := typeName(m); name != "" {
					visit(m, class+"$"+name)
				}
			case m.Kind != compiler.MethodDeclaration:
			case isMainMethod(m, decl):
				out = append(out, RunLensEntry{Name: declName(m), Class: class})
			case isTestMethod(m) && isTestClass(decl):
				out = append(out, RunLensEntry{Name: declName(m), Class: class, Method: declName(m).AsIdentifier().Text, Test: true})
			}
		}
	}
	for _, decl := range data.Statements.Nodes {
		if name := typeName(decl); isTypeDeclaration(decl) && name != "" {
			visit(decl, prefix+name)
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

// isMainMethod reports whether method is `public static void main(String[])`,
// the entry point `cappu run` looks for (an interface's methods are public).
func isMainMethod(method, owner *compiler.Node) bool {
	md := method.AsMethodDeclaration()
	if md.Name.AsIdentifier().Text != "main" || md.Parameters.Len() != 1 || md.Body == nil ||
		!hasKeyword(md.Modifiers, compiler.StaticKeyword) ||
		!hasKeyword(md.Modifiers, compiler.PublicKeyword) && owner.Kind != compiler.InterfaceDeclaration {
		return false
	}
	if rt := md.ReturnType; rt == nil || rt.Kind != compiler.PrimitiveType || rt.AsPrimitiveType().Keyword != compiler.VoidKeyword {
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

func isTestMethod(method *compiler.Node) bool {
	return annotatedWith(method.AsMethodDeclaration().Modifiers, testAnnotations)
}

// isTestClass reports whether JUnit runs decl as a test class: a concrete
// class that declares a test method or has an @Nested class that is one.
func isTestClass(decl *compiler.Node) bool {
	if decl.Kind != compiler.ClassDeclaration || hasKeyword(decl.AsClassDeclaration().Modifiers, compiler.AbstractKeyword) {
		return false
	}
	for _, m := range declMembers(decl) {
		if m.Kind == compiler.MethodDeclaration && isTestMethod(m) ||
			m.Kind == compiler.ClassDeclaration && annotatedWith(m.AsClassDeclaration().Modifiers, map[string]bool{"Nested": true}) && isTestClass(m) {
			return true
		}
	}
	return false
}
