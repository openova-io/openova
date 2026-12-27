package registryretention

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	queueLogin  = "redis://queue/not-for-a-log"
	imageDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	chartDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	kitDigest   = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	billRepo    = "openova-io/release/catalyst-bom"
	billYAML    = `schemaVersion: release.catalyst.openova.io/v1
version: 2.3.0
channel: stable
upgradeFrom: ['>=2.1.0 <2.3.0']
kubernetes:
  minimum: v1.31.0
  maximum: v1.33.99
kit:
  path: openova-io/release/catalyst-kit
  digest: '` + kitDigest + `'
artifacts:
  - tags: ['1.4.2']
    path: openova-io/bp-cilium
    digest: '` + chartDigest + `'
    kind: chart
  - path: openova-io/openova/console
    digest: '` + imageDigest + `'
    kind: image
`
)

// harbor is a stand-in with the answers of Harbor's API that the command uses.
type harbor struct {
	t        *testing.T
	projects map[string]*project
	policies map[int64]map[string]any
	schedule map[string]any
	bills    map[string]string // tag -> release.yaml
	requests []string          // every request, method and path
	writes   []string          // method, path and body of every request that is no GET
	forget   bool              // answers a write with success and stores nothing
}

func newHarbor(t *testing.T) *harbor {
	h := &harbor{t: t, projects: map[string]*project{}, policies: map[int64]map[string]any{}, bills: map[string]string{"2.3.0": billYAML}}
	h.projects["openova-io"] = &project{ID: 2, Name: "openova-io"}
	h.projects["node-artifacts"] = &project{ID: 3, Name: "node-artifacts"}
	h.projects["dockerhub"] = &project{ID: 4, Name: "dockerhub", RegistryID: 9}
	h.projects["proxy-quay"] = &project{ID: 5, Name: "proxy-quay"}
	h.projects["mirror"] = &project{ID: 6, Name: "mirror"}
	return h
}

