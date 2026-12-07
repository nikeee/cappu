package compiler

// Concrete AST node payloads, factory constructors and forEachChild methods.
// Field names and child order mirror src/compiler/types.ts so traversal order
// matches the Node build. This is the foundational set the early grammar needs;
// remaining kinds are added as the parser reaches them. Port of the node
// interfaces in types.ts + their forEachChild in parser.ts.

// tokenData backs leaf token nodes (EOF, punctuation/keyword tokens parsed as
// nodes); they have no children.
type tokenData struct{}

func (tokenData) forEachChild(Visitor) bool { return false }

func (f *NodeFactory) newToken(kind SyntaxKind) *Node { return f.newNode(kind, tokenData{}) }

// --- names -------------------------------------------------------------------

// IdentifierData is an Identifier's payload.
type IdentifierData struct{ Text string }

func (d *IdentifierData) forEachChild(Visitor) bool { return false }

func (f *NodeFactory) NewIdentifier(text string) *Node {
	return f.newNode(Identifier, &IdentifierData{Text: text})
}

// AsIdentifier recovers the Identifier payload.
func (n *Node) AsIdentifier() *IdentifierData { return n.data.(*IdentifierData) }

// QualifiedNameData is "left.right" (an EntityName).
type QualifiedNameData struct {
	Left  *Node // EntityName
	Right *Node // Identifier
}

func (d *QualifiedNameData) forEachChild(v Visitor) bool {
	return visit(v, d.Left) || visit(v, d.Right)
}

func (f *NodeFactory) NewQualifiedName(left, right *Node) *Node {
	return f.newNode(QualifiedName, &QualifiedNameData{Left: left, Right: right})
}

func (n *Node) AsQualifiedName() *QualifiedNameData { return n.data.(*QualifiedNameData) }

// --- type nodes --------------------------------------------------------------

// PrimitiveTypeData carries the primitive keyword kind (IntKeyword, ...).
// Annotations are SE8 type-use annotations written before the type (nikeee/cappu#25).
type PrimitiveTypeData struct {
	Keyword     SyntaxKind
	Annotations *NodeArray
}

func (d *PrimitiveTypeData) forEachChild(Visitor) bool { return false }

func (f *NodeFactory) NewPrimitiveType(keyword SyntaxKind) *Node {
	return f.newNode(PrimitiveType, &PrimitiveTypeData{Keyword: keyword})
}

func (n *Node) AsPrimitiveType() *PrimitiveTypeData { return n.data.(*PrimitiveTypeData) }

// VarTypeData is the SE10 inferred 'var' type (no children).
type VarTypeData struct{}

func (d *VarTypeData) forEachChild(Visitor) bool { return false }

func (f *NodeFactory) NewVarType() *Node { return f.newNode(VarType, &VarTypeData{}) }

// TypeReferenceData is a named type with optional type arguments.
// Annotations are SE8 type-use annotations written before the type (nikeee/cappu#25).
type TypeReferenceData struct {
	TypeName      *Node      // EntityName
	TypeArguments *NodeArray // TypeNode | WildcardType
	Annotations   *NodeArray
	// Verbatim marks a type whose source spelling carries syntax the AST does
	// not model: JSR-308 annotations on an array dimension (`String @A []`) or
	// on a qualified segment (`Outer.@A Inner`), and type arguments on a
	// non-final segment (`Outer<Number>.Inner`). Those are dropped - the name is
	// flattened and the type resolves like the plain dotted form - so the
	// formatter prints the source slice instead of rebuilding the type.
	Verbatim bool
}

func (d *TypeReferenceData) forEachChild(v Visitor) bool {
	return visit(v, d.TypeName) || visitNodes(v, d.TypeArguments)
}

func (f *NodeFactory) NewTypeReference(typeName *Node, typeArguments *NodeArray) *Node {
	return f.newNode(TypeReference, &TypeReferenceData{TypeName: typeName, TypeArguments: typeArguments})
}

func (n *Node) AsTypeReference() *TypeReferenceData { return n.data.(*TypeReferenceData) }

// ArrayTypeData is `elementType[]`.
type ArrayTypeData struct {
	ElementType *Node
	// See TypeReferenceData.Verbatim (annotated array dimensions land here).
	Verbatim bool
}

func (d *ArrayTypeData) forEachChild(v Visitor) bool { return visit(v, d.ElementType) }

