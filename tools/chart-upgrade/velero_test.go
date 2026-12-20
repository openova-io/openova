package chartupgrade

// The case of bp-velero (run by platform/velero/chart/tests/
// takes-over-in-place.sh), CLD-143: one Velero chart for every cloud.
//
// Kit slot 34 (HelmRelease flux-system/bp-velero, chart bp-velero) now serves
// the cloud that slot 34a (HelmRelease flux-system/bp-velero-hcs, the fork
// bp-velero-hcs) served. Both HelmReleases are the one Helm release velero in
// namespace velero: releaseName velero, targetNamespace velero, and no
// storageNamespace, so Helm stores the release in velero. Where the fork ran,
// helm-controller (Flux 2.8.8, helm-controller v1.5.5) finds that release in
// storage and no history in bp-velero, takes it as unmanaged and UPGRADES it
// (internal/reconcile/state.go, DetermineReleaseState; atomic_release.go,
// ReleaseStatusUnmanaged: NewUpgrade). The CRDs are not in the manifest of
// either release: Helm installs crds/ once and the pre-upgrade hook
// upgrade-crds applies them, and cleanUpCRDs is false, so no upgrade and no
// uninstall deletes them. Neither release renders a Schedule.
//
// TestVeleroTakesOverInPlace renders the release a Sovereign holds before the
// change (the chart and the values of each slot at the last commit that had
// slot 34a) and the chart under test with the values of slot 34 of this
// checkout, the kit key CLOUD_OBJECT_CHECKSUM_ALGORITHM (which the slot reads
// from the ConfigMap sovereign-variables through valuesFrom) taken from the
// profile of the cloud's provider pack, and judges, for each cloud:
//   - nothing of the deployed release leaves the manifest but the credentials
//     Secret, so Helm deletes no object (no BackupStorageLocation, no
//     Deployment); the Secret leaves it since SEC-247, and Helm keeps it
//     because the chart's pre-upgrade hook marks the live Secret
//     helm.sh/resource-policy: keep before Helm deletes anything (without the
//     mark, the known answer, Helm deletes it);
//   - each object of a kind the model knows converges under Helm's three-way
//     patch; the BackupStorageLocation (a custom kind: Helm sends it a JSON
//     merge patch from the deployed to the new render) is compared as
//     rendered, and the ExternalSecret and the SecretStore are new;
//   - the new render holds no Secret: its ExternalSecret writes the kept one
//     (same name, same type) and, once the ownership step of the hand-over
//     has written the cloud values of the pack's map
//     (infra/providers/<pack>/workspaces/cloud-values.yaml) at the paths it
//     reads, the same bytes in key cloud: no second Secret and no new value;
//   - every difference between the two renders, metadata included, is one of
//     a list this case names, and every object only the new render holds is
//     one of the store's (veleroAdded). Where the fork ran
//     nothing else differs: the pod template of the Velero Deployment
//     (strategy Recreate, so a change would stop the server) and the
//     BackupStorageLocation stay as they were. On the other cloud it is the
//     two images that move to the shared registry prefix and the checksum
//     line, whose value CRC32 is the plugin's default.
//
// TestVeleroKeepSecretHook runs the hook's script (files/keep-secret.sh) with
// curl against a stand-in API server: it marks a Secret that exists, does
// nothing for one that does not, and fails on any other answer, so the
// upgrade stops before Helm deletes the Secret.
//
// TestVeleroChecksumAlgorithmTable is one table of every value the kit key can
// take, each cell either the value the BackupStorageLocation renders or the
// sentence Flux (a key the ConfigMap lacks) or the chart refuses with. Flux
// sets the key with Helm's --set parser (veleroStrval), so an empty value
// stays the empty string and the words null and true are typed.
//
// What it cannot see: the deletion of the old HelmRelease. helm-controller
// uninstalls the release of a deleted HelmRelease unless the HelmRelease is
// suspended (helmrelease_controller.go, reconcileDelete), and the kit's prune
// deletes bp-velero-hcs; on a live Sovereign it is suspended first
// (docs/ledger/plan/found/CLD-143.md). Nor the defaults the API server adds to
// a live object, nor a Sovereign whose objects were changed by hand.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"text/template"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const (
	veleroChart     = "platform/velero/chart"
	veleroFork      = "platform/velero-hcs/chart"
	veleroRelease   = "velero"
	veleroSlot      = "clusters/_template/bootstrap-kit/34-velero.yaml"
	veleroForkSlot  = "clusters/_template/bootstrap-kit/34a-bp-velero-hcs.yaml"
	veleroKey       = "CLOUD_OBJECT_CHECKSUM_ALGORITHM"
	veleroBSL       = "BackupStorageLocation/default"
	veleroINIObject = "Secret/velero-objectstorage-credentials"
	veleroES        = "ExternalSecret/velero-objectstorage-credentials"
	veleroKeepJob   = "Job/velero-keep-credentials"
	veleroStageKey  = "OPENBAO_LISTENER_STAGE"
	veleroStageKit  = "both-clients-plain"
	veleroStage     = "${" + veleroStageKey + ":=" + veleroStageKit + "}"
)

