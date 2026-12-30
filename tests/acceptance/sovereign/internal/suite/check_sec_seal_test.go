package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// sealFake answers kubectl for SEC-G03 and SEC-G05 the way one healthy
// region does; a test changes one answer to make one fault.
type sealFake struct {
	t                         *testing.T
	probe                     string   // what the seal probe prints on a node
	secrets, jobs             string   // names of `get secret ... -o name` and of the Jobs
	jobObjects                []string // Jobs with more than a name, as JSON
	jobAnswer                 string   // the whole answer of `get jobs -o json`, when not made of the Jobs
	status, restarted         string   // bao status before and after the restart
	genRoot, read, waitErr    error    // errors of bao write, bao read and kubectl wait
	hcl, args, logs           string   // audit.hcl, the server args, the container log
	created, deleted, deletes []string
	restartedPod              bool
}

const sealStatusOK = `{"type":"static","initialized":true,"sealed":false,"n":0}`

func newSealFake(t *testing.T) *sealFake {
	return &sealFake{t: t,
		probe:     "seal_file=400:100:1000:32 seal_files=1 seal_dir=700:100:1000 seal_dev=64770 root_dev=64769",
		status:    sealStatusOK,
		restarted: sealStatusOK,
		genRoot:   errors.New("Error writing data to " + secGenerateRoot + ": Error making API request.\n\nCode: 405. Errors:\n\n* unsupported operation"),
		read:      errors.New("Error reading secret/data/x: Error making API request.\n\nCode: 403. Errors:\n\n* permission denied"),
		hcl:       "audit \"file\" \"stdout\" {\n  description = \"Audit to standard output; collected by the log pipeline.\"\n  options {\n    file_path = \"stdout\"\n  }\n}\n",
		args:      "/usr/local/bin/docker-entrypoint.sh bao server -config=/tmp/storageconfig.hcl -config=/openbao/userconfig/openbao-seal-config/",
	}
}

// auditOf is an audit response line of path, as the stdout device writes it.
func auditOf(path, id string) string {
	return fmt.Sprintf(`{"time":"2026-11-20T03:24:25Z","type":"response","auth":{},"request":{"id":%q,"operation":"read","path":%q},"error":"1 error occurred:\n\t* permission denied\n\n"}`, id, path)
}

// functionJob is a function-test Job as the API server returns it: what the
// charts render, with the defaults the server adds. ca is its second volume.
func functionJob(name, chart, release, account, ca string) string {
	return fmt.Sprintf(`{"apiVersion":"batch/v1","kind":"Job","metadata":{"name":%q,"namespace":"openbao",
  "labels":{"app.kubernetes.io/name":%q,"app.kubernetes.io/instance":%q,"catalyst.openova.io/function-test":"true"},
  "annotations":{"helm.sh/hook":"test","helm.sh/hook-delete-policy":"before-hook-creation"}},
  "spec":{"template":{"spec":{"serviceAccountName":%q,"serviceAccount":%[4]q,"restartPolicy":"OnFailure","dnsPolicy":"ClusterFirst","securityContext":{},
    "containers":[{"name":"function-test","image":"registry.example/proxy-dockerhub/alpine/k8s:1.31.4",
      "env":[{"name":"HOME","value":"/tmp"},{"name":"POD_NAME","valueFrom":{"fieldRef":{"apiVersion":"v1","fieldPath":"metadata.name"}}}],
      "securityContext":{"runAsNonRoot":true,"runAsUser":1001,"runAsGroup":1001,"allowPrivilegeEscalation":false,"readOnlyRootFilesystem":true,
        "capabilities":{"drop":["ALL"]},"seccompProfile":{"type":"RuntimeDefault"}}}],
    "volumes":[{"name":"tmp","emptyDir":{}},%s]}}}}`,
		name, chart, release, account, ca)
}

// The second volume of each, and the two function-test Jobs of a correct installation.
const (
	storeTestCA  = `{"name":"openbao-ca","secret":{"secretName":"openbao-listener-tls","items":[{"key":"ca.crt","path":"ca.crt"}],"defaultMode":420}}`
	driverTestCA = `{"name":"listener-ca","configMap":{"name":"openbao-listener-ca","defaultMode":420}}`
)

var (
	storeTestJob  = functionJob("openbao-function-test", "bp-openbao", "openbao", "openbao-function-test-account", storeTestCA)
	driverTestJob = functionJob("secrets-store-csi-function-test", "bp-secrets-store-csi", "secrets-store-csi", "eso-reader", driverTestCA)
)

