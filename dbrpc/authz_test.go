package dbrpc

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// parsePackageSources parses the package's non-test Go files.
func parsePackageSources(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, p, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[p] = f
	}
	return fset, files
}

// actionCaseLabels returns the string case labels of every `switch action` in the named
// function, which is how admin and archiveAdmin dispatch.
func actionCaseLabels(t *testing.T, files map[string]*ast.File, fn string) []string {
	t.Helper()
	var labels []string
	found := false
	for _, f := range files {
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Name.Name != fn || fd.Body == nil {
				continue
			}
			found = true
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				sw, ok := n.(*ast.SwitchStmt)
				if !ok {
					return true
				}
				if id, ok := sw.Tag.(*ast.Ident); !ok || id.Name != "action" {
					return true
				}
				for _, stmt := range sw.Body.List {
					for _, e := range stmt.(*ast.CaseClause).List {
						lit, ok := e.(*ast.BasicLit)
						if !ok || lit.Kind != token.STRING {
							t.Fatalf("%s: non-literal admin action case %T", fn, e)
						}
						s, err := strconv.Unquote(lit.Value)
						if err != nil {
							t.Fatal(err)
						}
						labels = append(labels, s)
					}
				}
				return true
			})
		}
	}
	if !found || len(labels) == 0 {
		t.Fatalf("found no `switch action` cases in %s", fn)
	}
	return labels
}

func authzNeed(l authLevel) string {
	switch l {
	case needOperator:
		return "operator"
	case needDaemon:
		return "daemon"
	}
	return l.String()
}

// TestAuthzTablesCoverDispatch keeps the classification and TestMaintenanceAuthorizationByLevel
// complete: every admin action the dispatch knows has a level and a row on each table type that
// takes it, every gated request has a row, and no handler gates on the options directly.
func TestAuthzTablesCoverDispatch(t *testing.T) {
	_, files := parsePackageSources(t)

	rows := map[string]authzRow{}
	bySubject := map[string][]authzRow{}
	for _, r := range append(authzRows(), authzRow{name: "restore", subject: "restore", need: "operator"}) {
		if _, dup := rows[r.name]; dup {
			t.Fatalf("duplicate row %q", r.name)
		}
		rows[r.name] = r
		bySubject[r.subject] = append(bySubject[r.subject], r)
	}

	// Every admin action, per table type, has a row whose level matches adminActionLevels, and
	// adminActionLevels names exactly the dispatched actions.
	dispatched := map[string]bool{}
	adminRowsSeen := map[string]bool{}
	for fn, kind := range map[string]string{"admin": "table", "archiveAdmin": "archive"} {
		for _, action := range actionCaseLabels(t, files, fn) {
			dispatched[action] = true
			name := "admin " + action + " on " + kind
			adminRowsSeen[name] = true
			r, ok := rows[name]
			if !ok {
				t.Errorf("%s dispatches %q but TestMaintenanceAuthorizationByLevel has no row %q", fn, action, name)
				continue
			}
			need, ok := adminActionLevels[action]
			if !ok {
				t.Errorf("admin action %q has no entry in adminActionLevels", action)
				continue
			}
			if r.need != authzNeed(need) {
				t.Errorf("row %q expects %s, adminActionLevels says %s", name, r.need, authzNeed(need))
			}
		}
	}
	for action := range adminActionLevels {
		if !dispatched[action] {
			t.Errorf("adminActionLevels lists %q, which neither admin nor archiveAdmin dispatches", action)
		}
	}
	for name := range rows {
		if strings.HasPrefix(name, "admin ") && name != "admin unknown action" && !adminRowsSeen[name] {
			t.Errorf("row %q names an admin action the dispatch does not have", name)
		}
	}

	// Every gated request has a row at its level, and every authorize call names a subject
	// requestLevels classifies (an unclassified one fails closed at run time; this fails first).
	for subject, need := range requestLevels {
		rs := bySubject[subject]
		if len(rs) == 0 {
			t.Errorf("request %q has no row in TestMaintenanceAuthorizationByLevel", subject)
			continue
		}
		matched := false
		for _, r := range rs {
			matched = matched || r.need == authzNeed(need)
		}
		if !matched {
			t.Errorf("no row for %q expects %s", subject, authzNeed(need))
		}
	}
	called := map[string]bool{}
	for name, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "authorize" || len(call.Args) != 1 {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				t.Errorf("%s: authorize with a non-literal subject", name)
				return true
			}
			s, _ := strconv.Unquote(lit.Value)
			called[s] = true
			if _, ok := requestLevels[s]; !ok {
				t.Errorf("%s: authorize(%q) has no entry in requestLevels", name, s)
			}
			return true
		})
	}
	for subject := range requestLevels {
		if !called[subject] {
			t.Errorf("requestLevels lists %q, which no handler authorizes", subject)
		}
	}

	// No handler gates on the options or writes its own refusal: the classification lives in
	// authz.go, where the tables above can see it.
	var stray []string
	for name, f := range files {
		if name == "authz.go" {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if n.Sel.Name == "Privileged" || n.Sel.Name == "Administrator" {
					stray = append(stray, name+": ."+n.Sel.Name)
				}
			case *ast.BasicLit:
				if n.Kind == token.STRING && (strings.Contains(n.Value, "requires DAEMON") ||
					strings.Contains(n.Value, "requires ADMINISTRATOR")) {
					stray = append(stray, name+": "+n.Value)
				}
			}
			return true
		})
	}
	sort.Strings(stray)
	for _, s := range stray {
		t.Errorf("authorization decided outside authz.go: %s", s)
	}
}