// The objects of the release's manifest only the chart under test renders
// (SEC-247): the namespace's store and its reader, and the ExternalSecret that
// takes the credentials Secret over. The hook that keeps that Secret is not in
// the manifest (Parse drops hooks); veleroKeepHook reads it from the render.
// The store trusts the OpenBao listener through the namespace's mirror of the
// listener CA (SEC-330).
var veleroAdded = []string{veleroES, "ConfigMap/openbao-listener-trust", "SecretStore/openbao", "ServiceAccount/eso-reader"}

// The input of each pack whose value flux-system/object-storage carries under
// each key: the shared cloud-init writes s3-access-key and s3-secret-key from
// object_storage_access_key and object_storage_secret_key
// (infra/providers/_shared/cloudinit-control-plane.tftpl), which the pack
// sets from these variables (infra/providers/hetzner/main.tf 924-925,
// infra/providers/huawei/main.tf 1287-1288).
var veleroInputs = map[string]map[string]string{
	"hetzner": {"s3-access-key": "object_storage_access_key", "s3-secret-key": "object_storage_secret_key"},
	"huawei":  {"s3-access-key": "huawei_access_key", "s3-secret-key": "huawei_secret_key"},
}

// What the Secret flux-system/object-storage hands the release through
// valuesFrom: a stand-in value for each of its keys.
var veleroObjectStorage = map[string]string{
	"s3-bucket": "bucket-a", "s3-region": "region-a", "s3-endpoint": "https://objects.region-a.example.test",
	"s3-access-key": "access-a", "s3-secret-key": "secret-a",
}

// The differences between the render before and the render after, for each
// cloud; nothing else may differ.
// Since SEC-247 the credentials Secret is in neither list: it leaves the
// release, kept, and Helm no longer patches it (the label and the comment
// that named the fork were the changes Helm made to it before).
var veleroChanges = map[string][]string{
	"huawei": nil,
	"hetzner": {
		veleroBSL + ` spec.config.checksumAlgorithm: missing, the new render holds "CRC32"`,
		`Deployment/velero spec.template.spec.containers[0].image: "docker.io/velero/velero:v1.18.0", want "harbor.openova.io/proxy-dockerhub/velero/velero:v1.18.0"`,
		`Deployment/velero spec.template.spec.initContainers[0].image: "velero/velero-plugin-for-aws:v1.14.0", want "harbor.openova.io/proxy-dockerhub/velero/velero-plugin-for-aws:v1.14.0"`,
	},
}

func TestVeleroTakesOverInPlace(t *testing.T) {
	root := needTools(t)
	before := veleroBefore(t, root)
	t.Logf("the kit before the change: commit %s", before)
	chart := veleroChartUnderTest(t, root)
	slot := veleroRead(t, filepath.Join(root, veleroSlot))
	for _, c := range []struct{ name, pack, slot, chart string }{
		{"the cloud the fork served: bp-velero-hcs to bp-velero", "huawei", veleroForkSlot, veleroFork},
		{"the other cloud: bp-velero to bp-velero", "hetzner", veleroSlot, veleroChart},
	} {
		t.Run(c.name, func(t *testing.T) {
			oldValues, version, refused := veleroValues(t, []byte(git(t, root, "show", before+":"+c.slot)), nil)
			if refused != "" {
				t.Fatal(refused)
			}
			commit := veleroReleaseCommit(t, root, before, c.chart, version)
			t.Logf("deployed: %s %s (commit %s) with the values of %s at %s", c.chart, version, commit, c.slot, before)
			deployed := render(t, withDependencies(t, extract(t, root, c.chart, commit)), veleroRelease, []string{"-f", oldValues})
			alg := veleroPackChecksum(t, root, c.pack)
			newValues, _, refused := veleroValues(t, slot, map[string]string{veleroKey: alg})
			if refused != "" {
				t.Fatal(refused)
			}
			next := render(t, chart, veleroRelease, []string{"-f", newValues})
			veleroTakeover(t, root, c.pack, deployed, next, veleroHooks(t, chart, []string{"-f", newValues}))
		})
	}
}

