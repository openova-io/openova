package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// offlineBundleJob is the CronJob release-sync as clusters/_template renders
// it, cut to what the check reads, with a second container and an init
// container the Pod must drop and keep.
const offlineBundleJob = `{"spec":{"jobTemplate":{"spec":{"template":{
 "metadata":{"labels":{"app.kubernetes.io/name":"release-sync"}},
 "spec":{"serviceAccountName":"release-sync","restartPolicy":"OnFailure",
  "initContainers":[{"name":"wait","image":"init"}],
  "containers":[
   {"name":"other","image":"other"},
   {"name":"release-sync","image":"ghcr.io/openova-io/openova/sovereign-ops:abc","args":["release-sync"],
    "envFrom":[{"configMapRef":{"name":"sovereign-variables"}}],
    "env":[{"name":"TMPDIR","value":"/tmp"},{"name":"ORIGIN_REGISTRY_HOST","value":"harbor.example"}],
    "volumeMounts":[{"name":"tmp","mountPath":"/tmp"}]}],
  "volumes":[{"name":"tmp","emptyDir":{"sizeLimit":"8Gi"}}]}}}}}}`

const offlineBundleRelease = `{"data":{"RELEASE_RUNNING_VERSION":"1.2.3"}}`

// offlineBundleVars has one capability on, one off, one never set.
const offlineBundleVars = `{"data":{"SOVEREIGN_FQDN":"sovereign.example","MODEL_PLANE_EMBEDDINGS":"true","MODEL_PLANE_TRANSCRIPTION":"False","KEYCLOAK_OPEN_BANKING":""}}`

// offlineBundleFake answers the kubectl calls of the check.
type offlineBundleFake struct {
	t       *testing.T
	job     string // the CronJob; "" fails the read
	cm      string // the ConfigMap sovereign-release
	vars    string // the ConfigMap sovereign-variables; "" fails the read
	ca      string // the chain Secret's ca.crt
	create  error  // what creating the Pod returns
	status  string // the Pod's status
	logs    string // the log of release-sync
	tail    string // the end of the log of a container that stopped
	pods    []kube.Object
	deletes int
	calls   []string
}

func (f *offlineBundleFake) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := strings.Join(args, " ")
	f.calls = append(f.calls, cmd)
	switch cmd {
	case "-n flux-system get cronjob release-sync -o json":
		if f.job == "" {
			return nil, errors.New("forbidden")
		}
		return []byte(f.job), nil
	case "-n flux-system get configmap sovereign-release -o json":
		return []byte(f.cm), nil
	case "-n flux-system get configmap sovereign-variables -o json":
		if f.vars == "" {
			return nil, errors.New("not found")
		}
		return []byte(f.vars), nil
	case `-n flux-system get secret cutover-harbor-ca --ignore-not-found -o jsonpath={.data.ca\.crt}`:
		return []byte(f.ca), nil
	case "-n flux-system delete pod sov-g14-offline-bundle --ignore-not-found --timeout=1m0s":
		f.deletes++
		return nil, nil
	case "-n flux-system create -f -":
		var p kube.Object
		if err := json.NewDecoder(stdin).Decode(&p); err != nil {
			f.t.Fatalf("the Pod is not JSON: %v", err)
		}
		f.pods = append(f.pods, p)
		return nil, f.create
	case "-n flux-system get pod sov-g14-offline-bundle -o json":
		return []byte(`{"status":` + f.status + `}`), nil
	case "-n flux-system logs sov-g14-offline-bundle -c release-sync":
		return []byte(f.logs), nil
	case "-n flux-system logs sov-g14-offline-bundle -c bundle-load --tail=20":
		return []byte(f.tail), nil
	}
	f.t.Fatalf("unexpected kubectl %s", cmd)
	return nil, nil
}

