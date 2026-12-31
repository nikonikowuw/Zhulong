package app

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// TestNewRegistersAllRouteGroups pins the assembled HTTP surface. The explicit
// route slices replaced the former Fx value groups, so a registrar dropped from
// New must fail here rather than at runtime.
func TestNewRegistersAllRouteGroups(t *testing.T) {
	restoreLogger := zap.ReplaceGlobals(zap.NewNop())
	defer restoreLogger()

	config := DefaultConfig()
	config.DataDir = t.TempDir()
	config.ConfigPath = ""
	// Keep assembly quiet; the baseline test is about route counts, not logs.
	config.Logging.Level = "error"

	application, err := New(config)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// New does not start the host; Stop on an unstarted runtime is a no-op walk
	// that also releases the log sink.
	t.Cleanup(func() {
		if stopErr := application.runtime.Stop(context.Background()); stopErr != nil {
			t.Logf("runtime Stop cleanup: %v", stopErr)
		}
	})

	want := routeCounts{
		public:    4,
		protected: 16,
		upload:    3,
		openAPI:   1,
	}
	if application.routes != want {
		t.Fatalf("route groups = %+v, want %+v", application.routes, want)
	}

	engine, ok := application.runtime.server.Handler.(*gin.Engine)
	if !ok {
		t.Fatalf("HTTP handler = %T, want *gin.Engine", application.runtime.server.Handler)
	}
	registered := make(map[string]bool)
	for _, ri := range engine.Routes() {
		registered[ri.Method+" "+ri.Path] = true
	}
	for _, wantRoute := range []string{
		"GET /api/v1/system/jobs",
		"GET /api/v1/system/jobs/:id",
		"POST /api/v1/system/jobs/:id/cancel",
	} {
		if !registered[wantRoute] {
			t.Errorf("expected route %q to be registered", wantRoute)
		}
	}
}

// TestWiringRouteRegistrarsAllMounted ensures every RouteRegistrar returned by
// provide* in wiring_*.go is actually placed into one of the four route slices
// in New. This catches silent drops like losing asyncJobsComp.ProtectedRoutes
// when migrating away from value groups.
func TestWiringRouteRegistrarsAllMounted(t *testing.T) {
	fset := token.NewFileSet()
	wiringFiles, err := filepath.Glob("wiring_*.go")
	if err != nil {
		t.Fatalf("glob wiring_*.go: %v", err)
	}
	if len(wiringFiles) == 0 {
		t.Fatal("no wiring_*.go files found")
	}

	outFields := make(map[string][]string) // outStruct -> []RouteRegistrarField
	providerOut := make(map[string]string) // provideFunc -> outStruct

	for _, file := range wiringFiles {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					st, ok := ts.Type.(*ast.StructType)
					if !ok {
						continue
					}
					for _, field := range st.Fields.List {
						ident, ok := field.Type.(*ast.Ident)
						if !ok || ident.Name != "RouteRegistrar" {
							continue
						}
						for _, name := range field.Names {
							outFields[ts.Name.Name] = append(outFields[ts.Name.Name], name.Name)
						}
					}
				}
			case *ast.FuncDecl:
				if d.Recv != nil || !strings.HasPrefix(d.Name.Name, "provide") || d.Type.Results == nil || len(d.Type.Results.List) == 0 {
					continue
				}
				if ident, ok := d.Type.Results.List[0].Type.(*ast.Ident); ok {
					providerOut[d.Name.Name] = ident.Name
				}
			}
		}
	}

	appFile, err := parser.ParseFile(fset, "app.go", nil, 0)
	if err != nil {
		t.Fatalf("parse app.go: %v", err)
	}

	routeSlices := map[string]bool{
		"publicRoutes":    true,
		"protectedRoutes": true,
		"uploadRoutes":    true,
		"openAPIRoutes":   true,
	}
	varTargets := make(map[string]string) // localVar -> outStruct
	mounted := make(map[string]bool)      // "localVar.Field" -> true

	for _, decl := range appFile.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "New" || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok || len(assign.Lhs) == 0 || len(assign.Rhs) == 0 {
				return true
			}
			lhs, ok := assign.Lhs[0].(*ast.Ident)
			if !ok {
				return true
			}
			if call, ok := assign.Rhs[0].(*ast.CallExpr); ok {
				if fnIdent, ok := call.Fun.(*ast.Ident); ok {
					if outType, exists := providerOut[fnIdent.Name]; exists && len(outFields[outType]) > 0 {
						varTargets[lhs.Name] = outType
					}
				}
			}
			if routeSlices[lhs.Name] {
				if lit, ok := assign.Rhs[0].(*ast.CompositeLit); ok {
					for _, elt := range lit.Elts {
						if sel, ok := elt.(*ast.SelectorExpr); ok {
							if x, ok := sel.X.(*ast.Ident); ok {
								mounted[x.Name+"."+sel.Sel.Name] = true
							}
						}
					}
				}
			}
			return true
		})
	}

	if len(varTargets) == 0 {
		t.Fatal("failed to discover any provider RouteRegistrar variables in app.New")
	}
	for varName, outType := range varTargets {
		for _, field := range outFields[outType] {
			key := varName + "." + field
			if !mounted[key] {
				t.Errorf("RouteRegistrar %s (from %s) is constructed in app.New but not mounted in any route slice", key, outType)
			}
		}
	}
}
