package api

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// exemptionReasonsByRoute are routes that are not part of the public API on
// purpose. Each key is a pattern as registered; each value is the reason.
var exemptionReasonsByRoute = map[string]string{
	"GET /volume-objects/{name...}": "served to runners only, on a listener of its own with mutual TLS (docs/architecture.md)",
}

const docsRouteHeadingPrefix = "### "

var (
	// A path segment with a wildcard. The docs and the code name some
	// wildcards differently (`sha256:{hex}` and `{ref}`, `{path}` and `{path...}`).
	wildcardSegmentPattern = regexp.MustCompile(`[^/]*\{[^}]*\}`)
	docsRoutePattern       = regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS) /\S*$`)
)

func normalizeRoute(route string) string {
	return wildcardSegmentPattern.ReplaceAllString(route, "{}")
}

// parseDir parses the non-test Go files of a directory.
func parseDir(t *testing.T, fileSet *token.FileSet, dir string) []*ast.File {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	return files
}

// stringConstantsByName returns the package-level constants of files, as
// unresolved expressions.
func stringConstantsByName(files []*ast.File) map[string]ast.Expr {
	constantsByName := map[string]ast.Expr{}
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				value := spec.(*ast.ValueSpec)
				for index, name := range value.Names {
					if index < len(value.Values) {
						constantsByName[name.Name] = value.Values[index]
					}
				}
			}
		}
	}
	return constantsByName
}

const modulePrefix = "github.com/n8n-io/sandbox-service/"

// routeResolver evaluates the first argument of a Handle call in one file.
type routeResolver struct {
	t               *testing.T
	fileSet         *token.FileSet
	constantsByName map[string]ast.Expr
	// importDirsByName holds the directory of each module package the file
	// imports, by the name the file uses for it.
	importDirsByName map[string]string
}

func newRouteResolver(t *testing.T, fileSet *token.FileSet, constantsByName map[string]ast.Expr, file *ast.File) routeResolver {
	importDirsByName := map[string]string{}
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		relativePath, ok := strings.CutPrefix(importPath, modulePrefix)
		if !ok {
			continue
		}
		name := path.Base(relativePath)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		importDirsByName[name] = filepath.Join("../..", relativePath)
	}
	return routeResolver{t: t, fileSet: fileSet, constantsByName: constantsByName, importDirsByName: importDirsByName}
}

func (resolver routeResolver) resolve(expr ast.Expr) (string, error) {
	switch node := expr.(type) {
	case *ast.BasicLit:
		if node.Kind != token.STRING {
			return "", fmt.Errorf("not a string literal")
		}
		return strconv.Unquote(node.Value)
	case *ast.ParenExpr:
		return resolver.resolve(node.X)
	case *ast.Ident:
		constant, ok := resolver.constantsByName[node.Name]
		if !ok {
			return "", fmt.Errorf("%s is not a string constant of the package", node.Name)
		}
		return resolver.resolve(constant)
	case *ast.SelectorExpr:
		alias, ok := node.X.(*ast.Ident)
		if !ok {
			return "", fmt.Errorf("unsupported selector")
		}
		dir, ok := resolver.importDirsByName[alias.Name]
		if !ok {
			return "", fmt.Errorf("%s is not a package of this module that the file imports", alias.Name)
		}
		literal, ok := stringConstantsByName(parseDir(resolver.t, resolver.fileSet, dir))[node.Sel.Name].(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			return "", fmt.Errorf("%s.%s is not a string literal constant", alias.Name, node.Sel.Name)
		}
		return strconv.Unquote(literal.Value)
	case *ast.BinaryExpr:
		if node.Op != token.ADD {
			return "", fmt.Errorf("unsupported operator %s", node.Op)
		}
		left, err := resolver.resolve(node.X)
		if err != nil {
			return "", err
		}
		right, err := resolver.resolve(node.Y)
		if err != nil {
			return "", err
		}
		return left + right, nil
	}
	return "", fmt.Errorf("unsupported expression %T", expr)
}

// registeredRoutes returns the pattern of each Handle and HandleFunc call in
// the non-test source of the package.
func registeredRoutes(t *testing.T) []string {
	t.Helper()
	fileSet := token.NewFileSet()
	files := parseDir(t, fileSet, ".")
	constantsByName := stringConstantsByName(files)

	var patterns []string
	for _, file := range files {
		resolver := newRouteResolver(t, fileSet, constantsByName, file)
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (selector.Sel.Name != "Handle" && selector.Sel.Name != "HandleFunc") || len(call.Args) == 0 {
				return true
			}
			position := fileSet.Position(call.Pos())
			pattern, err := resolver.resolve(call.Args[0])
			if err != nil {
				t.Errorf("%s: cannot read the route pattern of this %s call: %v: use a string literal, a string constant of the package, a string literal constant of another package of this module as name.Constant, or a + of these", position, selector.Sel.Name, err)
				return true
			}
			if !docsRoutePattern.MatchString(pattern) {
				t.Errorf("%s: route pattern %q is not of the form \"METHOD /path\"", position, pattern)
				return true
			}
			patterns = append(patterns, pattern)
			return true
		})
	}
	return patterns
}

// documentedRoutes returns the normalized routes of the "### METHOD /path"
// headings of docs/API.md. A heading can hold several routes, split by " · ".
func documentedRoutes(t *testing.T) map[string]struct{} {
	t.Helper()
	content, err := os.ReadFile("../../docs/API.md")
	if err != nil {
		t.Fatal(err)
	}
	routes := map[string]struct{}{}
	for _, line := range strings.Split(string(content), "\n") {
		heading, ok := strings.CutPrefix(line, docsRouteHeadingPrefix)
		if !ok {
			continue
		}
		for _, route := range strings.Split(heading, " · ") {
			route = strings.TrimSpace(route)
			if docsRoutePattern.MatchString(route) {
				routes[normalizeRoute(route)] = struct{}{}
			}
		}
	}
	return routes
}

func TestDocsListEveryRoute(t *testing.T) {
	patterns := registeredRoutes(t)
	if len(patterns) == 0 {
		t.Fatal("found no routes in the source: the test is broken")
	}
	documented := documentedRoutes(t)
	for _, pattern := range patterns {
		if _, ok := documented[normalizeRoute(pattern)]; ok {
			continue
		}
		if _, ok := exemptionReasonsByRoute[pattern]; ok {
			continue
		}
		t.Errorf("route %q is not in docs/API.md: add a %q section, or add the route to exemptionReasonsByRoute with the reason", pattern, docsRouteHeadingPrefix+pattern)
	}
}
