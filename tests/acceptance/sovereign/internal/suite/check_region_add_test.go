package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	g16FQDN   = "t42.omani.works"
	g16Commit = "0123456789abcdef0123456789abcdef01234567"
	g16Wait   = "timed out after 50ms; last observed: "
)

// g16Now is the clock of the walk; the code of the new region also takes the
// random part of the run identifier.
var g16Now = time.Date(2026, 12, 7, 15, 4, 5, 0, time.UTC)

// g16World is a Sovereign of two regions, its cluster and its console route.
// The route takes the region of its first POST; the base inputs list it from
// the second read on, so the check polls.
type g16World struct {
	t  *testing.T
	mu sync.Mutex

	multi, multiCloud, errAfter             bool     // the capabilities of the profile; the read of errName fails only after the POST
	profile, codes, clouds                  []string // the cloud regions of the profile; the regions of the base inputs
	profileStatus, addStatus, againStatus   int      // not 0: GET cloud-profile, the first and the second POST answer it
	folder, path, errName                   string   // the primary region's folder, the spec.path of sovereign-region, the object whose read fails
	commit, region, againError, againCommit string   // the first POST's commit and region (if not ""); the second's error and commit
	pathsFault, notListed                   string   // "missing" or "outside"; "json", "yaml", "object" or "absent"
	notBased, wsAbsent, wsNotReady          bool     // the base inputs never list the region; the state of the Workspace

	added        string // the code the route took
	reads, posts int    // the reads of the base inputs after the POST; the POSTs
	bodies       []map[string]any
}

func newG16World(t *testing.T) *g16World {
	return &g16World{t: t, multi: true, profile: []string{"me-east-215"}, folder: "hw-mct1-prod",
		codes: []string{"mct1", "mct2"}, clouds: []string{"me-east-215", "me-east-215"}, commit: g16Commit}
}

// newID is the folder name the route gives the region of code.
func (s *g16World) newID(code string) string {
	i := strings.Index(s.folder, s.codes[0])
	return s.folder[:i] + code + s.folder[i+len(s.codes[0]):]
}

func (s *g16World) check() regionAddCheck {
	return regionAddCheck{kubectl: s.kubectl, wait: 50 * time.Millisecond, interval: time.Millisecond, now: func() time.Time { return g16Now }}
}

// kubectl is the primary region's cluster: it answers the five reads of the
// check and nothing else.
func (s *g16World) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(args) > 2 && args[2] == s.errName && (!s.errAfter || s.added != "") {
		return nil, errors.New("boom")
	}
	var o any
	switch strings.Join(args, " ") {
	case "get " + cldG04Kustom + " sovereign-region -n flux-system -o json":
		o = map[string]any{"spec": map[string]any{"path": cmp.Or(s.path, "./clusters/"+g16FQDN+"/regions/"+s.folder)}}
	case "get configmap sovereign-base-inputs -n catalyst-infra -o json":
		regions := []any{}
		for i, c := range s.codes {
			regions = append(regions, map[string]any{"code": c, "cloud_region": s.clouds[i]})
		}
		if s.added != "" {
			s.reads++
			if s.reads > 1 && !s.notBased {
				regions = append(regions, map[string]any{"code": s.added, "cloud_region": "me-east-215"})
			}
		}
		doc, _ := json.Marshal(map[string]any{"regions": regions})
		o = map[string]any{"data": map[string]any{"inputs.auto.tfvars.json": string(doc)}}
	case "get " + cldG04Workspaces + " sovereign-base -n catalyst-infra --ignore-not-found -o json":
		if s.wsAbsent {
			return nil, nil
		}
		ready := map[string]any{"type": "Ready", "status": "True", "reason": "Available"}
		if s.wsNotReady {
			ready = map[string]any{"type": "Ready", "status": "False", "reason": "Creating"}
		}
		o = map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "Synced", "status": "True", "reason": "ReconcileSuccess"}, ready}}}
	case "get configmap sovereign-variables -n flux-system -o json":
		list, names := []any{map[string]any{"cloudRegion": s.folder, "workerCount": 3}}, []string{s.folder}
		if s.added != "" && s.notListed != "json" {
			list = append(list, map[string]any{"cloudRegion": s.newID(s.added), "workerCount": 1})
		}
		if s.added != "" && s.notListed != "yaml" {
			names = append(names, s.newID(s.added))
		}
		l, _ := json.Marshal(list)
		n, _ := json.Marshal(names)
		o = map[string]any{"data": map[string]any{regionAddList: string(l), regionAddNames: string(n)}}
	case "get " + regionAddKind + " sovereign-self --ignore-not-found -o json":
		if s.notListed == "absent" {
			return nil, nil
		}
		regions := []any{map[string]any{"code": s.folder}}
		if s.added != "" && s.notListed != "object" {
			regions = append(regions, map[string]any{"code": s.newID(s.added)})
		}
		o = map[string]any{"spec": map[string]any{"regions": regions}}
	default:
		s.t.Errorf("kubectl %q; the check reads five objects only", args)
		return nil, errors.New("unexpected read")
	}
	return json.Marshal(o)
}

