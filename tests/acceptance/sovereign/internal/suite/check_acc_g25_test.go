package suite

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g25Cluster is two regions, each with its own access controller: a
// controller opens, 10 seconds after its create, a session on a target that
// names no region or its own, and ends any other start-failed after 5
// seconds; a session's objects go 10 seconds after its delete. defect names
// what the clusters do wrong; "the first region ends it for another reason"
// is a refusal that is not the region filter's.
type g25Cluster struct {
	now               time.Time
	defect            string
	target, session   map[string]string    // per region: the manifest applied
	created, deleted  map[string]time.Time // per region
	calls             []string
	regionInTheTarget *regexp.Regexp
}

func newG25Cluster(defect string) *g25Cluster {
	return &g25Cluster{now: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC), defect: defect, target: map[string]string{}, session: map[string]string{},
		created: map[string]time.Time{}, deleted: map[string]time.Time{}, regionInTheTarget: regexp.MustCompile(`(?m)^  region: (\S*)$`)}
}

// owns is the region filter of the controller of region r.
func (f *g25Cluster) owns(r string) bool {
	m := f.regionInTheTarget.FindStringSubmatch(f.target[r])
	return f.defect == "every region opens every session" || m == nil || m[1] == r
}

func (f *g25Cluster) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := strings.Join(args, " ")
	f.calls = append(f.calls, r.ID+": "+cmd)
	in := []byte{}
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	uid := "5e5510n-" + r.ID
	created, deleted := f.created[r.ID], f.deleted[r.ID]
	controller := f.defect != "one controller for the Sovereign" || r.ID == "region-a"
	opens := controller && f.owns(r.ID)
	up := opens && !created.IsZero() && f.now.Sub(created) >= 10*time.Second
	refused := controller && !opens && !created.IsZero() && f.now.Sub(created) >= 5*time.Second && f.defect != "the first region never ends the session"
	gone := !deleted.IsZero() && f.now.Sub(deleted) >= 10*time.Second && f.defect != "the pod stays"
	held := up && !gone || refused && f.defect == "the first region creates the pod"
	switch {
	case strings.HasPrefix(cmd, "--as="+accG13Flux+" apply --server-side --field-manager=acc-g15"):
		if f.defect == "the CRD has no region" && strings.Contains(string(in), "region:") {
			return nil, errors.New(`Error from server: failed to create typed patch object: .spec.region: field not declared in schema`)
		}
		f.target[r.ID] = string(in)
		return nil, nil
	case strings.HasPrefix(cmd, "get accesstarget g13-shell"):
		return []byte(`{"status": {"conditions": [{"type": "Ready", "status": "True", "reason": "Present", "message": "m"}]}}`), nil
	case strings.HasPrefix(cmd, "get serviceaccount access-session"), strings.HasPrefix(cmd, "get pod acc-g03"):
		return []byte(`{"metadata": {"name": "x"}, "status": {"conditions": [{"type": "Ready", "status": "True", "reason": "r", "message": "m"}]}}`), nil
	case strings.HasPrefix(cmd, "get accessgrant "+accG25Grant):
		return []byte(`{"status": {"phase": "Active"}}`), nil
	case strings.HasPrefix(cmd, "--as="+accG14Controller+" create"):
		f.session[r.ID], f.created[r.ID] = string(in), f.now
		return nil, nil
	case strings.HasPrefix(cmd, "--as="+accG14Controller+" -n acc-g25-") && strings.Contains(cmd, " delete accesssession s-"):
		if deleted.IsZero() {
			f.deleted[r.ID] = f.now
		}
		return nil, nil
	case strings.HasPrefix(cmd, "get accesssession s-") && !created.IsZero():
		status := `{"phase": "Starting"}`
		switch {
		case up && f.defect == "the session has no credential":
			status = `{"phase": "Active"}`
		case up:
			status = `{"phase": "Active", "credentialID": "1a:2b"}`
		case refused && f.defect == "the first region ends it for another reason":
			status = `{"phase": "Closing", "endReason": "expired"}`
		case refused && f.defect == "the refused session stays Starting":
			status = `{"phase": "Starting", "endReason": "start-failed"}`
		case refused:
			status = `{"phase": "Closing", "endReason": "start-failed"}`
		case !controller:
			status = `{}`
		}
		return []byte(`{"metadata": {"uid": "` + uid + `"}, "status": ` + status + `}`), nil
	case strings.HasPrefix(cmd, "get ") && strings.Contains(cmd, "/access-"+uid+" ") && held:
		if strings.Contains(cmd, " -o name") {
			return []byte(args[1] + "\n"), nil
		}
		return []byte(`{"metadata": {"name": "access-s"}, "status": {"phase": "Running"}}`), nil
	case strings.HasPrefix(cmd, "get ") && strings.Contains(cmd, " --ignore-not-found"):
		return nil, nil
	case strings.HasPrefix(cmd, "get "):
		return nil, errors.New("Error from server (NotFound): not found")
	case strings.HasPrefix(cmd, "--as="+accG13Flux+" apply --server-side --field-manager=acc-g13"), strings.HasPrefix(cmd, "create namespace"), cmd == "create -f -", strings.HasPrefix(cmd, "delete namespace"):
		return nil, nil
	}
	return nil, errors.New("the fake cluster does not know: " + cmd)
}