func (f *NodeFactory) NewArrayType(elementType *Node) *Node {
	return f.newNode(ArrayType, &ArrayTypeData{ElementType: elementType})
}

func (n *Node) AsArrayType() *ArrayTypeData { return n.data.(*ArrayTypeData) }

// WildcardTypeData is `?`, `? extends T` or `? super T`.
type WildcardTypeData struct {
	HasExtends bool
	HasSuper   bool
	Type       *Node // optional
	// Verbatim is set when JSR-308 annotations precede the `?` (`List<@A ?>`),
	// which the node does not model - the formatter prints the source slice.
	Verbatim bool
}

func (d *WildcardTypeData) forEachChild(v Visitor) bool { return visit(v, d.Type) }

func (f *NodeFactory) NewWildcardType(hasExtends, hasSuper bool, typ *Node) *Node {
	return f.newNode(WildcardType, &WildcardTypeData{HasExtends: hasExtends, HasSuper: hasSuper, Type: typ})
}

func (n *Node) AsWildcardType() *WildcardTypeData { return n.data.(*WildcardTypeData) }

// TypeParameterData is `<@A T extends X & Y>`.
type TypeParameterData struct {
	Annotations *NodeArray
	Name        *Node      // Identifier
	Constraint  *NodeArray // bounds (TypeNode), optional
}

func (d *TypeParameterData) forEachChild(v Visitor) bool {
	return visitNodes(v, d.Annotations) || visit(v, d.Name) || visitNodes(v, d.Constraint)
}

func (f *NodeFactory) NewTypeParameter(annotations *NodeArray, name *Node, constraint *NodeArray) *Node {
	return f.newNode(TypeParameter, &TypeParameterData{Annotations: annotations, Name: name, Constraint: constraint})
}

func (n *Node) AsTypeParameter() *TypeParameterData { return n.data.(*TypeParameterData) }

// --- annotations -------------------------------------------------------------

// AnnotationData is `@TypeName(args?)`.
type AnnotationData struct {
	TypeName *Node      // EntityName
	Args     *NodeArray // AnnotationArgument, optional
}

func (d *AnnotationData) forEachChild(v Visitor) bool {
	return visit(v, d.TypeName) || visitNodes(v, d.Args)
}

func (f *NodeFactory) NewAnnotation(typeName *Node, args *NodeArray) *Node {
	return f.newNode(Annotation, &AnnotationData{TypeName: typeName, Args: args})
}

func (n *Node) AsAnnotation() *AnnotationData { return n.data.(*AnnotationData) }

// AnnotationArgumentData is one `name = value` pair (or a bare value for the
// single-element form).
type AnnotationArgumentData struct {
	Name  *Node // Identifier, optional
	Value *Node
}

func (d *AnnotationArgumentData) forEachChild(v Visitor) bool {
	return visit(v, d.Name) || visit(v, d.Value)
}

func (f *NodeFactory) NewAnnotationArgument(name, value *Node) *Node {
	return f.newNode(AnnotationArgument, &AnnotationArgumentData{Name: name, Value: value})
}

func (n *Node) AsAnnotationArgument() *AnnotationArgumentData {
	return n.data.(*AnnotationArgumentData)
}

// --- compilation unit --------------------------------------------------------

// SourceFileData is the root of a parsed file.
type SourceFileData struct {
	PackageDeclaration *Node      // optional
	Imports            *NodeArray // ImportDeclaration
	Statements         *NodeArray // top-level type declarations
	EndOfFileToken     *Node
	ModuleDeclaration  *Node // optional (module-info.java)
	FileName           string
	Text               string
	ParseDiagnostics   []Diagnostic
	BindDiagnostics    []Diagnostic
	lineStarts         []int // lazily computed by LineStarts (Text is immutable after parse)
}

func (d *SourceFileData) forEachChild(v Visitor) bool {
	return visit(v, d.PackageDeclaration) ||
		visitNodes(v, d.Imports) ||
		visit(v, d.ModuleDeclaration) ||
		visitNodes(v, d.Statements) ||
		visit(v, d.EndOfFileToken)
}

func (f *NodeFactory) NewSourceFile(pkg *Node, imports, statements *NodeArray, eof, module *Node) *Node {
	return f.newNode(SourceFile, &SourceFileData{
		PackageDeclaration: pkg, Imports: imports, Statements: statements,
		EndOfFileToken: eof, ModuleDeclaration: module,
	})
}