// veleroTakeover judges the upgrade of deployed (also the live objects) to next.
func veleroTakeover(t *testing.T, root, pack string, deployed, next, hooks map[string]Object) {
	t.Helper()
	if _, ok := deployed[veleroINIObject]; !ok {
		t.Fatalf("the deployed release holds no %s", veleroINIObject)
	}
	if !bytes.Contains(veleroField(t, deployed[veleroINIObject], "stringData"), []byte("aws_access_key_id="+veleroObjectStorage["s3-access-key"])) {
		t.Errorf("%s of the deployed release does not hold the access key of flux-system/object-storage", veleroINIObject)
	}
	for k := range deployed {
		if _, ok := next[k]; ok {
			continue
		}
		if k != veleroINIObject {
			t.Errorf("%s is in the deployed release and not in the new render: Helm deletes it", k)
			continue
		}
		live := stored(t, deployed[k])
		if !helmDeletes(t, deployed, next, live) {
			t.Errorf("known answer: %s of the deployed release carries keep already; Helm would delete it without the hook", k)
		}
		veleroKeepHook(t, hooks, live.Name)
		if live.Annotations == nil {
			live.Annotations = map[string]string{}
		}
		live.Annotations["helm.sh/resource-policy"] = "keep"
		if helmDeletes(t, deployed, next, live) {
			t.Errorf("%s marked keep by the hook: Helm deletes it all the same", k)
		}
	}
	known, custom := map[string]Object{}, map[string]Object{}
	for k, o := range next {
		if _, err := typed(o.GVK); err != nil {
			custom[k] = o
		} else {
			known[k] = o
		}
	}
	if want := []string{veleroBSL, veleroES, "SecretStore/openbao"}; !slices.Equal(veleroKeys(custom), slices.Sorted(slices.Values(want))) {
		t.Errorf("the objects of a custom kind are %v; want %v", veleroKeys(custom), want)
	}
	live := map[string]Object{}
	for k := range known {
		if o, ok := deployed[k]; ok {
			live[k] = o
		}
	}
	converges(t, upgradeAll(t, live, live, known), known)

	var secrets []string
	for k := range next {
		if strings.HasPrefix(k, "Secret/") {
			secrets = append(secrets, k)
		}
	}
	if len(secrets) != 0 {
		t.Errorf("the new render holds the Secrets %v; want none (the ExternalSecret writes %s)", secrets, veleroINIObject)
	}
	if got, want := veleroTakenOver(t, root, pack, next, stored(t, deployed[veleroINIObject])), stored(t, deployed[veleroINIObject]).Data["cloud"]; got != string(want) {
		t.Errorf("after the hand-over writes the cloud values, %s writes key cloud %q; the kept Secret holds %q", veleroES, got, want)
	}

	var got, added []string
	for _, k := range veleroKeys(next) {
		if _, ok := deployed[k]; !ok {
			added = append(added, k)
			continue
		}
		var d, n map[string]any
		if err := json.Unmarshal(deployed[k].JSON, &d); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(next[k].JSON, &n); err != nil {
			t.Fatal(err)
		}
		var out []string
		diff("", d, n, &out)
		for _, line := range out {
			got = append(got, k+" "+line)
		}
	}
	want := slices.Clone(veleroChanges[pack])
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("the renders before and after differ in:\n  %s\nwant exactly:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if !slices.Equal(added, slices.Sorted(slices.Values(veleroAdded))) {
		t.Errorf("the objects only the new render holds are %v; want %v", added, slices.Sorted(slices.Values(veleroAdded)))
	}
	t.Logf("%s: %d objects, the differences: %q, new: %q", pack, len(next), got, added)
}

// veleroHooks is the hooks of the render of chart with values, by kind/name:
// the objects Parse leaves out of the manifest.
func veleroHooks(t *testing.T, chart string, values []string) map[string]Object {
	t.Helper()
	out, stderr, err := veleroTemplate(chart, values)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr)
	}
	hooks := map[string]Object{}
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(out)))
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			return hooks
		}
		if err != nil {
			t.Fatal(err)
		}
		j, err := yaml.YAMLToJSON(doc)
		if err != nil {
			t.Fatal(err)
		}
		if string(bytes.TrimSpace(j)) == "null" {
			continue
		}
		var head struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Metadata   struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(j, &head); err != nil {
			t.Fatal(err)
		}
		if _, hook := head.Metadata.Annotations["helm.sh/hook"]; !hook {
			continue
		}
		gv, err := schema.ParseGroupVersion(head.APIVersion)
		if err != nil {
			t.Fatal(err)
		}
		o := Object{GVK: gv.WithKind(head.Kind), Name: head.Metadata.Name, JSON: j}
		hooks[o.Key()] = o
	}
}

// veleroKeepHook: the hooks of the render hold the one that keeps Secret
// name: a Job of the pre-upgrade hook alone, run before the upgrade changes or
// deletes anything, that patches that Secret of the release's namespace, and
// a Role that lets it.
func veleroKeepHook(t *testing.T, hooks map[string]Object, name string) {
	t.Helper()
	o, ok := hooks[veleroKeepJob]
	if !ok {
		t.Errorf("the new render holds no hook %s: nothing marks %s keep before Helm deletes it", veleroKeepJob, name)
		return
	}
	var role struct {
		Rules []struct {
			Resources     []string `json:"resources"`
			ResourceNames []string `json:"resourceNames"`
			Verbs         []string `json:"verbs"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(hooks["Role/velero-keep-credentials"].JSON, &role); err != nil {
		t.Errorf("the hook's Role/velero-keep-credentials: %v", err)
	}
	allowed := false
	for _, r := range role.Rules {
		allowed = allowed || (slices.Contains(r.Resources, "secrets") && slices.Contains(r.ResourceNames, name) && slices.Contains(r.Verbs, "patch"))
	}
	if !allowed {
		t.Errorf("the hook's Role/velero-keep-credentials does not let it patch Secret %s: %+v", name, role.Rules)
	}
	var job struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Env []struct {
							Name  string `json:"name"`
							Value string `json:"value"`
						} `json:"env"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(o.JSON, &job); err != nil {
		t.Fatal(err)
	}
	if h := job.Metadata.Annotations["helm.sh/hook"]; h != "pre-upgrade" {
		t.Errorf("%s is the hook %q; want pre-upgrade", veleroKeepJob, h)
	}
	env := map[string]string{}
	for _, c := range job.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			env[e.Name] = e.Value
		}
	}
	if env["SECRET_NAME"] != name || env["KUBE_NAMESPACE"] != veleroRelease {
		t.Errorf("%s keeps Secret %s/%s; want %s/%s", veleroKeepJob, env["KUBE_NAMESPACE"], env["SECRET_NAME"], veleroRelease, name)
	}
}

