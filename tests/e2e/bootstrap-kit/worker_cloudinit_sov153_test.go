package bootstrapkit

// SOV-153: the cloud-init of a worker the Hetzner autoscaler creates left the
// first-boot user data of the control plane (Secret flux-system/
// cloud-credentials lost its key hcloud-cloud-init). The chart
// bp-cluster-autoscaler-hcloud renders it in the cluster, from the
// workerCloudInit values slot 50 substitutes out of the region's variables
// document and from the region's join token.
//
// These tests render the chart's own templates with helm, copied into a chart
// without dependencies so no fetch is needed:
//
//   - the text equals, byte for byte, the module's worst-case worker render of
//     a primary and of a secondary region (testdata/sov153: the render of
//     infra/providers/hetzner/user_data_worst_case.py, its filler tokens
//     replaced by placeholders of the same length), with the inputs slot 50
//     substitutes, from a full and from a sparse variables document;
//   - an absent join Secret or key, a join or robot token that is empty or
//     only whitespace, an absent robot Secret while the registries carry the
//     robot login, or an empty k3s version fails;
//   - the Secret hetzner-node-config writes a stored non-empty cloud-init
//     verbatim (upgrade in place) and counts one that is only whitespace as
//     not stored;
//   - a render that reads the cluster (an install lists a Node: the chart
//     copy lists one in place of its Node lookup, as the precedent's chart
//     test sso-identity-7067.sh does) fails on an absent join Secret rather
//     than render an empty token; a render that cannot (helm template, the
//     shape of the offline checks that render slot 50) renders, writes no
//     cloud-init, and its NOTES.txt says why.
//
// What lookup reads in a cluster is proved in the validation phase.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	sov153ChartDir = "platform/cluster-autoscaler-hcloud/chart"
	sov153Slot     = "clusters/_template/bootstrap-kit/50-cluster-autoscaler.yaml"
	sov153JoinPri  = "sov153-test-join-token-primary-regionxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	sov153JoinSec  = "sov153-test-join-token-secondary-regionxxxxxxxxxxxxxxxxxxxxxxxxx"
	sov153Robot    = "sov153-test-robot-secretxxxxxxxx"
	sov153Probe    = `{{- if .Values.probe }}
apiVersion: v1
kind: ConfigMap
metadata:
  name: sov153-probe
data:
  cloud-init-b64: {{ include "bp-cluster-autoscaler-hcloud.workerCloudInitB64" (dict "w" .Values.clusterAutoscalerHcloud.workerCloudInit "join" .Values.probe.join "robot" .Values.probe.robot "pull" .Values.probe.pull) | quote }}
{{- end }}
`
)

// sov153Full is the worst-case region's variables document, the keys slot 50
// reads; sov153Sparse leaves out the keys equal to their contract default.
func sov153Full() map[string]string {
	return map[string]string{
		"K3S_VERSION":                  "v1.35.10+k3s1",
		"LOCAL_REGISTRY_HOST":          "registry.ae1r3b3eqk10j5wbg8ulhppktid7yj0g9.omani.works",
		"SOVEREIGN_CONSUME":            "origin",
		"REGISTRY_PROXY_PROJECTS_JSON": `{"docker.io":"proxy-dockerhub","gcr.io":"proxy-gcr","ghcr.io":"proxy-ghcr","public.ecr.aws":"proxy-ecr","quay.io":"proxy-quay","registry-1.docker.io":"proxy-dockerhub","registry.k8s.io":"proxy-k8s","xpkg.upbound.io":"proxy-xpkg"}`,
		"ORIGIN_REGISTRY_SCHEME":       "https",
		"ORIGIN_REGISTRY_HOST":         "registry.vhwtxhpiag5nlbjhyfkfz36kcox31rsv6.omantel.biz",
		"REGISTRY_PATH_NODE_ARTIFACTS": "node-artifacts",
		"ORIGIN_PROXY_ENDPOINTS_JSON":  "{}",
	}
}

func sov153Sparse() map[string]string {
	v := sov153Full()
	for _, k := range []string{"SOVEREIGN_CONSUME", "ORIGIN_REGISTRY_SCHEME", "REGISTRY_PATH_NODE_ARTIFACTS", "ORIGIN_PROXY_ENDPOINTS_JSON"} {
		delete(v, k)
	}
	return v
}

func sov153Secret(token string) map[string]any {
	return map[string]any{"data": map[string]any{"token": base64.StdEncoding.EncodeToString([]byte(token))}}
}

