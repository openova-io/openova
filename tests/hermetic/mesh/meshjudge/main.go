// Command meshjudge judges what the hermetic mesh test (tests/hermetic/mesh/mesh-test.sh) reads
// from the clusters of a local pack: the Cilium images of each region, the chart that case D or E
// writes into HelmRelease bp-cilium, and what case E proves after an upgrade by Flux alone.
//
// Each command reads JSON or lines on stdin (plan, denied, operator-log and refusal read files only), prints what it found on
// stdout and exits 0 when the judgement passes, 1 when it fails, and 2 when the call itself is
// wrong (the message then goes to stderr).
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const usage = `usage: meshjudge <command> [arguments]
  images                            stdin: the pods of kube-system (JSON); prints
                                    "<role> <namespace>/<pod> <container> <image>", sorted
  versions <code>=[<minor>]...      stdin: those lines with the region code in front; each named
                                    region runs agent, operator and apiserver on its minor (an
                                    empty minor: any one minor)
  plan D|E <kit-plan.tsv> <saved spec.json> <Chart.yaml> <code A> <code B>
                                    prints the chart spec case D or E writes into HelmRelease
                                    bp-cilium of region A, then the arguments of versions
  stored                            stdin: the CustomResourceDefinitions (a List); the seven Gateway
                                    API definitions Cilium needs serve v1 and store the version the
                                    bundle declares for storage
  owned <helmrelease.json>          stdin: the policy and its binding (a List); both belong to the
                                    release of the HelmRelease and carry no resource policy
  programmed                        stdin: a Gateway; Programmed for its generation
  node-ports                        stdin: the Services of the Gateways (a List); at least one, none
                                    of type NodePort and none that holds a node port
  order <minor> <helmrelease.json> <definitions.json>
                                    stdin: the ReplicaSets of the Cilium operator (a List); the first
                                    one of the minor came after the HelmRelease deployed its release,
                                    or after the seven Gateway API definitions served v1
  denied <exit> <file> <exit> <file> the dry runs of HTTPRoute's definition as stored (admitted) and
                                    as v1.3.0 (refused by safe-upgrades.gateway.networking.k8s.io)
  operator-log <exit> <log> <errors> the read of the Cilium operator's log succeeded and read lines,
                                    none saying the Gateway API resources are not found
  refusal <package> <exit> <errors> the tree's bp-cilium, rendered against the kinds Gateway API
                                    v1.3.0 serves at v1, is refused with the template's sentence`

// result is what a command prints and its exit code.
type result struct {
	lines []string
	code  int
}

func ok(lines ...string) result  { return result{lines, 0} }
func bad(lines ...string) result { return result{lines, 1} }
func judged(lines []string, failed bool) result {
	if failed {
		return result{lines, 1}
	}
	return result{lines, 0}
}
func wrong(format string, a ...any) result {
	return result{[]string{fmt.Sprintf(format, a...)}, 2}
}

func main() {
	r := run(os.Args[1:], os.Stdin)
	w := os.Stdout
	if r.code == 2 {
		w = os.Stderr
	}
	var b strings.Builder
	for _, l := range r.lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		os.Exit(2)
	}
	os.Exit(r.code)
}

func run(args []string, stdin io.Reader) result {
	if len(args) == 0 {
		return wrong("%s", usage)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "plan":
		return plan(rest)
	case "denied":
		return denied(rest)
	case "operator-log":
		return operatorLog(rest)
	case "refusal":
		return refusal(rest)
	}
	known := map[string]bool{"images": true, "versions": true, "stored": true, "owned": true, "programmed": true, "node-ports": true, "order": true}
	if !known[cmd] {
		return wrong("meshjudge: no command %s\n%s", quote(cmd), usage)
	}
	in, err := io.ReadAll(stdin)
	if err != nil {
		return wrong("meshjudge %s: stdin: %v", cmd, err)
	}
	switch cmd {
	case "images":
		return images(rest, in)
	case "versions":
		return versions(rest, string(in))
	case "stored":
		return stored(rest, in)
	case "owned":
		return owned(rest, in)
	case "programmed":
		return programmed(rest, in)
	case "node-ports":
		return nodePorts(rest, in)
	default:
		return order(rest, in)
	}
}