const offlineBundleDone = `{"phase":"Succeeded","initContainerStatuses":[
 {"name":"wait","state":{"terminated":{"exitCode":0}}},
 {"name":"bundle-make","state":{"terminated":{"exitCode":0}}},
 {"name":"bundle-load","state":{"terminated":{"exitCode":0}}}],
 "containerStatuses":[{"name":"release-sync","state":{"terminated":{"exitCode":0}}}]}`

func offlineBundleRun(t *testing.T, f *offlineBundleFake) *runner {
	t.Helper()
	f.t = t
	c := offlineBundleCheck{kubectl: f.kubectl, wait: restoreWaits{ready: time.Second, every: time.Millisecond, gone: time.Minute}}
	return runCheck(t, "offline-bundle", c, &CheckContext{})
}

func newOfflineBundleFake() *offlineBundleFake {
	return &offlineBundleFake{job: offlineBundleJob, cm: offlineBundleRelease, vars: offlineBundleVars, status: offlineBundleDone,
		logs: offlineBundleTook}
}

// offlineBundleTook is the line of release-sync that took the loaded release
// 1.2.3 the region runs.
const offlineBundleTook = "release-sync: nothing to do: the release 1.2.3 of the channel stable, which an offline bundle loaded, is the release this Sovereign runs\n"

func TestOfflineBundlePasses(t *testing.T) {
	for name, logs := range map[string]string{
		"the loaded release is the running release": offlineBundleTook,
		"the line among others of the run":          "closure-copy: verified the release 1.2.3 on the region's registry\n\n" + offlineBundleTook,
		"the loaded release of another channel":     "release-sync: nothing to do: the release 1.2.3 of the channel edge, which an offline bundle loaded, is the release this Sovereign runs\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newOfflineBundleFake()
			f.logs = logs
			r := offlineBundleRun(t, f)
			if got := failedSteps(r); len(got) != 0 || r.run.Checks[0].Status != Pass {
				t.Fatalf("status %s, failed steps %q", r.run.Checks[0].Status, got)
			}
			if len(r.run.Steps) != 4 || !strings.Contains(r.run.Steps[1].Name, "is deleted") || !strings.Contains(r.run.Steps[3].Name, "is deleted") {
				t.Fatalf("each region must run its Pod and delete it: %d steps", len(r.run.Steps))
			}
			if f.deletes != 4 || len(f.pods) != 2 {
				t.Fatalf("%d deletes and %d Pods for two regions, want 4 and 2", f.deletes, len(f.pods))
			}
		})
	}
}

