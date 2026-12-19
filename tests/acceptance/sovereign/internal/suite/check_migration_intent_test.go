package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// migrationSourceJSON is a complete vSphere source of the check.
const migrationSourceJSON = `{"url":"https://vcenter.lab.example/sdk","thumbprint":"AA:BB:CC",
"credentials":{"name":"vcenter-lab","epoch":2},"diskLibrary":"harbor.lab.example/vm-migration/vddk@sha256:0123",
"networkCIDRs":["10.20.0.0/16"],"network":{"id":"network-12","name":"VM Network"},
"datastore":{"id":"datastore-7","name":"ds1"},"machine":{"id":"vm-42","name":"web-1"},
"subnet":{"id":"subnet-1","cidr":"10.40.1.0/24"},"storageClass":"csi-disk"}`

// migrationKinds maps the kind of a route to the kind of its object.
var migrationKinds = map[string]string{"source-providers": "SourceProvider", "network-maps": "NetworkMap",
	"storage-maps": "StorageMap", "plans": "MigrationPlan", "migrations": "Migration"}

// fakeMigration is catalyst-api, the fleet repository and the cluster at
// once: a write through a route commits a file, and the live object is the
// file with a Ready condition.
type fakeMigration struct {
	mu        sync.Mutex
	calls     []string                  // the API calls, method and path
	kube      []string                  // the kubectl calls, region and arguments
	files     map[string]map[string]any // the file of Git of each name
	n         int                       // the changes made
	accept    bool                      // the plan route accepts an unknown flavor
	stale     string                    // the end of the name whose file keeps a change of its own
	noCutover bool                      // the live migration never takes the cutover
	conflicts int                       // the deletes of the provider refused with 409 first
	refusal   string                    // the body of the refusal of an unknown flavor, when set
	lag       string                    // the end of the name whose live object keeps the change before its write
	notReady  string                    // the end of the name whose live object is not Ready
	renamed   string                    // the end of the name whose file in Git names another object
	noWriter  bool                      // the controller names no writer region
	otherPlan bool                      // the migration route writes a migration of another plan
	// cutoverStatus and cutoverChange, when the status is set, are the answer
	// of the cutover route, which then commits nothing.
	cutoverStatus int
	cutoverChange string
	liveCutover   string // the cutover the live migration holds, when set
	deleted       string // the end of the name already deleted: its delete answers 404
}

func (f *fakeMigration) commit(w http.ResponseWriter, kind, name string, spec map[string]any) {
	f.n++
	change := "chg-" + strconv.Itoa(f.n)
	f.files[name] = map[string]any{"kind": migrationKinds[kind],
		"metadata": map[string]any{"name": name, "annotations": map[string]any{intentChangeAnnotation: change}},
		"spec":     spec}
	w.Header().Set("Catalyst-Change-Id", change)
	w.WriteHeader(http.StatusAccepted)
}

