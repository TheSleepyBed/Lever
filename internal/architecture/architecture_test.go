package architecture_test

// Architecture dependency test (docs/architecture/
// ARCHITECTURE_RULES.md + MODULE_DEPENDENCY_MAP.md). It parses
// the production import graph with go/parser (ImportsOnly, so
// build-tagged files for every platform are seen, unlike
// `go list` on one OS) and asserts the layer rules:
//
//	allowed:   API -> Application, Application -> Domain,
//	           Application -> Repository Interface (consumer-side
//	           interfaces; there is no repository package),
//	           Infrastructure -> Repository Interface (it
//	           implements domain-defined Store interfaces),
//	           Compose -> every module (assembly only)
//	forbidden: Domain -> API, Domain -> Infrastructure,
//	           Workflow -> dsh internals (agent/acp,
//	           agent/daemon), API -> direct database access,
//	           module A -> module B's internal implementation
//
// Formal allowances, encoded in the rules rather than the
// exception list (per the audit, so the list keeps its signal):
//   - ADR-0011 leaf packages (errcode/jsonstore/env/atomicfile/
//     sqlite/zipguard/instancelock): zero-business-dependency
//     technical capabilities any module may import. The leaves
//     themselves must stay pure (jsonstore -> atomicfile only).
//   - internal/kernel (M12 step 3): the shared-kernel leaf —
//     value types (NodeType/SideEffect/status enums/Envelope)
//     every module speaks, owned by none. Anyone may import it;
//     it may import only the errcode leaf.
//   - Workflow-runtime contract edges (M12 step 3): task/
//     scheduler (the workflow runtime) and task/cron (the
//     trigger that constructs runs) may import workflow/workflow
//     for the aggregate types they drive/construct; workflow
//     never imports them back. Policy/tools do NOT get this
//     allowance — they use kernel types + their own inputs.
//   - observability/obs recording edges: business -> obs is the
//     one sanctioned cross-module direction; obs never imports
//     business code back.
//   - infrastructure repositories -> the domain packages whose
//     Store interfaces / aggregate types they implement/persist
//     (registrystore -> mcp/skill; state ->
//     workflow/workflow, M12 step 3; approvalstore ->
//     approval, M12 step 5).
//   - embedded-asset packages (frontend/prompt/templates/
//     skills) may be imported by anyone; they hold content, not
//     business state.
//   - same-module edges (task/cron -> task/task) and
//     application -> application edges are internal.
//
// Everything else that violates a rule must be registered in
// exceptions_test.go as one exact edge with Rule/Reason/Owner/
// Expires. The list is a ratchet: it may only shrink
// (exceptionBaseline), a stale or expired entry fails, and a
// new violating edge without an entry fails. Three rules are
// non-exceptable because M1/M2 cleared them for good:
// domain -> API, workflow -> dsh internals, and API direct
// database access (SQL text, .SQL() handles, database/sql).
//
// Scope: production files only. _test.go wiring is assembly
// (fixtures legitimately construct concrete stores); the older
// boundary tests under knowledge/observability/infrastructure
// still cover their slices and coexist with this test.

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Layer classification (MODULE_DEPENDENCY_MAP.md §0: the repo
// has no domain/repository packages, so layers are mapped onto
// the existing module tree).
const (
	layerAPI     = "api"
	layerApp     = "app"
	layerCompose = "compose"
	layerInfra   = "infrastructure"
	layerAssets  = "assets"
	// Domain layers are "domain:<module>".
)

var domainModules = map[string]bool{
	"agent": true, "knowledge": true, "model": true,
	"observability": true, "policy": true, "task": true,
	"tools": true, "workflow": true,
}

var leafInfra = map[string]bool{
	"lever/internal/infrastructure/errcode":      true,
	"lever/internal/infrastructure/jsonstore":    true,
	"lever/internal/infrastructure/env":          true,
	"lever/internal/infrastructure/atomicfile":   true,
	"lever/internal/infrastructure/sqlite":       true,
	"lever/internal/infrastructure/zipguard":     true,
	"lever/internal/infrastructure/instancelock": true,
	"lever/internal/infrastructure/version":      true,
}

const kernelPkg = "lever/internal/kernel"

// workflowContractEdges are the sanctioned task -> workflow
// aggregate edges (see header). Exact edges, not a wildcard:
// any other cross-module edge into workflow/workflow still
// needs an exception entry.
var workflowContractEdges = map[edge]bool{
	{"lever/internal/task/scheduler", "lever/internal/workflow/workflow"}: true,
	{"lever/internal/task/cron", "lever/internal/workflow/workflow"}:      true,
}

var assetPkgs = map[string]bool{
	"lever/frontend": true, "lever/prompt": true,
	"lever/templates": true, "lever/skills": true,
}

// Infrastructure repositories implement/persist these domain
// types, so importing them is the sanctioned Infrastructure ->
// Repository Interface direction.
var repoImplements = map[string]map[string]bool{
	"lever/internal/infrastructure/registrystore": {
		"lever/internal/tools/mcp":   true,
		"lever/internal/tools/skill": true,
	},
	"lever/internal/infrastructure/state": {
		"lever/internal/workflow/workflow": true,
	},
	"lever/internal/infrastructure/approvalstore": {
		"lever/internal/policy/approval": true,
	},
}

const obsPkg = "lever/internal/observability/obs"

func layerOf(pkg string) (string, bool) {
	switch {
	case pkg == "lever/internal/api" || pkg == "lever/server/mcp/collaboration":
		// The collaboration MCP server is an adapter layer like
		// the HTTP API, held to the same rule.
		return layerAPI, true
	case strings.HasPrefix(pkg, "lever/internal/app/"):
		return layerApp, true
	case pkg == "lever/internal/compose" ||
		strings.HasPrefix(pkg, "lever/cmd/") ||
		strings.HasSuffix(pkg, "/cmd"):
		// Composition roots: compose plus main packages.
		return layerCompose, true
	case pkg == kernelPkg:
		return layerInfra, true // leaf; purity enforced in violation()
	case strings.HasPrefix(pkg, "lever/internal/infrastructure/"):
		return layerInfra, true
	case assetPkgs[pkg]:
		return layerAssets, true
	}
	rest, ok := strings.CutPrefix(pkg, "lever/internal/")
	if ok {
		if mod, _, found := strings.Cut(rest, "/"); found && domainModules[mod] {
			return "domain:" + mod, true
		}
	}
	return "", false
}

// Rule names. The first three are non-exceptable (M1/M2 cleared
// them; they must never come back, not even via the list).
const (
	ruleDomainAPI       = "domain-no-api"
	ruleWorkflowDSH     = "workflow-no-dsh-internals"
	ruleAPIDirectDB     = "api-no-direct-db"
	ruleLeafPurity      = "infra-leaf-purity"
	ruleAPIBypass       = "api-only-application"
	ruleAppNonLeafInfra = "app-no-nonleaf-infrastructure"
	ruleAppReverse      = "app-no-reverse-dependency"
	ruleDomainNonLeaf   = "domain-no-nonleaf-infrastructure"
	ruleCrossModule     = "no-cross-module-internals"
	ruleDomainOther     = "domain-no-reverse-dependency"
	ruleInfraReverse    = "infrastructure-only-repository-interfaces"
	ruleAssetsOther     = "assets-no-business-dependency"
)

var nonExceptable = map[string]bool{
	ruleDomainAPI: true, ruleWorkflowDSH: true,
	ruleAPIDirectDB: true, ruleLeafPurity: true,
}

// violation returns the rule an edge breaks, or "" if allowed.
func violation(from, to string) string {
	fromLayer, _ := layerOf(from)
	toLayer, _ := layerOf(to)
	if fromLayer == layerCompose {
		return "" // assembly root may import every module
	}
	if from == kernelPkg {
		// Shared kernel stays pure: errcode leaf only.
		if to == "lever/internal/infrastructure/errcode" {
			return ""
		}
		return ruleLeafPurity
	}
	if leafInfra[from] {
		// Leaves stay pure; jsonstore -> atomicfile is the one
		// sanctioned leaf-to-leaf edge.
		if from == "lever/internal/infrastructure/jsonstore" &&
			to == "lever/internal/infrastructure/atomicfile" {
			return ""
		}
		return ruleLeafPurity
	}
	if leafInfra[to] || to == kernelPkg || to == obsPkg || assetPkgs[to] {
		return "" // formal allowances, see header
	}
	if workflowContractEdges[edge{from, to}] {
		return ""
	}
	// Workflow must never reach into dsh internals, whatever
	// the generic cross-module rule would say.
	if strings.HasPrefix(from, "lever/internal/workflow/") &&
		(to == "lever/internal/agent/acp" || to == "lever/internal/agent/daemon") {
		return ruleWorkflowDSH
	}
	switch {
	case fromLayer == layerAPI:
		if toLayer == layerApp {
			return ""
		}
		return ruleAPIBypass
	case fromLayer == layerApp:
		if toLayer == layerApp || strings.HasPrefix(toLayer, "domain:") {
			return ""
		}
		if toLayer == layerInfra {
			return ruleAppNonLeafInfra
		}
		return ruleAppReverse
	case strings.HasPrefix(fromLayer, "domain:"):
		if toLayer == fromLayer {
			return "" // same module
		}
		switch {
		case toLayer == layerAPI:
			return ruleDomainAPI
		case toLayer == layerInfra:
			return ruleDomainNonLeaf
		case strings.HasPrefix(toLayer, "domain:"):
			return ruleCrossModule
		default:
			return ruleDomainOther
		}
	case fromLayer == layerInfra:
		if toLayer == layerInfra {
			return ""
		}
		if repoImplements[from][to] {
			return ""
		}
		return ruleInfraReverse
	case fromLayer == layerAssets:
		return ruleAssetsOther
	}
	return ruleDomainOther
}

type edge struct{ from, to string }

// prodGraph parses every production .go file in the repo and
// returns lever/* import edges with one evidence file each.
func prodGraph(t *testing.T) (map[edge]string, map[string][]string) {
	t.Helper()
	root := filepath.Join("..", "..")
	edges := map[edge]string{}
	filesByPkg := map[string][]string{}
	fset := token.NewFileSet()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case ".git", "node_modules", "frontend-src":
				return filepath.SkipDir
			}
			if strings.HasPrefix(info.Name(), ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		dir := filepath.ToSlash(filepath.Dir(rel))
		pkg := "lever"
		if dir != "." {
			pkg = "lever/" + dir
		}
		filesByPkg[pkg] = append(filesByPkg[pkg], rel)
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			to, err := strconv.Unquote(imp.Path.Value)
			if err != nil || !strings.HasPrefix(to, "lever/") || to == pkg {
				continue
			}
			e := edge{pkg, to}
			if _, seen := edges[e]; !seen {
				line := fset.Position(imp.Pos()).Line
				edges[e] = rel + ":" + strconv.Itoa(line)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking repo: %v", err)
	}
	return edges, filesByPkg
}

func TestArchitectureDependencyRules(t *testing.T) {
	edges, filesByPkg := prodGraph(t)

	// Every production package must be classified; a new module
	// cannot silently escape the rules.
	for pkg := range filesByPkg {
		if _, ok := layerOf(pkg); !ok {
			t.Errorf("package %s is not classified in layerOf; "+
				"assign it a layer in internal/architecture before adding it", pkg)
		}
	}

	// Index exceptions; duplicates and non-exceptable rules fail.
	byEdge := map[edge]exception{}
	for _, ex := range exceptions {
		e := edge{ex.From, ex.To}
		if _, dup := byEdge[e]; dup {
			t.Errorf("duplicate exception for %s -> %s", ex.From, ex.To)
		}
		byEdge[e] = ex
		if nonExceptable[ex.Rule] {
			t.Errorf("exception %s -> %s uses non-exceptable rule %s; "+
				"M1/M2 cleared this for good, fix the edge instead", ex.From, ex.To, ex.Rule)
		}
		if ex.Reason == "" || ex.Owner == "" {
			t.Errorf("exception %s -> %s lacks Reason/Owner", ex.From, ex.To)
		}
		expires, err := time.Parse("2006-01-02", ex.Expires)
		if err != nil {
			t.Errorf("exception %s -> %s has unparseable Expires %q (want YYYY-MM-DD)",
				ex.From, ex.To, ex.Expires)
		} else if time.Now().After(expires.Add(24 * time.Hour)) {
			t.Errorf("exception %s -> %s (%s) expired %s; clear the edge or "+
				"re-review and extend deliberately", ex.From, ex.To, ex.Rule, ex.Expires)
		}
	}

	// Ratchet: the list may only shrink.
	if len(exceptions) > exceptionBaseline {
		t.Errorf("exception list grew: %d entries, baseline %d. "+
			"New violations must be fixed, not registered; clearing an "+
			"edge means deleting its entry and lowering exceptionBaseline",
			len(exceptions), exceptionBaseline)
	}

	violating := map[edge]string{}
	var sorted []edge
	for e := range edges {
		if rule := violation(e.from, e.to); rule != "" {
			violating[e] = rule
			sorted = append(sorted, e)
		}
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].from != sorted[j].from {
			return sorted[i].from < sorted[j].from
		}
		return sorted[i].to < sorted[j].to
	})
	for _, e := range sorted {
		rule := violating[e]
		ex, registered := byEdge[e]
		if !registered {
			t.Errorf("architecture violation [%s] %s -> %s (%s); "+
				"fix the dependency or register the exact edge in "+
				"internal/architecture/exceptions_test.go with reason/owner/expiry",
				rule, e.from, e.to, edges[e])
			continue
		}
		if ex.Rule != rule {
			t.Errorf("exception %s -> %s registered under rule %s but the edge "+
				"violates %s; correct the entry", e.from, e.to, ex.Rule, rule)
		}
	}
	// Stale entries (edge cleared or never existed) fail so the
	// list cannot rot.
	for e, ex := range byEdge {
		if _, still := violating[e]; !still {
			t.Errorf("stale exception %s -> %s (%s): the edge no longer "+
				"violates; delete the entry and lower exceptionBaseline",
				e.from, e.to, ex.Rule)
		}
	}
}