// jobList is the answer of `get jobs -o json`: a bare Job per name in f.jobs
// and the Jobs of f.jobObjects.
func (f *sealFake) jobList() string {
	items := append([]string{}, f.jobObjects...)
	for _, j := range strings.Fields(f.jobs) {
		items = append(items, fmt.Sprintf(`{"metadata":{"name":%q}}`, strings.TrimPrefix(j, "job.batch/")))
	}
	return `{"apiVersion":"v1","kind":"List","items":[` + strings.Join(items, ",") + `]}`
}

func (f *sealFake) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	switch {
	case strings.HasPrefix(line, "get nodes"):
		return []byte("cp-1"), nil
	case strings.HasPrefix(line, "create namespace "):
		f.created = append(f.created, args[2])
	case strings.HasSuffix(line, " create -f -"):
		var o kube.Object
		b, _ := io.ReadAll(stdin)
		if err := json.Unmarshal(b, &o); err != nil {
			f.t.Fatalf("the probe Pod is not JSON: %v", err)
		}
		c := o.Objects("spec", "containers")[0]
		m := c.Objects("volumeMounts")
		if c.Int("securityContext", "runAsUser") != 100 || c.Int("securityContext", "runAsGroup") != 1000 || len(m) != 1 ||
			m[0].Get("readOnly") != true || m[0].Str("mountPath") != "/host/var/lib/catalyst/seal" {
			f.t.Errorf("the seal probe must run as 100:1000 with only the seal directory, read-only: %s", b)
		}
	case strings.Contains(line, " wait --for=condition=Ready pod --all"):
		return nil, nil
	case strings.Contains(line, " sh -s -- /host seal"):
		return []byte(f.probe), nil
	case strings.HasPrefix(line, "delete namespace "):
		f.deleted = append(f.deleted, args[2])
	case strings.Contains(line, " get secret "+strings.Join(secSealSecrets, " ")+" --ignore-not-found -o name"):
		return []byte(f.secrets), nil
	case strings.HasSuffix(line, " get jobs -o json"):
		if f.jobAnswer != "" {
			return []byte(f.jobAnswer), nil
		}
		return []byte(f.jobList()), nil
	case strings.HasSuffix(line, " bao status -address=https://127.0.0.1:8202 -format=json"):
		s := f.status
		if f.restartedPod {
			s = f.restarted
		}
		if strings.Contains(s, `"sealed":true`) {
			return []byte(s), errors.New("exit status 2")
		}
		return []byte(s), nil
	case strings.HasSuffix(line, " bao write -address=https://127.0.0.1:8202 -f "+secGenerateRoot):
		return []byte(`{"started":false}`), f.genRoot
	case strings.HasSuffix(line, " delete pod/openbao-0 --wait=false"):
		f.deletes = append(f.deletes, line)
		f.restartedPod = true
	case strings.Contains(line, " wait --for="):
		if !strings.Contains(line, " pod/openbao-0 --timeout=") {
			f.t.Errorf("a wait without its timeout: %s", line)
		}
		return nil, f.waitErr
	case strings.Contains(line, " get configmap openbao-seal-config "):
		return []byte(f.hcl), nil
	case strings.Contains(line, " get pod openbao-0 -o jsonpath={.spec.containers[?(@.name==\"openbao\")].args[0]}"):
		return []byte(f.args), nil
	case strings.Contains(line, " bao read -address=https://127.0.0.1:8202 secret/data/sec-g05-"):
		return nil, f.read
	case strings.HasSuffix(line, " logs openbao-0 -c openbao --since=60s"):
		return []byte(f.logs), nil
	default:
		f.t.Errorf("unexpected kubectl %s", line)
		return nil, errors.New("unexpected call")
	}
	return nil, nil
}

// sealRun runs c on two regions the way the runner does and returns the run.
func sealRun(t *testing.T, c Check, f *sealFake, want string) *runner {
	t.Helper()
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateRequired)}}, []Check{c}, cc, true)
	if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
		t.Errorf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
	}
	if strings.Join(f.created, " ") != strings.Join(f.deleted, " ") {
		t.Errorf("namespaces created %v, deleted %v", f.created, f.deleted)
	}
	return r
}

