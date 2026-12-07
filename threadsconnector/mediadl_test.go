// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
)

// mediadl's downloader is a package global shared with the Instagram and
// Messenger bridges in the same process: a proxy set here would also route
// their media downloads. Threads may only call mediadl.SetHTTP.
func TestThreadsNeverProxiesSharedMediaDownloader(t *testing.T) {
	for _, dir := range []string{".", "../threadsmeow"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		for _, path := range files {
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "mediadl" && sel.Sel.Name != "SetHTTP" && sel.Sel.Name[:3] == "Set" {
					t.Errorf("%s: mediadl.%s changes a downloader shared with Instagram and Messenger; use mediadl.SetHTTP with the bridge's settings only", fset.Position(sel.Pos()), sel.Sel.Name)
				}
				return true
			})
		}
	}
}