// ServeHTTP is catalyst-api: the cloud profile and the region route.
func (s *g16World) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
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

func (s *g16World) route(req *http.Request) (int, any) {
	switch req.Method + " " + req.URL.Path {
	case http.MethodGet + " " + regionAddProfile:
		if s.profileStatus != 0 {
			return s.profileStatus, map[string]string{"error": "cloud-profile-missing"}
		}
		regions := []any{}
		for _, r := range s.profile {
			regions = append(regions, map[string]any{"code": r, "defaultZone": r + "a"})
		}
		return http.StatusOK, map[string]any{"regions": regions, "capabilities": map[string]bool{"multiRegion": s.multi, "multiCloudRegion": s.multiCloud}}
	case http.MethodPost + " " + regionAddRoute:
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			s.t.Errorf("the body of the POST: %v", err)
		}
		s.bodies = append(s.bodies, body)
		s.posts++
		code, _ := body["code"].(string)
		if s.posts > 1 {
			return cmp.Or(s.againStatus, http.StatusConflict), map[string]string{"error": cmp.Or(s.againError, "region-exists"), "commit": s.againCommit}
		}
		if s.addStatus != 0 {
			return s.addStatus, map[string]string{"error": "git-failed"}
		}
		s.added = code
		id := s.newID(code)
		paths := []string{"clusters/" + g16FQDN + "/regions/" + id + "/platform/root/sovereign-variables.yaml",
			"clusters/" + g16FQDN + "/regions/" + s.folder + "/platform/root/sovereign-base-inputs.yaml"}
		switch s.pathsFault {
		case "missing":
			paths = paths[1:]
		case "outside":
			paths = append(paths, "clusters/other.omani.works/x.yaml")
		}
		return http.StatusAccepted, map[string]any{"commit": s.commit, "paths": paths, "region": cmp.Or(s.region, id)}
	}
	s.t.Errorf("%s %s; the check calls two routes only", req.Method, req.URL.Path)
	return http.StatusNotFound, map[string]string{"error": "not-found"}
}

// g16Made is a code made from a run identifier.
var g16Made = regexp.MustCompile(`^g[a-p]{4}$`)

