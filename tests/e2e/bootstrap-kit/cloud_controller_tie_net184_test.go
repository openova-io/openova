package bootstrapkit

// NET-184: the tie between the Huawei module and kit slot 55c. The module
// (infra/providers/huawei/main.tf) creates its pools EMPTY; each region's cloud
// controller, Deployment kube-system/cloud-controller from slot 55c's chart, writes
// the members. This test FAILS when the module holds no member resource AND the
// slot, rendered with the kit's test values, holds no such Deployment (the CCE
// members of managed_cluster.tf, ADR-0037, are not read). The Deployment is held
// to its shape: the chart's `# catalyst-api pin` image, the slot's settings and
// region flags, unprivileged, no Service and no node port, no
// sweepPeerRegionMembers (make before break).

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const n184Chart = "platform/huawei-cloud-controller/chart"

// n184Member is a member resource of the module, the form the earlier guard
// scripts/check-gateway-lb-active-standby.sh reads.
var n184Member = regexp.MustCompile(`(?m)^resource\s+"huaweicloud_elb_member"\s+"`)

// n184Vars are the kit's test values for the substitutes slot 55c reads.
var n184Vars = map[string]string{
	"SOVEREIGN_FQDN":           n164FQDN,
	"CLOUD_API_DOMAIN":         "cloud.example.test",
	"CLOUD_API_INSECURE_TLS":   "false",
	"SOVEREIGN_DEPLOYMENT_ID":  "d184",
	"SOVEREIGN_REGION_KEY":     "hw-b-rtz-prod",
	"SOVEREIGN_PRIMARY_REGION": "hw-a-rtz-prod",
}

// n184Want is what the rendered Deployment must carry.
type n184Want struct {
	image string
	flags []string
}

// n184Problems judges the module and the render of the slot. renderErr is the
// error of the render, if it failed.
func n184Problems(mainTF string, docs []map[string]any, renderErr error, w n184Want) []string {
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	var dep map[string]any
	if renderErr == nil {
		dep = cbFind(docs, "Deployment", "kube-system", "cloud-controller")
	}
	if dep == nil && !n184Member.MatchString(mainTF) {
		why := "the render holds none"
		if renderErr != nil {
			why = "the render failed: " + renderErr.Error()
		}
		bad("the Huawei module holds no load-balancer member resource and slot 55c holds no Deployment kube-system/cloud-controller (%s): nothing writes the members", why)
	}
	for _, d := range docs {
		if d["kind"] == "Service" {
			bad("the render holds Service %v: the controller has none", cbDig(d, "metadata", "name"))
		}
		if n184HasKey(d, "nodePort") {
			bad("the render of %v %v holds a nodePort: node ports are forbidden", d["kind"], cbDig(d, "metadata", "name"))
		}
	}
	if dep == nil {
		return problems
	}
	pod, _ := cbDig(dep, "spec", "template", "spec").(map[string]any)
	containers, _ := cbDig(pod, "containers").([]any)
	if len(containers) != 1 {
		bad("the Deployment has %d containers; want the one cloud-controller", len(containers))
		return problems
	}
	c, _ := containers[0].(map[string]any)
	if got, _ := c["image"].(string); w.image == "" || strings.HasSuffix(w.image, ":") || got != w.image {
		bad("the Deployment runs image %q; want the chart's pin %q", got, w.image)
	}
	args := map[string]int{}
	list, _ := c["args"].([]any)
	for _, a := range list {
		if s, ok := a.(string); ok {
			args[s]++
		}
	}
	for _, f := range w.flags {
		if args[f] != 1 {
			bad("the Deployment passes %s %d times; want once", f, args[f])
		}
	}
	if v := cbDig(pod, "securityContext", "runAsNonRoot"); v != true {
		bad("the pod's runAsNonRoot is %v; want true", v)
	}
	if v := cbDig(pod, "hostNetwork"); v == true {
		bad("the pod runs on the host network: the allow rule of kube-system admits it by its label on the pod network")
	}
	if v := cbDig(c, "securityContext", "allowPrivilegeEscalation"); v != false {
		bad("the container's allowPrivilegeEscalation is %v; want false", v)
	}
	if v := cbDig(c, "securityContext", "privileged"); v == true {
		bad("the container is privileged")
	}
	drop, _ := cbDig(c, "securityContext", "capabilities", "drop").([]any)
	if len(drop) != 1 || drop[0] != "ALL" {
		bad("the container drops capabilities %v; want [ALL]", drop)
	}
	return problems
}