// sov153Pull is Secret flux-system/ghcr-pull of an independent Sovereign: its
// own login for its own registry, beside the entry of another host.
func sov153Pull(host, user, password string) map[string]any {
	login := fmt.Sprintf(`{"username":%q,"password":%q,"auth":%q}`, user, password, base64.StdEncoding.EncodeToString([]byte(user+":"+password)))
	config := fmt.Sprintf(`{"auths":{"another.example.test":{"username":"other","password":"OtherPassword"},%q:%s}}`, host, login)
	return map[string]any{"data": map[string]any{".dockerconfigjson": base64.StdEncoding.EncodeToString([]byte(config))}}
}

// sov153Helm returns the helm binary, or skips the test.
func sov153Helm(t *testing.T) string {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	bin, err := exec.LookPath(helmBin)
	if err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	return bin
}

// sov153Read returns a file of the tree, named by its slash path from root.
func sov153Read(t *testing.T, root, name string) []byte {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS(root), name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// sov153Chart copies the chart's values and the templates the worker
// cloud-init needs into a chart without dependencies, with the probe template
// and NOTES.txt as a ConfigMap (helm template does not print NOTES.txt). Its
// renders cannot read a cluster, as helm template's.
func sov153Chart(t *testing.T, root string) string {
	t.Helper()
	return sov153ChartFor(t, root, false)
}

// sov153ClusterChart is sov153Chart whose renders read a cluster: it lists one
// Node in place of the chart's Node lookup, as an install's lookup would, and
// reads the Secrets catalyst-infra/k3s-join and flux-system/harbor-robot-token
// from the values sov153Cluster.join and sov153Cluster.robot in place of their
// lookups: without them a Secret is absent, as in a cluster without it.
func sov153ClusterChart(t *testing.T, root string) string {
	t.Helper()
	return sov153ChartFor(t, root, true)
}

func sov153ChartFor(t *testing.T, root string, cluster bool) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "templates"), 0o750); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"Chart.yaml":                  "apiVersion: v2\nname: bp-cluster-autoscaler-hcloud\nversion: 0.0.0-sov153\n",
		"templates/sov153-probe.yaml": sov153Probe,
	}
	for _, name := range []string{"values.yaml", "templates/_helpers.tpl", "templates/_worker-cloudinit.tpl", "templates/hetzner-node-config-secret.yaml"} {
		files[name] = string(sov153Read(t, root, path.Join(sov153ChartDir, name)))
	}
	notes := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sov153-notes\ndata:\n  notes: |\n"
	for _, line := range strings.Split(string(sov153Read(t, root, path.Join(sov153ChartDir, "templates/NOTES.txt"))), "\n") {
		if line != "" {
			notes += "    " + line + "\n"
		}
	}
	files["templates/sov153-notes.yaml"] = notes
	if cluster {
		node := regexp.MustCompile(`lookup\s+"v1"\s+"Node"\s+""\s+""`)
		h := files["templates/_helpers.tpl"]
		if !node.MatchString(h) {
			t.Fatal("templates/_helpers.tpl has no Node lookup to list a Node in place of")
		}
		files["templates/_helpers.tpl"] = node.ReplaceAllLiteralString(h, `(dict "items" (list (dict "metadata" (dict "name" "node-1"))))`)
		s := files["templates/hetzner-node-config-secret.yaml"]
		for key, lookup := range map[string]string{
			"join":  `lookup "v1" "Secret" "catalyst-infra" "k3s-join"`,
			"robot": `lookup "v1" "Secret" "flux-system" "harbor-robot-token"`,
			"pull":  `lookup "v1" "Secret" "flux-system" "ghcr-pull"`,
			"kept":  `lookup "v1" "Secret" .Release.Namespace "hetzner-node-config"`,
		} {
			if strings.Count(s, lookup) != 1 {
				t.Fatalf("templates/hetzner-node-config-secret.yaml does not read %s once to put the value sov153Cluster.%s in its place", lookup, key)
			}
			s = strings.Replace(s, lookup, `dig "sov153Cluster" "`+key+`" (dict) .Values.AsMap`, 1)
		}
		files["templates/hetzner-node-config-secret.yaml"] = s
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// sov153AsBuilt returns the documents without comments and without the quotes
// their values do not need, as kustomize writes them.
func sov153AsBuilt(t *testing.T, raw []byte) string {
	t.Helper()
	var out strings.Builder
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var d any
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			return out.String()
		}
		if err != nil {
			t.Fatalf("%s does not parse: %v", sov153Slot, err)
		}
		b, err := yaml.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString("---\n" + string(b))
	}
}