func (f *fakeMigration) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/migration/"), "/")
	switch {
	case r.URL.Path == "/api/v1/organizations":
		_, _ = io.WriteString(w, `{"items":[{"org_tenant_id":"org-1","subdomain":"gate-mig-g09","state":"done"}]}`)
	case r.Method == http.MethodPut && len(parts) == 2:
		spec, _ := body["spec"].(map[string]any)
		if vms, _ := spec["vms"].([]any); len(vms) > 0 && !f.accept {
			if vm, _ := vms[0].(map[string]any); vm["flavor"] == migrationNoFlavor {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, nonEmpty(f.refusal, `{"error":"flavor-unknown","flavors":["s6.large.2","c7.xlarge.4"]}`))
				return
			}
		}
		f.commit(w, parts[0], parts[1], spec)
	case r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "migrations":
		plan := parts[1]
		if f.otherPlan {
			plan = "other-plan"
		}
		f.commit(w, "migrations", body["name"].(string), map[string]any{"plan": plan})
	case r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "cutover" && f.cutoverStatus != 0:
		if f.cutoverChange != "" {
			w.Header().Set("Catalyst-Change-Id", f.cutoverChange)
		}
		w.WriteHeader(f.cutoverStatus)
	case r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "cutover":
		spec := f.files[parts[1]]["spec"].(map[string]any)
		f.commit(w, "migrations", parts[1], map[string]any{"plan": spec["plan"], "cutover": body["at"]})
	case r.Method == http.MethodDelete && parts[0] == "source-providers" && f.conflicts > 0:
		f.conflicts--
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"in-use"}`)
	case r.Method == http.MethodDelete && f.deleted != "" && strings.HasSuffix(r.URL.Path, f.deleted):
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

var migrationFilePath = regexp.MustCompile(`intent/migration/[a-z-]+/([a-z0-9-]+)\.yaml`)

func (f *fakeMigration) run(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kube = append(f.kube, r.ID+": "+strings.Join(args, " "))
	switch {
	case strings.Contains(strings.Join(args, " "), "WRITER_REGION") && f.noWriter:
		return []byte("\n"), nil
	case strings.Contains(strings.Join(args, " "), "WRITER_REGION"):
		return []byte("me-east-215-a\n"), nil
	case slices.Contains(args, "exec"):
		name := migrationFilePath.FindStringSubmatch(args[len(args)-1])[1]
		file, ok := f.files[name]
		if !ok {
			return nil, io.ErrUnexpectedEOF
		}
		if f.stale != "" && strings.HasSuffix(name, f.stale) {
			file = map[string]any{"kind": file["kind"], "spec": file["spec"],
				"metadata": map[string]any{"name": name, "annotations": map[string]any{intentChangeAnnotation: "chg-other"}}}
		}
		if f.renamed != "" && strings.HasSuffix(name, f.renamed) {
			file = map[string]any{"kind": file["kind"], "spec": file["spec"],
				"metadata": map[string]any{"name": name + "-old", "annotations": file["metadata"].(map[string]any)["annotations"]}}
		}
		return json.Marshal(file)
	case args[0] == "create":
		return io.ReadAll(stdin)
	case len(args) > 4 && args[2] == "get":
		file, ok := f.files[args[4]]
		if !ok {
			return nil, io.ErrUnexpectedEOF
		}
		spec := map[string]any{}
		for k, v := range file["spec"].(map[string]any) {
			switch {
			case k == "cutover" && f.noCutover:
			case k == "cutover" && f.liveCutover != "":
				spec[k] = f.liveCutover
			default:
				spec[k] = v
			}
		}
		meta, ready := file["metadata"], map[string]any{"type": "Ready", "status": "True", "reason": "Described"}
		if f.lag != "" && strings.HasSuffix(args[4], f.lag) {
			meta = map[string]any{"name": args[4], "annotations": map[string]any{intentChangeAnnotation: "chg-0"}}
		}
		if f.notReady != "" && strings.HasSuffix(args[4], f.notReady) {
			ready = map[string]any{"type": "Ready", "status": "False", "reason": "SourceNetworkNotFound", "message": "no network n on the source"}
		}
		return json.Marshal(map[string]any{"kind": file["kind"], "metadata": meta, "spec": spec,
			"status": map[string]any{"conditions": []any{ready}}})
	}
	return nil, io.ErrUnexpectedEOF
}

// migrationNames replaces the names of a run with B.
var migrationNames = regexp.MustCompile(`mig-g09-150405[0-9a-f]{4}`)

func runMigration(t *testing.T, f *fakeMigration, source string) *runner {
	t.Helper()
	f.files = map[string]map[string]any{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := migrationIntentCheck{kubectl: f.run, env: func(string) string { return source },
		now:  func() time.Time { return time.Date(2026, 12, 19, 15, 4, 5, 0, time.UTC) },
		wait: 50 * time.Millisecond, gone: 50 * time.Millisecond, every: time.Millisecond}
	return runCheck(t, "none", c, &CheckContext{API: api.New(srv.URL, "session-value"), Deploy: &DeploymentInfo{ID: "dep-1"}})
}

func (f *fakeMigration) apiCalls() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return migrationNames.ReplaceAllString(joined(f.calls), "B")
}

func TestMigrationIntentPassesWhenEveryWriteIsAFileAppliedAndReady(t *testing.T) {
	// The provider is still in use at its first delete; the network map is
	// already gone, which the cleanup takes as deleted.
	f := &fakeMigration{conflicts: 1, deleted: "-net"}
	r := runMigration(t, f, migrationSourceJSON)
	if got := failedSteps(r); len(got) != 0 {
		t.Fatalf("failed steps: %q", got)
	}
	want := []string{"MIG-G09.1 PASS", "MIG-G09.2 PASS", "MIG-G09.3 PASS", "MIG-G09.4 PASS",
		"MIG-G09.5 PASS", "MIG-G09.6 PASS", "MIG-G09.7 PASS"}
	if got := stepStatuses(r, "MIG-G09"); !slices.Equal(got, want) {
		t.Fatalf("statuses %q, want %q", got, want)
	}
	wantCalls := strings.Join([]string{"GET /api/v1/organizations",
		"PUT /api/v1/migration/source-providers/B", "PUT /api/v1/migration/network-maps/B-net",
		"PUT /api/v1/migration/storage-maps/B-disk", "PUT /api/v1/migration/plans/B-plan", "PUT /api/v1/migration/plans/B-plan",
		"POST /api/v1/migration/plans/B-plan/migrations", "POST /api/v1/migration/migrations/B-run/cutover",
		"DELETE /api/v1/migration/migrations/B-run", "DELETE /api/v1/migration/plans/B-plan",
		"DELETE /api/v1/migration/storage-maps/B-disk", "DELETE /api/v1/migration/network-maps/B-net",
		"DELETE /api/v1/migration/source-providers/B", "DELETE /api/v1/migration/source-providers/B"}, "\n")
	if got := f.apiCalls(); got != wantCalls {
		t.Fatalf("API calls:\n%s\nwant:\n%s", got, wantCalls)
	}
	if ev := evidenceOf(r, "MIG-G09.1"); ev["writer_region"] != "me-east-215-a" {
		t.Fatalf("step 1 evidence %v, want writer_region me-east-215-a", ev)
	}
	if ev := evidenceOf(r, "MIG-G09.2"); ev["http"] != 422 || ev["error"] != "flavor-unknown" {
		t.Fatalf("step 2 evidence %v, want HTTP 422 flavor-unknown", ev)
	}
	if ev := evidenceOf(r, "MIG-G09.6"); ev["cutover"] != "2027-01-18T15:04:05Z" {
		t.Fatalf("step 6 evidence %v, want cutover 2027-01-18T15:04:05Z", ev)
	}
	if ev := evidenceOf(r, "MIG-G09.7"); len(ev) != 5 {
		t.Fatalf("step 7 evidence %v, want the delete of five objects", ev)
	}
	got := map[string]string{}
	for name, file := range f.files {
		b, _ := json.Marshal(file["spec"])
		got[migrationNames.ReplaceAllString(name, "B")] = migrationNames.ReplaceAllString(string(b), "B")
	}
	for name, spec := range map[string]string{
		"B": `{"credentials":{"epoch":2,"name":"vcenter-lab"},"diskLibrary":{"image":"harbor.lab.example/vm-migration/vddk@sha256:0123"},` +
			`"networkCIDRs":["10.20.0.0/16"],"thumbprint":"AA:BB:CC","type":"vsphere","url":"https://vcenter.lab.example/sdk"}`,
		"B-net": `{"map":[{"destination":{"cidr":"10.40.1.0/24","subnetId":"subnet-1","type":"subnet"},` +
			`"source":{"id":"network-12","name":"VM Network"}}],"provider":"B"}`,
		"B-disk": `{"map":[{"destination":{"storageClass":"csi-disk"},"source":{"id":"datastore-7","name":"ds1"}}],"provider":"B"}`,
		"B-plan": `{"map":{"network":"B-net","storage":"B-disk"},"provider":"B",` +
			`"target":{"organization":"gate-mig-g09","region":"me-east-215-a","route":"cloud-server"},"type":"cold",` +
			`"vms":[{"flavor":"s6.large.2","id":"vm-42","name":"web-1"}]}`,
		"B-run": `{"cutover":"2027-01-18T15:04:05Z","plan":"B-plan"}`,
	} {
		if got[name] != spec {
			t.Errorf("the spec written of %s is %s, want %s", name, got[name], spec)
		}
	}
}

func TestMigrationIntentFailsWhenAPlanOfAnUnknownFlavorIsAccepted(t *testing.T) {
	f := &fakeMigration{accept: true}
	r := runMigration(t, f, migrationSourceJSON)
	want := []string{"MIG-G09.1 PASS", "MIG-G09.2 FAIL", "MIG-G09.7 PASS"}
	if got := stepStatuses(r, "MIG-G09"); !slices.Equal(got, want) {
		t.Fatalf("statuses %q, want %q", got, want)
	}
	if got := failedSteps(r); len(got) != 1 || !strings.Contains(got[0], "with flavor gate.no-such-flavor.1: HTTP 202 (want 422)") {
		t.Fatalf("failed steps %q, want the accepted unknown flavor", got)
	}
	// The accepted plan is deleted with the maps and the provider.
	if got := f.apiCalls(); !strings.HasSuffix(got, "DELETE /api/v1/migration/plans/B-plan\nDELETE /api/v1/migration/storage-maps/B-disk\n"+
		"DELETE /api/v1/migration/network-maps/B-net\nDELETE /api/v1/migration/source-providers/B") {
		t.Fatalf("API calls:\n%s\nwant the deletes of the plan, the maps and the provider last", got)
	}
}

func TestMigrationIntentFailsWhenTheFileInGitIsNotTheFileOfTheWrite(t *testing.T) {
	f := &fakeMigration{stale: "-plan"}
	r := runMigration(t, f, migrationSourceJSON)
	want := []string{"MIG-G09.1 PASS", "MIG-G09.2 PASS", "MIG-G09.3 PASS", "MIG-G09.4 FAIL", "MIG-G09.7 PASS"}
	if got := stepStatuses(r, "MIG-G09"); !slices.Equal(got, want) {
		t.Fatalf("statuses %q, want %q", got, want)
	}
	if got := failedSteps(r); len(got) != 1 || !strings.Contains(got[0], `carries change "chg-other" and the write answered change "chg-4": it is not the file of the write`) {
		t.Fatalf("failed steps %q, want the file of another change", got)
	}
}

func TestMigrationIntentFailsWhenTheCutoverNeverReachesTheLiveMigration(t *testing.T) {
	f := &fakeMigration{noCutover: true}
	r := runMigration(t, f, migrationSourceJSON)
	want := []string{"MIG-G09.1 PASS", "MIG-G09.2 PASS", "MIG-G09.3 PASS", "MIG-G09.4 PASS",
		"MIG-G09.5 PASS", "MIG-G09.6 FAIL", "MIG-G09.7 PASS"}
	if got := stepStatuses(r, "MIG-G09"); !slices.Equal(got, want) {
		t.Fatalf("statuses %q, want %q", got, want)
	}
	if got := failedSteps(r); len(got) != 1 || !strings.Contains(got[0], "last observed: change chg-6, cutover absent") {
		t.Fatalf("failed steps %q, want the live migration without the cutover", got)
	}
}

func TestMigrationIntentFailsWhenTheRefusalNamesNoFlavorToUse(t *testing.T) {
	for _, tc := range []struct{ name, refusal, want string }{
		{"no flavors", `{"error":"flavor-unknown","flavors":[]}`, "the refusal names no flavor the Sovereign knows"},
		{"another error", `{"error":"invalid","flavors":["s6.large.2"]}`, `the refusal names error "invalid" (want flavor-unknown)`},
		{"the refused flavor listed", `{"error":"flavor-unknown","flavors":["s6.large.2","gate.no-such-flavor.1"]}`,
			"the refusal lists the refused flavor gate.no-such-flavor.1 among those the Sovereign knows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeMigration{refusal: tc.refusal}
			r := runMigration(t, f, migrationSourceJSON)
			want := []string{"MIG-G09.1 PASS", "MIG-G09.2 FAIL", "MIG-G09.7 PASS"}
			if got := stepStatuses(r, "MIG-G09"); !slices.Equal(got, want) {
				t.Fatalf("statuses %q, want %q", got, want)
			}
			if got := failedSteps(r); len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Fatalf("failed steps %q, want %q", got, tc.want)
			}
			// The refused plan was never written, so only the maps and the provider are deleted.
			if got := f.apiCalls(); !strings.HasSuffix(got, "PUT /api/v1/migration/plans/B-plan\nDELETE /api/v1/migration/storage-maps/B-disk\n"+
				"DELETE /api/v1/migration/network-maps/B-net\nDELETE /api/v1/migration/source-providers/B") {
				t.Fatalf("API calls:\n%s\nwant no delete of the refused plan", got)
			}
		})
	}
}

func TestMigrationIntentFailsWhenAnAnswerIsNotTheWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		f      *fakeMigration
		failed int // the step that fails; the steps before it pass and the cleanup follows
		want   string
	}{
		{"no writer region", &fakeMigration{noWriter: true}, 1,
			"deploy/vm-migration-controller names no WRITER_REGION: a plan has no region to target"},
		{"the file names another object", &fakeMigration{renamed: "-net"}, 4, `-net-old" (want NetworkMap "mig-g09-`},
		{"the live map keeps the change before the write", &fakeMigration{lag: "-disk"}, 4,
			"vm-migration-system/mig-g09-150405"},
		{"the live map is not Ready", &fakeMigration{notReady: "-net"}, 4,
			"last observed: change chg-2, Ready False SourceNetworkNotFound: no network n on the source"},
		{"the migration of another plan", &fakeMigration{otherPlan: true}, 5, `names plan "other-plan" (want "mig-g09-`},
		{"the cutover answered 200", &fakeMigration{cutoverStatus: 200, cutoverChange: "chg-7"}, 6, "/cutover: HTTP 200 (want 202)"},
		{"the cutover answered no change", &fakeMigration{cutoverStatus: 202}, 6, "answered HTTP 202 with no Catalyst-Change-Id: the route did not commit"},
		{"the cutover answered the change of the create", &fakeMigration{cutoverStatus: 202, cutoverChange: "chg-5"}, 6,
			`answered change "chg-5", the change of the earlier write: it made no commit of its own`},
		{"the live cutover is another time", &fakeMigration{liveCutover: "2027-01-19T15:04:05Z"}, 6,
			"last observed: change chg-6, cutover 2027-01-19T15:04:05Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runMigration(t, tc.f, migrationSourceJSON)
			var want []string
			for n := 1; n < tc.failed; n++ {
				want = append(want, "MIG-G09."+strconv.Itoa(n)+" PASS")
			}
			want = append(want, "MIG-G09."+strconv.Itoa(tc.failed)+" FAIL")
			if tc.failed > 1 {
				want = append(want, "MIG-G09.7 PASS")
			}
			if got := stepStatuses(r, "MIG-G09"); !slices.Equal(got, want) {
				t.Fatalf("statuses %q, want %q", got, want)
			}
			if got := failedSteps(r); len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Fatalf("failed steps %q, want %q", got, tc.want)
			}
			if tc.f.lag != "" {
				if got := failedSteps(r)[0]; !strings.Contains(got, "the live StorageMap") || !strings.Contains(got, "last observed: change chg-0") {
					t.Fatalf("failed step %q, want the live StorageMap at the change chg-0 of before the write", got)
				}
			}
		})
	}
}

