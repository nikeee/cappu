package services

// Completion provider. Designed to stay useful on incomplete / broken code:
// member completion (`expr.|`) lists the members of the receiver's type when it
// is known and falls back to nothing (never a guess) when it is not; identifier
// completion always offers the names visible in the current scope, which works
// regardless of parse errors because the binder still produced scopes.
// Port of src/services/completions.ts.

import (
	"cmp"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
)

// CompletionItemKind mirrors a subset of LSP CompletionItemKind (numeric values
// match the protocol).
type CompletionItemKind int

const (
	CompletionItemKindMethod        CompletionItemKind = 2
	CompletionItemKindField         CompletionItemKind = 5
	CompletionItemKindVariable      CompletionItemKind = 6
	CompletionItemKindClass         CompletionItemKind = 7
	CompletionItemKindInterface     CompletionItemKind = 8
	CompletionItemKindEnum          CompletionItemKind = 10
	CompletionItemKindSnippet       CompletionItemKind = 15
	CompletionItemKindFile          CompletionItemKind = 17
	CompletionItemKindEnumMember    CompletionItemKind = 20
	CompletionItemKindTypeParameter CompletionItemKind = 25
)

// CompletionItem is one completion suggestion.
type CompletionItem struct {
	Label string
	Kind  CompletionItemKind
	// Deprecated is true when the symbol carries a @Deprecated annotation
	// (client renders it struck out).
	Deprecated bool
	// Detail is what the label names: a method's signature, the type of a
	// variable, field or enum constant, a type's qualified name.
	Detail string
	// Documentation is the declaration's Javadoc, cleaned.
	Documentation string
	// Snippet, when set, is inserted in place of the label, in LSP snippet
	// syntax: a method's call with a placeholder per parameter, or a template.
	Snippet string
	// SortText orders the list: the names whose type fits where the
	// completion goes, then the other names, then the types that need an
	// import; by name within each, a method's overloads in declaration order.
	SortText string
	// AdditionalChanges add the import a type from another package needs.
	AdditionalChanges []TextChange
}

// CompletionList is the answer to a completion request. Incomplete marks a
// list that leaves out what only a typed prefix selects (the types to
// import), so the client asks again once a prefix is typed.
type CompletionList struct {
	Items      []CompletionItem
	Incomplete bool
}

func completionKind(flags compiler.SymbolFlags) CompletionItemKind {
	switch {
	case flags&(compiler.SymbolFlagsClass|compiler.SymbolFlagsRecord|compiler.SymbolFlagsAnnotation) != 0:
		return CompletionItemKindClass
	case flags&compiler.SymbolFlagsInterface != 0:
		return CompletionItemKindInterface
	case flags&compiler.SymbolFlagsEnum != 0:
		return CompletionItemKindEnum
	case flags&(compiler.SymbolFlagsMethod|compiler.SymbolFlagsConstructor) != 0:
		return CompletionItemKindMethod
	case flags&compiler.SymbolFlagsField != 0:
		return CompletionItemKindField
	case flags&compiler.SymbolFlagsEnumConstant != 0:
		return CompletionItemKindEnumMember
	case flags&compiler.SymbolFlagsTypeParameter != 0:
		return CompletionItemKindTypeParameter
	default:
		return CompletionItemKindVariable
	}
}

// orderedSymbols accumulates name->symbol with first-wins semantics and stable
// insertion order (matching the TS Map). inherited holds, for a method name,
// the methods of the name a type's supertypes add (see gatherTypeMembers).
type orderedSymbols struct {
	names     []string
	byKey     map[string]*compiler.Symbol
	inherited map[string][]*compiler.Node
}

func newOrderedSymbols() *orderedSymbols {
	return &orderedSymbols{byKey: map[string]*compiler.Symbol{}, inherited: map[string][]*compiler.Node{}}
}

func (o *orderedSymbols) set(name string, symbol *compiler.Symbol) {
	if _, ok := o.byKey[name]; ok {
		return
	}
	o.byKey[name] = symbol
	o.names = append(o.names, name)
}