// sov153SlotValues returns slot 50's clusterAutoscalerHcloud.workerCloudInit
// after Flux's post-build substitution with vars. Flux substitutes the text
// kustomize built, which holds no quotes a value does not need, so the slot is
// written again without them first: a JSON object arrives as a map.
func sov153SlotValues(t *testing.T, root string, vars map[string]string) map[string]any {
	t.Helper()
	raw := sov153Read(t, root, sov153Slot)
	text, err := hccSubstitute(sov153AsBuilt(t, raw), vars)
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader([]byte(text)))
	for {
		var d struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Values struct {
					Hcloud struct {
						Worker map[string]any `yaml:"workerCloudInit"`
					} `yaml:"clusterAutoscalerHcloud"`
				} `yaml:"values"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&d); err != nil {
			if errors.Is(err, io.EOF) {
				t.Fatalf("%s holds no HelmRelease", sov153Slot)
			}
			t.Fatalf("%s does not parse after substitution: %v", sov153Slot, err)
		}
		if d.Kind != "HelmRelease" {
			continue
		}
		if d.Spec.Values.Hcloud.Worker == nil {
			t.Fatalf("%s: the HelmRelease sets no clusterAutoscalerHcloud.workerCloudInit", sov153Slot)
		}
		return d.Spec.Values.Hcloud.Worker
	}
}

// sov153Template runs helm template on the chart with the values and returns
// the one template's output.
func sov153Template(t *testing.T, bin, chart, showOnly string, values map[string]any) (string, error) {
	t.Helper()
	b, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	vf := filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(vf, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return sov153Run(bin, chart, vf, showOnly)
}

// sov153Run runs helm template on the chart with the values file and returns
// the one template's output, or helm's error text.
func sov153Run(bin, chart, vf, showOnly string) (string, error) {
	cmd := exec.Command(bin, "template", "sov153", chart, "--namespace", "cluster-autoscaler", "-f", vf, "--show-only", showOnly)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", errors.New(strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// sov153ProbeText renders the worker cloud-init through the probe template,
// with join and robot standing for the Secrets lookup reads. helm renders every
// template before --show-only selects one, so the probe stores a cloud-init:
// the Secret template then performs no lookup.
func sov153ProbeText(t *testing.T, bin, chart string, w, join, robot map[string]any) (string, error) {
	t.Helper()
	return sov153ProbeTextOf(t, bin, chart, w, map[string]any{"join": join, "robot": robot})
}

// sov153ProbeTextOf is sov153ProbeText with every Secret by its key.
func sov153ProbeTextOf(t *testing.T, bin, chart string, w, secrets map[string]any) (string, error) {
	t.Helper()
	out, err := sov153Template(t, bin, chart, "templates/sov153-probe.yaml", map[string]any{
		"clusterAutoscalerHcloud": map[string]any{"workerCloudInit": w, "cloudInit": "c3RvcmVk"},
		"probe":                   secrets,
	})
	if err != nil {
		return "", err
	}
	var cm struct {
		Data map[string]string `yaml:"data"`
	}
	if err := yaml.Unmarshal([]byte(out), &cm); err != nil {
		t.Fatalf("the probe output does not parse: %v", err)
	}
	text, err := base64.StdEncoding.DecodeString(cm.Data["cloud-init-b64"])
	if err != nil {
		t.Fatalf("the probe output is not base64: %v", err)
	}
	return string(text), nil
}

// sov153FirstDiff names the first line where got and want differ.
func sov153FirstDiff(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := 0; i < len(g) || i < len(w); i++ {
		var gl, wl string
		if i < len(g) {
			gl = g[i]
		}
		if i < len(w) {
			wl = w[i]
		}
		if gl != wl || i >= len(g) || i >= len(w) {
			return fmt.Sprintf("line %d:\n got: %s\nwant: %s", i+1, gl, wl)
		}
	}
	return "no line differs"
}

// TestWorkerCloudInit_SOV153_TakesTheJSONAsTextToo: the two JSON values reach
// the chart as objects from Flux, and as text from a values file; the text
// renders the same cloud-init, and a text that is no JSON object fails.
func TestWorkerCloudInit_SOV153_TakesTheJSONAsTextToo(t *testing.T) {
	bin := sov153Helm(t)
	root := repoRoot(t)
	chart := sov153Chart(t, root)
	vars := sov153Full()
	vars["ORIGIN_PROXY_ENDPOINTS_JSON"] = `{"quay.io":"https://mirror.example.test/quay"}`
	render := func(w map[string]any) (string, error) {
		return sov153ProbeText(t, bin, chart, w, sov153Secret(sov153JoinPri), sov153Secret(sov153Robot))
	}
	w := sov153SlotValues(t, root, vars)
	keys := map[string]string{"registryProxyProjectsJson": "REGISTRY_PROXY_PROJECTS_JSON", "originProxyEndpointsJson": "ORIGIN_PROXY_ENDPOINTS_JSON"}
	for key := range keys {
		if _, ok := w[key].(map[string]any); !ok {
			t.Fatalf("slot 50 delivers %s as %T, want an object as Flux does", key, w[key])
		}
	}
	want, err := render(w)
	if err != nil {
		t.Fatalf("the render fails with the objects Flux delivers: %v", err)
	}
	if !strings.Contains(want, "https://mirror.example.test/quay") {
		t.Fatal("the endpoint of quay.io is not in the cloud-init")
	}
	for key, name := range keys {
		w[key] = vars[name]
	}
	if got, err := render(w); err != nil || got != want {
		t.Fatalf("the text renders another cloud-init than the object (error %v); %s", err, sov153FirstDiff(got, want))
	}
	w["registryProxyProjectsJson"] = "map[quay.io:proxy-quay]"
	if _, err := render(w); err == nil || !strings.Contains(err.Error(), "is not a JSON object") {
		t.Fatalf("error %v, want one that the text is not a JSON object", err)
	}
}

// TestWorkerCloudInit_SOV153_MatchesTheModuleRender fails when the chart's
// worker cloud-init differs by one byte from the module's worst-case render of
// a primary or a secondary region, from a full or a sparse variables document.
func TestWorkerCloudInit_SOV153_MatchesTheModuleRender(t *testing.T) {
	bin := sov153Helm(t)
	root := repoRoot(t)
	chart := sov153Chart(t, root)
	for _, region := range []struct{ name, file, join string }{
		{"primary", "worker-primary.yaml", sov153JoinPri},
		{"secondary", "worker-secondary.yaml", sov153JoinSec},
	} {
		want := sov153Read(t, root, path.Join("tests/e2e/bootstrap-kit/testdata/sov153", region.file))
		for _, doc := range []struct {
			name string
			vars map[string]string
		}{{"full", sov153Full()}, {"sparse", sov153Sparse()}} {
			t.Run(region.name+"/"+doc.name, func(t *testing.T) {
				w := sov153SlotValues(t, root, doc.vars)
				got, err := sov153ProbeText(t, bin, chart, w, sov153Secret(region.join), sov153Secret(sov153Robot))
				if err != nil {
					t.Fatalf("the render fails: %v", err)
				}
				if got != string(want) {
					t.Fatalf("the chart's worker cloud-init (%d bytes) is not the module's (%d bytes); %s", len(got), len(want), sov153FirstDiff(got, string(want)))
				}
			})
		}
	}
}

// TestWorkerCloudInit_SOV153_FailsOnAnAbsentInput fails when the chart renders
// a worker cloud-init without the join token, without the robot secret the
// registries carry, or without the k3s version.
func TestWorkerCloudInit_SOV153_FailsOnAnAbsentInput(t *testing.T) {
	bin := sov153Helm(t)
	root := repoRoot(t)
	chart := sov153Chart(t, root)
	noVersion := sov153Full()
	delete(noVersion, "K3S_VERSION")
	for _, c := range []struct {
		name        string
		vars        map[string]string
		join, robot map[string]any
		want        string
	}{
		{"no join Secret", sov153Full(), map[string]any{}, sov153Secret(sov153Robot), "Secret catalyst-infra/k3s-join or its key token is absent"},
		{"no key token", sov153Full(), map[string]any{"data": map[string]any{"other": "eA=="}}, sov153Secret(sov153Robot), "Secret catalyst-infra/k3s-join or its key token is absent"},
		{"empty token", sov153Full(), sov153Secret(""), sov153Secret(sov153Robot), "Secret catalyst-infra/k3s-join or its key token is absent, empty or only whitespace"},
		{"whitespace token", sov153Full(), sov153Secret(" \n\t "), sov153Secret(sov153Robot), "Secret catalyst-infra/k3s-join or its key token is absent, empty or only whitespace"},
		{"no robot Secret", sov153Full(), sov153Secret(sov153JoinPri), map[string]any{}, "Secret flux-system/harbor-robot-token or its key token is absent"},
		{"empty robot", sov153Full(), sov153Secret(sov153JoinPri), sov153Secret(""), "Secret flux-system/harbor-robot-token or its key token is absent, empty or only whitespace"},
		{"whitespace robot", sov153Full(), sov153Secret(sov153JoinPri), sov153Secret("  \n"), "Secret flux-system/harbor-robot-token or its key token is absent, empty or only whitespace"},
		{"no k3s version", noVersion, sov153Secret(sov153JoinPri), sov153Secret(sov153Robot), "workerCloudInit.k3sVersion is empty"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := sov153ProbeText(t, bin, chart, sov153SlotValues(t, root, c.vars), c.join, c.robot)
			if err == nil {
				t.Fatalf("the render succeeds; it must fail with %q; it wrote %d bytes", c.want, len(got))
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("the render fails with %q; want %q", err, c.want)
			}
		})
	}
}

// TestWorkerCloudInit_SOV153_NoRobotWithoutOriginLogin fails when a worker of
// an independent Sovereign needs the robot Secret, names the origin or an
// address beside the Sovereign's own registry, brings another login than the
// one of Secret flux-system/ghcr-pull for that registry, or is rendered
// without one (SOV-697).
func TestWorkerCloudInit_SOV153_NoRobotWithoutOriginLogin(t *testing.T) {
	bin := sov153Helm(t)
	root := repoRoot(t)
	chart, cluster := sov153Chart(t, root), sov153ClusterChart(t, root)
	vars := sov153Full()
	vars["SOVEREIGN_CONSUME"] = "local"
	host := vars["LOCAL_REGISTRY_HOST"]
	w := sov153SlotValues(t, root, vars)
	pull := sov153Pull(host, "robot$own", "OwnPassword")
	got, err := sov153ProbeTextOf(t, bin, chart, w, map[string]any{"join": sov153Secret(sov153JoinPri), "pull": pull})
	if err != nil {
		t.Fatalf("the render fails without the robot Secret: %v", err)
	}
	want := `{"configs":{"` + host + `":{"auth":{"password":"OwnPassword","username":"robot$own"}}},"mirrors":{"*":{"endpoint":["https://` + host + `"]},`
	if !strings.Contains(got, want) {
		t.Fatalf("the registries line does not start %s:\n%s", want, got)
	}
	for _, m := range regexp.MustCompile(`(?:https?|oci)://([^/"' \\]+)`).FindAllStringSubmatch(got, -1) {
		if m[1] != host && m[1] != "$h" && m[1] != "10.0.1.2:6443" {
			t.Errorf("the worker names %s", m[0])
		}
	}
	for _, no := range []string{"omantel.biz", "get.k3s.io", "github.com", "openova-bot", "OtherPassword"} {
		if strings.Contains(got, no) {
			t.Errorf("the worker of an independent Sovereign holds %q", no)
		}
	}
	if strings.Count(got, "OwnPassword") != 1 || !strings.Contains(got, "INSTALL_K3S_SKIP_DOWNLOAD=true INSTALL_K3S_VERSION=v1.35.10+k3s1 ") || !strings.Contains(got, "h="+host+" a= r=node-artifacts t=v1.35.10-k3s1\n") {
		t.Errorf("the worker does not take k3s from its own registry with the login of its registry file:\n%s", got)
	}

	onlyAuth := map[string]any{"data": map[string]any{".dockerconfigjson": base64.StdEncoding.EncodeToString([]byte(`{"auths":{"` + host + `":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("robot$own:OwnPassword")) + `"}}}`))}}
	if again, err := sov153ProbeTextOf(t, bin, chart, w, map[string]any{"join": sov153Secret(sov153JoinPri), "pull": onlyAuth}); err != nil || again != got {
		t.Errorf("a login that stands in auth alone renders another worker (%v)", err)
	}

	sov153NodeConfig(t, bin, cluster, map[string]any{
		"clusterAutoscalerHcloud": map[string]any{"workerCloudInit": w}, "sov153Cluster": map[string]any{"join": sov153Secret(sov153JoinPri), "pull": pull},
	}, base64.StdEncoding.EncodeToString([]byte(got)), "chart-rendered")

	for name, bad := range map[string]map[string]any{"no Secret": {}, "another host": sov153Pull("registry.other.example.test", "robot$own", "OwnPassword"), "no password": sov153Pull(host, "robot$own", "")} {
		_, err := sov153Template(t, bin, cluster, "templates/hetzner-node-config-secret.yaml", map[string]any{
			"clusterAutoscalerHcloud": map[string]any{"workerCloudInit": w}, "sov153Cluster": map[string]any{"join": sov153Secret(sov153JoinPri), "pull": bad},
		})
		if err == nil || !strings.Contains(err.Error(), "flux-system/ghcr-pull holds no login of the Sovereign's own registry") || strings.Contains(err.Error(), "OwnPassword") {
			t.Errorf("%s: the render error is %v", name, err)
		}
	}
}

// TestWorkerCloudInit_SOV697_TheLoginIsOfTheRegistryAsked: where every region
// has its own registry, a new worker asks the first region's, so it brings the
// login of that one and never the region's own. While that login is not there,
// the cloud-init in the cluster stays; with none there the render fails.
func TestWorkerCloudInit_SOV697_TheLoginIsOfTheRegistryAsked(t *testing.T) {
	bin := sov153Helm(t)
	root := repoRoot(t)
	chart, cluster := sov153Chart(t, root), sov153ClusterChart(t, root)
	vars := sov153Full()
	vars["SOVEREIGN_CONSUME"], vars["SOVEREIGN_REGISTRY_PER_REGION"] = "local", "true"
	host := vars["LOCAL_REGISTRY_HOST"]
	w := sov153SlotValues(t, root, vars)
	join, regions := sov153Secret(sov153JoinPri), sov153Pull(host, "robot$own", "RegionPassword")
	worker := func(password string) string {
		t.Helper()
		text, err := sov153ProbeTextOf(t, bin, chart, w, map[string]any{"join": join, "pull": sov153Pull(host, "robot$own", password)})
		if err != nil || strings.Count(text, password) != 1 {
			t.Fatalf("no worker with the login %s: %v", password, err)
		}
		return base64.StdEncoding.EncodeToString([]byte(text))
	}
	values := func(w map[string]any, login string, secrets map[string]any) map[string]any {
		return map[string]any{"clusterAutoscalerHcloud": map[string]any{"workerCloudInit": w, "workerRegistryLogin": login}, "sov153Cluster": secrets}
	}
	both := map[string]any{"join": join, "pull": regions}
	// A changed login renders another document.
	for _, password := range []string{"FirstPassword", "NextPassword"} {
		login := base64.StdEncoding.EncodeToString([]byte("robot$own:" + password))
		sov153NodeConfig(t, bin, cluster, values(w, login, both), worker(password), "chart-rendered")
	}
	older := base64.StdEncoding.EncodeToString([]byte("#cloud-config of before"))
	now := map[string]any{"data": map[string]any{"cloud-init": base64.StdEncoding.EncodeToString([]byte(older))}}
	sov153NodeConfig(t, bin, cluster, values(w, "", map[string]any{"join": join, "pull": regions, "kept": now}), older, "kept")
	if _, err := sov153Template(t, bin, cluster, "templates/hetzner-node-config-secret.yaml", values(w, "", both)); err == nil || !strings.Contains(err.Error(), "has no key registry-login") {
		t.Errorf("without the login the render error is %v", err)
	}
	// One registry for all regions: the region's own login is that registry's.
	vars["SOVEREIGN_REGISTRY_PER_REGION"] = "false"
	sov153NodeConfig(t, bin, cluster, values(sov153SlotValues(t, root, vars), "", both), worker("RegionPassword"), "chart-rendered")

	// The release takes the login from the key its two writers write.
	slot := regexp.MustCompile(`(?m)name: cloud-credentials\n\s+valuesKey: registry-login\n\s+targetPath: clusterAutoscalerHcloud\.workerRegistryLogin\n\s+optional: true$`)
	for name, want := range map[string]*regexp.Regexp{
		sov153Slot:                        slot,
		"infra/providers/hetzner/main.tf": regexp.MustCompile(`registry-login: `),
		"core/cmd/sovereign-ops/internal/pivot/consumeinput.go": regexp.MustCompile(`registryLoginKey = "registry-login"`),
	} {
		if !want.Match(sov153Read(t, root, name)) {
			t.Errorf("%s does not match %s", name, want)
		}
	}
}

// sov153NodeConfig renders the Secret hetzner-node-config and checks that its
// key cloud-init and every pool's cloudInit of cluster-config are wantInit and
// that its annotation cloud-init-source is wantSource.
func sov153NodeConfig(t *testing.T, bin, chart string, values map[string]any, wantInit, wantSource string) {
	t.Helper()
	out, err := sov153Template(t, bin, chart, "templates/hetzner-node-config-secret.yaml", values)
	if err != nil {
		t.Fatalf("the render fails: %v", err)
	}
	var s struct {
		Metadata struct {
			Annotations map[string]string `yaml:"annotations"`
		} `yaml:"metadata"`
		StringData map[string]string `yaml:"stringData"`
	}
	if err := yaml.Unmarshal([]byte(out), &s); err != nil {
		t.Fatalf("the Secret does not parse: %v", err)
	}
	if got := s.StringData["cloud-init"]; got != wantInit {
		t.Errorf("cloud-init = %q; want %q", got, wantInit)
	}
	if got := s.Metadata.Annotations["catalyst.openova.io/cloud-init-source"]; got != wantSource {
		t.Errorf("cloud-init-source = %q; want %q", got, wantSource)
	}
	cfg, err := base64.StdEncoding.DecodeString(s.StringData["cluster-config"])
	if err != nil {
		t.Fatalf("cluster-config is not base64: %v", err)
	}
	var cc struct {
		NodeConfigs map[string]struct {
			CloudInit string `json:"cloudInit"`
		} `json:"nodeConfigs"`
	}
	if err := json.Unmarshal(cfg, &cc); err != nil {
		t.Fatalf("cluster-config is not JSON: %v", err)
	}
	if len(cc.NodeConfigs) == 0 {
		t.Fatal("cluster-config has no node config")
	}
	for pool, nc := range cc.NodeConfigs {
		if nc.CloudInit != wantInit {
			t.Errorf("cluster-config pool %s cloudInit = %q; want %q", pool, nc.CloudInit, wantInit)
		}
	}
}

// sov153Notes returns what NOTES.txt prints for the values, trimmed.
func sov153Notes(t *testing.T, bin, chart string, values map[string]any) string {
	t.Helper()
	out, err := sov153Template(t, bin, chart, "templates/sov153-notes.yaml", values)
	if err != nil {
		t.Fatalf("the render fails: %v", err)
	}
	var cm struct {
		Data map[string]string `yaml:"data"`
	}
	if err := yaml.Unmarshal([]byte(out), &cm); err != nil {
		t.Fatalf("the NOTES.txt probe does not parse: %v\n%s", err, out)
	}
	return strings.TrimSpace(cm.Data["notes"])
}

// TestWorkerCloudInit_SOV153_NodeConfigSecret fails when the Secret
// hetzner-node-config does not write a stored cloud-init verbatim, counts one
// that is only whitespace as stored, or writes anything while the chart does
// not render one, in a render that reads the cluster or one that cannot.
func TestWorkerCloudInit_SOV153_NodeConfigSecret(t *testing.T) {
	bin := sov153Helm(t)
	root := repoRoot(t)
	enabled := sov153SlotValues(t, root, sov153Full())
	disabled := map[string]any{"enabled": false}
	for mode, chart := range map[string]string{"offline": sov153Chart(t, root), "cluster": sov153ClusterChart(t, root)} {
		for _, c := range []struct {
			name, stored, wantInit, wantSource string
			w                                  map[string]any
		}{
			{"stored wins over the render", "c3RvcmVk", "c3RvcmVk", "stored", enabled},
			{"stored while disabled", "c3RvcmVk", "c3RvcmVk", "stored", disabled},
			{"disabled and not stored", "", "", "empty", disabled},
			{"only whitespace stored while disabled", " \n\t ", "", "empty", disabled},
		} {
			t.Run(mode+": "+c.name, func(t *testing.T) {
				values := map[string]any{"clusterAutoscalerHcloud": map[string]any{"cloudInit": c.stored, "workerCloudInit": c.w}}
				sov153NodeConfig(t, bin, chart, values, c.wantInit, c.wantSource)
				if notes := sov153Notes(t, bin, chart, values); notes != "" {
					t.Errorf("NOTES.txt prints %q; want nothing, the chart renders no worker cloud-init", notes)
				}
			})
		}
	}
}

// TestWorkerCloudInit_SOV153_ClusterRefusesOfflineRenders fails when a render
// that reads the cluster renders the Secret hetzner-node-config with an absent
// join Secret, or with both Secrets does not write the chart's cloud-init or
// prints NOTES.txt, or when a render that cannot (helm template: the offline
// checks render slot 50 so) fails, writes a cloud-init, or does not say why in
// NOTES.txt. A stored value that is only whitespace is not stored.
func TestWorkerCloudInit_SOV153_ClusterRefusesOfflineRenders(t *testing.T) {
	bin := sov153Helm(t)
	root := repoRoot(t)
	offline, cluster := sov153Chart(t, root), sov153ClusterChart(t, root)
	noVersion := sov153SlotValues(t, root, sov153Full())
	noVersion["k3sVersion"] = ""
	for _, stored := range []string{"", " \n\t "} {
		for name, w := range map[string]map[string]any{"full": sov153SlotValues(t, root, sov153Full()), "sparse": sov153SlotValues(t, root, sov153Sparse()), "no k3s version": noVersion} {
			values := map[string]any{"clusterAutoscalerHcloud": map[string]any{"cloudInit": stored, "workerCloudInit": w}}
			// No comma in a subtest's name: its temporary folder holds the
			// values file, and helm's -f splits a path at a comma.
			t.Run(fmt.Sprintf("cluster: %s: stored %q: no join Secret", name, stored), func(t *testing.T) {
				_, err := sov153Template(t, bin, cluster, "templates/hetzner-node-config-secret.yaml", values)
				want := "Secret catalyst-infra/k3s-join or its key token is absent"
				if name == "no k3s version" {
					want = "workerCloudInit.k3sVersion is empty"
				}
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("the render error is %v; want one with %q", err, want)
				}
			})
			t.Run(fmt.Sprintf("cluster: %s: stored %q: with the Secrets", name, stored), func(t *testing.T) {
				join, robot := sov153Secret(sov153JoinPri), sov153Secret(sov153Robot)
				read := map[string]any{"clusterAutoscalerHcloud": values["clusterAutoscalerHcloud"], "sov153Cluster": map[string]any{"join": join, "robot": robot}}
				if name == "no k3s version" {
					if _, err := sov153Template(t, bin, cluster, "templates/hetzner-node-config-secret.yaml", read); err == nil || !strings.Contains(err.Error(), "workerCloudInit.k3sVersion is empty") {
						t.Fatalf("the render error is %v; want one with %q", err, "workerCloudInit.k3sVersion is empty")
					}
					return
				}
				text, err := sov153ProbeText(t, bin, offline, w, join, robot)
				if err != nil {
					t.Fatalf("the probe render fails: %v", err)
				}
				sov153NodeConfig(t, bin, cluster, read, base64.StdEncoding.EncodeToString([]byte(text)), "chart-rendered")
				if notes := sov153Notes(t, bin, cluster, read); notes != "" {
					t.Errorf("NOTES.txt prints %q; want nothing, the chart renders the worker cloud-init", notes)
				}
			})
			t.Run(fmt.Sprintf("offline: %s: stored %q", name, stored), func(t *testing.T) {
				sov153NodeConfig(t, bin, offline, values, "", "offline")
				notes := sov153Notes(t, bin, offline, values)
				for _, want := range []string{"Worker cloud-init: not rendered", "cannot read the cluster", "catalyst-infra/k3s-join"} {
					if !strings.Contains(notes, want) {
						t.Errorf("NOTES.txt prints %q; want it to say %q", notes, want)
					}
				}
			})
		}
	}
	// helm template cannot run lookup, so the names it reads are compared with
	// the objects the first boot writes.
	t.Run("looks up the Secrets the first boot writes", func(t *testing.T) {
		text := string(sov153Read(t, root, path.Join(sov153ChartDir, "templates/hetzner-node-config-secret.yaml")))
		var got []string
		for _, m := range regexp.MustCompile(`lookup "v1" "Secret" "([^"]+)" "([^"]+)"`).FindAllStringSubmatch(text, -1) {
			got = append(got, m[1]+"/"+m[2])
		}
		if want := "catalyst-infra/k3s-join flux-system/harbor-robot-token flux-system/ghcr-pull"; strings.Join(got, " ") != want {
			t.Errorf("the chart looks up %q; want %q", got, want)
		}
		for name, needles := range map[string][]string{
			"infra/providers/_shared/cloudinit-control-plane.tftpl":        {"metadata: {name: k3s-join, namespace: catalyst-infra}"},
			"clusters/_template/bootstrap-secrets/harbor-robot-token.yaml": {"name: harbor-robot-token\n", "namespace: flux-system\n"},
			"clusters/_template/bootstrap-secrets/ghcr-pull.yaml":          {"name: ghcr-pull\n", "namespace: flux-system\n", ".dockerconfigjson:"},
		} {
			body := string(sov153Read(t, root, name))
			for _, n := range needles {
				if !strings.Contains(body, n) {
					t.Errorf("%s does not write %q", name, n)
				}
			}
		}
	})
}