// TestOfflineBundlePod pins the Pod: the template of release-sync, bundle-make
// and bundle-load after its init containers, release-sync alone with no origin
// registry and RELEASE_AUTO false, the bundle volume, and no shell.
func TestOfflineBundlePod(t *testing.T) {
	for _, chain := range []bool{false, true} {
		f := newOfflineBundleFake()
		if chain {
			f.ca = "LS0tLS1CRUdJTg=="
		}
		if got := failedSteps(offlineBundleRun(t, f)); len(got) != 0 {
			t.Fatalf("chain %v: failed steps %q", chain, got)
		}
		p := f.pods[0]
		if p.Str("kind") != "Pod" || p.Name() != "sov-g14-offline-bundle" || p.Namespace() != "flux-system" ||
			p.Str("metadata", "labels", "app.kubernetes.io/name") != "release-sync" || p.Str("spec", "restartPolicy") != "Never" ||
			p.Str("spec", "serviceAccountName") != "release-sync" {
			t.Fatalf("the Pod's identity: %v", p)
		}
		names := func(list string) []string {
			out := []string{}
			for _, c := range p.Objects("spec", list) {
				out = append(out, c.Str("name"))
			}
			return out
		}
		if got := names("initContainers"); !reflect.DeepEqual(got, []string{"wait", "bundle-make", "bundle-load"}) {
			t.Fatalf("init containers %q", got)
		}
		if got := names("containers"); !reflect.DeepEqual(got, []string{"release-sync"}) {
			t.Fatalf("containers %q", got)
		}
		mkCA, loadCA := []string{}, []string{}
		if chain {
			mkCA = []string{"--from-ca", "/var/run/release-sync/registry-chain/ca.crt"}
			loadCA = []string{"--to-ca", "/var/run/release-sync/registry-chain/ca.crt"}
		}
		common := []string{"--auth-file", "/var/run/release-sync/registry/config.json", "--version", "1.2.3", "--release-path", "$(REGISTRY_PATH_RELEASE)",
			"--switched-on", "MODEL_PLANE_EMBEDDINGS,SOVEREIGN_FQDN"}
		want := map[string][]string{
			"bundle-make": append(append(append([]string{"bundle-make", "--from", "$(LOCAL_REGISTRY_HOST)"}, mkCA...), common...), "--output", "/var/run/offline-bundle/release.tar"),
			"bundle-load": append(append([]string{"bundle-load", "--input", "/var/run/offline-bundle/release.tar", "--to", "$(LOCAL_REGISTRY_HOST)"}, loadCA...), common...),
		}
		for _, c := range p.Objects("spec", "initContainers")[1:] {
			args := []string{}
			for _, a := range c.Get("args").([]any) {
				args = append(args, a.(string))
			}
			if !reflect.DeepEqual(args, want[c.Str("name")]) {
				t.Fatalf("chain %v: %s args %q, want %q", chain, c.Str("name"), args, want[c.Str("name")])
			}
			if c.Str("image") != "ghcr.io/openova-io/openova/sovereign-ops:abc" || c.Get("command") != nil {
				t.Fatalf("%s must run the image of release-sync with no command: %v", c.Str("name"), c)
			}
			mounts := c.Objects("volumeMounts")
			if len(mounts) != 3 || mounts[1].Str("name") != "offline-bundle" || mounts[1].Str("mountPath") != "/var/run/offline-bundle" ||
				mounts[2].Str("name") != "offline-bundle-tmp" || mounts[2].Str("mountPath") != "/var/run/offline-bundle-tmp" {
				t.Fatalf("%s mounts %v", c.Str("name"), mounts)
			}
			// The whole release is kept under TMPDIR: on the volume of its
			// own, never the 8Gi /tmp of the job template.
			env := map[string]string{}
			for _, e := range c.Objects("env") {
				env[e.Str("name")] = e.Str("value")
			}
			if env["TMPDIR"] != "/var/run/offline-bundle-tmp" || env["ORIGIN_REGISTRY_HOST"] != "harbor.example" || len(c.Objects("env")) != 2 {
				t.Fatalf("%s env %v", c.Str("name"), c.Get("env"))
			}
		}
		run := p.Objects("spec", "containers")[0]
		env := map[string]string{}
		for _, e := range run.Objects("env") {
			env[e.Str("name")] = e.Str("value")
		}
		if v, ok := env["ORIGIN_REGISTRY_HOST"]; !ok || v != "" || env["RELEASE_AUTO"] != "false" || env["TMPDIR"] != "/tmp" || len(run.Objects("env")) != 3 {
			t.Fatalf("release-sync env %v", run.Get("env"))
		}
		if len(run.Objects("volumeMounts")) != 1 || !reflect.DeepEqual(run.Get("args"), []any{"release-sync"}) {
			t.Fatalf("release-sync must keep its own mounts and args: %v", run)
		}
		vols := p.Objects("spec", "volumes")
		if len(vols) != 3 || vols[0].Str("emptyDir", "sizeLimit") != "8Gi" || vols[1].Str("name") != "offline-bundle" || vols[1].Str("emptyDir", "sizeLimit") != "16Gi" ||
			vols[2].Str("name") != "offline-bundle-tmp" || vols[2].Str("emptyDir", "sizeLimit") != "32Gi" {
			t.Fatalf("volumes %v", vols)
		}
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), `"sh"`) || strings.Contains(string(raw), `"-c"`) {
			t.Fatalf("the Pod runs a shell: %s", raw)
		}
	}
}

