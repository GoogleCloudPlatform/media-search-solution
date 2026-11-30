// Copyright 2026 Google, LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// Author: kingman (Charlie Wang)

// Package security_test contains static guards that fail the build if
// injection-prone patterns are reintroduced into the codebase.
package security_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// quotedFmtVerb matches a fmt verb inside SQL single quotes, e.g. '%s' or '%v'.
var quotedFmtVerb = regexp.MustCompile(`'%[a-z]'`)

// sqlComparisonFmtVerb matches a fmt verb used directly as a SQL comparison
// operand, e.g. "= %d", "> %s", "IN (%s". The BigQuery named-argument arrow
// "=>" (e.g. "top_k => %d" in VECTOR_SEARCH) is not a comparison and is
// excluded: "=" must not be followed by ">" and ">" must not follow "=".
var sqlComparisonFmtVerb = regexp.MustCompile(`(?i)((?:^|[^=<>!])=|<|(?:^|[^=])>|\bin\b|\blike\b)\s*\(?\s*%[a-z]`)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate go.mod")
		}
		dir = parent
	}
}

type goFile struct {
	path string
	fset *token.FileSet
	file *ast.File
}

func parseRepo(t *testing.T) []goFile {
	t.Helper()
	root := repoRoot(t)
	var files []goFile
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == "node_modules" || name == ".git" || strings.HasPrefix(name, "bazel-") || name == "third_party" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files = append(files, goFile{path: path, fset: fset, file: f})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no Go files found; guard would be vacuous")
	}
	return files
}

func selectorName(e ast.Expr) string {
	if sel, ok := e.(*ast.SelectorExpr); ok {
		if id, ok := sel.X.(*ast.Ident); ok {
			return id.Name + "." + sel.Sel.Name
		}
		return sel.Sel.Name
	}
	return ""
}

// TestNoStringSplitIntoExecCommand fails if exec.Command receives arguments
// produced by strings.Split / strings.Fields directly (b/546239368 pattern).
func TestNoStringSplitIntoExecCommand(t *testing.T) {
	for _, gf := range parseRepo(t) {
		ast.Inspect(gf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || selectorName(call.Fun) != "exec.Command" {
				return true
			}
			for _, arg := range call.Args[1:] {
				inner, ok := arg.(*ast.CallExpr)
				if !ok {
					continue
				}
				switch selectorName(inner.Fun) {
				case "strings.Split", "strings.Fields", "strings.SplitN":
					t.Errorf("%s: exec.Command argv built with %s; use common.BuildCommandArgs",
						gf.fset.Position(call.Pos()), selectorName(inner.Fun))
				}
			}
			return true
		})
	}
}

// TestNoInterpolatedSQLValues fails if any string literal that looks like SQL
// interpolates a value with a fmt verb in a value position
// (b/546239676, b/546236952 pattern). Table names in backticks are allowed.
func TestNoInterpolatedSQLValues(t *testing.T) {
	checked := 0
	for _, gf := range parseRepo(t) {
		ast.Inspect(gf.file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			upper := strings.ToUpper(s)
			if !strings.Contains(upper, "SELECT ") || !strings.Contains(upper, " FROM ") {
				return true
			}
			checked++
			if quotedFmtVerb.MatchString(s) || sqlComparisonFmtVerb.MatchString(s) {
				t.Errorf("%s: SQL literal interpolates a value with a fmt verb; bind it with bigquery.QueryParameter instead:\n  %s",
					gf.fset.Position(lit.Pos()), s)
			}
			return true
		})
	}
	if checked == 0 {
		t.Fatal("no SQL literals found; guard would be vacuous")
	}
}
