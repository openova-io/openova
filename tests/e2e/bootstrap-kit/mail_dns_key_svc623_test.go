// SVC-623: catalyst-api writes the mail records (SPF, DKIM, DMARC) into the
// Sovereign's own PowerDNS. Its key is generated in the namespace of
// bp-powerdns, so it must be mirrored into the namespace of catalyst-api and
// mounted there at the file the code reads. A Secret named in a manifest but
// absent from the namespace is seen by no render of one chart alone: this test
// renders both kit slots with the kit's own values, for one region and for the
// primary of two.
package bootstrapkit

import (
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	mdkSecret  = "powerdns-org-dns-api-key" //nolint:gosec // the name of a Secret, not a value
	mdkMirror  = "reflector.v1.k8s.emberstack.com/reflection-auto-namespaces"
	mdkTwo     = "tests/fixtures/variables/two-region-primary.env"
	mdkAPICode = "products/catalyst/bootstrap/api/cmd/api/notify_wire.go"
	mdkSlotDNS = "clusters/_template/bootstrap-kit/11-powerdns.yaml"
	mdkSlotAPI = "clusters/_template/bootstrap-kit/13-bp-catalyst-platform.yaml"
	mdkStatus  = "products/catalyst/bootstrap/api/internal/notifydomain/status.go"
	mdkSlotSMT = "clusters/_template/bootstrap-kit/95-bp-stalwart-sovereign.yaml"
)

func TestMailDNSKeyReachesTheAPI(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Fatalf("helm not on PATH (%v): the charts cannot be rendered", err)
	}
	read := func(f string) string {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f))) //nolint:gosec // a file of the repository, named by the test
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	m := regexp.MustCompile(`(?m)^var mailDNSKeyFile = "([^"]+)"$`).FindStringSubmatch(read(mdkAPICode))
	if m == nil {
		t.Fatalf("%s names no mailDNSKeyFile: catalyst-api reads the key from no file", mdkAPICode)
	}
	dir, key := path.Dir(m[1]), path.Base(m[1])

	slotDNS, slotAPI := read(mdkSlotDNS), read(mdkSlotAPI)
	// In the tree, not a copy: both take chart libraries of the repository by path.
	dns := filepath.Join(root, "platform", "powerdns", "chart")
	api := filepath.Join(root, "products", "catalyst", "chart")
	ensureChartDeps(t, helmBin, dns)
	ensureChartDeps(t, helmBin, api)

	one := soVariables(t)
	two := soVariables(t)
	for _, l := range strings.Split(read(mdkTwo), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(l, "#") {
			two[k] = v
		}
	}
	for name, vars := range map[string]map[string]string{"one region": one, "primary of two regions": two} {
		t.Run(name, func(t *testing.T) {
			relAPI := mpeSlot(t, slotAPI, vars)
			docs, msg := mpeRender(t, helmBin, dns, mpeSlot(t, slotDNS, vars))
			if msg != "" {
				t.Fatalf("slot 11 does not render: %s", msg)
			}
			if !mdkMirrored(docs, relAPI.namespace, key) {
				t.Errorf("no ExternalSecret of slot 11 writes %s with the key %q and mirrors it into %s", mdkSecret, key, relAPI.namespace)
			}
			docs, msg = mpeRender(t, helmBin, api, relAPI)
			if msg != "" {
				t.Fatalf("slot 13 does not render: %s", msg)
			}
			dep := cbFind(docs, "Deployment", "", "catalyst-api")
			if dep == nil {
				t.Fatal("slot 13 renders no Deployment catalyst-api")
			}
			if !mdkMounted(dep, dir) {
				t.Errorf("catalyst-api does not mount the optional Secret %s at %s, where it reads the key", mdkSecret, dir)
			}
		})
	}
}

// TestMailSetupJobMayAskTheAPI: the API answers one ServiceAccount how far the
// mail records are. The setup Job and the CronJob of slot 95 must run under it,
// or the Job never turns green.
func TestMailSetupJobMayAskTheAPI(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	read := func(f string) string {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f))) //nolint:gosec // a file of the repository, named by the test
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	m := regexp.MustCompile(`(?m)^const MailSetupServiceAccount = "system:serviceaccount:([^:"]+):([^"]+)"$`).FindStringSubmatch(read(mdkStatus))
	if m == nil {
		t.Fatalf("%s names no MailSetupServiceAccount", mdkStatus)
	}
	chart := filepath.Join(root, "platform", "stalwart-sovereign", "chart")
	ensureChartDeps(t, helmBin, chart)
	rel := mpeSlot(t, read(mdkSlotSMT), soVariables(t))
	if rel.namespace != m[1] {
		t.Errorf("slot 95 installs into %s, the API answers a ServiceAccount of %s", rel.namespace, m[1])
	}
	docs, msg := mpeRender(t, helmBin, chart, rel)
	if msg != "" {
		t.Fatalf("slot 95 does not render: %s", msg)
	}
	asking := 0
	for _, d := range docs {
		pod := cbDig(d, "spec", "template")
		if d["kind"] == "CronJob" {
			pod = cbDig(d, "spec", "jobTemplate", "spec", "template")
		}
		if cbDig(pod, "metadata", "labels", "catalyst.openova.io/job") != "stalwart-sovereign-setup" {
			continue
		}
		asking++
		if sa := cbDig(pod, "spec", "serviceAccountName"); sa != m[2] {
			t.Errorf("%s of slot 95 runs as %v, the API answers only %s", d["kind"], sa, m[2])
		}
	}
	if asking != 2 {
		t.Errorf("%d workloads of slot 95 carry the label the network policies admit, want the setup Job and its CronJob", asking)
	}
}

// mdkMirrored: an ExternalSecret writes mdkSecret with key and mirrors it into namespace.
func mdkMirrored(docs []map[string]any, namespace, key string) bool {
	for _, d := range docs {
		target := cbDig(d, "spec", "target")
		if d["kind"] != "ExternalSecret" || cbDig(target, "name") != mdkSecret || cbDig(target, "template", "data", key) == nil {
			continue
		}
		into, _ := cbDig(target, "template", "metadata", "annotations", mdkMirror).(string)
		for _, ns := range strings.Split(into, ",") {
			if ns == namespace {
				return true
			}
		}
	}
	return false
}

// mdkMounted: the container catalyst-api mounts mdkSecret, whole and optional,
// at dir. Whole, never by subPath: only then does the kubelet bring a key that
// arrives later, or a new one, into the running Pod.
func mdkMounted(dep map[string]any, dir string) bool {
	volume := ""
	volumes, _ := cbDig(dep, "spec", "template", "spec", "volumes").([]any)
	for _, v := range volumes {
		if cbDig(v, "secret", "secretName") == mdkSecret && cbDig(v, "secret", "optional") == true {
			volume, _ = cbDig(v, "name").(string)
		}
	}
	containers, _ := cbDig(dep, "spec", "template", "spec", "containers").([]any)
	for _, c := range containers {
		if cbDig(c, "name") != "catalyst-api" {
			continue
		}
		mounts, _ := cbDig(c, "volumeMounts").([]any)
		for _, m := range mounts {
			if volume != "" && cbDig(m, "name") == volume && cbDig(m, "mountPath") == dir && cbDig(m, "subPath") == nil {
				return true
			}
		}
	}
	return false
}
