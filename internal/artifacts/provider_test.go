package artifacts_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestAttemptPrefixAcceptsCanonicalProviders(t *testing.T) {
	const runID = "aaaaaaaaaaaaaaaa"
	const attemptID = "bbbbbbbbbbbbbbbb"
	for _, provider := range reviewsettings.Providers {
		t.Run(provider, func(t *testing.T) {
			if _, err := artifacts.AttemptPrefix(runID, provider, attemptID); err != nil {
				t.Fatalf("canonical provider rejected: %v", err)
			}
		})
	}
	if _, err := artifacts.AttemptPrefix(runID, "unknown", attemptID); err == nil {
		t.Fatal("unknown provider accepted")
	}
}

func TestAttemptPrefixProviderCasesAreCanonical(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate artifact provider test source")
	}
	source, err := parser.ParseFile(token.NewFileSet(), filepath.Join(filepath.Dir(filename), "path.go"), nil, 0)
	if err != nil {
		t.Fatalf("parse artifact path source: %v", err)
	}
	// Enumerate the switch instead of copying its IDs so removing a canonical
	// provider also fails while its artifact path is still accepted.
	var providerSwitch *ast.SwitchStmt
	for _, decl := range source.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "attemptSectionPrefix" {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			stmt, ok := node.(*ast.SwitchStmt)
			if ok {
				if tag, ok := stmt.Tag.(*ast.Ident); ok && tag.Name == "provider" {
					providerSwitch = stmt
				}
			}
			return true
		})
	}
	if providerSwitch == nil {
		t.Fatal("provider switch not found in attemptSectionPrefix")
	}
	for _, clause := range providerSwitch.Body.List {
		for _, expr := range clause.(*ast.CaseClause).List {
			literal, ok := expr.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				t.Fatalf("provider case is not a string literal: %T", expr)
			}
			provider, err := strconv.Unquote(literal.Value)
			if err != nil {
				t.Fatalf("decode provider case: %v", err)
			}
			if _, err := artifacts.AttemptPrefix("aaaaaaaaaaaaaaaa", provider, "bbbbbbbbbbbbbbbb"); err != nil {
				t.Errorf("artifact switch provider %q rejected: %v", provider, err)
			}
			if !reviewsettings.Known(provider) {
				t.Errorf("artifact switch accepts noncanonical provider %q", provider)
			}
		}
	}
}