// TestSOVG16Walk walks the check against each failure state and the bounds
// of each input: the capabilities of the profile, one, two, five and six
// regions, the first code held none, one and two times by the folder name,
// and the code picked in each kind of profile.
func TestSOVG16Walk(t *testing.T) {
	const (
		post  = "POST /api/v1/sovereign/infrastructure/regions with the code g"
		multi = "hw-me-east-217-prod"
	)
	rows := []struct {
		name  string
		world func(s *g16World)
		want  string
		code  string // the code posted; "" for a code made from the run identifier
		posts int
		errs  []string
	}{
		{name: "region added", want: "PPPPP", posts: 2},
		{name: "five regions", world: func(s *g16World) {
			s.codes, s.clouds = []string{"mct1", "mct2", "mct3", "mct4", "mct5"}, slices.Repeat([]string{"me-east-215"}, 5)
		}, want: "PPPPP", posts: 2},
		{name: "profile of cloud regions", world: func(s *g16World) {
			s.multi, s.multiCloud, s.folder, s.codes, s.clouds = false, true, "hw-me-east-215-prod", []string{"me-east-215", "me-east-216"}, []string{"me-east-215", "me-east-216"}
			s.profile = []string{"me-east-215", "me-east-216", "me-east-217"}
		}, want: "PPPPP", code: "me-east-217", posts: 2},
		{name: "profile of cloud regions skips a used cloud region", world: func(s *g16World) {
			s.multiCloud, s.clouds, s.profile = true, []string{"me-east-215", "me-east-216"}, []string{"me-east-215", "me-east-217"}
		}, want: "PPPPP", code: "me-east-217", posts: 2},
		{name: "profile of cloud regions skips a used code", world: func(s *g16World) {
			s.multiCloud, s.folder, s.codes, s.clouds, s.profile = true, "hw-me-east-215-prod", []string{"me-east-215", "mct2"}, []string{"x1", "x2"}, []string{"me-east-215", "me-east-217"}
		}, want: "PPPPP", code: "me-east-217", posts: 2},
		// Steps 1, 2, 3, 4 and 5 in turn.
		{name: "no cloud profile", world: func(s *g16World) { s.profileStatus = http.StatusServiceUnavailable }, want: "FSSSS", errs: []string{`GET /api/v1/sovereign/cloud-profile: HTTP 503 {"error":"cloud-profile-missing"}`}},
		{name: "profile of one region", world: func(s *g16World) { s.multi = false }, want: "FSSSS", errs: []string{"the cloud profile takes one region: it has neither multiRegion nor multiCloudRegion"}},
		{name: "Kustomization unreadable", world: func(s *g16World) { s.errName = "sovereign-region" }, want: "FSSSS", errs: []string{"boom"}},
		{name: "Kustomization of another folder", world: func(s *g16World) { s.path = "./clusters/" + g16FQDN }, want: "FSSSS", errs: []string{`the Kustomization flux-system/sovereign-region applies "./clusters/t42.omani.works", want ./clusters/<fqdn>/regions/<region-id>`}},
		{name: "base inputs unreadable", world: func(s *g16World) { s.errName = "sovereign-base-inputs" }, want: "FSSSS", errs: []string{"boom"}},
		{name: "one region", world: func(s *g16World) { s.codes, s.clouds = s.codes[:1], s.clouds[:1] }, want: "FSSSS", errs: []string{`the base inputs list the regions ["mct1"]; a region is added from a secondary one, so the Sovereign needs two`}},
		{name: "six regions", world: func(s *g16World) {
			s.codes, s.clouds = []string{"mct1", "mct2", "mct3", "mct4", "mct5", "mct6"}, slices.Repeat([]string{"me-east-215"}, 6)
		}, want: "FSSSS", errs: []string{"the base inputs list 6 regions, the most the route takes"}},
		{name: "folder without the first code", world: func(s *g16World) { s.folder = "hw-x-prod" }, want: "FSSSS", errs: []string{"the primary region's folder hw-x-prod does not hold the first region's code mct1 once"}},
		{name: "folder with the first code twice", world: func(s *g16World) { s.folder = "mct1-mct1" }, want: "FSSSS", errs: []string{"the primary region's folder mct1-mct1 does not hold the first region's code mct1 once"}},
		{name: "profile of cloud regions all used", world: func(s *g16World) {
			s.multiCloud, s.clouds, s.profile = true, []string{"me-east-215", "me-east-216"}, []string{"me-east-216", "mct2"}
		}, want: "FSSSS", errs: []string{`the cloud profile lists no cloud region the regions ["mct1" "mct2"] do not use`}},
		{name: "regions in two cloud regions", world: func(s *g16World) { s.clouds = []string{"me-east-215", "me-east-216"} }, want: "FSSSS", errs: []string{`the regions sit in the cloud regions ["me-east-215" "me-east-216"]; the profile keeps every region in one`}},
		{name: "regions in a cloud region off the profile", world: func(s *g16World) { s.profile = []string{"me-east-216"} }, want: "FSSSS", errs: []string{`the cloud profile does not list the cloud region "me-east-215" the regions sit in`}},
		{name: "add refused", world: func(s *g16World) { s.addStatus = http.StatusInternalServerError }, want: "PFSSS", posts: 1, errs: []string{post, ` answered HTTP 500 {"error":"git-failed"}; want 202`}},
		{name: "add of no commit", world: func(s *g16World) { s.commit = "abc" }, want: "PFSSS", posts: 1, errs: []string{`answered the commit "abc" of the region "hw-g`, `-prod"; want a commit of the region hw-g`}},
		{name: "add of another region", world: func(s *g16World) { s.region = "hw-x-prod" }, want: "PFSSS", posts: 1, errs: []string{`answered the commit "` + g16Commit + `" of the region "hw-x-prod"; want a commit of the region hw-g`}},
		{name: "add without the variables", world: func(s *g16World) { s.pathsFault = "missing" }, want: "PFSSS", posts: 1, errs: []string{`the commit wrote the files ["clusters/t42.omani.works/regions/hw-mct1-prod/platform/root/sovereign-base-inputs.yaml"]; want clusters/t42.omani.works/regions/hw-g`}},
		{name: "add outside the folder", world: func(s *g16World) { s.pathsFault = "outside" }, want: "PFSSS", posts: 1, errs: []string{"the commit wrote clusters/other.omani.works/x.yaml, outside the Sovereign's folder clusters/t42.omani.works/"}},
		{name: "base inputs without the region", world: func(s *g16World) { s.notBased = true }, want: "PPFSP", posts: 2, errs: []string{g16Wait + `the base inputs list the regions ["mct1" "mct2"], not g`}},
		{name: "base inputs unreadable after the add", world: func(s *g16World) { s.errName, s.errAfter = "sovereign-base-inputs", true }, want: "PPFSP", posts: 2, errs: []string{"boom"}},
		{name: "Workspace absent", world: func(s *g16World) { s.wsAbsent = true }, want: "PPFSP", posts: 2, errs: []string{g16Wait + "the Workspace sovereign-base is absent"}},
		{name: "Workspace not Ready", world: func(s *g16World) { s.wsNotReady = true }, want: "PPFSP", posts: 2, errs: []string{g16Wait + "the Workspace sovereign-base: Synced=True (ReconcileSuccess: ), Ready=False (Creating: )"}},
		{name: "Workspace unreadable", world: func(s *g16World) { s.errName = "sovereign-base" }, want: "PPFSP", posts: 2, errs: []string{"boom"}},
		{name: "variables without the entry", world: func(s *g16World) { s.notListed = "json" }, want: "PPPFP", posts: 2, errs: []string{g16Wait + `sovereign-variables has SOVEREIGN_REGIONS_JSON [{"cloudRegion":"hw-mct1-prod","workerCount":3}] and SOVEREIGN_CONFIGURED_REGIONS_YAML ["hw-mct1-prod","hw-g`}},
		{name: "variables without the name", world: func(s *g16World) { s.notListed = "yaml" }, want: "PPPFP", posts: 2, errs: []string{g16Wait + `sovereign-variables has SOVEREIGN_REGIONS_JSON [{"cloudRegion":"hw-mct1-prod","workerCount":3},{"cloudRegion":"hw-g`, `SOVEREIGN_CONFIGURED_REGIONS_YAML ["hw-mct1-prod"]`}},
		{name: "variables unreadable", world: func(s *g16World) { s.errName = "sovereign-variables" }, want: "PPPFP", posts: 2, errs: []string{"boom"}},
		{name: "Sovereign object without the region", world: func(s *g16World) { s.notListed = "object" }, want: "PPPFP", posts: 2, errs: []string{g16Wait + `the Sovereign object sovereign-self lists the regions ["hw-mct1-prod"]`}},
		{name: "Sovereign object absent", world: func(s *g16World) { s.notListed = "absent" }, want: "PPPFP", posts: 2, errs: []string{g16Wait + "the Sovereign object sovereign-self lists the regions []"}},
		{name: "Sovereign object unreadable", world: func(s *g16World) { s.errName = "sovereign-self" }, want: "PPPFP", posts: 2, errs: []string{"boom"}},
		{name: "same region taken again", world: func(s *g16World) { s.againStatus, s.againError = http.StatusAccepted, "-" }, want: "PPPPF", posts: 2, errs: []string{post, ` a second time answered HTTP 202 {"commit":"","error":"-"}; want 409 region-exists`}},
		{name: "same region refused for another reason", world: func(s *g16World) { s.againError = "head-moved" }, want: "PPPPF", posts: 2, errs: []string{` a second time answered HTTP 409 {"commit":"","error":"head-moved"}; want 409 region-exists`}},
		{name: "same region refused of another status", world: func(s *g16World) { s.againStatus = http.StatusBadRequest }, want: "PPPPF", posts: 2, errs: []string{` a second time answered HTTP 400 {"commit":"","error":"region-exists"}; want 409 region-exists`}},
		{name: "same region refused with a commit", world: func(s *g16World) { s.againCommit = g16Commit }, want: "PPPPF", posts: 2, errs: []string{` a second time answered HTTP 409 {"commit":"` + g16Commit + `","error":"region-exists"}`}},
		{name: "step 5 after a failed step 3", world: func(s *g16World) { s.notBased, s.againError = true, "head-moved" }, want: "PPFSF", posts: 2, errs: []string{g16Wait, `"error":"head-moved"`}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			s := newG16World(t)
			if row.world != nil {
				row.world(s)
			}
			srv := httptest.NewServer(s)
			defer srv.Close()
			r := runCheck(t, "sov-g16", s.check(), &CheckContext{API: api.New(srv.URL, "s")})
			s.mu.Lock()
			defer s.mu.Unlock()
			got, skips := g04Statuses(r)
			if got != row.want {
				t.Fatalf("steps %s; want %s; failed %q; skipped %q", got, row.want, failedSteps(r), skips)
			}
			failed := strings.Join(failedSteps(r), "\n")
			for _, e := range row.errs {
				if !strings.Contains(failed, e) {
					t.Errorf("the failed steps say %q; want %q among them", failed, e)
				}
			}
			if len(row.errs) == 0 && failed != "" {
				t.Errorf("the failed steps say %q; want none", failed)
			}
			if s.posts != row.posts {
				t.Fatalf("the check posted %d times; want %d", s.posts, row.posts)
			}
			for _, b := range s.bodies {
				code, _ := b["code"].(string)
				if row.code != "" && code != row.code || row.code == "" && !g16Made.MatchString(code) {
					t.Errorf("the check posted the code %q; want %q", code, cmp.Or(row.code, g16Made.String()))
				}
				if b["role"] != "secondary" || b["workerCount"] != 1.0 || len(b) != 3 {
					t.Errorf("the check posted %v; want a secondary region of one worker", b)
				}
			}
			if len(s.bodies) == 2 && s.bodies[0]["code"] != s.bodies[1]["code"] {
				t.Errorf("the check posted the codes %v and %v; want the same twice", s.bodies[0]["code"], s.bodies[1]["code"])
			}
		})
	}
}