func TestOfflineBundleFails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		set        func(f *offlineBundleFake)
		created    bool
	}{
		{"the CronJob cannot be read", "cronjob flux-system/release-sync cannot be read", func(f *offlineBundleFake) { f.job = "" }, false},
		{"the CronJob is not JSON", "is not JSON", func(f *offlineBundleFake) { f.job = "<html>" }, false},
		{"the CronJob has no container release-sync", "has no container release-sync",
			func(f *offlineBundleFake) {
				f.job = strings.Replace(offlineBundleJob, `"name":"release-sync","image"`, `"name":"sync","image"`, 1)
			}, false},
		{"the running release is not known", "the release the region runs is not known", func(f *offlineBundleFake) { f.cm = `{"data":{}}` }, false},
		{"the variables cannot be read", "configmap flux-system/sovereign-variables cannot be read", func(f *offlineBundleFake) { f.vars = "" }, false},
		{"the Pod cannot be created", "cannot be created", func(f *offlineBundleFake) { f.create = errors.New("denied") }, false},
		{"bundle-load stops", "bundle-load ended with exit code 1; release-sync waits: PodInitializing; the log of bundle-load ends: bundle-load: the bundle does not hold the release",
			func(f *offlineBundleFake) {
				f.status = `{"phase":"Pending","initContainerStatuses":[{"name":"bundle-load","state":{"terminated":{"exitCode":1}}}],"containerStatuses":[{"name":"release-sync","state":{"waiting":{"reason":"PodInitializing"}}}]}`
				f.tail = "bundle-load: the bundle does not hold the release\n"
			}, true},
		{"release-sync reads the origin", "did not take the release 1.2.3",
			func(f *offlineBundleFake) {
				f.logs = "release-sync: SOVEREIGN_CONSUME is origin: the Sovereign reads the origin registry, so nothing is copied\n" +
					"release-sync: nothing to do: the channel stable offers the release 1.2.3, which this Sovereign runs\n"
			}, true},
		{"release-sync finds no loaded release", "did not take the release 1.2.3",
			func(f *offlineBundleFake) {
				f.logs = "release-sync: nothing to do: no offline bundle loaded a release of the channel stable into the region's registry\n"
			}, true},
		{"release-sync runs another release", "did not take the release 1.2.3",
			func(f *offlineBundleFake) {
				f.logs = "release-sync: nothing to do: the release 1.2.30 of the channel stable, which an offline bundle loaded, is the release this Sovereign runs\n" +
					"release-sync: nothing to do: the channel tag stable of the region's registry is at the release 1.2.4, which an offline bundle loaded\n" +
					"release-sync: verified the release 1.2.4 of the channel stable, which an offline bundle loaded, in the region's registry\n"
			}, true},
		{"release-sync refuses", "refused the loaded release",
			func(f *offlineBundleFake) {
				f.logs = "release-sync: refused: the release 1.2.4 an offline bundle loaded is not signed; nothing is copied\n"
			}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOfflineBundleFake()
			tc.set(f)
			r := offlineBundleRun(t, f)
			got := failedSteps(r)
			if r.run.Checks[0].Status != Fail || len(got) != 2 || !strings.Contains(got[0], tc.want) {
				t.Fatalf("status %s, failed steps %q, want two naming %q", r.run.Checks[0].Status, got, tc.want)
			}
			wantSteps := 2
			if tc.created {
				wantSteps = 4
			}
			if len(r.run.Steps) != wantSteps {
				t.Fatalf("%d steps, want %d: a created Pod is deleted, no other", len(r.run.Steps), wantSteps)
			}
		})
	}
}

func TestOfflineBundleNoRegion(t *testing.T) {
	c := offlineBundleCheck{}
	if err := c.Run(context.Background(), &CheckContext{}, nil); err == nil || !strings.Contains(err.Error(), "no region") {
		t.Fatalf("a run with no region: %v", err)
	}
}