func TestSecSealPasses(t *testing.T) {
	f := newSealFake(t)
	// The Jobs of the chart: the children of its three CronJobs and the listener CA hook.
	f.jobs = "job.batch/openbao-backup-29405057\njob.batch/openbao-restore-drill-29405052\njob.batch/openbao-listener-ca-29405055\njob.batch/openbao-listener-ca\n"
	// The function tests of the store and of the secrets driver, which stay after they ran.
	f.jobObjects = []string{storeTestJob, driverTestJob}
	r := sealRun(t, secSealCheck{kubectl: f.kubectl}, f, "")
	if len(r.run.Steps) != 14 || len(f.created) != 2 || len(f.deletes) != 2 {
		t.Errorf("want 14 steps, two probe namespaces and one pod delete per region; got %d steps, %v, %v", len(r.run.Steps), f.created, f.deletes)
	}
	ids := map[string]bool{}
	for _, s := range r.run.Steps {
		if ids[s.ID] {
			t.Errorf("step %s is recorded twice", s.ID)
		}
		ids[s.ID] = true
	}
	if ev := r.run.Steps[1].Evidence; ev["own_mount"] != true {
		t.Errorf("the probe evidence must say whether the seal directory is a mount of its own: %v", ev)
	}
}

func TestSecSealFails(t *testing.T) {
	for name, c := range map[string]struct {
		change func(f *sealFake)
		want   string
	}{
		"key file readable": {func(f *sealFake) { f.probe = strings.Replace(f.probe, "400:", "440:", 1) }, "a key file is 440:100:1000:32, want 400:100:1000:32"},
		"key file of root":  {func(f *sealFake) { f.probe = strings.Replace(f.probe, ":100:1000:32", ":0:0:32", 1) }, "a key file is 400:0:0:32"},
		"short key":         {func(f *sealFake) { f.probe = strings.Replace(f.probe, ":32 ", ":31 ", 1) }, "a key file is 400:100:1000:31"},
		"no key file":       {func(f *sealFake) { f.probe = "seal_files=0 seal_dir=700:100:1000" }, "no key file openbao-seal-*.key"},
		"probe broke":       {func(f *sealFake) { f.probe = "" }, "the probe did not finish"},
		"unseal Secret":     {func(f *sealFake) { f.secrets = "secret/" + secSealSecrets[0] + "\n" }, "Secrets exist: secret/openbao-unseal-"},
		"a Job":             {func(f *sealFake) { f.jobs = "job.batch/openbao-backup-29405057\njob.batch/openbao-init\n" }, "Jobs exist in namespace openbao: job.batch/openbao-init"},
		"a manual Job":      {func(f *sealFake) { f.jobs = "job.batch/openbao-backup-manual\n" }, "Jobs exist in namespace openbao: job.batch/openbao-backup-manual"},
		"a manual CA Job":   {func(f *sealFake) { f.jobs = "job.batch/openbao-listener-ca-manual\n" }, "Jobs exist in namespace openbao: job.batch/openbao-listener-ca-manual"},
		"CA Job, no number": {func(f *sealFake) { f.jobs = "job.batch/openbao-listener-ca-\n" }, "Jobs exist in namespace openbao: job.batch/openbao-listener-ca-"},
		"a longer CA name":  {func(f *sealFake) { f.jobs = "job.batch/openbao-listener-ca-peer-29405055\n" }, "Jobs exist in namespace openbao: job.batch/openbao-listener-ca-peer-29405055"},
		"prefixed CA name":  {func(f *sealFake) { f.jobs = "job.batch/x-openbao-listener-ca\n" }, "Jobs exist in namespace openbao: job.batch/x-openbao-listener-ca"},
		"a bare backup Job": {func(f *sealFake) { f.jobs = "job.batch/openbao-listener-ca\njob.batch/openbao-backup\n" }, "Jobs exist in namespace openbao: job.batch/openbao-backup"},
		"function test without its label": {func(f *sealFake) {
			f.jobObjects = []string{driverTestJob, strings.Replace(storeTestJob, `,"catalyst.openova.io/function-test":"true"`, "", 1)}
		}, "Jobs exist in namespace openbao: job.batch/openbao-function-test"},
		"function-test label false": {func(f *sealFake) {
			f.jobObjects = []string{strings.Replace(storeTestJob, `function-test":"true"`, `function-test":"false"`, 1)}
		}, "Jobs exist in namespace openbao: job.batch/openbao-function-test"},
		"the label on an unknown Job": {func(f *sealFake) {
			f.jobObjects = []string{storeTestJob, functionJob("openbao-init", "bp-openbao", "openbao", "openbao-function-test-account", storeTestCA)}
		}, "Jobs exist in namespace openbao: job.batch/openbao-init"},
		"another release's function test": {func(f *sealFake) {
			f.jobObjects = []string{functionJob("x-function-test", "bp-x", "x", "eso-reader", driverTestCA)}
		}, "Jobs exist in namespace openbao: job.batch/x-function-test"},
		"function test as the store's account": {func(f *sealFake) {
			f.jobObjects = []string{functionJob("openbao-function-test", "bp-openbao", "openbao", "openbao", storeTestCA)}
		}, "Jobs exist in namespace openbao: job.batch/openbao-function-test"},
		"function test as the other's account": {func(f *sealFake) {
			f.jobObjects = []string{functionJob("secrets-store-csi-function-test", "bp-secrets-store-csi", "secrets-store-csi", "openbao-function-test-account", driverTestCA)}
		}, "Jobs exist in namespace openbao: job.batch/secrets-store-csi-function-test"},
		"no list of Jobs": {func(f *sealFake) { f.jobAnswer = `{"apiVersion":"v1","kind":"List","items":null}` }, "the answer for the Jobs of namespace openbao holds no list"},
		"shamir":          {func(f *sealFake) { f.status = strings.Replace(sealStatusOK, "static", "shamir", 1) }, `the seal type is "shamir"`},
		"sealed":          {func(f *sealFake) { f.status = strings.Replace(sealStatusOK, `"sealed":false`, `"sealed":true`, 1) }, "OpenBao is sealed"},
		"not initialised": {func(f *sealFake) {
			f.status = strings.Replace(sealStatusOK, `"initialized":true`, `"initialized":false`, 1)
		}, "OpenBao is not initialised"},
		"root attempt": {func(f *sealFake) { f.genRoot = nil }, "a token-free PUT sys/generate-"},
		"no answer":    {func(f *sealFake) { f.genRoot = errors.New("error dialing backend") }, "the attempt got no answer from OpenBao"},
		"slow restart": {func(f *sealFake) { f.waitErr = errors.New("timed out waiting for the condition") }, "timed out waiting for the condition"},
		"sealed after": {func(f *sealFake) { f.restarted = strings.Replace(sealStatusOK, `"sealed":false`, `"sealed":true`, 1) }, "the new pod is Ready but sealed"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSealFake(t)
			c.change(f)
			sealRun(t, secSealCheck{kubectl: f.kubectl}, f, c.want)
		})
	}
}