func (n *Node) AsSourceFile() *SourceFileData { return n.data.(*SourceFileData) }

// PackageDeclarationData is `package a.b.c;` with optional annotations.
type PackageDeclarationData struct {
	Annotations *NodeArray
	Name        *Node // EntityName
}

func (d *PackageDeclarationData) forEachChild(v Visitor) bool {
	return visitNodes(v, d.Annotations) || visit(v, d.Name)
}

func (f *NodeFactory) NewPackageDeclaration(annotations *NodeArray, name *Node) *Node {
	return f.newNode(PackageDeclaration, &PackageDeclarationData{Annotations: annotations, Name: name})
}

func (n *Node) AsPackageDeclaration() *PackageDeclarationData {
	return n.data.(*PackageDeclarationData)
}

// ImportDeclarationData is `import [static] a.b.*?;`.
type ImportDeclarationData struct {
	IsStatic   bool
	Name       *Node // EntityName
	IsOnDemand bool
}

func (d *ImportDeclarationData) forEachChild(v Visitor) bool { return visit(v, d.Name) }

func (f *NodeFactory) NewImportDeclaration(isStatic bool, name *Node, isOnDemand bool) *Node {
	return f.newNode(ImportDeclaration, &ImportDeclarationData{IsStatic: isStatic, Name: name, IsOnDemand: isOnDemand})
}

func (n *Node) AsImportDeclaration() *ImportDeclarationData {
	return n.data.(*ImportDeclarationData)
}

// EmptyStatementData is `;`.
type EmptyStatementData struct{}

func (d *EmptyStatementData) forEachChild(Visitor) bool { return false }

func (f *NodeFactory) NewEmptyStatement() *Node {
	return f.newNode(EmptyStatement, &EmptyStatementData{})
}

// --- declarations ------------------------------------------------------------

// ClassDeclarationData is a class declaration.
type ClassDeclarationData struct {
	Modifiers       *NodeArray
	Name            *Node // Identifier
	TypeParameters  *NodeArray
	ExtendsType     *Node // optional
	ImplementsTypes *NodeArray
	PermitsTypes    *NodeArray
	Members         *NodeArray
}

func (d *ClassDeclarationData) forEachChild(v Visitor) bool {
	return visitNodes(v, d.Modifiers) ||
		visit(v, d.Name) ||
		visitNodes(v, d.TypeParameters) ||
		visit(v, d.ExtendsType) ||
		visitNodes(v, d.ImplementsTypes) ||
		visitNodes(v, d.PermitsTypes) ||
		visitNodes(v, d.Members)
}

func (f *NodeFactory) NewClassDeclaration(modifiers *NodeArray, name *Node, typeParameters *NodeArray, extendsType *Node, implementsTypes, permitsTypes, members *NodeArray) *Node {
	return f.newNode(ClassDeclaration, &ClassDeclarationData{
		Modifiers: modifiers, Name: name, TypeParameters: typeParameters,
		ExtendsType: extendsType, ImplementsTypes: implementsTypes, PermitsTypes: permitsTypes, Members: members,
	})
}

func (n *Node) AsClassDeclaration() *ClassDeclarationData { return n.data.(*ClassDeclarationData) }

// InterfaceDeclarationData is an interface declaration.
type InterfaceDeclarationData struct {
	Modifiers      *NodeArray
	Name           *Node
	TypeParameters *NodeArray
	ExtendsTypes   *NodeArray
	PermitsTypes   *NodeArray
	Members        *NodeArray
}

func (d *InterfaceDeclarationData) forEachChild(v Visitor) bool {
	return visitNodes(v, d.Modifiers) || visit(v, d.Name) || visitNodes(v, d.TypeParameters) ||
		visitNodes(v, d.ExtendsTypes) || visitNodes(v, d.PermitsTypes) || visitNodes(v, d.Members)
}

func (f *NodeFactory) NewInterfaceDeclaration(modifiers *NodeArray, name *Node, typeParameters, extendsTypes, permitsTypes, members *NodeArray) *Node {
	return f.newNode(InterfaceDeclaration, &InterfaceDeclarationData{
		Modifiers: modifiers, Name: name, TypeParameters: typeParameters,
		ExtendsTypes: extendsTypes, PermitsTypes: permitsTypes, Members: members,
	})
}

func (n *Node) AsInterfaceDeclaration() *InterfaceDeclarationData {
	return n.data.(*InterfaceDeclarationData)
}