func (o *orderedSymbols) items(ctx completionContext) []CompletionItem {
	out := make([]CompletionItem, 0, len(o.names))
	for _, name := range o.names {
		out = append(out, ctx.symbolItems(name, o.byKey[name], o.inherited[name])...)
	}
	return out
}

// The ranks SortText starts with.
const (
	rankExpected = iota // a name whose type fits where the completion goes
	rankVisible         // any other name in scope, and the templates
	rankImport          // a type that needs an import
)

func sortText(rank int, label, tiebreak string) string {
	return strconv.Itoa(rank) + strings.ToLower(label) + " " + tiebreak
}

// completionContext is what an item depends on besides its symbol.
type completionContext struct {
	program *compiler.Program
	checker *compiler.Checker
	// expected is the type the completed expression must have, or nil.
	expected *compiler.Type
	// call is set where a method's name starts a call: no "(" follows and
	// no "::" precedes it.
	call bool
}

func (ctx completionContext) rank(t *compiler.Type) int {
	if ctx.expected != nil && t != nil && t.Kind != compiler.TypeKindError && !isVoid(t) &&
		ctx.checker.IsAssignableTo(t, ctx.expected) {
		return rankExpected
	}
	return rankVisible
}

func isVoid(t *compiler.Type) bool { return t.Kind == compiler.TypeKindPrimitive && t.Name == "void" }

const valueFlags = compiler.SymbolFlagsField | compiler.SymbolFlagsEnumConstant |
	compiler.SymbolFlagsParameter | compiler.SymbolFlagsLocalVariable

// symbolItems renders a symbol: a method as one item per overload (its own,
// then the inherited ones it does not override), anything else as one item.
func (ctx completionContext) symbolItems(name string, symbol *compiler.Symbol, inherited []*compiler.Node) []CompletionItem {
	_, deprecated := compiler.SymbolDeprecation(symbol)
	kind := completionKind(symbol.Flags)
	var out []CompletionItem
	if kind == CompletionItemKindMethod {
		type method struct {
			owner  *compiler.Node // the declaring type
			params []string
		}
		var kept []method
	declarations:
		for _, d := range slices.Concat(symbol.Declarations, inherited) {
			if d.Kind != compiler.MethodDeclaration {
				continue
			}
			params := parameterTypes(ctx.checker, d)
			for _, k := range kept {
				if k.owner != d.Parent && ctx.overrides(k.owner, d.Parent, k.params, params) {
					continue declarations
				}
			}
			kept = append(kept, method{d.Parent, params})
			_, overloadDeprecated := compiler.ReadDeprecation(d)
			md := d.AsMethodDeclaration()
			signature, _ := ctx.checker.SignatureOfDeclaration(d)
			var returns *compiler.Type
			if md.ReturnType != nil {
				returns = ctx.checker.ResolveType(md.ReturnType, d)
			}
			item := CompletionItem{
				Label: name, Kind: kind, Deprecated: overloadDeprecated, Detail: signature,
				Documentation: documentation(ctx.checker, d),
				SortText:      sortText(ctx.rank(returns), name, fmt.Sprintf("%04d", len(out))),
			}
			if ctx.call {
				item.Snippet = callSnippet(name, md)
			}
			out = append(out, item)
		}
		if len(out) > 0 {
			return out
		}
	}
	item := CompletionItem{Label: name, Kind: kind, Deprecated: deprecated, Documentation: documentation(ctx.checker, symbolDeclaration(symbol))}
	var value *compiler.Type
	switch {
	case symbol.Flags&typeFlags != 0:
		item.Detail = qualifiedName(symbol)
	case symbol.Flags&valueFlags != 0:
		if t := ctx.checker.TypeStringOfSymbol(symbol); t != "<error>" {
			item.Detail = t
		}
		value = ctx.checker.GetTypeOfSymbol(symbol)
	}
	item.SortText = sortText(ctx.rank(value), name, "")
	return []CompletionItem{item}
}

