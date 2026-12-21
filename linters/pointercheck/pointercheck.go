// Copyright 2023-2025, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package pointercheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"reflect"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// allowMarker on the line where a comparison starts suppresses the finding.
const allowMarker = "// lint:allow-pointer-comparison"

var Analyzer = &analysis.Analyzer{
	Name:       "pointercheck",
	Doc:        "check for pointer comparison",
	Run:        run,
	ResultType: reflect.TypeOf(Result{}),
}

// pointerCmpError indicates the position of pointer comparison.
type pointerCmpError struct {
	Pos     token.Position
	Message string
}

// Result is returned from the checkStruct function, and holds all the
// configuration errors.
type Result struct {
	Errors []pointerCmpError
}

func run(pass *analysis.Pass) (interface{}, error) {
	var ret Result
	for _, f := range pass.Files {
		allowedLines := markedLines(pass, f)
		ast.Inspect(f, func(node ast.Node) bool {
			var res *Result
			switch e := node.(type) {
			case *ast.BinaryExpr:
				res = checkExpr(pass, e)
			default:
			}
			if res == nil {
				return true
			}
			for _, err := range res.Errors {
				if allowedLines[err.Pos.Line] {
					continue
				}
				ret.Errors = append(ret.Errors, err)
				pass.Report(analysis.Diagnostic{
					Pos:      pass.Fset.File(f.Pos()).Pos(err.Pos.Offset),
					Message:  err.Message,
					Category: "pointercheck",
				})
			}
			return true
		},
		)
	}
	return ret, nil
}

func markedLines(pass *analysis.Pass, f *ast.File) map[int]bool {
	lines := make(map[int]bool)
	for _, group := range f.Comments {
		for _, comment := range group.List {
			if strings.HasPrefix(comment.Text, allowMarker) {
				lines[pass.Fset.Position(comment.Pos()).Line] = true
			}
		}
	}
	return lines
}

func checkExpr(pass *analysis.Pass, e *ast.BinaryExpr) *Result {
	if e.Op != token.EQL && e.Op != token.NEQ {
		return nil
	}
	ret := &Result{}
	if ptrIdent(pass, e.X) && ptrIdent(pass, e.Y) {
		ret.Errors = append(ret.Errors, pointerCmpError{
			Pos:     pass.Fset.Position(e.Pos()),
			Message: fmt.Sprintf("comparison of two pointers in expression %v", e),
		})
	}
	return ret
}

func ptrIdent(pass *analysis.Pass, e ast.Expr) bool {
	switch tp := e.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		et := pass.TypesInfo.Types[tp].Type
		_, isPtr := (et).(*types.Pointer)
		return isPtr
	}
	return false
}