// EnumDeclarationData is an enum declaration.
type EnumDeclarationData struct {
	Modifiers       *NodeArray
	Name            *Node
	ImplementsTypes *NodeArray
	EnumConstants   *NodeArray
	Members         *NodeArray
}

func (d *EnumDeclarationData) forEachChild(v Visitor) bool {
	return visitNodes(v, d.Modifiers) || visit(v, d.Name) || visitNodes(v, d.ImplementsTypes) ||
		visitNodes(v, d.EnumConstants) || visitNodes(v, d.Members)
}

func (f *NodeFactory) NewEnumDeclaration(modifiers *NodeArray, name *Node, implementsTypes, enumConstants, members *NodeArray) *Node {
	return f.newNode(EnumDeclaration, &EnumDeclarationData{
		Modifiers: modifiers, Name: name, ImplementsTypes: implementsTypes,
		EnumConstants: enumConstants, Members: members,
	})
}

func (n *Node) AsEnumDeclaration() *EnumDeclarationData { return n.data.(*EnumDeclarationData) }

// AnnotationTypeDeclarationData is `@interface Name { ... }`.
type AnnotationTypeDeclarationData struct {
	Modifiers *NodeArray
	Name      *Node
	Members   *NodeArray
}

func (d *AnnotationTypeDeclarationData) forEachChild(v Visitor) bool {
	return visitNodes(v, d.Modifiers) || visit(v, d.Name) || visitNodes(v, d.Members)
}

func (f *NodeFactory) NewAnnotationTypeDeclaration(modifiers *NodeArray, name *Node, members *NodeArray) *Node {
	return f.newNode(AnnotationTypeDeclaration, &AnnotationTypeDeclarationData{Modifiers: modifiers, Name: name, Members: members})
}

func (n *Node) AsAnnotationTypeDeclaration() *AnnotationTypeDeclarationData {
	return n.data.(*AnnotationTypeDeclarationData)
}

// RecordComponentData is one component of a record header.
type RecordComponentData struct {
	Annotations *NodeArray
	Type        *Node
	IsVarArgs   bool
	// See ParameterData.VarArgsAnnotations.
	VarArgsAnnotations *NodeArray
	Name               *Node
}

func (d *RecordComponentData) forEachChild(v Visitor) bool {
	return visitNodes(v, d.Annotations) || visit(v, d.Type) || visitNodes(v, d.VarArgsAnnotations) || visit(v, d.Name)
}

func (f *NodeFactory) NewRecordComponent(annotations *NodeArray, typ *Node, isVarArgs bool, varArgsAnnotations *NodeArray, name *Node) *Node {
	return f.newNode(RecordComponent, &RecordComponentData{Annotations: annotations, Type: typ, IsVarArgs: isVarArgs, VarArgsAnnotations: varArgsAnnotations, Name: name})
}

func (n *Node) AsRecordComponent() *RecordComponentData { return n.data.(*RecordComponentData) }

// RecordDeclarationData is a record declaration.
type RecordDeclarationData struct {
	Modifiers        *NodeArray
	Name             *Node
	TypeParameters   *NodeArray
	RecordComponents *NodeArray
	ImplementsTypes  *NodeArray
	Members          *NodeArray
}

func (d *RecordDeclarationData) forEachChild(v Visitor) bool {
	return visitNodes(v, d.Modifiers) || visit(v, d.Name) || visitNodes(v, d.TypeParameters) ||
		visitNodes(v, d.RecordComponents) || visitNodes(v, d.ImplementsTypes) || visitNodes(v, d.Members)
}

func (f *NodeFactory) NewRecordDeclaration(modifiers *NodeArray, name *Node, typeParameters, recordComponents, implementsTypes, members *NodeArray) *Node {
	return f.newNode(RecordDeclaration, &RecordDeclarationData{
		Modifiers: modifiers, Name: name, TypeParameters: typeParameters,
		RecordComponents: recordComponents, ImplementsTypes: implementsTypes, Members: members,
	})
}

func (n *Node) AsRecordDeclaration() *RecordDeclarationData { return n.data.(*RecordDeclarationData) }

// EnumConstantDeclarationData is one enum constant.
type EnumConstantDeclarationData struct {
	Modifiers *NodeArray // annotations
	Name      *Node
	Arguments *NodeArray
	ClassBody *NodeArray
}

