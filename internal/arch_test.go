package internal_test

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const modulePrefix = "github.com/nikonikowuw/Zhulong/"

type goListPkg struct {
	ImportPath string
	Imports    []string
	CgoFiles   []string
}

func loadInternalPackages(t *testing.T) map[string]goListPkg {
	t.Helper()
	cmd := exec.Command("go", "list", "-json", "./...")
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list -json ./... failed: %v\n%s", err, errBuf.String())
	}

	pkgs := make(map[string]goListPkg)
	dec := json.NewDecoder(&out)
	for {
		var p goListPkg
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("decode go list output: %v", err)
		}
		if strings.HasPrefix(p.ImportPath, modulePrefix+"internal") {
			pkgs[p.ImportPath] = p
		}
	}
	return pkgs
}

func shortPkg(importPath string) string {
	return strings.TrimPrefix(importPath, modulePrefix)
}

func TestArchCGOBoundary(t *testing.T) {
	pkgs := loadInternalPackages(t)

	// Direct import "C" is allowed exclusively in internal/engine.
	for path, p := range pkgs {
		short := shortPkg(path)
		if len(p.CgoFiles) > 0 && short != "internal/engine" {
			t.Errorf("direct CGO (import \"C\") forbidden outside internal/engine: %s (%v)", short, p.CgoFiles)
		}
	}

	// Transitive dependency on internal/engine (CGO + static FFmpeg) is locked
	// to a shrinking allow-list; Wave 3 removes record, alertpush, and gb28181.
	engineAllow := map[string]bool{
		"internal/engine":    true,
		"internal/camera":    true,
		"internal/app":       true,
		"internal/record":    true, // Wave 3: extract Snapshot* types out of engine
		"internal/alertpush": true, // Wave 3: extract eventtypes out of record
		"internal/gb28181":   true, // Wave 3: sever camera DTO/helper dependency
	}
	enginePath := modulePrefix + "internal/engine"
	memo := make(map[string]bool)
	var reachesEngine func(string) bool
	reachesEngine = func(p string) bool {
		if p == enginePath {
			return true
		}
		if v, ok := memo[p]; ok {
			return v
		}
		memo[p] = false
		pkg, ok := pkgs[p]
		if !ok {
			return false
		}
		for _, imp := range pkg.Imports {
			if reachesEngine(imp) {
				memo[p] = true
				return true
			}
		}
		return false
	}

	for path := range pkgs {
		short := shortPkg(path)
		if reachesEngine(path) && !engineAllow[short] {
			t.Errorf("unexpected transitive internal/engine (CGO) dependency in %s", short)
		}
	}
}

func TestArchImportBoundaries(t *testing.T) {
	pkgs := loadInternalPackages(t)

	// Existing cross-layer edges slated for removal in Wave 3. No new edges may
	// be added here; entries should only be deleted as Wave 3 removes them.
	edgeAllow := map[string]string{
		"internal/algorithm -> internal/task":    "Wave 3: invert to task -> algorithm",
		"internal/mediafile -> internal/storage": "Wave 3: move provider.go adapters to internal/app",
		"internal/camera -> internal/auth":       "Wave 3: inject session token lookup func",
		"internal/storage -> internal/audit":     "Wave 3: replace with narrow SystemEventRecorder",
	}

	// Zero-business foundation leaves must not depend on HTTP/ORM/domain packages.
	foundationPkgs := map[string]bool{
		"internal/apperr":   true,
		"internal/idutil":   true,
		"internal/logctx":   true,
		"internal/logsafe":  true,
		"internal/aitypes":  true,
		"internal/algoipc":  true,
		"internal/schedule": true,
		"internal/region":   true,
		"internal/webui":    true,
	}

	for path, p := range pkgs {
		from := shortPkg(path)
		for _, imp := range p.Imports {
			if !strings.HasPrefix(imp, modulePrefix+"internal") {
				continue
			}
			to := shortPkg(imp)
			edge := from + " -> " + to

			if to == "internal/app" && from != "internal/app" {
				t.Errorf("reverse import of composition root forbidden: %s", edge)
			}
			if foundationPkgs[from] && !foundationPkgs[to] {
				t.Errorf("foundation leaf must only import foundation leaves: %s", edge)
			}
			if from == "internal/audit" && (to == "internal/httputil" || to == "internal/httpmiddleware") {
				// Existing audit/apperr/httputil edge is documented; disallow new HTTP middleware coupling.
				if to == "internal/httpmiddleware" {
					t.Errorf("audit core must not import httpmiddleware: %s", edge)
				}
			}
			if _, ok := edgeAllow[edge]; ok {
				continue
			}
			if (from == "internal/algorithm" && to == "internal/task") ||
				(from == "internal/mediafile" && to == "internal/storage") ||
				(from == "internal/camera" && to == "internal/auth") ||
				(from == "internal/storage" && to == "internal/audit") {
				t.Errorf("forbidden dependency edge: %s", edge)
			}
		}
	}
}