// TestSecFunctionTestPod changes the pod of a function test that has the right
// name, label and account: each change gives it more reach than its chart
// ships, and the check refuses the Job.
func TestSecFunctionTestPod(t *testing.T) {
	const box, tmp = `"containers":[{`, `{"name":"tmp","emptyDir":{}}`
	for name, c := range map[string]struct{ old, new string }{
		"a second container":        {box, box + `"name":"more"},{`},
		"an init container":         {box, `"initContainers":[{"name":"function-test"}],` + box},
		"another container name":    {`"name":"function-test","image"`, `"name":"other","image"`},
		"the seal directory":        {tmp, tmp + `,{"name":"seal","hostPath":{"path":"/var/lib/catalyst/seal","type":""}}`},
		"a host path for tmp":       {tmp, `{"name":"tmp","hostPath":{"path":"/var/lib/catalyst/seal"}}`},
		"another Secret":            {`"secretName":"openbao-listener-tls"`, `"secretName":"openbao-static-seal"`},
		"the listener's key":        {`{"key":"ca.crt","path":"ca.crt"}`, `{"key":"ca.crt","path":"ca.crt"},{"key":"tls.key","path":"tls.key"}`},
		"every key of the Secret":   {`"items":[{"key":"ca.crt","path":"ca.crt"}],`, ``},
		"one more Secret":           {tmp, tmp + `,{"name":"x","secret":{"secretName":"openbao-listener-tls"}}`},
		"a variable from a Secret":  {`{"name":"HOME","value":"/tmp"}`, `{"name":"HOME","valueFrom":{"secretKeyRef":{"name":"x","key":"y"}}}`},
		"all variables of a Secret": {`"env":[`, `"envFrom":[{"secretRef":{"name":"x"}}],"env":[`},
		"privileged":                {`"runAsNonRoot":true`, `"runAsNonRoot":true,"privileged":true`},
		"root":                      {`"runAsUser":1001`, `"runAsUser":0`},
		"a capability":              {`"drop":["ALL"]`, `"drop":["ALL"],"add":["SYS_ADMIN"]`},
		"a pod group":               {`"securityContext":{},`, `"securityContext":{"supplementalGroups":[1000]},`},
		"the host's network":        {box, `"hostNetwork":true,` + box},
		"the host's processes":      {box, `"hostPID":true,` + box},
		"the host's IPC":            {box, `"hostIPC":true,` + box},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.Count(storeTestJob, c.old) != 1 {
				t.Fatalf("the Job does not hold %s once", c.old)
			}
			f := newSealFake(t)
			f.jobObjects = []string{driverTestJob, strings.Replace(storeTestJob, c.old, c.new, 1)}
			sealRun(t, secSealCheck{kubectl: f.kubectl}, f, "Jobs exist in namespace openbao: job.batch/openbao-function-test")
		})
	}
}

