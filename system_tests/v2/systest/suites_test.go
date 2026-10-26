// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// External test package: blank-imports the test subpackages so their
// registrations run. Lives outside package systest to avoid an import cycle
// (systest can't import the suites).
package systest_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/offchainlabs/nitro/system_tests/v2/arbos"
	_ "github.com/offchainlabs/nitro/system_tests/v2/batching"
	_ "github.com/offchainlabs/nitro/system_tests/v2/blocks"
	_ "github.com/offchainlabs/nitro/system_tests/v2/filtering"
	_ "github.com/offchainlabs/nitro/system_tests/v2/gas"
	_ "github.com/offchainlabs/nitro/system_tests/v2/genesis"
	_ "github.com/offchainlabs/nitro/system_tests/v2/l3"
	_ "github.com/offchainlabs/nitro/system_tests/v2/messaging"
	_ "github.com/offchainlabs/nitro/system_tests/v2/rpc"
	_ "github.com/offchainlabs/nitro/system_tests/v2/sequencer"
	_ "github.com/offchainlabs/nitro/system_tests/v2/smoketest"
	_ "github.com/offchainlabs/nitro/system_tests/v2/staking"
	_ "github.com/offchainlabs/nitro/system_tests/v2/stylus"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	_ "github.com/offchainlabs/nitro/system_tests/v2/validation"
)

func TestSubpackagesAreImported(t *testing.T) {
	entries, err := os.ReadDir("../")
	if err != nil {
		t.Fatalf("read v2 dir: %v", err)
	}
	src, err := os.ReadFile("suites_test.go")
	if err != nil {
		t.Fatalf("read suites_test.go: %v", err)
	}
	suitesSrc := string(src)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "systest" || strings.HasPrefix(name, ".") {
			continue
		}
		want := fmt.Sprintf(`"github.com/offchainlabs/nitro/system_tests/v2/%s"`, name)
		if !strings.Contains(suitesSrc, want) {
			t.Errorf("subpackage %q not blank-imported in suites_test.go — add:\n\t_ %s", name, want)
		}
	}
}

func TestCIRunsEveryScenario(t *testing.T) {
	systest.CheckCICoverage(t, "../../../.github/workflows")
}

func TestEscapeHatchWaitsGiveAReason(t *testing.T) {
	fset := token.NewFileSet()
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "systest" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		// A comment counts only on its own line, at the statement's indentation, so a
		// trailing comment on the statement above doesn't pass.
		type lineCol struct{ line, col int }
		commentEnds := map[lineCol]bool{}
		for _, group := range file.Comments {
			start, end := fset.Position(group.Pos()), fset.Position(group.End())
			commentEnds[lineCol{end.Line, start.Column}] = true
		}
		ast.Inspect(file, func(n ast.Node) bool {
			// A defer or go keyword moves the call off the statement's indentation.
			var call *ast.CallExpr
			switch stmt := n.(type) {
			case *ast.ExprStmt:
				call, _ = stmt.X.(*ast.CallExpr)
			case *ast.DeferStmt:
				call = stmt.Call
			case *ast.GoStmt:
				call = stmt.Call
			}
			if call == nil {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "WaitFor" && sel.Sel.Name != "WaitForL1State") {
				return true
			}
			if pos := fset.Position(n.Pos()); !commentEnds[lineCol{pos.Line - 1, pos.Column}] {
				t.Errorf("%s:%d: %s needs a comment on the line above naming the dedicated wait systest lacks", path, pos.Line, sel.Sel.Name)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk the suites: %v", err)
	}
}
