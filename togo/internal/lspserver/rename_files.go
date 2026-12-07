package lspserver

// Keeping a public top-level class and its file name in sync (nikeee/cappu#91).
// javac wants `public class Foo` in Foo.java (JLS 7.6), so renaming the class
// renames the file (a RenameFile operation, when the client can apply one), and
// renaming the file renames the class (workspace/willRenameFiles).

import (
	"encoding/json"
	"maps"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/lsp"
	"github.com/nikeee/cappu/internal/services"
)

// renameEdits maps each file to the edits renaming the references to symbol
// (as resolveForRename sees them) that keep accepts (nil: all of them).
func (s *Server) renameEdits(symbol *compiler.Symbol, keep func(*compiler.Node) bool, newName string) map[string][]lsp.TextEdit {
	names := compiler.FindReferences(symbol, s.program, s.resolveForRename)
	if keep != nil {
		names = slices.DeleteFunc(names, func(node *compiler.Node) bool { return !keep(node) })
	}
	changes := map[string][]lsp.TextEdit{}
	for _, node := range names {
		loc := s.locationOf(node)
		changes[loc.URI] = append(changes[loc.URI], lsp.TextEdit{Range: loc.Range, NewText: newName})
	}
	return changes
}

// namesake returns the member of a type named like the type, or nil. The
// binder merges every member of that name into it: the constructors, and a
// method, field, enum constant or record component of the type's name.
func namesake(symbol *compiler.Symbol) *compiler.Symbol {
	if symbol == nil || symbol.Flags&compiler.SymbolFlagsType == 0 {
		return nil
	}
	return symbol.Members[symbol.EscapedName]
}

// namesakeUse is what a use of a type's namesake member names.
type namesakeUse int

const (
	// useType: a type, the one the name means there. The lookup of an
	// ambiguous name such as the `Foo` of `Foo.N`, `Foo.this` or `Foo::new` in
	// the type's (or a subtype's) body, or of `import static p.Foo.*`, meets
	// the namesake member before the type.
	useType        namesakeUse = iota
	useConstructor             // a constructor's declaration
	useMethod                  // a method's declaration or a call
	useVariable                // a field, enum constant or record component (and its accessor) named like the type
	useOther                   // none of these, nor a type: a label, a case label, an annotation element
)

func namesakeUseOf(member *compiler.Symbol, identifier *compiler.Node) namesakeUse {
	switch parent := identifier.Parent; {
	case parent.Kind == compiler.ConstructorDeclaration || parent.Kind == compiler.CompactConstructorDeclaration:
		return useConstructor
	case namesTypeOnly(identifier):
		return useType
	case namesMethod(identifier) && !declaresRecordComponent(member):
		return useMethod
	case member.Flags&(compiler.SymbolFlagsField|compiler.SymbolFlagsEnumConstant) != 0:
		return useVariable
	case qualifies(identifier):
		return useType
	}
	return useOther
}

// declaresRecordComponent reports whether member declares a record component:
// the component and its accessor are one member.
func declaresRecordComponent(member *compiler.Symbol) bool {
	return slices.ContainsFunc(member.Declarations, func(declaration *compiler.Node) bool {
		return declaration.Kind == compiler.RecordComponent
	})
}

// qualifies reports whether identifier qualifies another name, as a type may:
// `Foo.N`, `Foo::m`, the `Foo` of `Foo.In` or `import static p.Foo.*`.
func qualifies(identifier *compiler.Node) bool {
	switch parent := identifier.Parent; parent.Kind {
	case compiler.PropertyAccessExpression:
		return parent.AsPropertyAccessExpression().Expression == identifier
	case compiler.MethodReferenceExpression:
		return parent.AsMethodReferenceExpression().Expression == identifier
	case compiler.QualifiedName:
		if parent.AsQualifiedName().Left == identifier {
			return true
		}
		switch outer := parent.Parent; outer.Kind {
		case compiler.QualifiedName:
			return outer.AsQualifiedName().Left == parent
		case compiler.ImportDeclaration:
			return outer.AsImportDeclaration().IsOnDemand
		}
	}
	return false
}

