package mcp

// What tools/list says about a tool beyond its name, description and input:
// the title, the annotations and the outputSchema. Kept apart from the
// registrations in server.go and keyed by tool name; a test fails when a
// registered tool has no entry here or returns something its schema does not
// describe.

import (
	"reflect"
	"strings"

	"github.com/nikeee/cappu/internal/lsp"
)

type toolMeta struct {
	title string
	// openWorld marks a tool that reaches beyond the workspace: the package
	// sources or the advisory database. Every tool is read-only.
	openWorld bool
	// output is a zero value of the tool's result type; the outputSchema is
	// derived from it (see schemaOf).
	output any
}

var toolMetas = map[string]toolMeta{
	"diagnostics": {title: "Diagnostics", output: struct {
		Diagnostics []McpDiagnostic `json:"diagnostics"`
	}{}},
	"deprecated_uses": {title: "Deprecated uses", output: struct {
		DeprecatedUses []McpDeprecatedUse `json:"deprecatedUses"`
	}{}},
	"outline": {title: "File outline", output: struct {
		Symbols []lsp.DocumentSymbol `json:"symbols"`
	}{}},
	"search_symbols": {title: "Search symbols", output: struct {
		Matches []string `json:"matches"`
	}{}},
	"describe_symbol": {title: "Describe symbol", output: struct {
		Matches []McpMatch `json:"matches"`
	}{}},
	"find_definition": {title: "Find definition", output: struct {
		Definitions []McpLocation `json:"definitions"`
	}{}},
	"find_references":      {title: "Find references", output: FindReferencesResult{}},
	"find_implementations": {title: "Find implementations", output: FindImplementationsResult{}},
	"list_members":         {title: "List members", output: ListMembersResult{}},
	"find_callers":         {title: "Find callers", output: FindCallersResult{}},
	"type_hierarchy":       {title: "Type hierarchy", output: TypeHierarchyResult{}},
	"resolve_import": {title: "Resolve import", output: struct {
		Imports []string `json:"imports"`
	}{}},
	"rename_symbol":    {title: "Rename symbol (edits only)", output: RenameSymbolResult{}},
	"organize_imports": {title: "Organize imports (edits only)", output: CodeActionsResult{}},
	"code_actions":     {title: "Code actions (edits only)", output: CodeActionsResult{}},
	"decompile":        {title: "Decompile class", output: DecompileResult{}},
	"format":           {title: "Format file (text only)", output: FormatResult{}},

	"audit": {title: "Audit dependencies", openWorld: true, output: McpAuditReport{}},
	"licenses": {title: "Dependency licenses", openWorld: true, output: struct {
		Licenses []McpLicenseRow `json:"licenses"`
	}{}},
	"search_packages": {title: "Search packages", openWorld: true, output: struct {
		Matches []string `json:"matches"`
	}{}},
	"outdated": {title: "Outdated dependencies", openWorld: true, output: struct {
		Outdated []McpOutdatedDependency `json:"outdated"`
	}{}},
	"latest_version":  {title: "Latest version", openWorld: true, output: LatestResult{}},
	"dependency_tree": {title: "Dependency tree", openWorld: true, output: DependencyTreeResult{}},
}

// schemaOf is the JSON Schema of what encoding/json writes for a value of
// type t: a struct is an object of its tagged fields (required unless
// `omitempty` or `omitzero`, an embedded struct flattened), and a slice, map or pointer may
// also be null, as a nil one is written. A type that is already being
// described (lsp.DocumentSymbol has children of its own type) is left an
// unconstrained object. Only the kinds the results are made of are covered;
// anything else comes out unconstrained.
func schemaOf(t reflect.Type, open []reflect.Type) map[string]any {
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int:
		return map[string]any{"type": "integer"}
	case reflect.Slice:
		return map[string]any{"type": []string{"array", "null"}, "items": schemaOf(t.Elem(), open)}
	case reflect.Map:
		return map[string]any{"type": []string{"object", "null"}, "additionalProperties": schemaOf(t.Elem(), open)}
	case reflect.Pointer:
		schema := schemaOf(t.Elem(), open)
		if kind, ok := schema["type"].(string); ok {
			schema["type"] = []string{kind, "null"}
		}
		return schema
	case reflect.Struct:
		for _, o := range open {
			if o == t {
				return map[string]any{"type": "object"}
			}
		}
		properties := map[string]any{}
		var required []string
		addFields(t, append(open, t), properties, &required)
		schema := map[string]any{"type": "object", "properties": properties}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema
	}
	return map[string]any{}
}

func addFields(t reflect.Type, open []reflect.Type, properties map[string]any, required *[]string) {
	for field := range t.Fields() {
		tag, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.Anonymous && tag == "" {
			addFields(field.Type, open, properties, required)
			continue
		}
		if !field.IsExported() || tag == "-" {
			continue
		}
		if tag == "" {
			tag = field.Name
		}
		properties[tag] = schemaOf(field.Type, open)
		if !strings.Contains(options, "omitempty") && !strings.Contains(options, "omitzero") {
			*required = append(*required, tag)
		}
	}
}
