package contracts_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// What a person reads calls a space a space. The word "workspace" is left for the files
// of a session, in the few messages listed here.
func TestNoMessageCallsASpaceAWorkspace(t *testing.T) {
	word := regexp.MustCompile(`(?i)(^|[^/\w])workspaces?\b`)
	sessionFiles := []string{"workspaces of a sandbox kind", "workspaces of the earlier", "clear old workspace"}
	fset := token.NewFileSet()
	for _, dir := range []string{"../../cmd", "../../internal", "../../plugins"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				text, _ := strconv.Unquote(lit.Value)
				// A message has words; a path, a key or a wire value has none.
				if !strings.Contains(text, " ") || !word.MatchString(text) {
					return true
				}
				for _, phrase := range sessionFiles {
					if strings.Contains(text, phrase) {
						return true
					}
				}
				t.Errorf("%s: %q says workspace", fset.Position(lit.Pos()), text)
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