func TestAccG25Check(t *testing.T) {
	if _, ok := registry[accG25ID]; !ok || accG25ID != "ACC-G25" {
		t.Fatalf("check %s is not registered", accG25ID)
	}
	root := filepath.Join("..", "..", "..", "..", "..")
	for defect, want := range map[string]string{
		"":                                            "",
		"the CRD has no region":                       "ACC-G25.1: apply the target as",
		"one controller for the Sovereign":            "ACC-G25.2: not within 1m30s",
		"the session has no credential":               "ACC-G25.2: not within 1m30s",
		"every region opens every session":            "ACC-G25.3: the first region's controller started a session on a target of the second region",
		"the first region never ends the session":     "ACC-G25.3: not within 1m0s",
		"the first region ends it for another reason": "ACC-G25.3: not within 1m0s",
		"the refused session stays Starting":          "ACC-G25.3: not within 1m0s",
		"the first region creates the pod":            "ACC-G25.3: the first region holds [pod/access-5e5510n-region-a",
		"the pod stays":                               "ACC-G25.4: not within 1m0s",
	} {
		f := newG25Cluster(defect)
		c := accG25Check{kubectl: f.kubectl, now: func() time.Time { return f.now }, sleep: func(_ context.Context, d time.Duration) error { f.now = f.now.Add(d); return nil }}
		r := runCheck(t, "none", c, &CheckContext{RepoRoot: root})
		got, failed := r.run.Checks[0], []string{}
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				failed = append(failed, s.ID+": "+s.Error)
			}
		}
		calls := strings.Join(f.calls, "\n")
		switch {
		case want == "" && (got.Status != Pass || len(r.run.Steps) != 4):
			t.Errorf("healthy clusters: want PASS with 4 steps, got %s with %d steps: %v", got.Status, len(r.run.Steps), failed)
		case want != "" && (got.Status != Fail || !slices.ContainsFunc(failed, func(s string) bool { return strings.HasPrefix(s, want) })):
			t.Errorf("%s: want a failed step %q, got %s: %v", defect, want, got.Status, failed)
		case !strings.Contains(calls, "region-a: delete namespace acc-g25-") || !strings.Contains(calls, "region-b: delete namespace acc-g25-"):
			t.Errorf("%s: the namespaces of the check are not deleted in both regions: %s", defect, calls)
		}
		if defect != "" {
			continue
		}
		for _, region := range []string{"region-a", "region-b"} {
			for manifest, parts := range map[string][]string{
				f.target[region]:  {"region: region-b\n", "namespace: acc-g25-", "app.kubernetes.io/name: acc-g13"},
				f.session[region]: {"grantRef:\n    name: g25-grant", "notAfter: \"2026-12-17T09:14:00Z\"", "namespace: acc-g25-"},
			} {
				for _, part := range parts {
					if !strings.Contains(manifest, part) || strings.Contains(manifest, "${") {
						t.Errorf("%s: a manifest applied lacks %q or is not filled in:\n%s", region, part, manifest)
					}
				}
			}
		}
	}
	if err := (accG25Check{}).Run(context.Background(), &CheckContext{RepoRoot: root, Regions: []kube.Region{{ID: "region-a"}}}, nil); err == nil || !strings.Contains(err.Error(), "runs in two regions, and the run has 1") {
		t.Errorf("one region: want the check to fail on the run's regions, got %v", err)
	}
}