// veleroTakenOver is the key cloud the ExternalSecret of the release under
// test writes into the kept Secret once the ownership step of the hand-over
// has written the pack's cloud values: each value it reads, through its
// remote path openova/apps/<reader>/e1, to the input of the pack's map
// (cloud-values.yaml) that lists the reader, to the key of
// flux-system/object-storage that input fills (veleroInputs), whose stand-in
// value the deployed release was rendered with; the template executed over
// them (the external-secrets template engine v2 is Go text/template). It
// also checks that the ExternalSecret owns the kept Secret's name and sets its
// type (a Secret's type cannot change).
func veleroTakenOver(t *testing.T, root, pack string, next map[string]Object, live corev1.Secret) string {
	t.Helper()
	var es struct {
		Spec struct {
			Target struct {
				Name           string `json:"name"`
				CreationPolicy string `json:"creationPolicy"`
				Template       struct {
					Type string            `json:"type"`
					Data map[string]string `json:"data"`
				} `json:"template"`
			} `json:"target"`
			Data []struct {
				SecretKey string `json:"secretKey"`
				RemoteRef struct {
					Key      string `json:"key"`
					Property string `json:"property"`
				} `json:"remoteRef"`
			} `json:"data"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(next[veleroES].JSON, &es); err != nil {
		t.Fatal(err)
	}
	if es.Spec.Target.Name != live.Name || es.Spec.Target.CreationPolicy != "Owner" {
		t.Fatalf("%s writes Secret %q as %q; want the kept %q as Owner", veleroES, es.Spec.Target.Name, es.Spec.Target.CreationPolicy, live.Name)
	}
	if typ := corev1.SecretType(es.Spec.Target.Template.Type); typ != live.Type {
		t.Fatalf("%s sets type %q on the kept Secret of type %q", veleroES, typ, live.Type)
	}
	var m struct {
		Values []struct {
			Input   string   `json:"input"`
			Readers []string `json:"readers"`
		} `json:"values"`
	}
	if err := yaml.Unmarshal(veleroRead(t, filepath.Join(root, "infra/providers", pack, "workspaces/cloud-values.yaml")), &m); err != nil {
		t.Fatal(err)
	}
	input := map[string]string{}
	for _, v := range m.Values {
		for _, r := range v.Readers {
			input["openova/apps/"+r+"/e1"] = v.Input
		}
	}
	values := map[string]string{}
	for _, d := range es.Spec.Data {
		if d.RemoteRef.Property != "password" {
			t.Fatalf("%s reads property %q of %s; the ownership step writes key password", veleroES, d.RemoteRef.Property, d.RemoteRef.Key)
		}
		in, ok := input[d.RemoteRef.Key]
		if !ok {
			t.Fatalf("%s reads %s, which the map of pack %s writes no input to", veleroES, d.RemoteRef.Key, pack)
		}
		found := false
		for key, i := range veleroInputs[pack] {
			if i == in {
				values[d.SecretKey], found = veleroObjectStorage[key], true
			}
		}
		if !found {
			t.Fatalf("%s reads %s, the input %s of pack %s, which fills no key of flux-system/object-storage", veleroES, d.RemoteRef.Key, in, pack)
		}
	}
	if len(es.Spec.Target.Template.Data) != 1 {
		t.Fatalf("%s writes keys %v; want cloud alone", veleroES, slices.Sorted(maps.Keys(es.Spec.Target.Template.Data)))
	}
	tmpl, err := template.New("cloud").Option("missingkey=error").Parse(es.Spec.Target.Template.Data["cloud"])
	if err != nil {
		t.Fatalf("%s: template of key cloud: %v", veleroES, err)
	}
	var out strings.Builder
	if err := tmpl.Execute(&out, values); err != nil {
		t.Fatalf("%s: template of key cloud: %v", veleroES, err)
	}
	return out.String()
}

// TestVeleroKeepSecretHook runs files/keep-secret.sh of the chart under test,
// the script of the pre-upgrade hook, with sh and curl against a stand-in
// Kubernetes API (TLS, the cluster CA in KUBE_DIR/ca.crt as the projected
// volume gives it): each answer of the API, the requests the script sends and
// its exit code.
func TestVeleroKeepSecretHook(t *testing.T) {
	root := needTools(t)
	for _, tool := range []string{"sh", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("UPGRADE_PROOF") == "required" {
				t.Fatalf("%s: %v", tool, err)
			}
			t.Skipf("%s: %v", tool, err)
		}
	}
	script := filepath.Join(chartUnderTest(root, veleroChart), "files/keep-secret.sh")
	const (
		token = "token-of-the-hook"
		path  = "/api/v1/namespaces/velero/secrets/velero-objectstorage-credentials"
		patch = `{"metadata":{"annotations":{"helm.sh/resource-policy":"keep"}}}`
	)
	for _, c := range []struct {
		name       string
		get, patch int  // the API's answer to each
		noToken    bool // the token file is not mounted
		exit       int
		requests   []string // method of each request the API receives
	}{
		{name: "the Secret exists: marked keep", get: 200, patch: 200, exit: 0, requests: []string{"GET", "PATCH"}},
		{name: "no Secret: nothing to keep", get: 404, exit: 0, requests: []string{"GET"}},
		{name: "reading it is refused", get: 403, exit: 1, requests: []string{"GET"}},
		{name: "marking it is refused", get: 200, patch: 422, exit: 1, requests: []string{"GET", "PATCH"}},
		{name: "no token mounted", noToken: true, exit: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var (
				mu   sync.Mutex
				seen []string
			)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				seen = append(seen, r.Method)
				mu.Unlock()
				if r.URL.Path != path || r.Header.Get("Authorization") != "Bearer "+token {
					t.Errorf("%s %s with Authorization %q; want %s with the mounted token", r.Method, r.URL.Path, r.Header.Get("Authorization"), path)
				}
				switch r.Method {
				case http.MethodGet:
					w.WriteHeader(c.get)
				case http.MethodPatch:
					if ct := r.Header.Get("Content-Type"); ct != "application/merge-patch+json" || string(body) != patch {
						t.Errorf("PATCH %s of %s; want %s of application/merge-patch+json", body, ct, patch)
					}
					w.WriteHeader(c.patch)
				default:
					t.Errorf("method %s", r.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			defer srv.Close()
			dir := t.TempDir()
			ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
			if err := os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o600); err != nil {
				t.Fatal(err)
			}
			if !c.noToken {
				if err := os.WriteFile(filepath.Join(dir, "token"), []byte(token), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", script) // #nosec G204 -- the script of the chart under test
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "KUBE_API=" + srv.URL, "KUBE_NAMESPACE=velero", "KUBE_DIR=" + dir, "SECRET_NAME=velero-objectstorage-credentials"}
			out, err := cmd.CombinedOutput()
			code := 0
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				code = exit.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			srv.Close()
			mu.Lock()
			defer mu.Unlock()
			if code != c.exit || !slices.Equal(seen, c.requests) {
				t.Errorf("exit %d after %v; want exit %d after %v\n%s", code, seen, c.exit, c.requests, out)
			}
			if strings.Contains(string(out), token) {
				t.Errorf("the token is in the output:\n%s", out)
			}
		})
	}
}

func TestVeleroChecksumAlgorithmTable(t *testing.T) {
	root := needTools(t)
	chart := veleroChartUnderTest(t, root)
	slot := veleroRead(t, filepath.Join(root, veleroSlot))
	key := func(v string) map[string]string { return map[string]string{veleroKey: v} }
	pack := func(p string) map[string]string { return key(veleroPackChecksum(t, root, p)) }
	accepted := `; velero-plugin-for-aws accepts only "" (no checksum), CRC32, CRC32C, SHA1 or SHA256`
	typed := ", not a string: the kit key CLOUD_OBJECT_CHECKSUM_ALGORITHM must name a checksum or be empty"
	where := "velero.configuration.backupStorageLocation[0] (default) has "
	entry := "    - kind: ConfigMap\n      name: sovereign-variables\n      valuesKey: " + veleroKey + "\n      targetPath: velero.configuration.backupStorageLocation[0].config.checksumAlgorithm\n"
	placeholder := "              checksumAlgorithm: \"\"\n"
	for _, c := range []struct {
		name    string
		keys    map[string]string // the kit keys of the ConfigMap sovereign-variables
		cut     []string          // lines deleted from the slot first
		backups bool              // false: the chart's own values, backups off
		want    string            // spec.config.checksumAlgorithm of the location rendered
		refused string            // or the whole sentence Flux or the chart refuses with
	}{
		{name: "pack hetzner", keys: pack("hetzner"), backups: true, want: "CRC32"},
		{name: "pack huawei", keys: pack("huawei"), backups: true, want: ""},
		{name: "pack local", keys: pack("local"), backups: true, want: ""},
		{name: "key absent", keys: map[string]string{}, backups: true,
			refused: "could not resolve ConfigMap chart values reference 'flux-system/sovereign-variables' with key 'CLOUD_OBJECT_CHECKSUM_ALGORITHM': key not found"},
		{name: "key empty", keys: key(""), backups: true, want: ""},
		{name: "CRC32C", keys: key("CRC32C"), backups: true, want: "CRC32C"},
		{name: "SHA1", keys: key("SHA1"), backups: true, want: "SHA1"},
		{name: "SHA256", keys: key("SHA256"), backups: true, want: "SHA256"},
		{name: "an unknown value", keys: key("MD5"), backups: true, refused: where + `config.checksumAlgorithm "MD5"` + accepted},
		{name: "lower case", keys: key("crc32"), backups: true, refused: where + `config.checksumAlgorithm "crc32"` + accepted},
		{name: "the word null", keys: key("null"), backups: true, refused: where + "config.checksumAlgorithm <nil> (invalid)" + typed},
		{name: "the word true", keys: key("true"), backups: true, refused: where + "config.checksumAlgorithm true (bool)" + typed},
		{name: "the valuesFrom entry deleted", keys: key("CRC32"), cut: []string{entry}, backups: true, want: ""},
		{name: "the valuesFrom entry and the placeholder deleted", keys: key("CRC32"), cut: []string{entry, placeholder}, backups: true,
			refused: where + "no config.checksumAlgorithm: set it from the kit key CLOUD_OBJECT_CHECKSUM_ALGORITHM (empty turns the request checksum off); without it velero-plugin-for-aws sends CRC32, which some object stores reject on every write"},
		{name: "backups off (the chart's own values)", want: "none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var args []string
			if c.backups {
				text := slot
				for _, line := range c.cut {
					text = veleroCut(t, text, line)
				}
				file, _, refused := veleroValues(t, text, c.keys)
				if refused != "" {
					if refused != c.refused {
						t.Fatalf("Flux refuses with %q; want %q", refused, c.refused)
					}
					return
				}
				args = []string{"-f", file}
			}
			out, stderr, err := veleroTemplate(chart, args)
			if c.refused != "" {
				if err == nil || !strings.Contains(stderr, ": "+c.refused+"\n") {
					t.Fatalf("helm template: %v; want the refusal %q, got:\n%s", err, c.refused, stderr)
				}
				return
			}
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, stderr)
			}
			objs, err := Parse(out)
			if err != nil {
				t.Fatal(err)
			}
			bsl, ok := objs[veleroBSL]
			if c.want == "none" {
				if ok {
					t.Fatalf("the chart's own values render %s", veleroBSL)
				}
				return
			}
			if !ok {
				t.Fatalf("no %s in the render", veleroBSL)
			}
			var b struct {
				Spec struct {
					Config map[string]*string `json:"config"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(bsl.JSON, &b); err != nil {
				t.Fatal(err)
			}
			if got := b.Spec.Config["checksumAlgorithm"]; got == nil || *got != c.want {
				t.Fatalf("spec.config.checksumAlgorithm of %s is %v; want %q", veleroBSL, got, c.want)
			}
		})
	}
}