// quote is the JSON form of a string, as jq's @json writes it (no HTML escaping).
func quote(s string) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(s); err != nil {
		return fmt.Sprintf("%q", s)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// compact is the JSON of a value on one line, without HTML escaping.
func compact(v any) (string, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

func readFile(path string) ([]byte, error) {
	return os.ReadFile(filepath.Clean(path))
}

// --- images ---------------------------------------------------------------------------------

type podList struct {
	Items []struct {
		Metadata struct {
			Name              string            `json:"name"`
			Namespace         string            `json:"namespace"`
			Labels            map[string]string `json:"labels"`
			DeletionTimestamp *string           `json:"deletionTimestamp"`
		} `json:"metadata"`
		Spec struct {
			Containers []container `json:"containers"`
		} `json:"spec"`
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
	} `json:"items"`
}

type container struct {
	Name  string `json:"name"`
	Image string `json:"image"`
}

// role is the Cilium role of a pod by its labels, and the containers that run Cilium's image (nil:
// every container). The clustermesh-apiserver's etcd is not Cilium's image.
func role(labels map[string]string) (string, []string) {
	switch {
	case labels["k8s-app"] == "cilium":
		return "agent", []string{"cilium-agent"}
	case labels["io.cilium/app"] == "operator":
		return "operator", nil
	case labels["k8s-app"] == "clustermesh-apiserver":
		return "apiserver", []string{"apiserver", "kvstoremesh"}
	}
	return "", nil
}

func images(args []string, in []byte) result {
	if len(args) != 0 {
		return wrong("usage: meshjudge images < pods.json")
	}
	var pods podList
	if err := json.Unmarshal(in, &pods); err != nil {
		return wrong("meshjudge images: stdin is not a list of pods: %v", err)
	}
	var out []string
	for _, p := range pods.Items {
		if p.Metadata.DeletionTimestamp != nil || p.Status.Phase != "Running" {
			continue
		}
		r, only := role(p.Metadata.Labels)
		if r == "" {
			continue
		}
		for _, c := range p.Spec.Containers {
			if only != nil && !contains(only, c.Name) {
				continue
			}
			out = append(out, fmt.Sprintf("%s %s/%s %s %s", r, p.Metadata.Namespace, p.Metadata.Name, c.Name, c.Image))
		}
	}
	sort.Strings(out)
	return ok(out...)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// --- versions -------------------------------------------------------------------------------

var (
	argRe      = regexp.MustCompile(`^([^=\s]+)=([0-9]+\.[0-9]+)?$`)
	lineRe     = regexp.MustCompile(`^\s*(\S+)\s+(\S+)\s+(\S+)\s+(\S+)\s+(\S+)\s*$`)
	imageVerRe = regexp.MustCompile(`:v?([0-9]+\.[0-9]+\.[0-9]+)(-[0-9A-Za-z.]+)?(@[^@]+)?$`)
	nonSpaceRe = regexp.MustCompile(`\S`)
	minorRe    = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
	codeRe     = regexp.MustCompile(`^[^=\s]+$`)
	roles      = []string{"agent", "operator", "apiserver"}
)

// imageVersion is the version an image tag carries ("1.20.4" of quay.io/cilium/cilium:v1.20.4@sha256:…),
// or "".
func imageVersion(image string) string {
	if m := imageVerRe.FindStringSubmatch(image); m != nil {
		return m[1]
	}
	return ""
}

func minorOf(v string) string {
	if i := strings.LastIndexByte(v, '.'); i > 0 {
		return v[:i]
	}
	return v
}

type seenLine struct{ code, role, pod, ctr, image, v string }

// versions prints each line that is wrong, then "<code> on Cilium <versions> (<minor> expected)"
// per named region. It passes when every line names a named region and an image tagged with the
// minor named for it (any one minor when the argument names none), and each named region has at
// least one agent, operator and apiserver line.
func versions(args []string, in string) result {
	want := map[string]string{}
	var badArgs []string
	for _, a := range args {
		m := argRe.FindStringSubmatch(a)
		if m == nil {
			badArgs = append(badArgs, fmt.Sprintf("versions: argument %s is not <region code>=<minor>", quote(a)))
			continue
		}
		want[m[1]] = m[2]
	}
	if len(args) == 0 {
		badArgs = append(badArgs, "versions: no region named")
	}
	var seen []seenLine
	var badLines []string
	for _, l := range strings.Split(in, "\n") {
		if !nonSpaceRe.MatchString(l) {
			continue
		}
		m := lineRe.FindStringSubmatch(l)
		if m == nil {
			badLines = append(badLines, fmt.Sprintf("versions: line %s is not <code> <role> <pod> <container> <image>", quote(l)))
			continue
		}
		seen = append(seen, seenLine{m[1], m[2], m[3], m[4], m[5], imageVersion(m[5])})
	}
	codes := make([]string, 0, len(want))
	for c := range want {
		codes = append(codes, c)
	}
	sort.Strings(codes)

	out := append(badArgs, badLines...)
	for _, s := range seen {
		if _, named := want[s.code]; !named {
			out = append(out, fmt.Sprintf("%s %s %s: a region the case does not name", s.code, s.pod, s.ctr))
		}
	}
	for _, s := range seen {
		if _, named := want[s.code]; named && s.v == "" {
			out = append(out, fmt.Sprintf("%s %s %s: image %s carries no version tag", s.code, s.pod, s.ctr, s.image))
		}
	}
	for _, s := range seen {
		if m, named := want[s.code]; named && m != "" && s.v != "" && !strings.HasPrefix(s.v, m+".") {
			out = append(out, fmt.Sprintf("%s %s %s: Cilium %s, expected %s", s.code, s.pod, s.ctr, s.v, m))
		}
	}
	found := map[string][]string{}
	for _, c := range codes {
		found[c] = regionVersions(seen, c)
		if want[c] != "" {
			continue
		}
		minors := map[string]bool{}
		for _, v := range found[c] {
			minors[minorOf(v)] = true
		}
		if len(minors) > 1 {
			out = append(out, fmt.Sprintf("%s: Cilium on more than one minor: %s", c, strings.Join(found[c], ",")))
		}
	}
	for _, c := range codes {
		for _, r := range roles {
			if !hasRole(seen, c, r) {
				out = append(out, fmt.Sprintf("%s: no running %s container", c, r))
			}
		}
	}
	failed := len(out) > 0
	for _, c := range codes {
		vs := "nothing"
		if len(found[c]) > 0 {
			vs = strings.Join(found[c], ",")
		}
		expected := want[c]
		if expected == "" {
			expected = "one minor"
		}
		out = append(out, fmt.Sprintf("%s on Cilium %s (%s expected)", c, vs, expected))
	}
	return judged(out, failed)
}

// regionVersions is the sorted, distinct versions of the region's lines.
func regionVersions(seen []seenLine, code string) []string {
	set := map[string]bool{}
	for _, s := range seen {
		if s.code == code && s.v != "" {
			set[s.v] = true
		}
	}
	vs := make([]string, 0, len(set))
	for v := range set {
		vs = append(vs, v)
	}
	sort.Strings(vs)
	return vs
}

func hasRole(seen []seenLine, code, r string) bool {
	for _, s := range seen {
		if s.code == code && s.role == r {
			return true
		}
	}
	return false
}

// --- plan -----------------------------------------------------------------------------------

// plan prints the chart spec case D or E writes into HelmRelease bp-cilium of region A, then the
// arguments of versions for both regions. The kit plan is local-pack.sh's kit-plan.tsv: per
// HelmRelease of the kit <release> <namespace> <chart> <version> <source kind> <source name>
// <source url> <origin> <folder> <because>, where the version and the source are the kit's own
// (the published chart its slot pins) even for a release the pack installs from the tree.
//
//	D: the saved spec (region A's chart from the tree) with the kit's chart, version and source:
//	   region A runs the published bp-cilium, on whatever minor it carries; region B stays on
//	   the tree's minor.
//	E: the saved spec unchanged: both regions on the tree's minor.
//
// The tree's minor is that of the dependency cilium in the chart's Chart.yaml.
func plan(args []string) result {
	if len(args) != 6 || (args[0] != "D" && args[0] != "E") {
		return wrong("usage: meshjudge plan D|E <kit-plan.tsv> <saved spec.json> <Chart.yaml> <code A> <code B>")
	}
	c, tsvPath, savedPath, chartPath, a, b := args[0], args[1], args[2], args[3], args[4], args[5]
	for _, code := range []string{a, b} {
		if !codeRe.MatchString(code) {
			return wrong("meshjudge plan: %s is not a region code", quote(code))
		}
	}
	chart, err := readFile(chartPath)
	if err != nil {
		return bad(fmt.Sprintf("plan: %v", err))
	}
	ver := depVersion(string(chart), "cilium")
	m := regexp.MustCompile(`^v?([0-9]+\.[0-9]+)\.[0-9]+`).FindStringSubmatch(ver)
	if m == nil {
		return bad(fmt.Sprintf("plan: %s declares no dependency cilium with a version (read %s)", chartPath, quote(ver)))
	}
	tree := m[1]
	raw, err := readFile(savedPath)
	if err != nil {
		return bad(fmt.Sprintf("plan: %v", err))
	}
	var spec map[string]any
	if err := json.Unmarshal(raw, &spec); err != nil || spec == nil {
		return bad(fmt.Sprintf("plan: %s holds no chart spec (a JSON object)", savedPath))
	}
	minors := fmt.Sprintf("%s=%s %s=%s", a, tree, b, tree)
	if c == "D" {
		tsv, err := readFile(tsvPath)
		if err != nil {
			return bad(fmt.Sprintf("plan: %v", err))
		}
		row := kitRow(string(tsv), "bp-cilium")
		if row == nil {
			return bad(fmt.Sprintf("plan: %s holds no row of HelmRelease bp-cilium", tsvPath))
		}
		names := []string{"release", "namespace", "chart", "version", "source kind", "source name"}
		for i, n := range names {
			if row[i] == "" || row[i] == "-" {
				return bad(fmt.Sprintf("plan: the kit's row of bp-cilium names no %s", n))
			}
		}
		spec["chart"] = row[2]
		spec["version"] = row[3]
		spec["sourceRef"] = map[string]any{"kind": row[4], "name": row[5], "namespace": row[1]}
		minors = fmt.Sprintf("%s= %s=%s", a, b, tree)
	}
	s, err := compact(spec)
	if err != nil {
		return bad(fmt.Sprintf("plan: %v", err))
	}
	return ok(s, minors)
}

// kitRow is the fields of the first row of the kit plan whose release is rel, or nil when there
// is none or it holds fewer than six fields.
func kitRow(tsv, rel string) []string {
	for _, l := range strings.Split(tsv, "\n") {
		f := strings.Split(l, "\t")
		if f[0] == rel {
			if len(f) < 6 {
				return nil
			}
			return f
		}
	}
	return nil
}

// depVersion is the version of the dependency named name in a Chart.yaml, or "".
func depVersion(text, name string) string {
	in := false
	var entries []map[string]string
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		top := l[0] != ' ' && l[0] != '\t'
		if top && !strings.HasPrefix(t, "-") {
			in = t == "dependencies:"
			continue
		}
		if !in {
			continue
		}
		if strings.HasPrefix(t, "-") {
			entries = append(entries, map[string]string{})
			t = strings.TrimSpace(strings.TrimPrefix(t, "-"))
		}
		k, v, found := strings.Cut(t, ":")
		if !found || len(entries) == 0 {
			continue
		}
		if i := strings.Index(v, " #"); i >= 0 {
			v = v[:i]
		}
		entries[len(entries)-1][strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	for _, e := range entries {
		if e["name"] == name {
			return e["version"]
		}
	}
	return ""
}

// --- stored ---------------------------------------------------------------------------------

// gatewayDefinitions is the seven definitions whose v1 Cilium 1.20 needs (the kinds of
// platform/cilium/chart/templates/gateway-api-kinds-required.yaml).
var gatewayDefinitions = []string{
	"gatewayclasses", "gateways", "httproutes", "grpcroutes", "tlsroutes", "referencegrants", "backendtlspolicies",
}

// storageVersion is the version each definition of the vendored bundle (Gateway API v1.6.1,
// platform/gateway-api/chart/templates/) marks storage: true. ReferenceGrant keeps v1beta1:
// upstream serves its v1 and stores v1beta1. A test reads the templates and holds this map.
var storageVersion = map[string]string{
	"gatewayclasses": "v1", "gateways": "v1", "httproutes": "v1", "grpcroutes": "v1",
	"tlsroutes": "v1", "referencegrants": "v1beta1", "backendtlspolicies": "v1",
}

// stored judges each definition against the bundle: the definition marks the bundle's storage
// version storage: true, that version is among status.storedVersions (the apiserver adds it when
// it writes an object), and v1 is served, which is what Cilium 1.20 reads.
func stored(args []string, in []byte) result {
	if len(args) != 0 {
		return wrong("usage: meshjudge stored < definitions.json")
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Versions []struct {
					Name    string `json:"name"`
					Served  bool   `json:"served"`
					Storage bool   `json:"storage"`
				} `json:"versions"`
			} `json:"spec"`
			Status struct {
				StoredVersions []string `json:"storedVersions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(in, &list); err != nil {
		return wrong("meshjudge stored: stdin is not a list of definitions: %v", err)
	}
	var out []string
	failed := false
	for _, p := range gatewayDefinitions {
		name, want := p+".gateway.networking.k8s.io", storageVersion[p]
		var sv, storage []string
		found, served := false, false
		for _, it := range list.Items {
			if it.Metadata.Name == name {
				sv, found = it.Status.StoredVersions, true
				for _, v := range it.Spec.Versions {
					served = served || (v.Name == "v1" && v.Served)
					if v.Storage {
						storage = append(storage, v.Name)
					}
				}
			}
		}
		switch {
		case !found:
			out = append(out, name+": no such definition")
			failed = true
		case len(storage) != 1 || storage[0] != want:
			out = append(out, fmt.Sprintf("%s: storage version [%s], the bundle's is %s", name, strings.Join(storage, ","), want))
			failed = true
		case !contains(sv, want):
			out = append(out, fmt.Sprintf("%s: stored versions [%s], without its storage version %s", name, strings.Join(sv, ","), want))
			failed = true
		case !served:
			out = append(out, name+": v1 is not served (spec.versions)")
			failed = true
		default:
			out = append(out, fmt.Sprintf("%s stores [%s] (storage %s), serves v1", name, strings.Join(sv, ","), want))
		}
	}
	return judged(out, failed)
}

// --- owned ----------------------------------------------------------------------------------

type condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	ObservedGeneration int64  `json:"observedGeneration"`
}

type snapshot struct {
	Name          string `json:"name"`
	Namespace     string `json:"namespace"`
	Status        string `json:"status"`
	ChartName     string `json:"chartName"`
	ChartVersion  string `json:"chartVersion"`
	FirstDeployed string `json:"firstDeployed"`
}

type helmRelease struct {
	Metadata struct {
		Name       string `json:"name"`
		Namespace  string `json:"namespace"`
		Generation int64  `json:"generation"`
	} `json:"metadata"`
	Spec struct {
		ReleaseName     string `json:"releaseName"`
		TargetNamespace string `json:"targetNamespace"`
	} `json:"spec"`
	Status struct {
		Conditions []condition `json:"conditions"`
		History    []snapshot  `json:"history"`
	} `json:"status"`
}

func readRelease(path string) (helmRelease, error) {
	var h helmRelease
	raw, err := readFile(path)
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return h, fmt.Errorf("%s is not a HelmRelease: %v", path, err)
	}
	if h.Metadata.Name == "" || h.Metadata.Namespace == "" {
		return h, fmt.Errorf("%s is not a HelmRelease: no name or namespace", path)
	}
	return h, nil
}

// release is the name and namespace of the Helm release of a HelmRelease: those its last
// snapshot recorded, else helm-controller's rule (spec.releaseName, else
// <targetNamespace>-<name> when a target namespace is set, else the name; the release lives in
// the target namespace, else in the HelmRelease's).
func (h helmRelease) release() (string, string) {
	if len(h.Status.History) > 0 && h.Status.History[0].Name != "" && h.Status.History[0].Namespace != "" {
		return h.Status.History[0].Name, h.Status.History[0].Namespace
	}
	name, ns := h.Metadata.Name, h.Metadata.Namespace
	if h.Spec.TargetNamespace != "" {
		name, ns = h.Spec.TargetNamespace+"-"+h.Metadata.Name, h.Spec.TargetNamespace
	}
	if h.Spec.ReleaseName != "" {
		name = h.Spec.ReleaseName
	}
	return name, ns
}

// ready is the HelmRelease's Ready condition as a line, and whether it is True for the current
// generation.
func (h helmRelease) ready() (string, bool) {
	c := condition{Status: "None"}
	for _, x := range h.Status.Conditions {
		if x.Type == "Ready" {
			c = x
			break
		}
	}
	line := fmt.Sprintf("HelmRelease %s/%s: Ready=%s for generation %d of %d, %s", h.Metadata.Namespace, h.Metadata.Name,
		c.Status, c.ObservedGeneration, h.Metadata.Generation, c.Reason)
	return line, c.Status == "True" && h.Metadata.Generation != 0 && c.ObservedGeneration == h.Metadata.Generation
}

type object struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name        string            `json:"name"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
}

// objects is the items of a List, or the one object when stdin holds a single object.
func objects(in []byte) ([]object, error) {
	var list struct {
		object
		Items []object `json:"items"`
	}
	if err := json.Unmarshal(in, &list); err != nil {
		return nil, err
	}
	if list.Kind != "List" && !strings.HasSuffix(list.Kind, "List") && list.Kind != "" {
		return []object{list.object}, nil
	}
	return list.Items, nil
}

const safeUpgrades = "safe-upgrades.gateway.networking.k8s.io"

// owned passes when the ValidatingAdmissionPolicy and the ValidatingAdmissionPolicyBinding
// safe-upgrades.gateway.networking.k8s.io belong to the Helm release of the HelmRelease (Helm's
// ownership annotations and label, helm-controller's origin labels) and carry no
// helm.sh/resource-policy, so that the release can remove them.
func owned(args []string, in []byte) result {
	if len(args) != 1 {
		return wrong("usage: meshjudge owned <helmrelease.json> < policy-and-binding.json")
	}
	h, err := readRelease(args[0])
	if err != nil {
		return bad("owned: " + err.Error())
	}
	objs, err := objects(in)
	if err != nil {
		return wrong("meshjudge owned: stdin is not a list of objects: %v", err)
	}
	rel, relNS := h.release()
	wantLabels := [][2]string{
		{"app.kubernetes.io/managed-by", "Helm"},
		{"helm.toolkit.fluxcd.io/name", h.Metadata.Name},
		{"helm.toolkit.fluxcd.io/namespace", h.Metadata.Namespace},
	}
	wantAnnotations := [][2]string{
		{"meta.helm.sh/release-name", rel},
		{"meta.helm.sh/release-namespace", relNS},
	}
	var out []string
	failed := false
	for _, kind := range []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"} {
		var o *object
		for i := range objs {
			if objs[i].Kind == kind && objs[i].Metadata.Name == safeUpgrades {
				o = &objs[i]
			}
		}
		if o == nil {
			out = append(out, fmt.Sprintf("%s %s: not found", kind, safeUpgrades))
			failed = true
			continue
		}
		var miss []string
		for _, w := range wantLabels {
			if o.Metadata.Labels[w[0]] != w[1] {
				miss = append(miss, fmt.Sprintf("label %s is %s, not %s", w[0], quote(o.Metadata.Labels[w[0]]), w[1]))
			}
		}
		for _, w := range wantAnnotations {
			if o.Metadata.Annotations[w[0]] != w[1] {
				miss = append(miss, fmt.Sprintf("annotation %s is %s, not %s", w[0], quote(o.Metadata.Annotations[w[0]]), w[1]))
			}
		}
		if v, keep := o.Metadata.Annotations["helm.sh/resource-policy"]; keep {
			miss = append(miss, fmt.Sprintf("annotation helm.sh/resource-policy=%s, so the release could not remove it", v))
		}
		if len(miss) > 0 {
			out = append(out, fmt.Sprintf("%s %s: %s", kind, safeUpgrades, strings.Join(miss, "; ")))
			failed = true
			continue
		}
		out = append(out, fmt.Sprintf("%s %s: release %s/%s of HelmRelease %s/%s, no resource policy",
			kind, safeUpgrades, relNS, rel, h.Metadata.Namespace, h.Metadata.Name))
	}
	return judged(out, failed)
}

// --- programmed -----------------------------------------------------------------------------

func programmed(args []string, in []byte) result {
	if len(args) != 0 {
		return wrong("usage: meshjudge programmed < gateway.json")
	}
	var g struct {
		Metadata struct {
			Name       string `json:"name"`
			Namespace  string `json:"namespace"`
			Generation int64  `json:"generation"`
		} `json:"metadata"`
		Status struct {
			Conditions []condition `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal(in, &g); err != nil {
		return wrong("meshjudge programmed: stdin is not a Gateway: %v", err)
	}
	c := condition{Status: "None"}
	for _, x := range g.Status.Conditions {
		if x.Type == "Programmed" {
			c = x
			break
		}
	}
	msg := c.Message
	if len(msg) > 300 {
		msg = msg[:300]
	}
	line := fmt.Sprintf("Gateway %s/%s: Programmed=%s for generation %d of %d, %s: %s", g.Metadata.Namespace, g.Metadata.Name,
		c.Status, c.ObservedGeneration, g.Metadata.Generation, c.Reason, msg)
	return judged([]string{line}, c.Status != "True" || g.Metadata.Generation == 0 || c.ObservedGeneration != g.Metadata.Generation)
}

// --- node-ports -----------------------------------------------------------------------------

// nodePorts passes when the Services of the Gateways hold no node port. It prints one line that
// names each Service with its type, class, node ports and number of addresses, so that a node port
// left behind and a Service that got no address are told apart.
func nodePorts(args []string, in []byte) result {
	if len(args) != 0 {
		return wrong("usage: meshjudge node-ports < services.json")
	}
	var l struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Spec struct {
				Type                string `json:"type"`
				LoadBalancerClass   string `json:"loadBalancerClass"`
				HealthCheckNodePort int    `json:"healthCheckNodePort"`
				Ports               []struct {
					Port     int `json:"port"`
					NodePort int `json:"nodePort"`
				} `json:"ports"`
			} `json:"spec"`
			Status struct {
				LoadBalancer struct {
					Ingress []json.RawMessage `json:"ingress"`
				} `json:"loadBalancer"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(in, &l); err != nil {
		return wrong("meshjudge node-ports: stdin is not a List of Services: %v", err)
	}
	if len(l.Items) == 0 {
		return bad("no Service of a Gateway was found")
	}
	var out []string
	failed := false
	for _, s := range l.Items {
		var held []string
		for _, p := range s.Spec.Ports {
			if p.NodePort != 0 {
				held = append(held, fmt.Sprintf("%d->%d", p.Port, p.NodePort))
			}
		}
		if s.Spec.HealthCheckNodePort != 0 {
			held = append(held, fmt.Sprintf("health check->%d", s.Spec.HealthCheckNodePort))
		}
		ports := "no node port"
		if len(held) > 0 {
			ports = "node ports " + strings.Join(held, ", ")
		}
		if len(held) > 0 || s.Spec.Type == "NodePort" {
			failed = true
		}
		out = append(out, fmt.Sprintf("Service %s/%s: type %s, class %s, %s, %d addresses", s.Metadata.Namespace, s.Metadata.Name,
			s.Spec.Type, quote(s.Spec.LoadBalancerClass), ports, len(s.Status.LoadBalancer.Ingress)))
	}
	return judged([]string{strings.Join(out, "; ")}, failed)
}

// --- order ----------------------------------------------------------------------------------

// definitionsBefore says whether each of the seven definitions served v1 at the time at: the
// definition was created, and Established, at or before it, and serves v1 in the spec it was created
// with (metadata.generation 1; the API server raises it with every change of the spec). A definition
// that was created early in an older version and raised later has a higher generation: when it began
// to serve v1 is not on the cluster, so its age proves nothing. The line names the last definition to
// come and its time, or each definition that breaks the rule.
func definitionsBefore(path string, at time.Time) (string, bool) {
	raw, err := readFile(path)
	if err != nil {
		return "the Gateway API definitions: " + err.Error(), false
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				CreationTimestamp string `json:"creationTimestamp"`
				Generation        int64  `json:"generation"`
			} `json:"metadata"`
			Spec struct {
				Versions []struct {
					Name   string `json:"name"`
					Served bool   `json:"served"`
				} `json:"versions"`
			} `json:"spec"`
			Status struct {
				Conditions []struct {
					Type               string `json:"type"`
					Status             string `json:"status"`
					LastTransitionTime string `json:"lastTransitionTime"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return "the Gateway API definitions could not be read: " + err.Error(), false
	}
	var faults []string
	var last string
	var lastAt time.Time
	for _, p := range gatewayDefinitions {
		name := p + ".gateway.networking.k8s.io"
		found, served := false, false
		var generation int64
		var created, established string
		for _, it := range list.Items {
			if it.Metadata.Name != name {
				continue
			}
			found, created, generation = true, it.Metadata.CreationTimestamp, it.Metadata.Generation
			for _, v := range it.Spec.Versions {
				served = served || (v.Name == "v1" && v.Served)
			}
			for _, c := range it.Status.Conditions {
				if c.Type == "Established" && c.Status == "True" {
					established = c.LastTransitionTime
				}
			}
		}
		createdAt, createdErr := time.Parse(time.RFC3339, created)
		establishedAt, establishedErr := time.Parse(time.RFC3339, established)
		switch {
		case !found:
			faults = append(faults, name+": no such definition")
		case !served:
			faults = append(faults, name+": v1 is not served")
		case createdErr != nil:
			faults = append(faults, fmt.Sprintf("%s: creationTimestamp %s", name, quote(created)))
		case createdAt.After(at):
			faults = append(faults, fmt.Sprintf("%s: created at %s", name, stamp(createdAt)))
		case generation != 1:
			faults = append(faults, fmt.Sprintf("%s: created at %s, its spec changed since (generation %d), so since when it serves v1 is unknown", name, stamp(createdAt), generation))
		case establishedErr != nil:
			faults = append(faults, name+": not Established")
		case establishedAt.After(at):
			faults = append(faults, fmt.Sprintf("%s: Established at %s", name, stamp(establishedAt)))
		}
		for _, t := range []time.Time{createdAt, establishedAt} {
			if last == "" || t.After(lastAt) {
				last, lastAt = name, t
			}
		}
	}
	if len(faults) > 0 {
		return strings.Join(faults, "; "), false
	}
	return fmt.Sprintf("the %d Gateway API definitions served v1, the last of them %s at %s", len(gatewayDefinitions), last, stamp(lastAt)), true
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// order holds the rule that the operator of the minor never starts on a cluster that does not serve
// the Gateway API definitions it needs. The HelmRelease must be Ready with a deployed release, and the
// first ReplicaSet of the Cilium operator whose image carries the minor must have one of two proofs:
// it was created at or after the HelmRelease first deployed its release (the earliest deployed or
// superseded snapshot of its history), which is what an upgrade by Flux alone gives; or at or after
// the seven definitions served v1, which is what a first boot gives that lays them itself.
func order(args []string, in []byte) result {
	if len(args) != 3 || !minorRe.MatchString(args[0]) {
		return wrong("usage: meshjudge order <minor> <helmrelease.json> <definitions.json> < replicasets.json")
	}
	minor := args[0]
	h, err := readRelease(args[1])
	if err != nil {
		return bad("order: " + err.Error())
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				CreationTimestamp string `json:"creationTimestamp"`
			} `json:"metadata"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []container `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(in, &list); err != nil {
		return wrong("meshjudge order: stdin is not a list of ReplicaSets: %v", err)
	}
	var first string
	var firstAt time.Time
	var firstVer string
	for _, rs := range list.Items {
		v := ""
		for _, c := range rs.Spec.Template.Spec.Containers {
			if cv := imageVersion(c.Image); strings.HasPrefix(cv, minor+".") {
				v = cv
			}
		}
		if v == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339, rs.Metadata.CreationTimestamp)
		if err != nil {
			return bad(fmt.Sprintf("order: ReplicaSet %s: creationTimestamp %s: %v", rs.Metadata.Name, quote(rs.Metadata.CreationTimestamp), err))
		}
		if first == "" || at.Before(firstAt) {
			first, firstAt, firstVer = rs.Metadata.Name, at, v
		}
	}
	readyLine, isReady := h.ready()
	if !isReady {
		return bad(readyLine)
	}
	var dep snapshot
	var depAt time.Time
	for _, s := range h.Status.History {
		if s.Status != "deployed" && s.Status != "superseded" {
			continue
		}
		at, err := time.Parse(time.RFC3339, s.FirstDeployed)
		if err != nil {
			return bad(fmt.Sprintf("order: HelmRelease %s/%s: firstDeployed %s: %v", h.Metadata.Namespace, h.Metadata.Name, quote(s.FirstDeployed), err))
		}
		if dep.Status == "" || at.Before(depAt) {
			dep, depAt = s, at
		}
	}
	if dep.Status == "" {
		return bad(fmt.Sprintf("HelmRelease %s/%s records no deployed release", h.Metadata.Namespace, h.Metadata.Name))
	}
	if first == "" {
		return bad(fmt.Sprintf("no ReplicaSet of the Cilium operator runs Cilium %s", minor))
	}
	created := fmt.Sprintf("ReplicaSet %s (Cilium %s) was created at %s", first, firstVer, stamp(firstAt))
	deployed := fmt.Sprintf("HelmRelease %s/%s first deployed %s %s at %s", h.Metadata.Namespace, h.Metadata.Name, dep.ChartName, dep.ChartVersion, stamp(depAt))
	if !firstAt.Before(depAt) {
		return ok(fmt.Sprintf("%s, after %s; %s", created, deployed, readyLine))
	}
	line, before := definitionsBefore(args[2], firstAt)
	if before {
		return ok(fmt.Sprintf("%s, after %s (laid by the first boot: %s); %s", created, line, deployed, readyLine))
	}
	return bad(fmt.Sprintf("%s, before %s, and not every Gateway API definition is proven to have served v1 by then: %s", created, deployed, line))
}

// --- denied, operator-log, refusal ---------------------------------------------------------------
// The shell only reads: it keeps each read's exit code and writes what the read said to a file.
// These judge the two together; a failed read fails the judgement.

// missingResources is what the Cilium operator logs when it does not find the Gateway API kinds.
const missingResources = "Required GatewayAPI resources are not found"

// refusalSentence is what the tree's bp-cilium says when it is rendered against the kinds Gateway
// API v1.3.0 serves at v1 (templates/gateway-api-kinds-required.yaml; TestRefusalSentence holds
// the two together).
const refusalSentence = "bp-cilium: Cilium 1.20 needs gateway.networking.k8s.io/v1 for TLSRoute, ReferenceGrant, BackendTLSPolicy, which this cluster does not serve; upgrade bp-gateway-api first."

// reading is an exit code argument and the text of the file its read wrote.
func reading(code, path string) (int, string, error) {
	n, err := strconv.Atoi(code)
	if err != nil {
		return 0, "", fmt.Errorf("exit code %s is not a number", quote(code))
	}
	b, err := readFile(path)
	return n, string(b), err
}

// flat is a text on one line, at most 300 characters.
func flat(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// denied judges the dry runs of HTTPRoute's definition: as stored it is admitted, as v1.3.0 the
// policy refuses it.
func denied(args []string) result {
	if len(args) != 4 {
		return wrong("usage: meshjudge denied <exit code> <file> <exit code> <file>")
	}
	rcStored, stored, err := reading(args[0], args[1])
	if err != nil {
		return wrong("meshjudge denied: %v", err)
	}
	rcOld, old, err := reading(args[2], args[3])
	if err != nil {
		return wrong("meshjudge denied: %v", err)
	}
	switch {
	case rcStored != 0:
		return bad(fmt.Sprintf("the stored definition itself is not admitted (exit %d): %s", rcStored, flat(stored)))
	case rcOld == 0:
		return bad("a v1.3.0 definition of HTTPRoute is admitted: " + flat(old))
	case !strings.Contains(old, safeUpgrades):
		return bad("a v1.3.0 definition is refused, but not by the policy: " + flat(old))
	}
	return ok(flat(old))
}

// operatorLog judges the read of the Cilium operator's log: it succeeded, read lines, and none of
// them says the Gateway API resources are not found.
func operatorLog(args []string) result {
	if len(args) != 3 {
		return wrong("usage: meshjudge operator-log <exit code> <log file> <error file>")
	}
	rc, text, err := reading(args[0], args[1])
	if err != nil {
		return wrong("meshjudge operator-log: %v", err)
	}
	said, err := readFile(args[2])
	if err != nil {
		return wrong("meshjudge operator-log: %v", err)
	}
	if rc != 0 {
		return bad(fmt.Sprintf("the log of the Cilium operator could not be read (exit %d): %s", rc, flat(string(said))))
	}
	n := 0
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, missingResources) {
			return bad(flat(l))
		}
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	if n == 0 {
		return bad("no log of the Cilium operator was read")
	}
	return ok(fmt.Sprintf("%d lines, none says the Gateway API resources are missing", n))
}

// refusal judges the render of the tree's bp-cilium against the kinds Gateway API v1.3.0 serves:
// it fails, with the template's sentence.
func refusal(args []string) result {
	if len(args) != 3 {
		return wrong("usage: meshjudge refusal <package> <exit code> <error file>")
	}
	if fi, err := os.Stat(filepath.Clean(args[0])); err != nil || fi.IsDir() {
		return bad("no package of the tree's bp-cilium: " + args[0])
	}
	pkg := filepath.Base(args[0])
	rc, text, err := reading(args[1], args[2])
	if err != nil {
		return wrong("meshjudge refusal: %v", err)
	}
	switch {
	case rc == 0:
		return bad(pkg + " renders against the kinds of Gateway API v1.3.0")
	case !strings.Contains(text, refusalSentence):
		return bad(pkg + " is refused, but not with the sentence: " + flat(text))
	}
	return ok(pkg + ": " + refusalSentence)
}