// namesTypeOnly reports whether identifier stands where only a type name may
// (JLS 15.8.4, 15.11.2, 15.13): the qualifier of `Foo.this` and `Foo.super`,
// and the `Foo` of `Foo::new`. Elsewhere a variable of the name wins over the
// type (JLS 6.5.2).
func namesTypeOnly(identifier *compiler.Node) bool {
	switch parent := identifier.Parent; parent.Kind {
	case compiler.ThisExpression:
		return parent.AsThisExpression().Qualifier == identifier
	case compiler.SuperExpression:
		return parent.AsSuperExpression().Qualifier == identifier
	case compiler.MethodReferenceExpression:
		reference := parent.AsMethodReferenceExpression()
		return reference.IsConstructorRef && reference.Expression == identifier
	}
	return false
}

// resolveForRename resolves identifier as a rename sees it: a use of a type's
// namesake member that names a constructor is a use of the type, one that
// names a type a use of the type the name means there, and one that names
// neither the member nor a type (useOther) names nothing. Constructors are not
// inherited (JLS 8.8), so the `Foo` of `Foo.N` in a subclass of a.Foo means
// whichever Foo is in scope there: b.Foo, should the subclass import that
// one. Else the renamed type, and the file renamed after it, would not
// compile.
func (s *Server) resolveForRename(identifier *compiler.Node) *compiler.Symbol {
	symbol := s.checker.ResolveName(identifier)
	if symbol == nil || namesake(symbol.Parent) != symbol {
		return symbol
	}
	switch namesakeUseOf(symbol, identifier) {
	case useConstructor:
		return symbol.Parent
	case useType:
		name := identifier // the Foo of p.Foo names p.Foo
		if parent := identifier.Parent; parent.Kind == compiler.QualifiedName && parent.AsQualifiedName().Right == identifier {
			name = parent
		}
		return compiler.ResolveTypeEntityName(name, identifier, s.program)
	case useOther:
		return nil
	}
	return symbol
}

// renameTarget is what a rename at identifier renames: the symbol it resolves
// to (resolveForRename), and, for the method, field, enum constant or record
// component named like its type, which of the namesake's uses (keep): a method
// rename leaves a field of the name alone, and the other way round. A method
// misread as a constructor (no return type) is not named like the type and
// stays itself.
func (s *Server) renameTarget(identifier *compiler.Node) (*compiler.Symbol, func(*compiler.Node) bool) {
	symbol := s.resolveForRename(identifier)
	if symbol != nil && namesake(symbol.Parent) == symbol {
		use := namesakeUseOf(symbol, identifier)
		return symbol, func(node *compiler.Node) bool { return namesakeUseOf(symbol, node) == use }
	}
	return symbol, nil
}

// namesMethod reports whether identifier is a method's name: in its
// declaration or a call.
func namesMethod(identifier *compiler.Node) bool {
	parent := identifier.Parent
	switch parent.Kind {
	case compiler.MethodDeclaration:
		return parent.AsMethodDeclaration().Name == identifier
	case compiler.PropertyAccessExpression:
		if parent.AsPropertyAccessExpression().Name != identifier {
			return false
		}
		identifier, parent = parent, parent.Parent
	}
	return parent.Kind == compiler.CallExpression && parent.AsCallExpression().Expression == identifier
}

// withFileRename turns a rename's edits into a WorkspaceEdit that also renames
// the file when symbol is the public top-level class of a file named after it
// and the client applies RenameFile operations. The text edits come first:
// they address the old URI, and the client applies documentChanges in order.
// A file already at the new name is never replaced, and the class is not
// renamed without its file either (javac would reject it): the rename fails.
// The RenameFile carries no options (neither overwrite nor ignoreIfExists):
// should a file appear there before the client applies the edit, the client
// reports the failure instead of overwriting that file or silently skipping
// the rename.
func (s *Server) withFileRename(symbol *compiler.Symbol, newName string, changes map[string][]lsp.TextEdit) (any, *lsp.ResponseError) {
	oldURI, ok := publicClassFile(symbol)
	if !s.clientRenamesFiles || !ok || newName == symbol.EscapedName {
		return lsp.WorkspaceEdit{Changes: changes}, nil
	}
	newURI := oldURI[:strings.LastIndex(oldURI, "/")+1] + url.PathEscape(newName) + ".java"
	// A case-only rename on a case-insensitive disk finds the old file itself
	// at the new name: no file in the way.
	if !sameFile(oldURI, newURI) && s.fileExists(newURI) {
		return nil, &lsp.ResponseError{
			Code:    lsp.ErrRequestFailed,
			Message: "Cannot rename " + symbol.EscapedName + " to " + newName + ": " + newName + ".java already exists.",
		}
	}
	var documentChanges []any
	for _, uri := range slices.Sorted(maps.Keys(changes)) {
		var version *int
		if v, open := s.versions[compiler.URI(uri)]; open {
			version = &v
		}
		documentChanges = append(documentChanges, lsp.TextDocumentEdit{
			TextDocument: lsp.OptionalVersionedTextDocumentIdentifier{URI: uri, Version: version},
			Edits:        changes[uri],
		})
	}
	return lsp.WorkspaceEdit{DocumentChanges: append(documentChanges, lsp.RenameFile{
		Kind:   "rename",
		OldURI: oldURI,
		NewURI: newURI,
	})}, nil
}