// TestVeleroImagesAndHooks: every image of the render, hooks included, is
// pulled through the shared registry prefix (the policy harbor-proxy-pull),
// and the hook Jobs upgrade-crds and keep-credentials (SEC-247) ask for CPU
// and memory (the policy resource-requests). The values of slot 34 render the
// server, the plugin, the upgrade-crds hook and the keep-credentials hook;
// with namespace.labels set the chart also renders the label-namespace hook,
// the one reader of the kubectl image.
func TestVeleroImagesAndHooks(t *testing.T) {
	root := needTools(t)
	chart := veleroChartUnderTest(t, root)
	slot := veleroRead(t, filepath.Join(root, veleroSlot))
	file, _, refused := veleroValues(t, slot, map[string]string{veleroKey: ""})
	if refused != "" {
		t.Fatal(refused)
	}
	for _, c := range []struct {
		name   string
		args   []string
		images []string // the containers that must render, kind/name/container
	}{
		{"the values of slot 34", []string{"-f", file}, []string{
			"Deployment/velero/velero-plugin-for-aws", "Deployment/velero/velero", "Job/velero-upgrade-crds/velero",
			"Job/velero-keep-credentials/keep"}},
		{"with namespace.labels", []string{"-f", file, "--set", "velero.namespace.labels.probe=on"}, []string{
			"Job/velero-label-namespace/label-namespace"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, stderr, err := veleroTemplate(chart, c.args)
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, stderr)
			}
			seen := map[string]bool{}
			r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(out)))
			for {
				doc, err := r.Read()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				j, err := yaml.YAMLToJSON(doc)
				if err != nil {
					t.Fatal(err)
				}
				var o struct {
					APIVersion string `json:"apiVersion"`
					Kind       string `json:"kind"`
					Metadata   struct {
						Name string `json:"name"`
					} `json:"metadata"`
				}
				if string(bytes.TrimSpace(j)) == "null" {
					continue
				}
				if err := json.Unmarshal(j, &o); err != nil {
					t.Fatal(err)
				}
				gv, err := schema.ParseGroupVersion(o.APIVersion)
				if err != nil {
					t.Fatal(err)
				}
				spec, _, err := PodSpec(Object{GVK: gv.WithKind(o.Kind), Name: o.Metadata.Name, JSON: j})
				if err != nil {
					t.Fatal(err)
				}
				if spec == nil {
					continue
				}
				for _, k := range slices.Concat(spec.InitContainers, spec.Containers) {
					id := o.Kind + "/" + o.Metadata.Name + "/" + k.Name
					seen[id] = true
					if !strings.HasPrefix(k.Image, "harbor.openova.io/proxy-") {
						t.Errorf("%s: image %s is not pulled through harbor.openova.io/proxy-*", id, k.Image)
					}
					if (strings.HasPrefix(id, "Job/velero-upgrade-crds/") || strings.HasPrefix(id, veleroKeepJob+"/")) && (k.Resources.Requests.Cpu().IsZero() || k.Resources.Requests.Memory().IsZero()) {
						t.Errorf("%s asks for no CPU or no memory: %v", id, k.Resources.Requests)
					}
				}
			}
			for _, id := range c.images {
				if !seen[id] {
					t.Errorf("the render has no container %s; it has %v", id, slices.Sorted(maps.Keys(seen)))
				}
			}
		})
	}
}