var sqlText = regexp.MustCompile(
	`(?i)\b(UPDATE\s+\w+\s+SET|INSERT\s+INTO|DELETE\s+FROM|CREATE\s+TABLE|SELECT\s+.+\s+FROM)\b`)

// TestNoDirectDatabaseAccess covers what import edges cannot
// see: bare SQL and raw *sql.DB handles (migration M2). These
// are non-exceptable.
func TestNoDirectDatabaseAccess(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case ".git", "node_modules", "frontend-src":
				return filepath.SkipDir
			}
			if strings.HasPrefix(info.Name(), ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		src := string(raw)
		// M12: infrastructure/database owns the handle and the
		// infrastructure repositories (state/storage) borrow it
		// via .SQL(). The handle still must not escape
		// infrastructure into application/domain code.
		if strings.Contains(src, ".SQL()") &&
			!strings.HasPrefix(rel, "internal/infrastructure/") {
			t.Errorf("%s uses .SQL(): raw *sql.DB handles must not escape "+
				"infrastructure (M2 deleted the storage accessor; add a repository method instead)", rel)
		}
		if strings.Contains(src, `"database/sql"`) &&
			!strings.HasPrefix(rel, "internal/infrastructure/") &&
			!strings.HasPrefix(rel, "internal/knowledge/memory/") {
			t.Errorf("%s imports database/sql outside infrastructure/memory; "+
				"database access belongs behind a repository/store", rel)
		}
		if strings.HasPrefix(rel, "internal/api/") && sqlText.MatchString(src) {
			t.Errorf("%s contains SQL text: the API layer must not operate "+
				"the database directly (M2); go through app/domain services", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking repo: %v", err)
	}
}