// sameFile reports whether two file URIs name one file on disk: a case-only
// rename on a case-insensitive file system.
func sameFile(a, b string) bool {
	infoA, errA := os.Stat(string(uriToPath(compiler.URI(a))))
	infoB, errB := os.Stat(string(uriToPath(compiler.URI(b))))
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// publicClassFile returns the URI of the file symbol is the public top-level
// class of, when that file is named after it (Foo.java declaring
// `public class Foo`). A file already named otherwise is left alone.
func publicClassFile(symbol *compiler.Symbol) (string, bool) {
	name := compiler.GetDeclarationNameNode(symbol)
	if name == nil {
		return "", false
	}
	sourceFile := compiler.GetSourceFileOfNode(name)
	uri := sourceFile.AsSourceFile().FileName
	base, ok := javaFileClassName(uri)
	if !ok || services.PublicTopLevelTypeName(sourceFile, base) != name {
		return "", false
	}
	return uri, true
}

// javaFileClassName returns the class name a file:// .java URI is named for
// ("Foo" for file:///p/Foo.java).
func javaFileClassName(uri string) (string, bool) {
	if !strings.HasPrefix(uri, "file://") {
		return "", false
	}
	return strings.CutSuffix(path.Base(string(uriToPath(compiler.URI(uri)))), ".java")
}

// validTypeName reports whether name can name a class: a TypeIdentifier is an
// identifier other than permits, record, sealed, var and yield (JLS 3.8), and
// `_` is a keyword since Java 9.
func validTypeName(name string) bool {
	switch name {
	case "_", "permits", "record", "sealed", "var", "yield":
		return false
	}
	return compiler.IsValidIdentifier(name)
}

// fileExists reports whether there is a file at uri: an open (possibly
// unsaved) document or a file on disk.
func (s *Server) fileExists(uri string) bool {
	if _, open := s.docs[compiler.URI(uri)]; open {
		return true
	}
	_, err := os.Stat(string(uriToPath(compiler.URI(uri))))
	return err == nil
}

// onWillRenameFiles renames the public top-level class of a .java file the
// editor is about to rename: Foo.java -> Bar.java renames `public class Foo` to
// Bar. The client applies the edit before renaming the file, so the edits
// address the old URI. A new name that cannot name a class renames nothing,
// and neither does a folder rename (it lists only the folder).
func (s *Server) onWillRenameFiles(params json.RawMessage) (any, *lsp.ResponseError) {
	p := decode[lsp.RenameFilesParams](params)
	changes := map[string][]lsp.TextEdit{}
	for _, f := range p.Files {
		oldName, okOld := javaFileClassName(f.OldURI)
		newName, okNew := javaFileClassName(f.NewURI)
		if !okOld || !okNew || oldName == newName || !validTypeName(newName) {
			continue
		}
		sourceFile := s.program.GetSourceFile(compiler.URI(f.OldURI))
		if sourceFile == nil { // a file read from disk is keyed by the server's spelling of its URI
			sourceFile = s.program.GetSourceFile(pathToURI(uriToPath(compiler.URI(f.OldURI))))
		}
		if sourceFile == nil {
			continue
		}
		name := services.PublicTopLevelTypeName(sourceFile, oldName)
		if name == nil {
			continue
		}
		symbol := s.checker.ResolveName(name)
		if symbol == nil {
			continue
		}
		for uri, edits := range s.renameEdits(symbol, nil, newName) {
			changes[uri] = append(changes[uri], edits...)
		}
	}
	if len(changes) == 0 {
		return nil, nil
	}
	return lsp.WorkspaceEdit{Changes: changes}, nil
}