func (d *EnumConstantDeclarationData) forEachChild(v Visitor) bool {
	return visitNodes(v, d.Modifiers) || visit(v, d.Name) || visitNodes(v, d.Arguments) || visitNodes(v, d.ClassBody)
}

func (f *NodeFactory) NewEnumConstantDeclaration(modifiers *NodeArray, name *Node, arguments, classBody *NodeArray) *Node {
	return f.newNode(EnumConstantDeclaration, &EnumConstantDeclarationData{Modifiers: modifiers, Name: name, Arguments: arguments, ClassBody: classBody})
}

func (n *Node) AsEnumConstantDeclaration() *EnumConstantDeclarationData {
	return n.data.(*EnumConstantDeclarationData)
}

// FieldDeclarationData is one or more declarators of a type.
type FieldDeclarationData struct {
	Modifiers   *NodeArray
	Type        *Node
	Declarators *NodeArray // VariableDeclarator
}

func (d *FieldDeclarationData) forEachChild(v Visitor) bool {
	return visitNodes(v, d.Modifiers) || visit(v, d.Type) || visitNodes(v, d.Declarators)
}

func (f *NodeFactory) NewFieldDeclaration(modifiers *NodeArray, typ *Node, declarators *NodeArray) *Node {
	return f.newNode(FieldDeclaration, &FieldDeclarationData{Modifiers: modifiers, Type: typ, Declarators: declarators})
}

func (n *Node) AsFieldDeclaration() *FieldDeclarationData { return n.data.(*FieldDeclarationData) }

// VariableDeclaratorData is `name[]* (= initializer)?`.
type VariableDeclaratorData struct {
	Name               *Node
	ArrayRankAfterName int
	Initializer        *Node // optional
}

func (d *VariableDeclaratorData) forEachChild(v Visitor) bool {
	return visit(v, d.Name) || visit(v, d.Initializer)
}

func (f *NodeFactory) NewVariableDeclarator(name *Node, arrayRankAfterName int, initializer *Node) *Node {
	return f.newNode(VariableDeclarator, &VariableDeclaratorData{Name: name, ArrayRankAfterName: arrayRankAfterName, Initializer: initializer})
}

func (n *Node) AsVariableDeclarator() *VariableDeclaratorData {
	return n.data.(*VariableDeclaratorData)
}

// --- statements --------------------------------------------------------------

// BlockData is `{ statements }`.
type BlockData struct{ Statements *NodeArray }

func (d *BlockData) forEachChild(v Visitor) bool { return visitNodes(v, d.Statements) }

func (f *NodeFactory) NewBlock(statements *NodeArray) *Node {
	return f.newNode(Block, &BlockData{Statements: statements})
}

func (n *Node) AsBlock() *BlockData { return n.data.(*BlockData) }

// ExpressionStatementData is `expression;`.
type ExpressionStatementData struct{ Expression *Node }

func (d *ExpressionStatementData) forEachChild(v Visitor) bool { return visit(v, d.Expression) }

func (f *NodeFactory) NewExpressionStatement(expr *Node) *Node {
	return f.newNode(ExpressionStatement, &ExpressionStatementData{Expression: expr})
}

func (n *Node) AsExpressionStatement() *ExpressionStatementData {
	return n.data.(*ExpressionStatementData)
}

// ReturnStatementData is `return expr?;`.
type ReturnStatementData struct{ Expression *Node } // optional

func (d *ReturnStatementData) forEachChild(v Visitor) bool { return visit(v, d.Expression) }

func (f *NodeFactory) NewReturnStatement(expr *Node) *Node {
	return f.newNode(ReturnStatement, &ReturnStatementData{Expression: expr})
}

func (n *Node) AsReturnStatement() *ReturnStatementData { return n.data.(*ReturnStatementData) }

// --- expressions -------------------------------------------------------------

// LiteralExpressionData backs numeric/string/character/text-block literals; the
// node's Kind distinguishes them.
type LiteralExpressionData struct{ Value string }

func (d *LiteralExpressionData) forEachChild(Visitor) bool { return false }

func (f *NodeFactory) NewLiteralExpression(kind SyntaxKind, value string) *Node {
	return f.newNode(kind, &LiteralExpressionData{Value: value})
}

func (n *Node) AsLiteralExpression() *LiteralExpressionData {
	return n.data.(*LiteralExpressionData)
}

// PrefixUnaryExpressionData is `op operand` (e.g. -x, !b, ++i).
type PrefixUnaryExpressionData struct {
	Operator SyntaxKind
	Operand  *Node
}

