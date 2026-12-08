package cmd

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

const whatsappInfrastructureImport = "github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"

// Static pin: initApp must start the WhatsApp Web version guard as an unconditional
// top-level statement BEFORE any store or client is created. The guard refreshes the
// client version the first handshake advertises (a stale one fails every connect with
// 405 "Client outdated"); started after the clients it would be too late for them, and
// behind a condition it could be skipped entirely. initApp wires live storage, so the
// pin reads its syntax tree instead of running it.
func TestInitAppStartsTheWAVersionGuardBeforeTheFirstClient(t *testing.T) {
	source, err := os.ReadFile("root.go")
	if err != nil {
		t.Fatalf("read root.go: %v", err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), "root.go", source, 0)
	if err != nil {
		t.Fatalf("parse root.go: %v", err)
	}

	whatsappName := ""
	for _, spec := range file.Imports {
		path, _ := strconv.Unquote(spec.Path.Value)
		if path != whatsappInfrastructureImport {
			continue
		}
		whatsappName = path[strings.LastIndex(path, "/")+1:]
		if spec.Name != nil {
			whatsappName = spec.Name.Name
		}
	}
	if whatsappName == "" {
		t.Fatalf("root.go does not import %s", whatsappInfrastructureImport)
	}

	var initApp *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "initApp" {
			initApp = fn
		}
	}
	if initApp == nil || initApp.Body == nil {
		t.Fatalf("root.go has no initApp function to pin")
	}

	// selectorName names "pkg.Func" when fun is such a call target, else "".
	selectorName := func(fun ast.Expr) string {
		sel, ok := fun.(*ast.SelectorExpr)
		if !ok {
			return ""
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != whatsappName {
			return ""
		}
		return sel.Sel.Name
	}
	// isGuardCall reports whether a top-level statement IS the unconditional call
	// whatsapp.StartWAVersionGuard(ctx). A nested or conditional call is not a
	// top-level statement and therefore does not count.
	isGuardCall := func(stmt ast.Stmt) bool {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok {
			return false
		}
		call, ok := expr.X.(*ast.CallExpr)
		return ok && selectorName(call.Fun) == "StartWAVersionGuard"
	}
	// createsClient reports whether a statement creates a store, a client or the
	// device manager anywhere inside it, including assignments and if-initializers.
	createsClient := func(stmt ast.Stmt) bool {
		found := false
		ast.Inspect(stmt, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if ok && !found {
				switch selectorName(call.Fun) {
				case "InitWaDB", "InitWaCLI", "InitializeDeviceManager", "GetDeviceManager":
					found = true
				}
			}
			return !found
		})
		return found
	}

	guardIndex, firstClientIndex := -1, -1
	for i, stmt := range initApp.Body.List {
		if isGuardCall(stmt) {
			if guardIndex != -1 {
				t.Fatalf("initApp calls %s.StartWAVersionGuard more than once", whatsappName)
			}
			guardIndex = i
		}
		if firstClientIndex == -1 && createsClient(stmt) {
			firstClientIndex = i
		}
	}

	if guardIndex == -1 {
		t.Fatalf("initApp must call %s.StartWAVersionGuard as an unconditional top-level statement", whatsappName)
	}
	if firstClientIndex == -1 {
		t.Fatalf("initApp no longer creates a store or client through %s; update this pin so the ordering check cannot be vacuous", whatsappName)
	}
	if guardIndex > firstClientIndex {
		t.Fatalf("initApp must start the version guard (statement %d) before the first store or client is created (statement %d)", guardIndex, firstClientIndex)
	}
}
