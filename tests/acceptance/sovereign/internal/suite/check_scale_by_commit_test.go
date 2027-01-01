package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	s10Region = "me-east-215-a"
	s10Dir    = "clusters/t42.omani.works/regions/me-east-215-a/platform/infrastructure/nodepools/"
)

var s10Now = time.Date(2026, 12, 7, 15, 4, 5, 0, time.UTC)

// s10World is the Sovereign of gate check SOV-G10: the node pool routes of
// catalyst-api over the files of the region folder, and the cluster of
// g04World that applies them, with the labels and the change identifier Flux
// puts on what the Kustomization sovereign-region applies. The routes and the
// cluster run on two goroutines, so both take mu.
type s10World struct {
	*g04World
	mu sync.Mutex

	// The routes.
	noRule        bool     // GET names no flavor rule
	primary       string   // the primary region GET names
	regions       []string // the regions GET names
	getStatus     int      // the status of every GET, 0 for the list
	taken         bool     // GET lists a pool of the walk's name before the walk
	bad           string   // a fault of PUT number badPut: status, commit or paths
	badPut        int      // 0 for the first PUT
	listFault     string   // a fault of the next GET after the bad PUT: replicas, flavor, error or path
	noRefuse      bool     // DELETE removes a pool that counts replicas
	refuseErr     string   // the error of the refusal, "" for pool-not-empty
	refuseDeletes bool     // DELETE removes a pool that counts replicas and answers the refusal
	refuseStatus  int      // the status of the refusal, 0 for 409
	refuseFault   string   // a fault of the next GET after the refusal, as listFault
	goneStatus    int      // the status of a DELETE of a pool of zero replicas, 0 for 202
	ghost         bool     // GET lists a removed pool still
	bounds        bool     // the pack's pools take bounds (check_scale_by_need_test.go)
	need          s10Need

	// The cluster.
	labels     string          // the NodePool lacks a label of Flux: managed or kustomization
	noChange   bool            // the NodePool has no change identifier
	sameChange bool            // every commit gives the NodePool the same change identifier
	atZero     func(*g04World) // a fault the cluster takes when a PUT sets zero replicas
	staleNames bool            // the NodePool of no machine names a node still

	seen     string // the pool name whose Workspace the check read
	flavor   string // the flavor the pool was added with
	puts     int
	nextList string // the fault of the next GET
	ghosts   []string
	change   string // the change identifier of the commit applied last
}

func newS10World(t *testing.T, provider string) *s10World {
	return &s10World{g04World: newG04World(t, provider), primary: s10Region, regions: []string{s10Region}}
}

// kubectl is the cluster: g04World's, with what Flux adds to the NodePool.
func (s *s10World) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if out, done, err := s.need.kubectl(s, stdin, args); done {
		return out, err
	}
	if len(args) > 2 && args[0] == "get" && args[1] == cldG04Workspaces {
		s.seen = args[2]
	}
	// The check reads the NodePool it commits without --ignore-not-found;
	// kubectl answers NotFound for an absent one.
	strict := len(args) == 7 && args[0] == "get" && args[1] == cldG04Pools && args[5] == "-o"
	if strict {
		args = append(args[:5:5], "--ignore-not-found", "-o", "json")
	}
	pending := s.pending
	out, err := s.g04World.kubectl(r, ctx, stdin, args...)
	if strict && err == nil && len(out) == 0 {
		return nil, fmt.Errorf("Error from server (NotFound): nodepools %q not found", args[2])
	}
	if pending && !s.pending {
		s.change = s.commits[len(s.commits)-1].changeID // the commit Flux applied
	}
	if err != nil || len(out) == 0 || args[1] != cldG04Pools {
		return out, err
	}
	np := map[string]any{}
	if err := json.Unmarshal(out, &np); err != nil {
		s.t.Errorf("the NodePool: %v", err)
		return nil, err
	}
	meta, _ := np["metadata"].(map[string]any)
	labels := map[string]any{scaleByCommitManaged: "flux", scaleByCommitFlux: "sovereign-region"}
	switch s.labels {
	case "managed":
		labels[scaleByCommitManaged] = "Helm"
	case "kustomization":
		labels[scaleByCommitFlux] = "sovereign-platform"
	}
	meta["labels"] = labels
	change := s.change
	if s.sameChange {
		change = "chg-same"
	}
	if !s.noChange {
		meta["annotations"] = map[string]any{scaleByCommitChange: change}
	}
	if status, _ := np["status"].(map[string]any); s.need.scaled(s) {
		status["nodeNames"] = []any{} // the module names no machine of a pool with bounds
	} else if s.staleNames && len(s.machines) == 0 {
		status["nodeNames"] = []any{"sov-gone-0"}
	}
	return g04JSON(s.t, np), nil
}