func (d *PrefixUnaryExpressionData) forEachChild(v Visitor) bool { return visit(v, d.Operand) }

func (f *NodeFactory) NewPrefixUnaryExpression(operator SyntaxKind, operand *Node) *Node {
	return f.newNode(PrefixUnaryExpression, &PrefixUnaryExpressionData{Operator: operator, Operand: operand})
}

func (n *Node) AsPrefixUnaryExpression() *PrefixUnaryExpressionData {
	return n.data.(*PrefixUnaryExpressionData)
}

// PostfixUnaryExpressionData is `operand op` (i++, i--).
type PostfixUnaryExpressionData struct {
	Operand  *Node
	Operator SyntaxKind
}

func (d *PostfixUnaryExpressionData) forEachChild(v Visitor) bool { return visit(v, d.Operand) }

func (f *NodeFactory) NewPostfixUnaryExpression(operand *Node, operator SyntaxKind) *Node {
	return f.newNode(PostfixUnaryExpression, &PostfixUnaryExpressionData{Operand: operand, Operator: operator})
}

func (n *Node) AsPostfixUnaryExpression() *PostfixUnaryExpressionData {
	return n.data.(*PostfixUnaryExpressionData)
}

// ConditionalExpressionData is `condition ? whenTrue : whenFalse`.
type ConditionalExpressionData struct {
	Condition *Node
	WhenTrue  *Node
	WhenFalse *Node
}

func (d *ConditionalExpressionData) forEachChild(v Visitor) bool {
	return visit(v, d.Condition) || visit(v, d.WhenTrue) || visit(v, d.WhenFalse)
}

func (f *NodeFactory) NewConditionalExpression(condition, whenTrue, whenFalse *Node) *Node {
	return f.newNode(ConditionalExpression, &ConditionalExpressionData{Condition: condition, WhenTrue: whenTrue, WhenFalse: whenFalse})
}

func (n *Node) AsConditionalExpression() *ConditionalExpressionData {
	return n.data.(*ConditionalExpressionData)
}

// AssignmentExpressionData is `left op= right`.
type AssignmentExpressionData struct {
	Left          *Node
	OperatorToken SyntaxKind
	Right         *Node
}

func (d *AssignmentExpressionData) forEachChild(v Visitor) bool {
	return visit(v, d.Left) || visit(v, d.Right)
}

func (f *NodeFactory) NewAssignmentExpression(left *Node, op SyntaxKind, right *Node) *Node {
	return f.newNode(AssignmentExpression, &AssignmentExpressionData{Left: left, OperatorToken: op, Right: right})
}

func (n *Node) AsAssignmentExpression() *AssignmentExpressionData {
	return n.data.(*AssignmentExpressionData)
}

// InstanceofExpressionData is `expression instanceof type [name]` (or record pattern).
type InstanceofExpressionData struct {
	Expression *Node
	Type       *Node // optional (absent for the record-pattern form)
	Name       *Node // optional SE16 binding
	Pattern    *Node // optional SE21 record pattern
}

func (d *InstanceofExpressionData) forEachChild(v Visitor) bool {
	return visit(v, d.Expression) || visit(v, d.Type) || visit(v, d.Name) || visit(v, d.Pattern)
}

func (f *NodeFactory) NewInstanceofExpression(expr, typ, name, pattern *Node) *Node {
	return f.newNode(InstanceofExpression, &InstanceofExpressionData{Expression: expr, Type: typ, Name: name, Pattern: pattern})
}

func (n *Node) AsInstanceofExpression() *InstanceofExpressionData {
	return n.data.(*InstanceofExpressionData)
}

// CastExpressionData is `(type [& bounds]) expression`.
type CastExpressionData struct {
	Type       *Node
	Bounds     *NodeArray // optional SE8 intersection cast
	Expression *Node
}

func (d *CastExpressionData) forEachChild(v Visitor) bool {
	return visit(v, d.Type) || visitNodes(v, d.Bounds) || visit(v, d.Expression)
}

func (f *NodeFactory) NewCastExpression(typ *Node, bounds *NodeArray, expr *Node) *Node {
	return f.newNode(CastExpression, &CastExpressionData{Type: typ, Bounds: bounds, Expression: expr})
}

func (n *Node) AsCastExpression() *CastExpressionData { return n.data.(*CastExpressionData) }

