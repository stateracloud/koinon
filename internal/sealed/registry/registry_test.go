// SPDX-License-Identifier: Apache-2.0

package registry_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/sealed/registry"
)

// pkgConsts maps a package directory name and a constant name to the string constant, so that a
// declaration may name a constant of another package (mcpcredfile.ServersTable).
var pkgConsts = map[string]map[string]string{}

// ref names a column; a sealed.Column holds functions, so it cannot be a map key.
type ref struct{ Table, Column string }

const (
	secretstorePath = "github.com/stateracloud/koinon/internal/secretstore"
	sealedPath      = "github.com/stateracloud/koinon/internal/sealed"
)

// Every secretstore.Binding the code builds names a column that holds envelopes; the key tool
// must know all of them, or rotation could retire a KEK they still need (old issue 96). A plain test,
// not a spec of the suite, so it runs without Docker.
func TestEveryBindingIsListed(t *testing.T) {
	g := NewWithT(t)
	known := listed(g)
	found := scan(g, filepath.Join("..", "..", ".."), secretstorePath, "Binding", "sealed")
	g.Expect(found).NotTo(BeEmpty(), "the scan found no bindings; it no longer matches the code")
	for where, c := range found {
		g.Expect(known).To(HaveKey(c), "%s binds %s.%s, which registry.Columns (or registry.Transient) does not list", where, c.Table, c.Column)
	}
}

// Every ref an owner declares in the code is listed by the registry: an owner that declares a
// column and is not listed would never be rotated, verified, forgotten or scrubbed.
func TestEveryDeclaredColumnIsListed(t *testing.T) {
	g := NewWithT(t)
	known := map[ref]bool{}
	for _, c := range registry.Columns() {
		known[ref{Table: c.Table, Column: c.Column}] = true
	}
	found := scan(g, filepath.Join("..", "..", ".."), sealedPath, "Column", "registry")
	g.Expect(found).NotTo(BeEmpty(), "the scan found no declarations; it no longer matches the code")
	for where, c := range found {
		g.Expect(known).To(HaveKey(c), "%s declares %s.%s, which registry.Columns does not list", where, c.Table, c.Column)
	}
	declared := map[ref]bool{}
	for _, c := range found {
		declared[c] = true
	}
	for c := range known {
		g.Expect(declared).To(HaveKey(c), "registry.Columns lists %s.%s, which no owner declares as a literal", c.Table, c.Column)
	}
}

// listed is the columns of the registry and the transient ones, by table and column.
func listed(g Gomega) map[ref]bool {
	known := map[ref]bool{}
	for _, c := range registry.Columns() {
		known[ref{Table: c.Table, Column: c.Column}] = true
	}
	for _, c := range registry.Transient() {
		k := ref{Table: c.Table, Column: c.Column}
		g.Expect(known).NotTo(HaveKey(k), "%s.%s is in Columns and in Transient", c.Table, c.Column)
		known[k] = true
	}
	return known
}

// The registry is a valid Set.
func TestRegistryIsAValidSet(t *testing.T) {
	g := NewWithT(t)
	g.Expect(func() { registry.Set() }).NotTo(Panic())
	g.Expect(registry.Set().Columns()).To(HaveLen(len(registry.Columns())))
	g.Expect(registry.Columns()).To(HaveLen(16))
}

// A credential of an org is scrubbed from the org's traces: every org-owned column has Secrets, except
// saved work, which is files (ADR 0074 decision 6), and the columns sealed to the gateway key, which the
// gateway scrubs (ADR 0096 A5.6). The platform's column belongs to no org.
func TestEveryOrgColumnExceptSavedWorkHasSecrets(t *testing.T) {
	g := NewWithT(t)
	for _, c := range registry.Columns() {
		switch {
		case c.Platform:
			g.Expect(c.Secrets).To(BeNil(), "%s is the platform's: no org trace holds it", c)
		case c.Table == "saved_work":
			g.Expect(c.Secrets).To(BeNil(), "saved work is files, not a credential")
		case c.GatewayOnly:
			g.Expect(c.Secrets).To(BeNil(), "%s is sealed to the gateway key: the gateway scrubs it, this router cannot open it", c)
		default:
			g.Expect(c.Secrets).NotTo(BeNil(), "%s is an org's credential: the trace router must scrub it", c)
		}
	}
}

