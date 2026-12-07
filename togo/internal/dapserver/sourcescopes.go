package dapserver

// Which method a source line is written in. A breakpoint on a line without
// code may only move to a later line of the same method; the line tables of the
// class files cannot tell where a method starts (a header or a blank line has
// no entry), so the source is parsed with cappu's own Java parser.

import (
	"strings"

	"github.com/nikeee/cappu/internal/compiler"
)

type sourceScopes struct {
	root       *compiler.Node
	text       string
	lineStarts []int
}

func parseSourceScopes(text string) *sourceScopes {
	return &sourceScopes{
		root:       compiler.ParseSourceFile("", text),
		text:       text,
		lineStarts: compiler.ComputeLineStarts(text),
	}
}

// sameMethod reports whether the 1-based lines a and b are written in the same
// method, constructor, initializer block or lambda body. It is false when a is
// in none (between members, in a class body), and when a itself opens another
// method or class body further right: that line's code can belong to the
// opened one, whose class may not be loaded yet.
func (s *sourceScopes) sameMethod(a, b int32) bool {
	scope := s.scopeOfLine(a)
	return scope != nil && isMethodScope(scope) && !s.opensScope(a) && scope == s.scopeOfLine(b)
}

// compilesTo reports whether the method the 1-based line is written in can be
// the JVM method of that name. A line that starts in a method can still hold
// only code of a class nested in it (its constructor, a one-line method), and
// the line tables cannot tell the two apart; the name can, short of a nested
// method with the name of the one around it (see Session.movedTarget).
func (s *sourceScopes) compilesTo(line int32, jvmName string) bool {
	scope := s.scopeOfLine(line)
	if scope == nil {
		return false
	}
	switch scope.Kind {
	case compiler.MethodDeclaration:
		name := scope.AsMethodDeclaration().Name
		return name != nil && name.Kind == compiler.Identifier && name.AsIdentifier().Text == jvmName
	case compiler.ConstructorDeclaration, compiler.CompactConstructorDeclaration:
		return jvmName == "<init>"
	case compiler.InitializerBlock:
		return jvmName == "<init>" || jvmName == "<clinit>"
	case compiler.LambdaExpression:
		return strings.HasPrefix(jvmName, "lambda$")
	}
	return false
}

// lineOffsets is the offset of the 1-based line's first non-blank character
// and of the line's end; ok is false for a line outside the file.
func (s *sourceScopes) lineOffsets(line int32) (first, end int, ok bool) {
	if line < 1 || int(line) > len(s.lineStarts) {
		return 0, 0, false
	}
	first, end = s.lineStarts[line-1], len(s.text)
	if int(line) < len(s.lineStarts) {
		end = s.lineStarts[line]
	}
	for first < end && (s.text[first] == ' ' || s.text[first] == '\t') {
		first++
	}
	return first, end, true
}

// opensScope reports whether a scope starts on the line after its first
// non-blank character.
func (s *sourceScopes) opensScope(line int32) bool {
	first, end, ok := s.lineOffsets(line)
	if !ok {
		return false
	}
	var walk compiler.Visitor
	walk = func(n *compiler.Node) bool {
		if n.End <= first || n.Pos >= end {
			return false
		}
		if start := s.scopeStart(n); start > first && start < end {
			return true
		}
		return n.ForEachChild(walk)
	}
	return walk(s.root)
}

// scopeOfLine is the innermost method-like or class-like node that holds the
// first non-blank character of the 1-based line; nil when there is none.
func (s *sourceScopes) scopeOfLine(line int32) *compiler.Node {
	off, _, ok := s.lineOffsets(line)
	if !ok {
		return nil
	}
	var best *compiler.Node
	var walk compiler.Visitor
	walk = func(n *compiler.Node) bool {
		// Pos includes the leading trivia, so a comment above a method is still
		// searched, but it only counts as inside from the scope's start on.
		if off < n.Pos || off >= n.End {
			return false
		}
		if start := s.scopeStart(n); start >= 0 && off >= start {
			best = n
		}
		n.ForEachChild(walk)
		return false
	}
	walk(s.root)
	return best
}

func isMethodScope(n *compiler.Node) bool {
	switch n.Kind {
	case compiler.MethodDeclaration, compiler.ConstructorDeclaration, compiler.CompactConstructorDeclaration,
		compiler.InitializerBlock, compiler.LambdaExpression:
		return true
	}
	return false
}

// scopeStart is the offset a scope node starts at (its first token), or -1 when
// n is no scope. A class body is a scope of its own: a line between its members
// belongs to no method. An anonymous class starts at its body, so the
// constructor arguments before it stay in the enclosing method.
func (s *sourceScopes) scopeStart(n *compiler.Node) int {
	switch n.Kind {
	case compiler.ClassDeclaration, compiler.InterfaceDeclaration, compiler.EnumDeclaration,
		compiler.RecordDeclaration, compiler.AnnotationTypeDeclaration, compiler.EnumConstantDeclaration:
		return compiler.SkipTrivia(s.text, n.Pos)
	case compiler.ObjectCreationExpression:
		if body := n.AsObjectCreationExpression().ClassBody; body != nil {
			return body.Pos
		}
		return -1
	}
	if isMethodScope(n) {
		return compiler.SkipTrivia(s.text, n.Pos)
	}
	return -1
}