func TestMigrationIntentNeedsASessionAndACompleteVSphereSource(t *testing.T) {
	for _, tc := range []struct {
		name, source, want string
		noSession          bool
	}{
		{"no session", migrationSourceJSON, "the run has no console session", true},
		{"no source", " ", "MIGRATION_SOURCE is not set: the check needs a vSphere source", false},
		{"not a source", `{"url":"https://v","flavor":"x"}`, `MIGRATION_SOURCE is not a source: json: unknown field "flavor"`, false},
		{"incomplete source", `{"url":"http://vcenter","credentials":{"name":"Lab","epoch":0},"diskLibrary":"harbor/vddk:8",
			"network":{"id":"n"},"datastore":{"id":"d"},"machine":{"id":"m"},"subnet":{"id":"s","cidr":"10.0.0.0/24"},"storageClass":"c"}`,
			"MIGRATION_SOURCE lacks or holds no valid url, thumbprint, credentials.name, credentials.epoch, diskLibrary, networkCIDRs", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeMigration{files: map[string]map[string]any{}}
			srv := httptest.NewServer(f)
			t.Cleanup(srv.Close)
			cc := &CheckContext{API: api.New(srv.URL, "session-value")}
			if tc.noSession {
				cc.API = nil
			}
			c := migrationIntentCheck{kubectl: f.run, env: func(string) string { return tc.source },
				now: time.Now, wait: time.Millisecond, gone: time.Millisecond, every: time.Millisecond}
			r := runCheck(t, "none", c, cc)
			if got := failedSteps(r); len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Fatalf("failed steps %q, want %q", got, tc.want)
			}
			if got := f.apiCalls() + strings.Join(f.kube, ""); got != "" {
				t.Fatalf("the check called %q before it knew its source", got)
			}
		})
	}
}