// scan returns the table and column of every pkgPath.typeName composite literal in the non-test Go
// files under root, keyed by position, outside the directories named skip and the ones that build
// bindings from the registry. Table and Column must be string constants of the same package.
func scan(g Gomega, root, pkgPath, typeName, skip string) map[string]ref {
	out := map[string]ref{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(dir string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		switch d.Name() {
		case ".git", "node_modules", "gen", "secretstore", "testdata":
			return filepath.SkipDir
		}
		if rel, _ := filepath.Rel(root, dir); rel == filepath.Join("internal", skip) || rel == filepath.Join("internal", "sealed", skip) {
			return filepath.SkipDir
		}
		files, err := parseDir(fset, dir)
		if err != nil {
			return err
		}
		consts := stringConsts(files)
		pkgConsts[filepath.Base(dir)] = consts
		for _, f := range files {
			name := importName(g, fset, f, pkgPath)
			if name == "" {
				continue
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				// An empty literal (the zero value) declares nothing.
				if isType(lit.Type, name, typeName) && len(lit.Elts) > 0 {
					out[fset.Position(lit.Pos()).String()] = bindingColumn(g, fset, lit, consts)
				}
				// []sealed.Column{{...}, {...}}: the elements carry no type of their own.
				if arr, ok := lit.Type.(*ast.ArrayType); ok && isType(arr.Elt, name, typeName) {
					for _, e := range lit.Elts {
						if el, ok := e.(*ast.CompositeLit); ok && el.Type == nil {
							out[fset.Position(el.Pos()).String()] = bindingColumn(g, fset, el, consts)
						}
					}
				}
				return true
			})
		}
		return nil
	})
	g.Expect(err).NotTo(HaveOccurred())
	return out
}

// importName returns the name a file uses for the package at path, or "" when it does not
// import it. A dot or blank import would hide its literals from the scan, so it fails.
func importName(g Gomega, fset *token.FileSet, f *ast.File, path string) string {
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p != path {
			continue
		}
		if imp.Name == nil {
			return filepath.Base(path)
		}
		g.Expect(imp.Name.Name).NotTo(BeElementOf(".", "_"), "%s: import the package by name", fset.Position(imp.Pos()))
		return imp.Name.Name
	}
	return ""
}

// parseDir parses the non-test Go files of one directory (one package).
func parseDir(fset *token.FileSet, dir string) ([]*ast.File, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	var files []*ast.File
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

// bindingColumn reads the Table and Column fields of a literal.
func bindingColumn(g Gomega, fset *token.FileSet, lit *ast.CompositeLit, consts map[string]string) ref {
	var c ref
	for _, e := range lit.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		g.Expect(ok).To(BeTrue(), "%s: the literal needs field names", fset.Position(e.Pos()))
		key, _ := kv.Key.(*ast.Ident)
		if key == nil || (key.Name != "Table" && key.Name != "Column") {
			continue
		}
		v := value(kv.Value, consts)
		g.Expect(v).NotTo(BeEmpty(), "%s: %s must be a string constant", fset.Position(kv.Pos()), key.Name)
		if key.Name == "Table" {
			c.Table = v
		} else {
			c.Column = v
		}
	}
	return c
}

func isType(e ast.Expr, pkgName, typeName string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == pkgName && sel.Sel.Name == typeName
}

// stringConsts maps the string constants of a directory's files (one package) to their values.
func stringConsts(files []*ast.File) map[string]string {
	out := map[string]string{}
	for _, f := range files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i < len(vs.Values) {
						if bl, ok := vs.Values[i].(*ast.BasicLit); ok && bl.Kind == token.STRING {
							out[name.Name], _ = strconv.Unquote(bl.Value)
						}
					}
				}
			}
		}
	}
	return out
}

func value(e ast.Expr, consts map[string]string) string {
	switch v := e.(type) {
	case *ast.BasicLit:
		s, _ := strconv.Unquote(v.Value)
		return s
	case *ast.Ident:
		return consts[v.Name]
	case *ast.SelectorExpr:
		if pkg, ok := v.X.(*ast.Ident); ok {
			return pkgConsts[pkg.Name][v.Sel.Name]
		}
	}
	return ""
}