func TestArchTableOwnershipAndAppPurity(t *testing.T) {
	// Authoritative owning package (relative to internal/) for all 25 active tables.
	owners := map[string]string{
		"cameras":                  "camera",
		"camera_streams":           "camera",
		"gb_devices":               "gb28181",
		"gb_channels":              "gb28181",
		"gb28181_configs":          "gb28181",
		"users":                    "auth",
		"api_tokens":               "apitoken",
		"audit_logs":               "audit",
		"system_async_jobs":        "asyncjob",
		"system_time_configs":      "systemtime",
		"system_settings":          "systeminfo",
		"system_metadata":          "storage",
		"alert_destinations":       "alertpush",
		"algorithms":               "algorithm",
		"analysis_tasks":           "task",
		"task_algorithms":          "task",
		"persons":                  "person",
		"person_faces":             "person",
		"canvas_maps":              "spatial",
		"camera_canvas_positions":  "spatial",
		"recognitions":             "record",
		"alarms":                   "record",
		"captures":                 "record",
		"pending_snapshot_deletes": "record",
		"event_clips":              "recording",
	}

	// Read-only cross-table references scheduled for cleanup in Wave 3.
	// Any new cross-package Table()/TableName() or any SQL in internal/app fails immediately.
	readOnlyAllow := map[string]bool{
		"algorithm/impact_store.go:alarms":          true,
		"algorithm/impact_store.go:analysis_tasks":  true,
		"algorithm/impact_store.go:captures":        true,
		"algorithm/impact_store.go:recognitions":    true,
		"algorithm/impact_store.go:task_algorithms": true,
		"record/algorithm_resolver.go:algorithms":   true,
		"record/store.go:person_faces":              true,
		"record/store.go:persons":                   true,
		"spatial/store.go:cameras":                  true,
		"spatial/store.go:captures":                 true,
		"spatial/store.go:recognitions":             true,
		"task/store.go:algorithms":                  true,
	}

	fset := token.NewFileSet()
	appForbidden := regexp.MustCompile(`\.DB\(\)\.(Exec|Raw)\(|\.Table\(`)
	tableNamePattern := regexp.MustCompile(`^([a-z0-9_]+)`)

	err := filepath.WalkDir(".", func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == "migrations" || name == "apidocs" || name == "testdata" || name == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel := filepath.ToSlash(p)
		pkgDir := filepath.ToSlash(filepath.Dir(p))

		if pkgDir == "app" {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if loc := appForbidden.FindString(string(data)); loc != "" {
				t.Errorf("internal/app must not contain raw SQL or Table() calls: %s matched %q", rel, loc)
			}
		}

		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			// Check func (...) TableName() string { return "<table>" }
			if fn, ok := n.(*ast.FuncDecl); ok && fn.Name.Name == "TableName" && fn.Body != nil {
				ast.Inspect(fn.Body, func(bn ast.Node) bool {
					ret, ok := bn.(*ast.ReturnStmt)
					if !ok || len(ret.Results) != 1 {
						return true
					}
					lit, ok := ret.Results[0].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						return true
					}
					tbl, err := strconv.Unquote(lit.Value)
					if err != nil {
						return true
					}
					owner, known := owners[tbl]
					if known && owner != pkgDir {
						t.Errorf("duplicate/foreign TableName() for %q in internal/%s (owner: internal/%s)", tbl, rel, owner)
					}
					return true
				})
			}

			// Check .Table("<table> ...")
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Table" {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			rawTbl, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			m := tableNamePattern.FindStringSubmatch(strings.TrimSpace(rawTbl))
			if len(m) < 2 {
				return true
			}
			tbl := m[1]
			owner, known := owners[tbl]
			if !known || owner == pkgDir {
				return true
			}
			if !readOnlyAllow[rel+":"+tbl] {
				t.Errorf("cross-package Table(%q) access in internal/%s (owner: internal/%s)", tbl, rel, owner)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}
}

func TestArchSwaggerDirParity(t *testing.T) {
	makefileData, err := os.ReadFile(filepath.Join("..", "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	dirRe := regexp.MustCompile(`swag[^\n]*--dir\s+([^\s\\]+)`)
	matches := dirRe.FindAllStringSubmatch(string(makefileData), -1)
	if len(matches) == 0 {
		t.Fatal("could not find swag --dir list in Makefile")
	}

	covered := make(map[string]bool)
	for _, d := range strings.Split(matches[0][1], ",") {
		covered[strings.TrimSpace(d)] = true
	}

	routerPkgs := make(map[string]bool)
	err = filepath.WalkDir(".", func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "apidocs" || d.Name() == "migrations" || d.Name() == "testdata" || d.Name() == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte("@Router ")) {
			routerPkgs[filepath.ToSlash(filepath.Join("internal", filepath.Dir(p)))] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}

	var missing []string
	for pkg := range routerPkgs {
		isCovered := covered[pkg]
		if !isCovered {
			for root := range covered {
				if strings.HasPrefix(pkg, root+"/") {
					isCovered = true
					break
				}
			}
		}
		if !isCovered {
			missing = append(missing, pkg)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("packages with @Router missing from Makefile api-docs --dir: %v", missing)
	}
}