// veleroBefore is the last commit that holds slot 34a: the parent of the
// commit that deleted it, or HEAD while the deletion is not committed.
func veleroBefore(t *testing.T, root string) string {
	t.Helper()
	if c := git(t, root, "log", "-1", "--format=%H", "--diff-filter=D", "--", veleroForkSlot); c != "" {
		return git(t, root, "rev-parse", c+"^")
	}
	if err := exec.Command("git", "-C", root, "cat-file", "-e", "HEAD:"+veleroForkSlot).Run(); err != nil { // #nosec G204 -- git on the repository of the test
		t.Fatalf("no commit deleted %s and HEAD does not hold it", veleroForkSlot)
	}
	return git(t, root, "rev-parse", "HEAD")
}

// veleroReleaseCommit is the newest commit up to before whose Chart.yaml of
// chartPath reads that version: the chart a Sovereign that ran the kit of
// before holds. releaseCommit looks from HEAD, where the fork is deleted.
func veleroReleaseCommit(t *testing.T, root, before, chartPath, version string) string {
	t.Helper()
	line := "version: " + version
	for _, c := range strings.Fields(git(t, root, "log", "--format=%H", "-S", line, before, "--", chartPath+"/Chart.yaml")) {
		if slices.Contains(strings.Split(git(t, root, "show", c+":"+chartPath+"/Chart.yaml"), "\n"), line) {
			return c
		}
	}
	t.Fatalf("no commit up to %s has %s/Chart.yaml at %s", before, chartPath, line)
	return ""
}