// TestSecFunctionTestsAreTheCharts renders the function test of each chart
// with helm, under the release name of its kit slot, and holds secFunctionTests
// to it: a chart that changes the pod of its test is red here, not on an
// installation. Only the chart's values, its named templates and the test are
// copied, so no dependency is fetched; helm itself turns the Job into JSON.
func TestSecFunctionTestsAreTheCharts(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not on PATH")
	}
	for name, c := range map[string]struct {
		chart, release string
		set            []string
	}{
		"openbao-function-test":           {"../../../../../platform/openbao/chart", "openbao", []string{"--set", "seal.stanza=x", "--set", "selfInit.enabled=true"}},
		"secrets-store-csi-function-test": {"../../../../../platform/secrets-store-csi/chart", "secrets-store-csi", nil},
	} {
		t.Run(name, func(t *testing.T) {
			chart := t.TempDir()
			for dir, from := range map[string]string{"templates": c.chart, "charts/kube-access-lib/templates": "../../../../../platform/kube-access-lib/chart"} {
				tpls, _ := filepath.Glob(filepath.Join(from, "templates", "*.tpl"))
				for _, tpl := range tpls {
					copyInto(t, tpl, filepath.Join(chart, dir, filepath.Base(tpl)))
				}
			}
			copyInto(t, "../../../../../platform/kube-access-lib/chart/Chart.yaml", filepath.Join(chart, "charts/kube-access-lib/Chart.yaml"))
			copyInto(t, filepath.Join(c.chart, "values.yaml"), filepath.Join(chart, "values.yaml"))
			copyInto(t, filepath.Join(c.chart, "templates/tests/function-test.yaml"), filepath.Join(chart, "templates/tests/function-test.yaml"))
			for file, text := range map[string]string{
				"Chart.yaml": "apiVersion: v2\nname: function-test\nversion: 0.0.1\n",
				"templates/job.yaml": `{{ range splitList "\n---\n" (include (print .Template.BasePath "/tests/function-test.yaml") .) }}{{ $o := fromYaml . }}{{ if eq (toString $o.kind) "Job" }}
{{ toJson $o }}
{{ end }}{{ end }}`,
			} {
				if err := os.WriteFile(filepath.Join(chart, file), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, err := exec.Command(helm, append([]string{"template", c.release, chart, "--namespace", "openbao", "--show-only", "templates/job.yaml"}, c.set...)...).CombinedOutput() //nolint:gosec // G204: the helm of PATH, with arguments of the test
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, out)
			}
			jobs := []kube.Object{}
			for _, line := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(line, "{") {
					var job kube.Object
					if err := json.Unmarshal([]byte(line), &job); err != nil {
						t.Fatal(err)
					}
					jobs = append(jobs, job)
				}
			}
			if len(jobs) != 1 || jobs[0].Name() != name || jobs[0].Namespace() != secBaoNS {
				t.Fatalf("want the one Job %s in namespace %s, got\n%s", name, secBaoNS, out)
			}
			if got, want := secPodFacts(jobs[0]), secFunctionTests[name]; !slices.Equal(got, want) {
				t.Errorf("the chart renders a pod with\n  %s\nand secFunctionTests holds\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
			}
			if !secIsFunctionTest(jobs[0]) {
				t.Errorf("the check refuses the Job the chart renders, labels %v", jobs[0].Get("metadata", "labels"))
			}
		})
	}
}