// TestSOVG16Skips names the step each skipped step waits for.
func TestSOVG16Skips(t *testing.T) {
	rows := []struct {
		name  string
		world func(s *g16World)
		want  []string
	}{
		{"step 1 failed", func(s *g16World) { s.multi = false }, []string{"SOV-G16.2: step 1 must pass first", "SOV-G16.3: step 1 must pass first", "SOV-G16.4: step 1 must pass first", "SOV-G16.5: step 1 must pass first"}},
		{"step 2 failed", func(s *g16World) { s.commit = "" }, []string{"SOV-G16.3: step 2 must pass first", "SOV-G16.4: step 2 must pass first", "SOV-G16.5: step 2 must pass first"}},
		{"step 3 failed", func(s *g16World) { s.wsAbsent = true }, []string{"SOV-G16.4: step 3 must pass first"}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			s := newG16World(t)
			row.world(s)
			srv := httptest.NewServer(s)
			defer srv.Close()
			r := runCheck(t, "sov-g16", s.check(), &CheckContext{API: api.New(srv.URL, "s")})
			if _, skips := g04Statuses(r); !slices.Equal(skips, row.want) {
				t.Errorf("skipped %q; want %q", skips, row.want)
			}
		})
	}
}

// TestSOVG16Code maps each hexadecimal digit of the run identifier's random
// part to a letter.
func TestSOVG16Code(t *testing.T) {
	for id, want := range map[string]string{"20261207T150405Z-0000": "gaaaa", "20261207T150405Z-09af": "gajkp", "20261207T150405Z-1234": "gbcde",
		"20261207T150405Z-ffff": "gpppp", "20261207T150405Z-5b8e": "gflio"} {
		if got := regionAddCode(id); got != want {
			t.Errorf("regionAddCode(%q) = %q; want %q", id, got, want)
		}
	}
	if got := regionAddCode(NewRunID(g16Now)); !g16Made.MatchString(got) {
		t.Errorf("the code of a run identifier is %q; want %s", got, g16Made)
	}
}