// veleroChartUnderTest is a copy of the chart under test with its
// dependencies built from their sources (cleanCopy).
func veleroChartUnderTest(t *testing.T, root string) string {
	t.Helper()
	return withDependencies(t, cleanCopy(t, chartUnderTest(root, veleroChart), veleroChart))
}

// cleanCopy copies the chart at src to rel under a new temporary root, and
// each local dependency its Chart.yaml names (a file:// repository, a path
// relative to the chart's folder: file://../../secrets-lib/chart since
// SEC-247) to the same relative place, so that helm dependency build of the
// copy finds it as it does in the repository. It removes charts/ and
// Chart.lock from every folder it copies: neither is tracked (.gitignore), so
// what a checkout holds there is the output of an earlier build (scripts/
// helm-dep.sh build of the chart, as acceptance A2 and the chart tests run it)
// that withDependencies would take as built. The dependencies of the copy are
// always built from the sources, as in a fresh checkout.
func cleanCopy(t *testing.T, src, rel string) string {
	t.Helper()
	top := t.TempDir()
	dst := filepath.Join(top, rel)
	cleanCopyChart(t, src, dst, top)
	return dst
}

func cleanCopyChart(t *testing.T, src, dst, top string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		t.Fatalf("copy %s: %v", src, err)
	}
	for _, built := range []string{"charts", "Chart.lock"} {
		p := filepath.Join(dst, built)
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		t.Logf("%s/%s is the output of an earlier build: removed from the copy", src, built)
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	var c struct {
		Dependencies []struct {
			Repository string `json:"repository"`
		} `json:"dependencies"`
	}
	if err := yaml.Unmarshal(veleroRead(t, filepath.Join(dst, "Chart.yaml")), &c); err != nil {
		t.Fatal(err)
	}
	for _, d := range c.Dependencies {
		path, local := strings.CutPrefix(d.Repository, "file://")
		if !local {
			continue
		}
		to := filepath.Join(dst, path)
		if r, err := filepath.Rel(top, to); filepath.IsAbs(path) || err != nil || !filepath.IsLocal(r) {
			t.Fatalf("%s names the local dependency %s, which is not a relative path inside the copy's root %s", src, d.Repository, top)
		}
		if _, err := os.Stat(to); err == nil {
			continue
		}
		cleanCopyChart(t, filepath.Join(src, path), to, top)
	}
}

func veleroRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- a file of the repository
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// veleroCut deletes the one occurrence of text from the slot.
func veleroCut(t *testing.T, slot []byte, text string) []byte {
	t.Helper()
	if n := bytes.Count(slot, []byte(text)); n != 1 {
		t.Fatalf("the slot holds %q %d times, want once: the case cuts the lines of the checksum", text, n)
	}
	return bytes.Replace(slot, []byte(text), nil, 1)
}

