package mime

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestHeaderParserCallers: every parser of a mail header without a limit of
// its own is called only where the header is limited before. A new call
// belongs behind LimitHeader or ParseMediaType, and then into this list.
// Counter-proof: add a call.
func TestHeaderParserCallers(t *testing.T) {
	parsers := map[string][]string{
		"github.com/emersion/go-message":           {"Read", "ReadWithOptions"},
		"github.com/emersion/go-message/mail":      {"CreateReader"},
		"github.com/emersion/go-message/textproto": {"ReadHeader"},
		"net/mail": {"ReadMessage"},
		"mime":     {"ParseMediaType"},
	}
	want := map[string]int{
		"internal/archive/exchange_import.go ReadMessage": 1, // readMessageHeader counts
		"internal/archive/headers.go ReadMessage":         1, // LimitHeader
		"internal/archive/import.go ReadMIMEHeader":       1, // LimitHeader
		"internal/jreport/jreport.go ReadMessage":         1, // readHeader counts
		"internal/mime/walk.go ParseMediaType":            1, // ParseMediaType
		"internal/mime/walk.go ReadHeader":                1, // headerMeter
		"internal/web/middleware.go ParseMediaType":       2, // the header of an HTTP request
	}
	got := map[string]int{}
	const root = "../.."
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			funcs := map[string][]string{} // by the package's name in this file
			for _, imp := range file.Imports {
				p, _ := strconv.Unquote(imp.Path.Value)
				if names, ok := parsers[p]; ok {
					name := strings.TrimPrefix(p[strings.LastIndex(p, "/")+1:], "go-")
					if imp.Name != nil {
						name = imp.Name.Name
					}
					funcs[name] = names
				}
			}
			rel, _ := filepath.Rel(root, path)
			ast.Inspect(file, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, _ := sel.X.(*ast.Ident)
				if sel.Sel.Name == "ReadMIMEHeader" || pkg != nil && slices.Contains(funcs[pkg.Name], sel.Sel.Name) {
					got[filepath.ToSlash(rel)+" "+sel.Sel.Name]++
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("header parsers are called in\n%v, want\n%v", got, want)
	}
}