// ServeHTTP is the node pool routes of catalyst-api.
func (s *s10World) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, err := req.Cookie("catalyst_session"); err != nil || c.Value != "s" {
		s.t.Errorf("%s %s without the session", req.Method, req.URL.Path)
	}
	status, body := s.route(req)
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	if err := json.NewEncoder(rw).Encode(body); err != nil {
		s.t.Errorf("the answer: %v", err)
	}
}

func (s *s10World) route(req *http.Request) (int, any) {
	if req.Method == http.MethodGet && req.URL.Path == scaleByCommitRoute {
		if s.getStatus != 0 {
			return s.getStatus, map[string]string{"error": "boom"}
		}
		return http.StatusOK, s.list()
	}
	name, found := strings.CutPrefix(req.URL.Path, scaleByCommitRoute+"/"+s10Region+"/")
	path := s10Dir + name + ".yaml"
	switch {
	case !found || strings.Contains(name, "/"):
	case req.Method == http.MethodPut:
		return s.put(req, name, path)
	case req.Method == http.MethodDelete:
		return s.remove(path)
	}
	s.t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
	return http.StatusNotFound, map[string]string{"error": "not-found"}
}

func (s *s10World) list() map[string]any {
	fault := s.nextList
	s.nextList = ""
	pools := []map[string]any{}
	for path, f := range s.files {
		name, replicas := g04NameLine.FindStringSubmatch(f.content), g04ReplicasLine.FindStringSubmatch(f.content)
		n, _ := strconv.Atoi(replicas[1])
		p := map[string]any{"region": s10Region, "name": name[1], "path": path, "flavor": s.flavor, "zone": "me-east-215a", "replicas": n}
		switch fault {
		case "replicas":
			p["replicas"] = n + 1
		case "flavor":
			p["flavor"] = "other"
		case "error":
			p["error"] = "boom"
		case "path":
			p["path"] = "x/" + name[1] + ".yaml"
		case "gone":
			continue
		}
		if b := s10BoundsLine.FindStringSubmatch(f.content); b != nil {
			p["minReplicas"], _ = strconv.Atoi(b[1])
			p["maxReplicas"], _ = strconv.Atoi(b[2])
		}
		pools = append(pools, p)
	}
	others := s.ghosts
	if s.taken && s.seen != "" {
		others = append(others, s.seen)
	}
	for _, name := range others {
		pools = append(pools, map[string]any{"region": s10Region, "name": name, "path": s10Dir + name + ".yaml", "flavor": "x", "replicas": 0})
	}
	l := map[string]any{"pack": s.provider, "regions": s.regions, "primary": s.primary, "flavorRule": "a flavor of the cloud", "maxReplicas": 100, "pools": pools}
	if s.bounds {
		l["bounds"] = true
	}
	if s.noRule {
		delete(l, "flavorRule")
	}
	if s.provider == "local" {
		l["flavors"] = []string{"small", "medium"}
	}
	return l
}

// commit commits the file of path, "" to delete it, and gives the cluster
// the change to apply.
func (s *s10World) commit(op, path, content string) {
	if op == "delete" {
		delete(s.files, path)
	} else {
		s.blobs++
		s.files[path] = g04File{content: content, sha: fmt.Sprintf("b%d", s.blobs)}
	}
	s.commits = append(s.commits, g04Commit{operation: op, path: path, content: content, changeID: fmt.Sprintf("chg-%d", len(s.commits)+1)})
	s.pending, s.reads = true, 0
}