// veleroPackChecksum is spec.objectStorage.checksumAlgorithm of the profile of
// a provider pack, the value its module writes as the kit key.
func veleroPackChecksum(t *testing.T, root, pack string) string {
	t.Helper()
	var p struct {
		Spec struct {
			ObjectStorage struct {
				ChecksumAlgorithm *string `json:"checksumAlgorithm"`
			} `json:"objectStorage"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(veleroRead(t, filepath.Join(root, "infra", "providers", pack, "profile.yaml")), &p); err != nil {
		t.Fatal(err)
	}
	if p.Spec.ObjectStorage.ChecksumAlgorithm == nil {
		t.Fatalf("the profile of the pack %s has no spec.objectStorage.checksumAlgorithm", pack)
	}
	return *p.Spec.ObjectStorage.ChecksumAlgorithm
}

// veleroValues writes the values a HelmRelease of a slot hands Helm: its
// spec.values with each valuesFrom entry at its targetPath, the keys of the
// Secret flux-system/object-storage from veleroObjectStorage and the kit keys
// of the ConfigMap flux-system/sovereign-variables from keys. It returns the
// file and the chart version the slot pins, or no file and the sentence Flux
// refuses with when keys lacks a key that an entry not marked optional reads
// (fluxcd/pkg chartutil ChartValuesFromReferences, ErrKeyNotFound).
func veleroValues(t *testing.T, slot []byte, keys map[string]string) (file, version, refused string) {
	t.Helper()
	// Flux's postBuild substitutes the listener stage from the kit key of
	// sovereign-variables; unset or empty, it is the kit's default stage,
	// both-clients-plain (SEC-330).
	stage := keys[veleroStageKey]
	if stage == "" {
		stage = veleroStageKit
	}
	slot = bytes.ReplaceAll(slot, []byte(veleroStage), []byte(stage))
	var hr struct {
		Spec struct {
			Chart struct {
				Spec struct {
					Version string `json:"version"`
				} `json:"spec"`
			} `json:"chart"`
			Values     map[string]any `json:"values"`
			ValuesFrom []struct {
				Kind       string `json:"kind"`
				Name       string `json:"name"`
				ValuesKey  string `json:"valuesKey"`
				TargetPath string `json:"targetPath"`
				Optional   bool   `json:"optional"`
			} `json:"valuesFrom"`
		} `json:"spec"`
	}
	found := 0
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(slot)))
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		var head struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal(doc, &head); err != nil {
			t.Fatal(err)
		}
		if head.Kind == "HelmRelease" {
			found++
			if err := yaml.Unmarshal(doc, &hr); err != nil {
				t.Fatal(err)
			}
		}
	}
	if found != 1 || hr.Spec.Values == nil {
		t.Fatalf("the slot holds %d HelmReleases; want one, with values", found)
	}
	for _, f := range hr.Spec.ValuesFrom {
		var v any
		switch {
		case f.Kind == "Secret" && f.Name == "object-storage" && veleroObjectStorage[f.ValuesKey] != "":
			v = veleroObjectStorage[f.ValuesKey]
		case f.Kind == "ConfigMap" && f.Name == "sovereign-variables":
			s, ok := keys[f.ValuesKey]
			if !ok && f.Optional {
				continue
			}
			if !ok {
				return "", "", fmt.Sprintf("could not resolve ConfigMap chart values reference 'flux-system/%s' with key '%s': key not found", f.Name, f.ValuesKey)
			}
			v = veleroStrval(s)
		default:
			t.Fatalf("valuesFrom %s/%s key %s: the case knows the keys of Secret object-storage and of ConfigMap sovereign-variables", f.Kind, f.Name, f.ValuesKey)
		}
		if err := veleroSet(hr.Spec.Values, f.TargetPath, v); err != nil {
			t.Fatalf("valuesFrom targetPath %s: %v", f.TargetPath, err)
		}
	}
	b, err := json.Marshal(hr.Spec.Values)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("${")) {
		t.Fatalf("the values hold a substitution the case does not model: %s", b)
	}
	file = filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return file, hr.Spec.Chart.Spec.Version, ""
}

// veleroStrval is the value Flux sets at a valuesFrom targetPath (fluxcd/pkg
// chartutil ReplacePathValue): a value in single or double quotes is the text
// between them (Helm strvals.ParseIntoString); any other goes through Helm's
// strvals.ParseInto, which keeps an empty value as the empty string and types
// the rest (typedVal): true and false are booleans, null is nil, 0 and a
// decimal that does not start with 0 are integers, anything else a string.
func veleroStrval(v string) any {
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		return v[1 : len(v)-1]
	}
	switch {
	case v == "":
		return ""
	case strings.EqualFold(v, "true"):
		return true
	case strings.EqualFold(v, "false"):
		return false
	case strings.EqualFold(v, "null"):
		return nil
	case strings.EqualFold(v, "0"):
		return int64(0)
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && v[0] != '0' {
		return n
	}
	return v
}

var veleroStep = regexp.MustCompile(`^([^.\[\]]+)(?:\[(\d+)\])?$`)

// veleroSet writes value at a targetPath of the form a.b[0].c into values,
// into maps and list items that exist, as Flux does with valuesFrom.
func veleroSet(values map[string]any, path string, value any) error {
	steps := strings.Split(path, ".")
	cur := values
	for i, s := range steps {
		m := veleroStep.FindStringSubmatch(s)
		if m == nil {
			return fmt.Errorf("step %q is not modelled", s)
		}
		last := i == len(steps)-1
		if m[2] == "" {
			if last {
				cur[m[1]] = value
				return nil
			}
			next, ok := cur[m[1]].(map[string]any)
			if !ok {
				next = map[string]any{}
				cur[m[1]] = next
			}
			cur = next
			continue
		}
		list, ok := cur[m[1]].([]any)
		n, _ := strconv.Atoi(m[2])
		if !ok || n >= len(list) || last {
			return fmt.Errorf("%s is not a list with an item %d holding a map", m[1], n)
		}
		item, ok := list[n].(map[string]any)
		if !ok {
			return fmt.Errorf("item %d of %s is not a map", n, m[1])
		}
		cur = item
	}
	return nil
}

// veleroTemplate is helm template of the chart; an error is returned, not fatal.
func veleroTemplate(chart string, values []string) ([]byte, string, error) {
	args := append([]string{"template", veleroRelease, chart, "--namespace", veleroRelease}, values...)
	var stderr bytes.Buffer
	c := exec.Command("helm", args...) // #nosec G204 -- helm on a chart of the repository
	c.Stderr = &stderr
	out, err := c.Output()
	return out, stderr.String(), err
}

func veleroField(t *testing.T, o Object, field string) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(o.JSON, &m); err != nil {
		t.Fatal(err)
	}
	return m[field]
}

func veleroKeys(objs map[string]Object) []string {
	keys := make([]string, 0, len(objs))
	for k := range objs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