func (h *harbor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	h.requests = append(h.requests, r.Method+" "+r.URL.EscapedPath())
	if r.Method != http.MethodGet {
		h.writes = append(h.writes, r.Method+" "+r.URL.Path+" "+string(body))
	}
	answer := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	path := r.URL.EscapedPath()
	if strings.HasPrefix(path, "/v2/") {
		if r.Header.Get("Authorization") != "Bearer pull-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.registry(w, strings.TrimPrefix(path, "/v2/"))
		return
	}
	if u, p, _ := r.BasicAuth(); u != "admin" || p != "pw" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	api := strings.TrimPrefix(path, "/api/v2.0")
	switch {
	case path == "/service/token":
		answer(200, map[string]string{"token": "pull-token"})
	case strings.Contains(api, "/repositories/"):
		switch {
		case strings.Contains(api, "/repositories/openova%252Fconsole/artifacts/"+imageDigest):
			answer(200, map[string]any{"tags": []map[string]string{{"name": "abc1234"}}})
		case strings.Contains(api, "/repositories/bp-cilium/artifacts/"+chartDigest):
			answer(200, map[string]any{"tags": nil})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	case strings.HasPrefix(api, "/projects/"):
		p := h.projects[strings.TrimPrefix(api, "/projects/")]
		if p == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		answer(200, p)
	case strings.HasSuffix(api, "/executions"):
		answer(200, []map[string]any{{"id": 7, "status": "Error", "start_time": "2026-01-02T01:00:00Z"}, {"id": 6, "status": "Success"}})
	case strings.HasPrefix(api, "/retentions"):
		h.retentions(w, r.Method, strings.TrimPrefix(strings.TrimPrefix(api, "/retentions"), "/"), body, answer)
	case api == "/system/gc/schedule":
		h.collection(w, r.Method, body, answer)
	case api == "/system/gc":
		answer(200, []map[string]any{{"job_status": "Success", "creation_time": "2026-01-02T03:00:00Z", "job_parameters": queueLogin}})
	default:
		h.t.Errorf("unexpected request %s %s", r.Method, path)
		w.WriteHeader(http.StatusTeapot)
	}
}

func (h *harbor) retentions(w http.ResponseWriter, method, id string, body []byte, answer func(int, any)) {
	n, _ := strconv.ParseInt(id, 10, 64)
	if method == http.MethodGet {
		if h.policies[n] == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		answer(200, h.policies[n])
		return
	}
	var p map[string]any
	if err := json.Unmarshal(body, &p); err != nil {
		h.t.Error(err)
	}
	// Harbor adds the next time to the settings of a stored schedule.
	p["trigger"].(map[string]any)["settings"].(map[string]any)["next_scheduled_time"] = "2026-01-03T01:00:00Z"
	status := http.StatusOK
	if method == http.MethodPost {
		status = http.StatusCreated
		ref := int64(p["scope"].(map[string]any)["ref"].(float64))
		n = 100 + ref
		for _, pr := range h.projects {
			if pr.ID == ref {
				pr.Metadata.RetentionID = strconv.FormatInt(n, 10)
			}
		}
	}
	if !h.forget {
		h.policies[n] = p
	} else if h.policies[n] == nil {
		h.policies[n] = map[string]any{}
	}
	w.WriteHeader(status)
}

func (h *harbor) collection(w http.ResponseWriter, method string, body []byte, answer func(int, any)) {
	if method == http.MethodGet {
		if h.schedule != nil {
			answer(200, h.schedule)
		}
		return
	}
	var in struct {
		Schedule   map[string]any `json:"schedule"`
		Parameters map[string]any `json:"parameters"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		h.t.Error(err)
	}
	in.Parameters["redis_url_reg"] = queueLogin
	params, _ := json.Marshal(in.Parameters)
	h.schedule = map[string]any{"schedule": in.Schedule, "job_parameters": string(params)}
	if method == http.MethodPost {
		w.WriteHeader(http.StatusCreated)
	}
}

func (h *harbor) registry(w http.ResponseWriter, path string) {
	rest, ok := strings.CutPrefix(path, billRepo+"/")
	if !ok {
		h.t.Errorf("a read of %s, which is no bill", path)
		w.WriteHeader(http.StatusTeapot)
		return
	}
	digest := func(s string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(s))) }
	if rest == "tags/list" {
		tags := []string{"sha256-abc.sig"}
		for t := range h.bills {
			tags = append(tags, t)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tags": tags})
		return
	}
	for tag, y := range h.bills {
		switch rest {
		case "manifests/" + tag:
			_ = json.NewEncoder(w).Encode(map[string]any{"layers": []map[string]string{{"digest": digest(y)}}})
			return
		case "blobs/" + digest(y):
			_, _ = io.WriteString(w, y)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

func declared() Config {
	return Config{
		Projects: []string{"openova-io", "node-artifacts"}, ProxyProjects: []string{"mirror"},
		ReleaseBills: []string{billRepo}, KeepTags: []string{"stable", "latest", "sha256-*"},
		ExcludeRepositories: []string{"release-candidates/**"},
		PulledWithinDays:    90, PushedWithinDays: 30, NewestPerRepository: 20,
		RetentionCron: "0 0 1 * * *", CollectionCron: "0 0 3 * * *", CollectionWorkers: 1,
	}
}

func ensure(t *testing.T, h *harbor, c Config) (string, error) {
	t.Helper()
	s := httptest.NewServer(h)
	defer s.Close()
	var log bytes.Buffer
	out, err := Ensure(context.Background(), s.URL, c, s.Client(), "pw", &log)
	all := strings.Join(out, "\n") + log.String()
	if err != nil {
		all += err.Error()
	}
	if strings.Contains(all, "not-for-a-log") || strings.Contains(all, "pull-token") {
		t.Error("the evidence or the error holds a login")
	}
	return strings.Join(out, "\n"), err
}

func TestWritesTheDeclaredStateOnceAndASecondRunChangesNothing(t *testing.T) {
	h := newHarbor(t)
	out, err := ensure(t, h, declared())
	if err != nil {
		t.Fatal(err)
	}
	if len(h.writes) != 3 {
		t.Fatalf("want two policies and one schedule written, got %q", h.writes)
	}
	if !strings.Contains(out, "2 release tags kept for good") {
		t.Errorf("evidence %s", out)
	}
	var p policy
	b, _ := json.Marshal(h.policies[102])
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if p.Algorithm != "or" || p.Trigger.Kind != "Schedule" || p.Scope.Level != "project" || p.Scope.Ref != 2 {
		t.Errorf("policy %+v", p)
	}
	var got []string
	for _, r := range p.Rules {
		got = append(got, fmt.Sprint(r.Action, " ", r.Template, " ", r.Params, " ", r.TagSelectors[0].Pattern, " ", r.TagSelectors[0].Extras))
		var repos []string
		for _, s := range r.ScopeSelectors["repository"] {
			repos = append(repos, s.Decoration+" "+s.Pattern)
		}
		if !slices.Equal(repos, []string{"repoExcludes release-candidates/**", "repoExcludes release/catalyst-bom"}) {
			t.Errorf("rule %s has the repositories %q", r.Template, repos)
		}
	}
	want := []string{
		`retain always map[] {latest,sha256-*,stable} {"untagged":true}`,
		`retain always map[] {1.4.2,abc1234} {"untagged":true}`,
		`retain nDaysSinceLastPull map[nDaysSinceLastPull:90] ** {"untagged":true}`,
		`retain nDaysSinceLastPush map[nDaysSinceLastPush:30] ** {"untagged":true}`,
		`retain latestPushedK map[latestPushedK:20] ** {"untagged":true}`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("rules\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	h.writes = nil
	out, err = ensure(t, h, declared())
	if err != nil {
		t.Fatal(err)
	}
	if len(h.writes) != 0 || strings.Count(out, "nothing to do") != 3 {
		t.Errorf("the second run wrote %q; %s", h.writes, out)
	}
	if !strings.Contains(out, "2026-01-02T01:00:00Z has the status Error") {
		t.Errorf("the last retention run is not in the evidence: %s", out)
	}
}

func TestRepairsAStoredRuleWithoutAnAlgorithm(t *testing.T) {
	h := newHarbor(t)
	if _, err := ensure(t, h, declared()); err != nil {
		t.Fatal(err)
	}
	h.policies[102]["algorithm"] = ""
	h.writes = nil
	if _, err := ensure(t, h, declared()); err != nil {
		t.Fatal(err)
	}
	if len(h.writes) != 1 || !strings.HasPrefix(h.writes[0], "PUT /api/v2.0/retentions/102 ") || h.policies[102]["algorithm"] != "or" {
		t.Errorf("writes %q", h.writes)
	}
}

func TestASchedulesRemovedByHandComeBack(t *testing.T) {
	h := newHarbor(t)
	if _, err := ensure(t, h, declared()); err != nil {
		t.Fatal(err)
	}
	h.schedule = nil
	h.policies[103]["trigger"].(map[string]any)["settings"].(map[string]any)["cron"] = ""
	h.writes = nil
	if _, err := ensure(t, h, declared()); err != nil {
		t.Fatal(err)
	}
	if len(h.writes) != 2 || h.schedule == nil {
		t.Errorf("writes %q", h.writes)
	}
}

func TestAnotherCollectionScheduleIsReplacedAndNeverDeletesUntagged(t *testing.T) {
	h := newHarbor(t)
	h.schedule = map[string]any{
		"schedule":       map[string]any{"type": "Weekly", "cron": "0 0 0 * * 0"},
		"job_parameters": `{"delete_untagged":true,"dry_run":false,"workers":1,"redis_url_reg":"` + queueLogin + `"}`,
	}
	if _, err := ensure(t, h, declared()); err != nil {
		t.Fatal(err)
	}
	last := h.writes[len(h.writes)-1]
	if !strings.HasPrefix(last, "PUT /api/v2.0/system/gc/schedule ") || !strings.Contains(last, `"delete_untagged":false`) ||
		!strings.Contains(last, `"type":"Custom"`) {
		t.Errorf("wrote %s", last)
	}
}

// The caches of upstream registries are never governed: whatever way a cache is
// recognised, and wherever it is named, nothing is written and nothing of a
// repository is read.
func TestAPullThroughProjectEndsTheRunBeforeAnyWrite(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"an upstream registry in Harbor":        func(c *Config) { c.Projects = append(c.Projects, "dockerhub") },
		"the name of a cache":                   func(c *Config) { c.Projects = append(c.Projects, "proxy-quay") },
		"declared as a cache":                   func(c *Config) { c.Projects = append(c.Projects, "mirror") },
		"a bill in a cache":                     func(c *Config) { c.ReleaseBills = []string{"dockerhub/release/bom"} },
		"a bill in a declared cache":            func(c *Config) { c.ReleaseBills = []string{"mirror/release/bom"} },
		"a bill in a project of a cache's name": func(c *Config) { c.ReleaseBills = []string{"proxy-quay/release/bom"} },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarbor(t)
			c := declared()
			change(&c)
			_, err := ensure(t, h, c)
			if err == nil || !strings.Contains(err.Error(), "pull-through project") {
				t.Fatalf("error %v", err)
			}
			if len(h.writes) != 0 {
				t.Errorf("wrote %q", h.writes)
			}
			for _, q := range h.requests {
				if strings.Contains(q, "/v2/") || strings.Contains(q, "/service/token") || strings.Contains(q, "/repositories/") {
					t.Errorf("read %s", q)
				}
			}
		})
	}
}

// Over every path of a run that writes: no write names a cache or its number,
// no request deletes, no collection starts at once.
func TestNoRequestNamesACacheOrDeletes(t *testing.T) {
	h := newHarbor(t)
	h.projects["dockerhub"].Metadata.RetentionID = "44"
	h.policies[44] = map[string]any{"algorithm": ""}
	if _, err := ensure(t, h, declared()); err != nil {
		t.Fatal(err)
	}
	for _, q := range h.requests {
		if strings.HasPrefix(q, "DELETE") || strings.Contains(q, "dockerhub") || strings.Contains(q, "proxy-") ||
			strings.Contains(q, "mirror") || strings.Contains(q, "/retentions/44") {
			t.Errorf("request %s", q)
		}
	}
	for _, q := range h.writes {
		_, body, _ := strings.Cut(q, "{")
		var in struct {
			Scope struct {
				Ref int64 `json:"ref"`
			} `json:"scope"`
			Schedule struct {
				Type string `json:"type"`
			} `json:"schedule"`
		}
		if err := json.Unmarshal([]byte("{"+body), &in); err != nil {
			t.Fatal(err)
		}
		collects := strings.Contains(q, "/system/gc/schedule")
		if (!collects && in.Scope.Ref != 2 && in.Scope.Ref != 3) || (collects && in.Schedule.Type != "Custom") || strings.Contains(q, `"delete_untagged":true`) {
			t.Errorf("wrote %s", q)
		}
	}
}

func TestABillThatCannotBeReadWritesNothing(t *testing.T) {
	for name, bills := range map[string]map[string]string{
		"no release.yaml": {"2.3.0": billYAML, "2.4.0": "a: b\n"},
		"no bill at all":  {},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarbor(t)
			h.bills = bills
			_, err := ensure(t, h, declared())
			if err == nil || !strings.Contains(err.Error(), "nothing was written") || len(h.writes) != 0 {
				t.Errorf("error %v, writes %q", err, h.writes)
			}
		})
	}
}

func TestAWriteThatDoesNotStickIsAnError(t *testing.T) {
	h := newHarbor(t)
	h.forget = true
	if _, err := ensure(t, h, declared()); err == nil || !strings.Contains(err.Error(), "read back differ") {
		t.Errorf("error %v", err)
	}
}

func TestAMissingProjectIsAnError(t *testing.T) {
	h := newHarbor(t)
	c := declared()
	c.Projects = append(c.Projects, "gone")
	if _, err := ensure(t, h, c); err == nil || !strings.Contains(err.Error(), "no such project") || len(h.writes) != 0 {
		t.Errorf("error %v, writes %q", err, h.writes)
	}
}

func TestConfigRefuses(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"projects is empty":      func(c *Config) { c.Projects = nil },
		"not a project name":     func(c *Config) { c.Projects = []string{"a/b"} },
		"releaseBills":           func(c *Config) { c.ReleaseBills = nil },
		"not both":               func(c *Config) { c.ReleasesNamedByKeepTags = true },
		"<project>/<repository>": func(c *Config) { c.ReleaseBills = []string{"bom"} },
		"keepTags is empty":      func(c *Config) { c.KeepTags = nil },
		"not a tag pattern":      func(c *Config) { c.KeepTags = []string{"a,b"} },
		"not a repository":       func(c *Config) { c.ExcludeRepositories = []string{"{a}"} },
		"must each be 1 or more": func(c *Config) { c.PulledWithinDays = 0 },
		"collectionWorkers":      func(c *Config) { c.CollectionWorkers = 11 },
		"six fields of a Harbor": func(c *Config) { c.CollectionCron = "0 3 * * *" },
	} {
		t.Run(name, func(t *testing.T) {
			c := declared()
			change(&c)
			b, _ := json.Marshal(c)
			env := map[string]string{"HARBOR_CORE_URL": "http://harbor", "REGISTRY_RETENTION": string(b)}
			if _, _, err := ConfigFrom(func(k string) string { return env[k] }); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("error %v", err)
			}
		})
	}
}

func TestMainReadsItsVariablesAndTheMountedPassword(t *testing.T) {
	h := newHarbor(t)
	s := httptest.NewServer(h)
	defer s.Close()
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte("pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(declared())
	env := map[string]string{"HARBOR_CORE_URL": s.URL + "/", "REGISTRY_RETENTION": string(b)}
	w := wiring{getenv: func(k string) string { return env[k] }, client: s.Client(), adminFile: file}
	if _, err := w.main(context.Background(), []string{"extra"}, io.Discard); err == nil {
		t.Error("an argument is accepted")
	}
	if _, err := w.main(context.Background(), nil, io.Discard); err != nil {
		t.Error(err)
	}
	env["REGISTRY_RETENTION"] = `{"project":["openova-io"]}`
	if _, err := w.main(context.Background(), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Errorf("an unknown field gives %v", err)
	}
}