// ElementAccessExpressionData is `expression[argumentExpression]`.
type ElementAccessExpressionData struct {
	Expression         *Node
	ArgumentExpression *Node
}

func (d *ElementAccessExpressionData) forEachChild(v Visitor) bool {
	return visit(v, d.Expression) || visit(v, d.ArgumentExpression)
}

func (f *NodeFactory) NewElementAccessExpression(expr, arg *Node) *Node {
	return f.newNode(ElementAccessExpression, &ElementAccessExpressionData{Expression: expr, ArgumentExpression: arg})
}

func (n *Node) AsElementAccessExpression() *ElementAccessExpressionData {
	return n.data.(*ElementAccessExpressionData)
}

// ThisExpressionData is `this` or `Qualifier.this`.
type ThisExpressionData struct{ Qualifier *Node }

func (d *ThisExpressionData) forEachChild(v Visitor) bool { return visit(v, d.Qualifier) }

func (f *NodeFactory) NewThisExpression(qualifier *Node) *Node {
	return f.newNode(ThisExpression, &ThisExpressionData{Qualifier: qualifier})
}

func (n *Node) AsThisExpression() *ThisExpressionData { return n.data.(*ThisExpressionData) }

// SuperExpressionData is `super` or `Qualifier.super`.
type SuperExpressionData struct{ Qualifier *Node }

func (d *SuperExpressionData) forEachChild(v Visitor) bool { return visit(v, d.Qualifier) }

func (f *NodeFactory) NewSuperExpression(qualifier *Node) *Node {
	return f.newNode(SuperExpression, &SuperExpressionData{Qualifier: qualifier})
}

func (n *Node) AsSuperExpression() *SuperExpressionData { return n.data.(*SuperExpressionData) }

// BinaryExpressionData is `left op right`.
type BinaryExpressionData struct {
	Left          *Node
	OperatorToken SyntaxKind
	Right         *Node
}

func (d *BinaryExpressionData) forEachChild(v Visitor) bool {
	return visit(v, d.Left) || visit(v, d.Right)
}

func (f *NodeFactory) NewBinaryExpression(left *Node, op SyntaxKind, right *Node) *Node {
	return f.newNode(BinaryExpression, &BinaryExpressionData{Left: left, OperatorToken: op, Right: right})
}

func (n *Node) AsBinaryExpression() *BinaryExpressionData { return n.data.(*BinaryExpressionData) }

// PropertyAccessExpressionData is `expression.name`.
type PropertyAccessExpressionData struct {
	Expression *Node
	Name       *Node // Identifier
}

func (d *PropertyAccessExpressionData) forEachChild(v Visitor) bool {
	return visit(v, d.Expression) || visit(v, d.Name)
}

func (f *NodeFactory) NewPropertyAccessExpression(expr, name *Node) *Node {
	return f.newNode(PropertyAccessExpression, &PropertyAccessExpressionData{Expression: expr, Name: name})
}

func (n *Node) AsPropertyAccessExpression() *PropertyAccessExpressionData {
	return n.data.(*PropertyAccessExpressionData)
}

// CallExpressionData is `expression<typeArgs>(arguments)`.
type CallExpressionData struct {
	Expression    *Node
	TypeArguments *NodeArray
	Arguments     *NodeArray
}

func (d *CallExpressionData) forEachChild(v Visitor) bool {
	return visit(v, d.Expression) || visitNodes(v, d.TypeArguments) || visitNodes(v, d.Arguments)
}

func (f *NodeFactory) NewCallExpression(expr *Node, typeArgs, args *NodeArray) *Node {
	return f.newNode(CallExpression, &CallExpressionData{Expression: expr, TypeArguments: typeArgs, Arguments: args})
}

func (n *Node) AsCallExpression() *CallExpressionData { return n.data.(*CallExpressionData) }

// ParenthesizedExpressionData is `(expression)`.
type ParenthesizedExpressionData struct{ Expression *Node }

func (d *ParenthesizedExpressionData) forEachChild(v Visitor) bool { return visit(v, d.Expression) }

func (f *NodeFactory) NewParenthesizedExpression(expr *Node) *Node {
	return f.newNode(ParenthesizedExpression, &ParenthesizedExpressionData{Expression: expr})
}

func (n *Node) AsParenthesizedExpression() *ParenthesizedExpressionData {
	return n.data.(*ParenthesizedExpressionData)
}