// documentation is a declaration's Javadoc. A field's stands before the
// field declaration, so its first declarator takes it from there.
func documentation(checker *compiler.Checker, declaration *compiler.Node) string {
	if declaration == nil {
		return ""
	}
	if parent := declaration.Parent; declaration.Kind == compiler.VariableDeclarator && parent != nil &&
		parent.Kind == compiler.FieldDeclaration && parent.AsFieldDeclaration().Declarators.Nodes[0] == declaration {
		declaration = parent
	}
	doc, _ := checker.GetDocumentationOfNode(declaration)
	return doc
}

// qualifiedName is a type's name behind its package and enclosing types.
func qualifiedName(symbol *compiler.Symbol) string {
	name := symbol.EscapedName
	for p := symbol.Parent; p != nil && p.EscapedName != "" && p.Flags&(typeFlags|compiler.SymbolFlagsPackage) != 0; p = p.Parent {
		name = p.EscapedName + "." + name
	}
	return name
}

var snippetEscaper = strings.NewReplacer(`\`, `\\`, `$`, `\$`, `}`, `\}`)

// callSnippet calls the method with a placeholder per parameter, named like
// the parameter: add(${1:a}, ${2:b}).
func callSnippet(name string, method *compiler.MethodDeclarationData) string {
	var params []string
	if method.Parameters != nil {
		for i, p := range method.Parameters.Nodes {
			label := "arg" + strconv.Itoa(i)
			if n := p.AsParameter().Name; n != nil {
				label = n.AsIdentifier().Text
			}
			params = append(params, "${"+strconv.Itoa(i+1)+":"+snippetEscaper.Replace(label)+"}")
		}
	}
	return snippetEscaper.Replace(name) + "(" + strings.Join(params, ", ") + ")"
}

// parameterTypes are a method's parameter types without type arguments
// (java.lang.String[], int): a type variable of the method as its erasure, a
// type variable of a type as "?" and an unresolved type as "" (?[], []).
func parameterTypes(checker *compiler.Checker, method *compiler.Node) []string {
	var out []string
	for _, p := range nodesOf(method.AsMethodDeclaration().Parameters) {
		pd := p.AsParameter()
		name := ""
		if pd.Type != nil {
			name = rawTypeName(checker, checker.ResolveType(pd.Type, method), 0)
		}
		dims := pd.ArrayRankAfterName
		if pd.IsVarArgs {
			dims++
		}
		out = append(out, name+strings.Repeat("[]", dims))
	}
	return out
}

// rawTypeName is t without type arguments, as parameterTypes has it; depth
// stops a cycle of method type variables bounding each other.
func rawTypeName(checker *compiler.Checker, t *compiler.Type, depth int) string {
	switch t.Kind {
	case compiler.TypeKindPrimitive:
		return t.Name
	case compiler.TypeKindClass:
		return qualifiedName(t.Symbol)
	case compiler.TypeKindArray:
		if element := rawTypeName(checker, t.ElementType, depth); element != "" {
			return element + "[]"
		}
	case compiler.TypeKindTypeVariable:
		if len(t.Symbol.Declarations) == 0 {
			return ""
		}
		parameter := t.Symbol.Declarations[0]
		if parameter.Kind != compiler.TypeParameter || parameter.Parent == nil || parameter.Parent.Kind != compiler.MethodDeclaration {
			return "?"
		}
		// erased to its leftmost bound (JLS 4.6)
		bounds := nodesOf(parameter.AsTypeParameter().Constraint)
		if len(bounds) == 0 {
			return "java.lang.Object"
		}
		if depth < 8 {
			return rawTypeName(checker, checker.ResolveType(bounds[0], parameter.Parent), depth+1)
		}
	}
	return ""
}

// overrides reports whether the method of keptOwner with the parameter types
// sub overrides or implements the method of owner with super, which then is
// no member of its own (JLS 8.4.8): the types are the same and resolved, a
// method of a class implements an interface's that way too. A subtype's
// method also overrides one with a type variable of its type where it has a
// reference type: completion does not substitute type arguments, so String's
// compareTo(String) overrides Comparable's compareTo(T), but put(int) does
// not override Box<T>'s put(T).
func (ctx completionContext) overrides(keptOwner, owner *compiler.Node, sub, super []string) bool {
	if len(sub) != len(super) {
		return false
	}
	same := true
	for i := range sub {
		if strings.TrimRight(sub[i], "[]") == "" || strings.TrimRight(super[i], "[]") == "" {
			return false
		}
		same = same && sub[i] == super[i] && !strings.HasPrefix(sub[i], "?")
	}
	if same {
		return true
	}
	if keptOwner.Symbol == nil || owner.Symbol == nil || !isCatchSubtype(keptOwner.Symbol, owner.Symbol, ctx.program) {
		return false
	}
	for i := range sub {
		if sub[i] == super[i] {
			continue
		}
		dims := strings.TrimPrefix(super[i], "?")
		if dims == super[i] || !strings.HasSuffix(sub[i], dims) || primitiveTypeNames[strings.TrimSuffix(sub[i], dims)] {
			return false
		}
	}
	return true
}

var primitiveTypeNames = map[string]bool{
	"boolean": true, "byte": true, "char": true, "short": true, "int": true, "long": true, "float": true, "double": true,
}

// templates are snippets for common code, offered by where they can stand.
var (
	statementTemplates = []CompletionItem{
		{Label: "sout", Detail: "System.out.println", Snippet: "System.out.println($0);"},
		{Label: "fori", Detail: "for loop over an index", Snippet: "for (int ${1:i} = 0; ${1:i} < ${2:n}; ${1:i}++) {\n\t$0\n}"},
		{Label: "foreach", Detail: "for loop over the elements", Snippet: "for (${1:var} ${2:item} : ${3:items}) {\n\t$0\n}"},
		{Label: "try", Detail: "try/catch", Snippet: "try {\n\t$0\n} catch (${1:Exception} ${2:e}) {\n}"},
	}
	mainTemplate = CompletionItem{Label: "main", Detail: "main method", Snippet: "public static void main(String[] args) {\n\t$0\n}"}
)

func templateItems(templates []CompletionItem) []CompletionItem {
	out := make([]CompletionItem, len(templates))
	for i, t := range templates {
		t.Kind = CompletionItemKindSnippet
		t.SortText = sortText(rankVisible, t.Label, "")
		out[i] = t
	}
	return out
}

// prevNonSpace is the last byte before offset that is no whitespace, 0 at
// the start of the text.
func prevNonSpace(text string, offset int) byte {
	for i := offset - 1; i >= 0; i-- {
		if !isSpace(text[i]) {
			return text[i]
		}
	}
	return 0
}

// atStatementStart reports whether a statement can start where the word
// being typed is: node is that word, an expression statement of its own, or,
// with nothing typed, the block itself after a `{`, `}` or `;`.
func atStatementStart(node *compiler.Node, text string, wordStart int) bool {
	if node.Kind == compiler.Identifier {
		p := node.Parent
		return p != nil && p.Kind == compiler.ExpressionStatement && p.AsExpressionStatement().Expression == node
	}
	return node.Kind == compiler.Block && strings.IndexByte("{};", prevNonSpace(text, wordStart)) >= 0
}

// memberStart is atStatementStart for a member: the type a member can start
// in where the word being typed is, else nil. The word is the type of a
// field declaration of nothing else (its one declarator has no name), or
// with nothing typed, the cursor is in the type's body after a `{`, `}` or
// `;`.
func memberStart(node *compiler.Node, text string, wordStart int) *compiler.Node {
	if node.Kind == compiler.Identifier {
		ref := node.Parent
		if ref == nil || ref.Kind != compiler.TypeReference || ref.Parent == nil || ref.Parent.Kind != compiler.FieldDeclaration {
			return nil
		}
		field := ref.Parent.AsFieldDeclaration()
		nameless := field.Declarators.Len() == 0 || field.Declarators.Len() == 1 && field.Declarators.Nodes[0].Pos == field.Declarators.Nodes[0].End
		if owner := ref.Parent.Parent; field.Type == ref && field.Modifiers.Len() == 0 && nameless && completionsIsTypeDeclaration(owner.Kind) {
			return owner
		}
		return nil
	}
	if completionsIsTypeDeclaration(node.Kind) && strings.IndexByte("{};", prevNonSpace(text, wordStart)) >= 0 {
		return node
	}
	return nil
}

// declaresMain reports whether a type declares a main(String[]) already.
func declaresMain(checker *compiler.Checker, decl *compiler.Node) bool {
	for _, m := range declMembers(decl) {
		if m.Kind == compiler.MethodDeclaration && m.AsMethodDeclaration().Name.AsIdentifier().Text == "main" &&
			slices.Equal(parameterTypes(checker, m), []string{"java.lang.String[]"}) {
			return true
		}
	}
	return false
}

// inCommentOrLiteral reports whether offset lies in a comment or in a
// string, character or text block literal: in text, not in code.
func inCommentOrLiteral(text string, offset int) bool {
	scanner := compiler.NewScanner(text, nil)
	for {
		kind := scanner.Scan()
		start := scanner.TokenStart()
		// the comments before the token
		for p := scanner.TokenFullStart(); p < start && p < offset; p++ {
			rest := text[p:start]
			end, closer := start, 0 // the comment's text ends at end, its closer is closer long
			switch {
			case strings.HasPrefix(rest, "//"):
				if i := strings.IndexAny(rest, "\r\n"); i >= 0 {
					end = p + i
				}
			case strings.HasPrefix(rest, "/*"):
				if i := strings.Index(rest[2:], "*/"); i >= 0 {
					end, closer = p+2+i, 2
				}
			default:
				continue
			}
			if offset >= p+2 && offset <= end {
				return true
			}
			p = end + closer - 1
		}
		if kind == compiler.EndOfFileToken || start >= offset {
			return false
		}
		switch kind {
		case compiler.StringLiteral, compiler.CharacterLiteral, compiler.TextBlockLiteral:
			end := scanner.TokenEnd()
			if offset > start && (offset < end || offset == end && scanner.TokenFlags()&compiler.Unterminated != 0) {
				return true
			}
		}
	}
}

// expectedType is the type the completed expression must have, or nil: a
// variable's declared type for its initializer, the left side's for the
// right side of an assignment, the method's return type for a return value.
// e is the expression being completed and context its parent; with nothing
// typed, e is nil and context the node before the cursor.
func expectedType(checker *compiler.Checker, e, context *compiler.Node, after byte) *compiler.Type {
	var t *compiler.Type
	switch context.Kind {
	case compiler.VariableDeclarator:
		if d := context.AsVariableDeclarator(); context.Symbol != nil && (e == nil && after == '=' || e != nil && d.Initializer == e) {
			t = checker.GetTypeOfSymbol(context.Symbol)
		}
	case compiler.AssignmentExpression:
		if a := context.AsAssignmentExpression(); a.OperatorToken == compiler.EqualsToken && (e == nil && after == '=' || e != nil && a.Right == e) {
			t = checker.GetTypeOfExpression(a.Left)
		}
	case compiler.ReturnStatement:
		if e == nil || context.AsReturnStatement().Expression == e {
			t = returnTypeOf(checker, context)
		}
	}
	if t == nil || t.Kind == compiler.TypeKindError || isVoid(t) {
		return nil
	}
	return t
}

// returnTypeOf is the return type of the method a return statement is in,
// nil in a lambda.
func returnTypeOf(checker *compiler.Checker, statement *compiler.Node) *compiler.Type {
	for n := statement.Parent; n != nil; n = n.Parent {
		switch n.Kind {
		case compiler.MethodDeclaration:
			if rt := n.AsMethodDeclaration().ReturnType; rt != nil {
				return checker.ResolveType(rt, n)
			}
			return nil
		case compiler.LambdaExpression, compiler.ConstructorDeclaration, compiler.InitializerBlock:
			return nil
		}
	}
	return nil
}

func inImportOrPackage(node *compiler.Node) bool {
	for n := node; n != nil; n = n.Parent {
		if n.Kind == compiler.ImportDeclaration || n.Kind == compiler.PackageDeclaration {
			return true
		}
	}
	return false
}

// maxTypesToImport caps the types to import in one list.
const maxTypesToImport = 100

// importableTypes are the public types of other packages whose simple name
// starts with prefix (ignoring case) and is no type in scope yet, each with
// the import it needs: the first maxTypesToImport by name, the exact matches
// first, capped reports whether there were more.
func importableTypes(program *compiler.Program, checker *compiler.Checker, sourceFile *compiler.SourceFileData, prefix string, visible *orderedSymbols) (items []CompletionItem, capped bool) {
	index := program.GetGlobalIndex()
	here := filePackage(sourceFile)
	var fqns []string
	for _, fqn := range index.GetAllTypeFqns() {
		name := string(fqn)
		pkg := packageOf(name)
		simple := name[len(pkg)+1:]
		if pkg == "" || pkg == here || pkg == "java.lang" || len(simple) < len(prefix) || !strings.EqualFold(simple[:len(prefix)], prefix) {
			continue
		}
		if v, ok := visible.byKey[simple]; ok && v.Flags&(typeFlags|compiler.SymbolFlagsTypeParameter) != 0 {
			continue
		}
		if !isPublicType(index.GetType(fqn)) {
			continue
		}
		fqns = append(fqns, name)
	}
	simpleName := func(fqn string) string { return fqn[strings.LastIndex(fqn, ".")+1:] }
	// exact matches (ignoring case) first, so the cap never drops them
	rank := func(fqn string) int {
		if strings.EqualFold(simpleName(fqn), prefix) {
			return 0
		}
		return 1
	}
	slices.SortFunc(fqns, func(a, b string) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), strings.Compare(simpleName(a), simpleName(b)), strings.Compare(a, b))
	})
	if len(fqns) > maxTypesToImport {
		fqns, capped = fqns[:maxTypesToImport], true
	}
	out := make([]CompletionItem, 0, len(fqns))
	for _, fqn := range fqns {
		symbol := index.GetType(compiler.Fqn(fqn))
		simple := simpleName(fqn)
		_, deprecated := compiler.SymbolDeprecation(symbol)
		out = append(out, CompletionItem{
			Label: simple, Kind: completionKind(symbol.Flags), Deprecated: deprecated, Detail: fqn,
			Documentation:     documentation(checker, symbolDeclaration(symbol)),
			SortText:          sortText(rankImport, simple, fqn),
			AdditionalChanges: []TextChange{importInsertion(sourceFile, "import "+fqn+";")},
		})
	}
	return out, capped
}

func isExpressionKind(kind compiler.SyntaxKind) bool {
	return kind == compiler.Identifier || (kind >= compiler.FirstExpression && kind <= compiler.LastExpression)
}

func completionsIsTypeDeclaration(kind compiler.SyntaxKind) bool {
	switch kind {
	case compiler.ClassDeclaration, compiler.InterfaceDeclaration, compiler.EnumDeclaration,
		compiler.AnnotationTypeDeclaration, compiler.RecordDeclaration:
		return true
	default:
		return false
	}
}

// gatherTypeMembers adds the members of a type and its supertypes to into,
// the type's first. A method name of the type gets the supertypes' methods
// of the name as inherited too; not so the names into has already, which an
// enclosing scope cannot overload (JLS 15.12.1).
func gatherTypeMembers(typeSymbol *compiler.Symbol, program *compiler.Program, into *orderedSymbols, includeTypeParameters bool) {
	members := newOrderedSymbols()
	seen := map[*compiler.Symbol]bool{}
	var gather func(typeSymbol *compiler.Symbol)
	gather = func(typeSymbol *compiler.Symbol) {
		if seen[typeSymbol] {
			return
		}
		seen[typeSymbol] = true
		for _, name := range typeSymbol.Members.OrderedKeys() {
			symbol := typeSymbol.Members[name]
			if !includeTypeParameters && symbol.Flags&compiler.SymbolFlagsTypeParameter != 0 {
				continue
			}
			if symbol.Flags&compiler.SymbolFlagsConstructor != 0 {
				continue
			}
			if first, ok := members.byKey[name]; ok && first != symbol && first.Flags&symbol.Flags&compiler.SymbolFlagsMethod != 0 {
				for _, d := range symbol.Declarations {
					// a private method is not inherited (JLS 8.2)
					if d.Kind != compiler.MethodDeclaration || !hasKeyword(d.AsMethodDeclaration().Modifiers, compiler.PrivateKeyword) {
						members.inherited[name] = append(members.inherited[name], d)
					}
				}
			}
			members.set(name, symbol)
		}
		for _, superSymbol := range compiler.GetDirectSuperTypeSymbols(typeSymbol, program) {
			gather(superSymbol)
		}
	}
	gather(typeSymbol)
	for _, name := range members.names {
		if _, ok := into.byKey[name]; !ok {
			into.set(name, members.byKey[name])
			into.inherited[name] = members.inherited[name]
		}
	}
}

func addAll(table compiler.SymbolTable, into *orderedSymbols) {
	for _, name := range table.OrderedKeys() {
		into.set(name, table[name])
	}
}

func collectScopeSymbols(node *compiler.Node, program *compiler.Program) *orderedSymbols {
	result := newOrderedSymbols()
	current := node
	for current != nil {
		if current.Symbol != nil && current.Symbol.Members != nil && completionsIsTypeDeclaration(current.Kind) {
			gatherTypeMembers(current.Symbol, program, result, true)
		} else {
			addAll(current.Locals, result)
		}
		current = current.Parent
	}
	sourceFile := compiler.GetSourceFileOfNode(node).AsSourceFile()
	index := program.GetGlobalIndex()
	pkg := compiler.PackageName("")
	if sourceFile.PackageDeclaration != nil {
		pkg = compiler.PackageName(compiler.EntityNameToString(sourceFile.PackageDeclaration.AsPackageDeclaration().Name))
	}
	addAll(index.GetPackageTypes(pkg), result)
	addAll(index.GetPackageTypes("java.lang"), result)
	for _, imp := range sourceFile.Imports.Nodes {
		d := imp.AsImportDeclaration()
		if d.IsStatic {
			continue
		}
		if d.IsOnDemand {
			addAll(index.GetPackageTypes(compiler.PackageName(compiler.EntityNameToString(d.Name))), result)
		} else {
			fqn := compiler.EntityNameToString(d.Name)
			if t := index.GetType(compiler.Fqn(fqn)); t != nil {
				result.set(fqn[strings.LastIndex(fqn, ".")+1:], t)
			}
		}
	}
	return result
}

// --- classpath-resource completion -------------------------------------------

var resourceMethods = map[string]bool{"getResource": true, "getResourceAsStream": true}

func enclosingStringLiteral(node *compiler.Node) *compiler.Node {
	if node != nil && node.Kind == compiler.StringLiteral {
		return node
	}
	return nil
}

func isResourceArgument(str *compiler.Node) bool {
	call := str.Parent
	if call == nil || call.Kind != compiler.CallExpression {
		return false
	}
	callee := call.AsCallExpression().Expression
	return callee.Kind == compiler.PropertyAccessExpression &&
		resourceMethods[callee.AsPropertyAccessExpression().Name.AsIdentifier().Text]
}

func classpathResources(cfg *config.Config) []CompletionItem {
	seen := map[string]bool{}
	for _, root := range cfg.CompilerOptions.ResourcePaths {
		base := cfg.ResolvePath(root)
		_ = filepath.WalkDir(base, func(path string, dEntry fs.DirEntry, err error) error {
			if err != nil || dEntry.IsDir() {
				return nil
			}
			rel, rerr := filepath.Rel(base, path)
			if rerr != nil {
				return nil
			}
			seen["/"+filepath.ToSlash(rel)] = true
			return nil
		})
	}
	var labels []string
	for label := range seen {
		labels = append(labels, label)
	}
	slices.Sort(labels)
	out := make([]CompletionItem, 0, len(labels))
	for _, label := range labels {
		out = append(out, CompletionItem{Label: label, Kind: CompletionItemKindFile})
	}
	return out
}

// --- entry point -------------------------------------------------------------

func isIdentChar(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

// GetCompletions returns completions at an offset. cfg (may be nil) enables the
// classpath-resource completion inside getResource(AsStream) strings.
func GetCompletions(program *compiler.Program, checker *compiler.Checker, sourceFile *compiler.Node, offset int, cfg *config.Config) CompletionList {
	data := sourceFile.AsSourceFile()
	text := data.Text

	if cfg != nil {
		back := offset - 1
		if back < 0 {
			back = 0
		}
		str := enclosingStringLiteral(compiler.GetNodeAtPosition(sourceFile, back))
		if str != nil && isResourceArgument(str) {
			return CompletionList{Items: classpathResources(cfg)}
		}
	}
	// in a comment or a literal, no code at all: not even after a dot
	if inCommentOrLiteral(text, offset) {
		return CompletionList{}
	}

	wordStart := offset
	for wordStart > 0 && isIdentChar(text[wordStart-1]) {
		wordStart--
	}
	wordEnd := offset
	for wordEnd < len(text) && isIdentChar(text[wordEnd]) {
		wordEnd++
	}
	next := wordEnd
	for next < len(text) && isSpace(text[next]) {
		next++
	}
	i := wordStart - 1
	for i >= 0 && isSpace(text[i]) {
		i--
	}
	ctx := completionContext{program: program, checker: checker, call: (next >= len(text) || text[next] != '(') && (i < 1 || text[i-1:i+1] != "::")}

	if i >= 0 && text[i] == '.' {
		dot := i
		if dot == 0 {
			return CompletionList{}
		}
		expr := compiler.GetNodeAtPosition(sourceFile, dot-1)
		for expr.Parent != nil && expr.Parent.End == dot && isExpressionKind(expr.Parent.Kind) {
			expr = expr.Parent
		}
		typ := checker.GetTypeOfExpression(expr)
		if typ.Kind != compiler.TypeKindClass {
			return CompletionList{}
		}
		if access := expr.Parent; access != nil && access.Kind == compiler.PropertyAccessExpression && access.AsPropertyAccessExpression().Expression == expr {
			ctx.expected = expectedType(checker, access, access.Parent, 0)
		}
		members := newOrderedSymbols()
		gatherTypeMembers(typ.Symbol, program, members, false)
		return CompletionList{Items: members.items(ctx)}
	}

	back := offset - 1
	if back < 0 {
		back = 0
	}
	node := compiler.GetNodeAtPosition(sourceFile, back)
	switch {
	case node.Kind == compiler.Identifier && node.Parent != nil:
		ctx.expected = expectedType(checker, node, node.Parent, 0)
	case wordStart == offset && i >= 0:
		ctx.expected = expectedType(checker, nil, compiler.GetNodeAtPosition(sourceFile, i), text[i])
	}
	visible := collectScopeSymbols(node, program)
	list := CompletionList{Items: visible.items(ctx)}
	if atStatementStart(node, text, wordStart) {
		var release *int
		if cfg != nil {
			release = cfg.CompilerOptions.Release
		}
		for _, t := range templateItems(statementTemplates) {
			// foreach declares its variable with var
			if t.Label != "foreach" || NewLanguageFeatures(release).SupportsVar {
				list.Items = append(list.Items, t)
			}
		}
	}
	if owner := memberStart(node, text, wordStart); owner != nil && owner.Kind != compiler.AnnotationTypeDeclaration && !declaresMain(checker, owner) {
		list.Items = append(list.Items, templateItems([]CompletionItem{mainTemplate})...)
	}
	if !inImportOrPackage(node) {
		if wordStart == offset {
			list.Incomplete = true
		} else {
			types, capped := importableTypes(program, checker, data, text[wordStart:offset], visible)
			list.Items = append(list.Items, types...)
			list.Incomplete = capped
		}
	}
	return list
}