func copyInto(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from) //nolint:gosec // G304: a file of the checkout
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSecSealScript(t *testing.T) {
	root := t.TempDir()
	hostFile(t, root, "var/lib/catalyst/seal/openbao-seal-3f9a1c0b7d2e4a61.key", 0o400, make([]byte, 32))
	hostFile(t, root, "var/lib/catalyst/seal/README", 0o644, nil)
	cmd := exec.Command("sh")
	cmd.Args = append(cmd.Args, "-s", "--", root, "seal")
	cmd.Stdin = strings.NewReader(secSealScript)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	v, ev := parseProbe(out), Evidence{}
	owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	if got := v["seal_file"]; len(got) != 1 || got[0] != "400:"+owner+":32" || v.one("seal_files") != "1" || v.one("seal_dir") != "750:"+owner {
		t.Errorf("the script printed %q", out)
	}
	if err := judgeSeal(v, ev); (err == nil) != (owner == "100:1000") {
		t.Errorf("judged %v for owner %s", err, owner)
	}
}

func TestSecAudit(t *testing.T) {
	const run = "20261120T032425Z-ab12"
	path := "secret/data/sec-g05-" + strings.ToLower(run)
	for name, c := range map[string]struct {
		change func(f *sealFake)
		want   string
	}{
		"audited":            {func(f *sealFake) {}, ""},
		"not in the log":     {func(f *sealFake) { f.logs = "2026-11-20T03:24:25Z [INFO] core: vault is unsealed\n" }, "no audit response of " + path},
		"only the request":   {func(f *sealFake) { f.logs = strings.ReplaceAll(f.logs, `"type":"response"`, `"type":"request"`) }, "no audit response of " + path},
		"read answered":      {func(f *sealFake) { f.read = nil }, "a token-free read of " + path + " was answered"},
		"no answer":          {func(f *sealFake) { f.read = errors.New("container not found") }, "got no 403 from OpenBao"},
		"no device declared": {func(f *sealFake) { f.hcl = "" }, "declares no file audit device stdout/"},
		"to a file": {func(f *sealFake) {
			f.hcl = strings.Replace(f.hcl, `file_path = "stdout"`, `file_path = "/openbao/audit.log"`, 1)
		}, "declares no file audit device stdout/"},
		"not loaded": {func(f *sealFake) { f.args = "bao server -config=/tmp/storageconfig.hcl" }, "the server does not load /openbao/userconfig/openbao-seal-config/"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSealFake(t)
			f.logs = "2026-11-20T03:24:24Z [INFO] core: post-unseal setup complete\n" + auditOf("secret/data/other", "x-1") + "\n" + auditOf(path, "f0d33990-4a80") + "\n"
			c.change(f)
			r := sealRun(t, secAuditCheck{kubectl: f.kubectl, run: func() string { return run }}, f, c.want)
			if len(r.run.Steps) != 4 {
				t.Errorf("want 2 steps per region, got %d", len(r.run.Steps))
			}
			if ev := r.run.Steps[1].Evidence; c.want == "" && ev["request_id"] != "f0d33990-4a80" {
				t.Errorf("the request identifier of the audit line is not recorded: %v", ev)
			}
		})
	}
}

func TestSecSealRegistered(t *testing.T) {
	seal, isSeal := registry[secSealID].(secSealCheck)
	audit, isAudit := registry[secAuditID].(secAuditCheck)
	if !isSeal || !isAudit || seal.kubectl == nil || audit.kubectl == nil || audit.run == nil || audit.run() == "" {
		t.Errorf("the registry must hold %s and %s, each with kube.Region.Run", secSealID, secAuditID)
	}
}

// baoTLS refuses a script for the OpenBao server pod that does not begin by
// naming the TLS listener: the pod's own BAO_ADDR is https on the plain 8200.
func baoTLS(script string) error {
	if !strings.HasPrefix(script, "export BAO_ADDR=https://127.0.0.1:8202\n") {
		return errors.New("http: server gave HTTP response to HTTPS client")
	}
	return nil
}

func wantBaoTLS(t *testing.T, script string) {
	t.Helper()
	if err := baoTLS(script); err != nil {
		t.Errorf("a script in the OpenBao pod does not speak to the TLS listener: %v", err)
	}
}