func (s *s10World) put(req *http.Request, name, path string) (int, any) {
	var body struct {
		Replicas *int    `json:"replicas"`
		Flavor   *string `json:"flavor"`
		Min      *int    `json:"minReplicas"`
		Max      *int    `json:"maxReplicas"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Replicas == nil {
		s.t.Errorf("PUT %s: a body without replicas: %v", path, err)
		return http.StatusBadRequest, map[string]string{"error": "bad-replicas"}
	}
	s.puts++
	bad := ""
	if s.puts == max(s.badPut, 1) {
		bad = s.bad
	}
	if bad == "status" {
		return http.StatusInternalServerError, map[string]string{"error": "boom"}
	}
	op := "update"
	if _, ok := s.files[path]; !ok {
		if body.Flavor == nil {
			return http.StatusBadRequest, map[string]string{"error": "bad-flavor"}
		}
		op, s.flavor = "create", *body.Flavor
	}
	file := fmt.Sprintf("kind: NodePool\nmetadata:\n  name: %s\nspec:\n  replicas: %d\n", name, *body.Replicas)
	if body.Min != nil && body.Max != nil {
		file += fmt.Sprintf("  bounds: %d to %d\n", *body.Min, *body.Max)
	}
	s.commit(op, path, file)
	if *body.Replicas == 0 && s.atZero != nil {
		s.atZero(s.g04World)
	}
	commit, paths := strings.Repeat(strconv.FormatInt(int64(len(s.commits)), 16), 40), []string{path}
	switch bad {
	case "commit":
		commit = "abc"
	case "paths":
		paths = append(paths, s10Dir+"other.yaml")
	case "variables":
		paths = append(paths, s10Variables)
	case "list":
		s.nextList = s.listFault
	}
	return http.StatusAccepted, map[string]any{"commit": commit, "paths": paths}
}

func (s *s10World) remove(path string) (int, any) {
	f, ok := s.files[path]
	if !ok {
		return http.StatusNotFound, map[string]string{"error": "no-pool"}
	}
	if g04ReplicasLine.FindStringSubmatch(f.content)[1] != "0" && !s.noRefuse {
		if s.refuseDeletes {
			s.commit("delete", path, "")
		}
		s.nextList = s.refuseFault
		return cmp.Or(s.refuseStatus, http.StatusConflict), map[string]string{"error": cmp.Or(s.refuseErr, "pool-not-empty"), "field": "replicas"}
	}
	if s.need.drains > 0 && s.need.scaled(s) {
		s.need.drains--
		return http.StatusConflict, map[string]string{"error": "pool-not-empty", "field": "name", "detail": "the pool still has the nodes ip-10-0-0-1"}
	}
	if s.goneStatus != 0 {
		return s.goneStatus, map[string]string{"error": "boom"}
	}
	s.commit("delete", path, "")
	if s.ghost {
		s.ghosts = append(s.ghosts, g04NameLine.FindStringSubmatch(f.content)[1])
	}
	return http.StatusAccepted, map[string]any{"commit": strings.Repeat("d", 40), "paths": []string{path}}
}

// s10Check is the check against the world, with the waits of a test.
func s10Check(s *s10World) scaleByCommitCheck {
	return scaleByCommitCheck{kubectl: s.kubectl, wait: 100 * time.Millisecond, interval: time.Millisecond, now: func() time.Time { return s10Now }}
}

func TestSOVG10Walk(t *testing.T) {
	const (
		put   = "PUT /api/v1/sovereign/pools/me-east-215-a/s10-150405-"
		del   = "DELETE /api/v1/sovereign/pools/me-east-215-a/s10-150405-"
		lists = "after the commit the route lists the pool s10-150405-"
		wait  = "timed out after 100ms; last observed: "
	)
	all := "create update update delete"
	rows := []struct {
		name, provider string
		world          func(s *s10World)
		want           string
		errs           []string
		commits        string
		left           int // the files left on main
	}{
		{name: "huawei", want: "PPPPPP", commits: all},
		{name: "local takes the first flavor of the pack", provider: "local", world: func(s *s10World) { s.noConfigMap = "infrastructure-facts" }, want: "PPPPPP", commits: all},

		// Step 1.
		{name: "no flavor rule", world: func(s *s10World) { s.noRule = true }, want: "FSSSSS",
			errs: []string{`the route offers no node pool for the pack "huawei": it names no flavor rule`}},
		{name: "folder of no region", world: func(s *s10World) { s.folder = "./clusters/t42.omani.works" }, want: "FSSSSS",
			errs: []string{`the Kustomization flux-system/sovereign-region applies "./clusters/t42.omani.works", want ./clusters/<fqdn>/regions/<region-id>`}},
		{name: "another primary", world: func(s *s10World) { s.primary, s.regions = "me-east-215-b", []string{s10Region, "me-east-215-b"} }, want: "FSSSSS",
			errs: []string{`the route names the primary region "me-east-215-b" of the regions ["me-east-215-a" "me-east-215-b"]; the first region of the run applies the folder of the region me-east-215-a`}},
		{name: "primary of no region", world: func(s *s10World) { s.regions = []string{"me-east-215-b"} }, want: "FSSSSS",
			errs: []string{`the route names the primary region "me-east-215-a" of the regions ["me-east-215-b"]`}},
		{name: "facts without region code", world: func(s *s10World) { s.facts = map[string]any{"sovereign_fqdn": "t42.omani.works"} }, want: "FSSSSS",
			errs: []string{"the facts of ConfigMap catalyst-infra/infrastructure-facts have no region_code"}},
		{name: "no facts", world: func(s *s10World) { s.noConfigMap = "infrastructure-facts" }, want: "FSSSSS",
			errs: []string{`configmaps "infrastructure-facts" not found`}},
		{name: "region code of no input", world: func(s *s10World) { s.facts["region_code"] = "mec" }, want: "FSSSSS",
			errs: []string{"the regions of the bootstrap inputs have no entry with the code mec of the facts"}},
		{name: "no inputs", world: func(s *s10World) { s.noConfigMap = "sovereign-base-inputs" }, want: "FSSSSS",
			errs: []string{`configmaps "sovereign-base-inputs" not found`}},
		{name: "a Workspace of the name", world: func(s *s10World) { s.collide = true }, want: "FSSSSS",
			errs: []string{"a Workspace catalyst-infra/s10-150405-"}},
		{name: "a pool of the name", world: func(s *s10World) { s.taken = true }, want: "FSSSSS",
			errs: []string{"the route lists the pool s10-150405-", " of the region me-east-215-a already, at " + s10Dir + "s10-150405-"}},
		{name: "no list", world: func(s *s10World) { s.getStatus = http.StatusBadGateway }, want: "FSSSSS",
			errs: []string{`GET /api/v1/sovereign/pools: HTTP 502 {"error":"boom"}`}},

		// Step 2.
		{name: "add refused", world: func(s *s10World) { s.bad = "status" }, want: "PFSSSP",
			errs: []string{put, ` with 1 replicas answered HTTP 500 {"error":"boom"}`, "; want 202"}},
		{name: "commit of no SHA", world: func(s *s10World) { s.bad = "commit" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{put, ` answered the commit "abc" of the files ["` + s10Dir + "s10-150405-", "; want a commit of " + s10Dir}},
		{name: "commit of two files", world: func(s *s10World) { s.bad = "paths" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{`.yaml" "` + s10Dir + `other.yaml"]; want a commit of `}},
		{name: "listed with other replicas", world: func(s *s10World) { s.bad, s.listFault = "list", "replicas" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{lists, `, 2 replicas of "m7n.xlarge.8"; want the pool s10-150405-`, `, 1 replicas of m7n.xlarge.8`}},
		{name: "listed with another flavor", world: func(s *s10World) { s.bad, s.listFault = "list", "flavor" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{lists, `, 1 replicas of "other"; want`}},
		{name: "listed unreadable", world: func(s *s10World) { s.bad, s.listFault = "list", "error" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{lists, `, 1 replicas of "m7n.xlarge.8", unreadable: boom; want`}},
		{name: "not listed after the commit", world: func(s *s10World) { s.bad, s.listFault = "list", "gone" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{"after the commit the route lists no such pool; want the pool s10-150405-"}},
		{name: "listed at another path", world: func(s *s10World) { s.bad, s.listFault = "list", "path" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{lists, " at x/s10-150405-"}},
		{name: "NodePool not Ready", world: func(s *s10World) { s.npNotReady = true }, want: "PFSSSP", commits: "create update delete",
			errs: []string{wait + "the NodePool is Synced=True (ReconcileSuccess: ), Ready=False (Creating: Unready resources: workspace)"}},
		{name: "node not Ready", world: func(s *s10World) { s.notReady = "False" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{wait, "-0 (NotReady)]"}},
		{name: "Workspace not Ready", world: func(s *s10World) { s.wsNotReady = true }, want: "PFSSSP", commits: "create update delete",
			errs: []string{wait, "the Workspace is Synced=True (ReconcileSuccess: ), Ready=False (Creating: )"}},
		{name: "Workspace of another composite", world: func(s *s10World) { s.composite = "other" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{wait, `composed by "other"`}},
		{name: "applied by another manager", world: func(s *s10World) { s.labels = "managed" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{`has the labels app.kubernetes.io/managed-by="Helm" and kustomize.toolkit.fluxcd.io/name="sovereign-region"; want flux and sovereign-region`}},
		{name: "applied by another Kustomization", world: func(s *s10World) { s.labels = "kustomization" }, want: "PFSSSP", commits: "create update delete",
			errs: []string{`has the labels app.kubernetes.io/managed-by="flux" and kustomize.toolkit.fluxcd.io/name="sovereign-platform"`}},
		{name: "no change identifier", world: func(s *s10World) { s.noChange = true }, want: "PFSSSP", commits: "create update delete",
			errs: []string{"has no annotation catalyst.openova.io/change-id"}},

		// Step 3.
		{name: "scale refused", world: func(s *s10World) { s.bad, s.badPut = "status", 2 }, want: "PPFSSP", commits: "create update delete",
			errs: []string{put, " with 2 replicas answered HTTP 500"}},
		{name: "scale replaces the node", world: func(s *s10World) { s.replaces = true }, want: "PPFSSP", commits: all,
			errs: []string{wait, "; the node of step 2 is not one of them"}},
		{name: "same change identifier", world: func(s *s10World) { s.sameChange = true }, want: "PPFSSP", commits: all,
			errs: []string{"still has the change identifier chg-same of the step before: the new commit was not applied"}},

		// Step 4.
		{name: "removal of replicas taken", world: func(s *s10World) { s.noRefuse = true }, want: "PPPFSP", commits: "create update delete",
			errs: []string{del, " of a pool of 2 replicas answered HTTP 202 ", "; want 409 pool-not-empty"}},
		{name: "refusal of another error", world: func(s *s10World) { s.refuseErr = "conflict" }, want: "PPPFSP", commits: all,
			errs: []string{` answered HTTP 409 {"error":"conflict"`}},
		{name: "refusal that removes", world: func(s *s10World) { s.refuseDeletes = true }, want: "PPPFSP", commits: "create update delete",
			errs: []string{"after the refusal the route lists no such pool; want the pool of 2 replicas"}},
		{name: "refusal of another status", world: func(s *s10World) { s.refuseStatus = http.StatusBadRequest }, want: "PPPFSP", commits: all,
			errs: []string{del, ` of a pool of 2 replicas answered HTTP 400 {"error":"pool-not-empty"`, "; want 409 pool-not-empty"}},
		{name: "refusal that changes the count", world: func(s *s10World) { s.refuseFault = "replicas" }, want: "PPPFSP", commits: all,
			errs: []string{"after the refusal the route lists the pool s10-150405-", `, 3 replicas of "m7n.xlarge.8"; want the pool of 2 replicas`}},

		// Step 5.
		{name: "zero refused", world: func(s *s10World) { s.bad, s.badPut = "status", 3 }, want: "PPPPFP", commits: all,
			errs: []string{put, " with 0 replicas answered HTTP 500"}},
		{name: "NodePool of zero not Ready", world: func(s *s10World) { s.atZero = func(w *g04World) { w.npNotReady = true } }, want: "PPPPFP", commits: all,
			errs: []string{wait + "the NodePool is Synced=True (ReconcileSuccess: ), Ready=False"}},
		{name: "Workspace of zero not Synced", world: func(s *s10World) { s.atZero = func(w *g04World) { w.notSynced = true } }, want: "PPPPFP", commits: all,
			errs: []string{wait, "the Workspace is Synced=False (ReconcileError: cannot run plan: boom)"}},
		{name: "Workspace of zero not Ready", world: func(s *s10World) { s.atZero = func(w *g04World) { w.wsNotReady = true } }, want: "PPPPFP", commits: all,
			errs: []string{wait, "Ready=False (Creating: ), composed by"}},
		{name: "Workspace of zero of another composite", world: func(s *s10World) { s.atZero = func(w *g04World) { w.composite = "other" } }, want: "PPPPFP", commits: all,
			errs: []string{wait, `composed by "other"`}},
		{name: "NodePool of zero names a node", world: func(s *s10World) { s.staleNames = true }, want: "PPPPFP", commits: all,
			errs: []string{wait, `status.nodeNames ["sov-gone-0"]`}},
		{name: "nodes of zero stay", world: func(s *s10World) { s.lingers = true }, want: "PPPPFF", commits: all,
			errs: []string{wait, "; the pool has 2 nodes [", wait, "; the pool has 2 nodes ["}},

		// Step 6.
		{name: "NodePool stays", world: func(s *s10World) { s.npStays = true }, want: "PPPPPF", commits: all,
			errs: []string{wait + "the NodePool is Synced=True"}},
		{name: "Workspace stays", world: func(s *s10World) { s.wsStays = true }, want: "PPPPPF", commits: all,
			errs: []string{wait + "the NodePool does not exist; the Workspace is Synced=True"}},
		{name: "removal refused", world: func(s *s10World) { s.goneStatus = http.StatusInternalServerError }, want: "PPPPPF", commits: "create update update", left: 1,
			errs: []string{del, ` answered HTTP 500 {"error":"boom"}`, "; want 202"}},
		{name: "zero of the cleanup refused", world: func(s *s10World) { s.labels, s.bad, s.badPut = "managed", "status", 2 }, want: "PFSSSF", commits: "create", left: 1,
			errs: []string{"has the labels", put, " with 0 replicas answered HTTP 500"}},
		{name: "listed after the removal", world: func(s *s10World) { s.ghost = true }, want: "PPPPPF", commits: all,
			errs: []string{"after the removal the route lists the pool s10-150405-", ", 0 replicas of \"x\""}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			provider := cmp.Or(row.provider, "huawei")
			s := newS10World(t, provider)
			if row.world != nil {
				row.world(s)
			}
			srv := httptest.NewServer(s)
			defer srv.Close()
			r := runCheck(t, "sov-g10", s10Check(s), &CheckContext{API: api.New(srv.URL, "s")})
			s.mu.Lock()
			defer s.mu.Unlock()
			got, skips := g04Statuses(r)
			if got != row.want {
				t.Fatalf("steps %s; want %s; failed %q; skipped %q", got, row.want, failedSteps(r), skips)
			}
			failed := failedSteps(r)
			if len(row.errs) > 0 {
				// The parts of a row are of its failed steps in order.
				joined, at := strings.Join(failed, "\n"), 0
				for _, part := range row.errs {
					i := strings.Index(joined[at:], part)
					if i < 0 {
						t.Errorf("failed steps %q; want %q after offset %d", failed, part, at)
						break
					}
					at += i + len(part)
				}
			} else if len(failed) > 0 {
				t.Errorf("failed steps %q; the row names none", failed)
			}
			// A skipped step names the last step before it that ran.
			wantSkips, ran := []string{}, 0
			for i, letter := range row.want {
				if letter != 'S' {
					ran = i + 1
					continue
				}
				wantSkips = append(wantSkips, fmt.Sprintf("SOV-G10.%d: step %d must pass first", i+1, ran))
			}
			if strings.Join(skips, "|") != strings.Join(wantSkips, "|") {
				t.Errorf("skipped %q; want %q", skips, wantSkips)
			}
			ops := []string{}
			for _, c := range s.commits {
				ops = append(ops, c.operation)
				if want := s10Dir + s.seen + ".yaml"; c.path != want {
					t.Errorf("a commit of %s; want %s", c.path, want)
				}
			}
			if strings.Join(ops, " ") != row.commits {
				t.Errorf("commits %q; want %q", ops, row.commits)
			}
			if len(s.files) != row.left {
				t.Errorf("%d files left on main; want %d", len(s.files), row.left)
			}
			if row.want[0] == 'F' {
				return
			}
			if !regexp.MustCompile(`^s10-150405-[0-9a-f]{4}$`).MatchString(s.seen) {
				t.Errorf("the pool %q; want s10-150405- and the random part of the run identifier", s.seen)
			}
			flavor := map[string]string{"huawei": "m7n.xlarge.8", "local": "small"}[provider]
			ev := r.run.Steps[0].Evidence
			if ev["pool"] != s.seen || ev["path"] != s10Dir+s.seen+".yaml" || ev["flavor"] != flavor || ev["region_id"] != s10Region {
				t.Errorf("step 1 evidence %v; want the pool %s of the flavor %s", ev, s.seen, flavor)
			}
			if len(s.commits) > 0 && s.flavor != flavor {
				t.Errorf("the pool was added with the flavor %q; want %q", s.flavor, flavor)
			}
		})
	}
}

func TestSOVG10NoSession(t *testing.T) {
	for _, client := range []*api.Client{nil, {}} {
		s := newS10World(t, "huawei")
		r := runCheck(t, "sov-g10", s10Check(s), &CheckContext{API: client})
		if got := failedSteps(r); len(got) != 1 || got[0] != "the run has no console session to call the node pool routes of catalyst-api with" || len(s.commits) != 0 {
			t.Errorf("without a session: failed steps %q, %d commits", got, len(s.commits))
		}
	}
}

func TestSOVG10NoRegion(t *testing.T) {
	err := scaleByCommitCheck{}.Run(context.Background(), &CheckContext{API: api.New("http://console.invalid", "s")}, nil)
	if err == nil || err.Error() != "the run has no region" {
		t.Errorf("without a region: %v", err)
	}
}

// TestSOVG10Name holds the pool name to the name rule of the route:
// a letter first, at most 20 characters, no reserved name.
func TestSOVG10Name(t *testing.T) {
	got := scaleByCommitName(NewRunID(s10Now))
	if !regexp.MustCompile(`^s10-150405-[0-9a-f]{4}$`).MatchString(got) || !regexp.MustCompile(`^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$`).MatchString(got) {
		t.Errorf("the pool name %q", got)
	}
	if got := scaleByCommitName("20261207T150405Z-AB12"); got != "s10-150405-ab12" {
		t.Errorf("the pool name %q; want s10-150405-ab12", got)
	}
}

func TestSOVG10Registered(t *testing.T) {
	c, ok := registry[scaleByCommitID].(scaleByCommitCheck)
	if !ok || c.kubectl == nil || c.now == nil || c.wait != cldG04Wait || c.interval != cldG04Interval {
		t.Errorf("the registered check %+v; want kubectl, the clock and the waits of CLD-G04", c)
	}
}
