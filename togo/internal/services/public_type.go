package services

import "github.com/nikeee/cappu/internal/compiler"

// PublicTopLevelTypeName returns the name Identifier of the public top-level
// type declaration called name in sourceFile, or nil. javac requires such a
// type to live in a file of the same name (JLS 7.6), so the language server
// renames the type and its file together (nikeee/cappu#91).
func PublicTopLevelTypeName(sourceFile *compiler.Node, name string) *compiler.Node {
	for _, decl := range nodesOf(sourceFile.AsSourceFile().Statements) {
		if !isTypeDeclaration(decl) {
			continue
		}
		id := declName(decl)
		if id == nil || id.AsIdentifier().Text != name {
			continue
		}
		for _, modifier := range nodesOf(declModifiers(decl)) {
			if modifier.Kind == compiler.PublicKeyword {
				return id
			}
		}
	}
	return nil
}
