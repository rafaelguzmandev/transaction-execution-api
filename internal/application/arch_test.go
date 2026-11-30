package application

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Dependency rule (constitution §5): application may import the stdlib and
// domain, never an adapter; and domain must not import application (guarded
// by TestDomain_ImportsOnlyStdlib).
func TestApplication_ImportsOnlyStdlibAndDomain(t *testing.T) {
	const domainPkg = "github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			first, _, _ := strings.Cut(path, "/")
			if path != domainPkg && strings.Contains(first, ".") {
				t.Errorf("%s imports %q; application may only import the stdlib and domain", name, path)
			}
		}
	}
}