// n184HasKey reports whether a key of that name is anywhere in the tree.
func n184HasKey(v any, key string) bool {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if k == key || n184HasKey(e, key) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if n184HasKey(e, key) {
				return true
			}
		}
	}
	return false
}

// n184Render is helm template of the chart with the values file; it decodes
// the standard output only (a warning on the error output is not the render).
func n184Render(helmBin, chart, release, namespace, values string) ([]map[string]any, error) {
	cmd := exec.Command(helmBin, "template", release, chart, "--namespace", namespace, "-f", values) //nolint:gosec // helm on PATH or HELM_BIN, arguments fixed by the test
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc != nil {
			docs = append(docs, doc)
		}
	}
	return docs, nil
}

func TestCloudController_TieWithTheModule_NET184(t *testing.T) {
	root := repoRoot(t)
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) //nolint:gosec // a file of this repository, named by the test
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	mainTF := read(hccMainTF)

	// The slot with the kit's test values: spec.values substituted, and each
	// target of spec.valuesFrom set to a test text (Secret cloud-credentials).
	text, err := hccSubstitute(read(hccRelease), n184Vars)
	if err != nil {
		t.Fatal(err)
	}
	hr, err := hccDecode(text)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]any{}
	for k, v := range hr.Spec.Values {
		values[k] = v
	}
	for _, f := range hr.Spec.ValuesFrom {
		values[f.TargetPath] = "t-" + f.ValuesKey
	}
	cc, _ := values["cloudController"].(map[string]any)
	if cc == nil {
		t.Fatal("slot 55c sets no cloudController values: the controller has no settings")
	}
	var chartValues struct {
		CloudController struct {
			Image struct {
				Repository string `yaml:"repository"`
				Tag        string `yaml:"tag"`
			} `yaml:"image"`
		} `yaml:"cloudController"`
	}
	if err := yaml.Unmarshal([]byte(read(n184Chart+"/values.yaml")), &chartValues); err != nil {
		t.Fatal(err)
	}
	img := chartValues.CloudController.Image
	w := n184Want{image: img.Repository + ":" + img.Tag}
	for flag, key := range map[string]string{
		"--sovereign-fqdn":         "sovereignFQDN",
		"--cloud-api-insecure-tls": "cloudAPIInsecureTLS",
		"--deployment-id":          "deploymentID",
		"--region-key":             "regionKey",
		"--primary-region-key":     "primaryRegionKey",
	} {
		v, _ := cc[key].(string)
		if v == "" {
			t.Errorf("slot 55c renders cloudController.%s empty with the kit's test values", key)
		}
		w.flags = append(w.flags, flag+"="+v)
	}
	if v := cc["sovereignFQDN"]; v != n164FQDN {
		t.Errorf("slot 55c sets cloudController.sovereignFQDN to %v; want ${SOVEREIGN_FQDN} (%s)", v, n164FQDN)
	}
	// Make before break: the slot leaves the chart's default (false), so a
	// controller removes no other region's member until Git sets the value
	// after every region's own door serves (docs/RUNBOOKS.md).
	if v, set := cc["sweepPeerRegionMembers"]; set {
		t.Errorf("slot 55c sets cloudController.sweepPeerRegionMembers to %v; the slot must leave the chart's default false", v)
	}

	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v): the slot cannot be rendered", err)
	}
	over, err := yaml.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	valuesFile := filepath.Join(t.TempDir(), "slot-55c.yaml")
	if err := os.WriteFile(valuesFile, over, 0o600); err != nil {
		t.Fatal(err)
	}
	render := func(chart string) ([]map[string]any, error) {
		return n184Render(helmBin, chart, hr.Spec.ReleaseName, hr.Spec.TargetNamespace, valuesFile)
	}
	docs, renderErr := render(filepath.Join(root, filepath.FromSlash(n184Chart)))
	if p := n184Problems(mainTF, docs, renderErr, w); len(p) != 0 {
		t.Errorf("the module and slot 55c of this repository: %q", p)
	}
	if renderErr != nil {
		return
	}

	// Each rule fails on an input changed the wrong way.
	copyDocs := func() []map[string]any {
		var out []map[string]any
		b, _ := yaml.Marshal(docs)
		if err := yaml.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	without := func(kind, name string) []map[string]any {
		var out []map[string]any
		for _, d := range copyDocs() {
			if d["kind"] != kind || cbDig(d, "metadata", "name") != name {
				out = append(out, d)
			}
		}
		return out
	}
	editDep := func(edit func(pod, c map[string]any)) []map[string]any {
		out := copyDocs()
		d := cbFind(out, "Deployment", "kube-system", "cloud-controller")
		pod, _ := cbDig(d, "spec", "template", "spec").(map[string]any)
		cs, _ := pod["containers"].([]any)
		c, _ := cs[0].(map[string]any)
		edit(pod, c)
		return out
	}
	dropArg := func(prefix string) func(pod, c map[string]any) {
		return func(_, c map[string]any) {
			var kept []any
			for _, a := range c["args"].([]any) {
				if s, _ := a.(string); !strings.HasPrefix(s, prefix) {
					kept = append(kept, a)
				}
			}
			c["args"] = kept
		}
	}
	const member = "\nresource \"huaweicloud_elb_member\" \"gateway\" {\n  pool_id = \"p\"\n}\n"
	service := map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "cloud-controller", "namespace": "kube-system"},
		"spec": map[string]any{"ports": []any{map[string]any{"port": 8081, "nodePort": 30081}}}}
	noDep := without("Deployment", "cloud-controller")
	for name, c := range map[string]struct {
		mainTF string
		docs   []map[string]any
		err    error
		want   string
	}{
		"no Deployment and no member":     {mainTF, noDep, nil, "nothing writes the members"},
		"the render failed and no member": {mainTF, nil, fmt.Errorf("image.tag is required"), "the render failed: image.tag is required"},
		"the image off the pin":           {mainTF, editDep(func(_, c map[string]any) { c["image"] = img.Repository + ":other" }), nil, "want the chart's pin"},
		"a region flag missing":           {mainTF, editDep(dropArg("--region-key=")), nil, "--region-key=hw-b-rtz-prod 0 times"},
		"the primary region flag missing": {mainTF, editDep(dropArg("--primary-region-key=")), nil, "--primary-region-key=hw-a-rtz-prod 0 times"},
		"the deployment flag missing":     {mainTF, editDep(dropArg("--deployment-id=")), nil, "--deployment-id=d184 0 times"},
		"the domain flag missing":         {mainTF, editDep(dropArg("--sovereign-fqdn=")), nil, "--sovereign-fqdn=" + n164FQDN + " 0 times"},
		"the TLS setting another value": {mainTF, editDep(func(_, c map[string]any) {
			dropArg("--cloud-api-insecure-tls=")(nil, c)
			c["args"] = append(c["args"].([]any), "--cloud-api-insecure-tls=true")
		}), nil, "--cloud-api-insecure-tls=false 0 times"},
		"root allowed":                             {mainTF, editDep(func(pod, _ map[string]any) { delete(pod["securityContext"].(map[string]any), "runAsNonRoot") }), nil, "runAsNonRoot is <nil>"},
		"escalation allowed":                       {mainTF, editDep(func(_, c map[string]any) { c["securityContext"].(map[string]any)["allowPrivilegeEscalation"] = true }), nil, "allowPrivilegeEscalation is true"},
		"privileged":                               {mainTF, editDep(func(_, c map[string]any) { c["securityContext"].(map[string]any)["privileged"] = true }), nil, "the container is privileged"},
		"capabilities kept":                        {mainTF, editDep(func(_, c map[string]any) { delete(c["securityContext"].(map[string]any), "capabilities") }), nil, "drops capabilities []"},
		"on the host network":                      {mainTF, editDep(func(pod, _ map[string]any) { pod["hostNetwork"] = true }), nil, "runs on the host network"},
		"a Service with a node port":               {mainTF, append(copyDocs(), service), nil, "holds Service cloud-controller"},
		"a node port in the render":                {mainTF, append(copyDocs(), service), nil, "holds a nodePort"},
		"a second container":                       {mainTF, editDep(func(pod, c map[string]any) { pod["containers"] = []any{c, c} }), nil, "has 2 containers"},
		"a member in the module and no Deployment": {mainTF + member, noDep, nil, ""},
	} {
		p := n184Problems(c.mainTF, c.docs, c.err, w)
		joined := strings.Join(p, "\n")
		if c.want == "" {
			// The AND of the rule: with a member resource back in the module
			// (which the earlier guard refuses), the absent Deployment alone is
			// no tie failure; this proves the test reads the module's members.
			if strings.Contains(joined, "nothing writes the members") {
				t.Errorf("%s: the rules find %q; want no tie failure", name, p)
			}
			continue
		}
		if !strings.Contains(joined, c.want) {
			t.Errorf("%s: the rules find %q; want one with %q", name, p, c.want)
		}
	}
}