// TestSOVG16NoRun refuses a run with no region or no console session.
func TestSOVG16NoRun(t *testing.T) {
	region := []kube.Region{{ID: "region-a"}}
	for name, cc := range map[string]*CheckContext{
		"the run has no region": {API: api.New("http://x", "s")},
		"the run has no console session to call the region route of catalyst-api with": {Regions: region},
	} {
		if err := (regionAddCheck{}).Run(context.Background(), cc, nil); err == nil || err.Error() != name {
			t.Errorf("Run = %v; want %s", err, name)
		}
	}
	if err := (regionAddCheck{}).Run(context.Background(), &CheckContext{Regions: region, API: &api.Client{}}, nil); err == nil || !strings.Contains(err.Error(), "no console session") {
		t.Errorf("Run with a client of no address = %v; want no console session", err)
	}
}

func TestSOVG16Registered(t *testing.T) {
	c, ok := registry[regionAddID].(regionAddCheck)
	if !ok || regionAddID != "SOV-G16" {
		t.Fatalf("the registry must hold the check SOV-G16")
	}
	if c.kubectl == nil || c.now == nil || c.wait != 30*time.Minute || c.interval != 15*time.Second {
		t.Errorf("the registered check waits %s every %s (kubectl set: %t, clock set: %t); want 30m0s every 15s", c.wait, c.interval, c.kubectl != nil, c.now != nil)
	}
}

// TestSOVG16Gate holds the gate row: SOV-970 delivers SOV-G16, run by this
// check; it fails until a Sovereign takes a region.
func TestSOVG16Gate(t *testing.T) {
	raw, err := os.ReadFile("../../../../../docs/ledger/gates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	start := slices.Index(lines, "- id: "+regionAddID)
	if start < 0 {
		t.Fatalf("docs/ledger/gates.yaml has no gate %s", regionAddID)
	}
	fields := map[string]string{}
	for _, l := range lines[start+1:] {
		if !strings.HasPrefix(l, "  ") {
			break
		}
		if k, v, ok := strings.Cut(strings.TrimSpace(l), ": "); ok {
			fields[k] = v
		}
	}
	for k, want := range map[string]string{"state": "expected-fail", "runs_in": "[cloud]", "implementation": "tests/acceptance/sovereign/internal/suite/check_region_add.go", "delivered_by": "SOV-970"} {
		if fields[k] != want {
			t.Errorf("gate %s has %s %q; want %q", regionAddID, k, fields[k], want)
		}
	}
}
