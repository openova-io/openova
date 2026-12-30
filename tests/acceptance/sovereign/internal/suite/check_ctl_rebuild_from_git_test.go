package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	rebuildBkt   = "https://obs.example.test/bkt/"
	rebuildPage1 = rebuildBkt + "?list-type=2&prefix=git%2F"
	rebuildPage2 = rebuildPage1 + "&start-after=git%2Facme%2Fsite%2FREADME"
	rebuildHRs   = "helmreleases.helm.toolkit.fluxcd.io"
	rebuildKSs   = "kustomizations.kustomize.toolkit.fluxcd.io"
	rebuildGits  = "gitrepositories.source.toolkit.fluxcd.io"
	rebuildApply = "system:serviceaccount:flux-system:intent-applier"
	rebuildGitea = "http://gitea-http.gitea.svc.cluster.local:3000" // the GITEA_URL of the bundle CronJob

	rebuildSyncKs = `{"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization", "metadata": {"name": "flux-system", "namespace": "flux-system"},
  "spec": {"interval": "10m", "path": "./clusters/t/root", "prune": true, "sourceRef": {"kind": "GitRepository", "name": "flux-system"}}}
`
	rebuildIntentKs = `{"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization", "metadata": {"name": "intent", "namespace": "flux-system"},
  "spec": {"interval": "10m", "path": "./clusters/t/intent", "prune": true, "targetNamespace": "apps", "serviceAccountName": "intent-applier",
    "sourceRef": {"kind": "GitRepository", "name": "flux-system"},
    "postBuild": {"substitute": {"DOMAIN": "t07.omani.works"},
      "substituteFrom": [{"kind": "ConfigMap", "name": "cluster-vars"}, {"kind": "ConfigMap", "name": "optional-vars", "optional": true}]}}}
`
	rebuildBindings = `[
  {"metadata": {"name": "intent-lock-enforce", "labels": {"catalyst.openova.io/intent-lock-stage": "enforce"}},
   "spec": {"validationActions": ["Deny"], "matchResources": {"resourceRules": [
     {"apiGroups": ["helm.toolkit.fluxcd.io"], "resources": ["helmreleases", "helmreleases/status"]},
     {"apiGroups": ["kustomize.toolkit.fluxcd.io"], "resources": ["kustomizations"]}]}}},
  {"metadata": {"name": "intent-lock-audit", "labels": {"catalyst.openova.io/intent-lock-stage": "audit"}},
   "spec": {"validationActions": ["Audit", "Warn"], "matchResources": {"resourceRules": [
     {"apiGroups": [""], "resources": ["namespaces"]}, {"apiGroups": ["example.io"], "resources": ["widgets"]}]}}}]`
	rebuildAPIResources = `helmreleases      hr        helm.toolkit.fluxcd.io/v2        true    HelmRelease
kustomizations    ks        kustomize.toolkit.fluxcd.io/v1   true    Kustomization
gitrepositories   gitrepo   source.toolkit.fluxcd.io/v1      true    GitRepository
namespaces        ns        v1                               false   Namespace
configmaps        cm        v1                               true    ConfigMap
`
)

var rebuildFakeSplit = regexp.MustCompile(`(?m)^---[ \t]*$`)

// rebuildFiles is the content of repository openova/fleet: the root
// Kustomization applies clusters/t/root, which holds the Kustomization intent
// of clusters/t/intent. values.yaml holds no locked kind, README.md is no
// manifest, and intent-other is under no path. clusters/t/intent/extra holds a
// kustomization.yaml: the container build builds it, with the restrictor
// LoadRestrictionsNone once the default refuses it (OUTSIDE), and keeps the
// HelmRelease of the build, not its ConfigMap.
func rebuildFiles() map[string]string {
	return map[string]string{
		"clusters/t/intent/extra/kustomization.yaml": "resources: [hr.yaml, cm.yaml]\n",
		"clusters/t/intent/extra/OUTSIDE":            "",
		"clusters/t/intent/extra/hr.yaml":            "apiVersion: \"helm.toolkit.fluxcd.io/v2\"\nkind: HelmRelease\nmetadata: {\"name\": \"built\"}\nspec: {\"chart\": \"built\", \"values\": {\"zone\": \"${ZONE}\"}}\n",
		"clusters/t/intent/extra/cm.yaml":            "apiVersion: v1\nkind: ConfigMap\nmetadata: {\"name\": \"built-values\"}\ndata: {\"a\": \"b\"}\n",
		"clusters/t/root/namespace.yaml":             `{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "apps"}}` + "\n",
		"clusters/t/root/sync.yaml":                  rebuildSyncKs,
		"clusters/t/root/intent.yaml":                rebuildIntentKs,
		"clusters/t/intent/app.yaml": `{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": {"name": "app"},
  "spec": {"chart": "app", "values": {"host": "app.${DOMAIN}", "zone": "${ZONE}", "tier": "${TIER:-gold}", "keep": "$${KEEP}"}}}
`,
		"clusters/t/intent/web.yaml": `{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": {"name": "web", "namespace": "other"},
  "spec": {"chart": "web", "values": {"zone": "${ZONE}"}}}
---
{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "web-values"}, "data": {"a": "b"}}
---
{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
  "metadata": {"name": "raw", "annotations": {"kustomize.toolkit.fluxcd.io/substitute": "disabled"}},
  "spec": {"chart": "raw", "values": {"text": "${KEEP_RAW}"}}}
`,
		"clusters/t/intent/values.yaml":      `{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "values"}, "data": {"k": "v"}}` + "\n",
		"clusters/t/intent/README.md":        "kind: HelmRelease\n",
		"clusters/t/intent-other/stray.yaml": `{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": {"name": "stray"}, "spec": {"chart": "stray"}}` + "\n",
	}
}

// rebuildFleet commits the stray file, then all files, and bundles both
// commits. It returns the bundle, the head and the first commit.
func rebuildFleet(t *testing.T, files map[string]string) (bundle []byte, head, first string) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git")
		cmd.Args = append(append(cmd.Args, "-C", dir, "-c", "user.name=drill", "-c", "user.email=drill@example.test", "-c", "init.defaultBranch=main"), args...)
		cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path string) {
		p := filepath.Join(dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(files[path]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	const stray = "clusters/t/intent-other/stray.yaml"
	if _, ok := files[stray]; ok {
		write(stray)
	}
	git("add", "-A")
	git("commit", "-q", "--allow-empty", "-m", "one")
	first = git("rev-parse", "HEAD")
	for path := range files {
		write(path)
	}
	git("add", "-A")
	git("commit", "-q", "--allow-empty", "-m", "two")
	head = git("rev-parse", "HEAD")
	git("bundle", "create", "-q", filepath.Join(dir, "b.bundle"), "--all")
	bundle, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "b.bundle")))
	if err != nil {
		t.Fatal(err)
	}
	return bundle, head, first
}

// rebuildFake answers kubectl for check CTL-G08: region-b runs the bundle
// CronJob. Its create of the drill Pod runs the real drill script against the
// fake bucket and the git of the host; its dry runs echo the objects with the
// defaults an API server adds.
type rebuildFake struct {
	t                *testing.T
	bucket           *fakeBucket
	cronJobs         string
	bindings         string
	apiResources     string
	lists            map[string][]any  // the live objects, by resource
	configMaps       map[string]string // by <namespace>/<name>
	created, deleted []string
	secret           kube.Object
	logs, buildLogs  []byte // the logs of the containers restore and build
	exit, buildExit  int
	editLogs         func([]byte) []byte
	editBuild        func([]byte) []byte
	buildStop        int                 // the exit code the container build ends with in place of its own
	identities       map[string]string   // the identity of each server dry run, by <namespace>/<name>
	helmReleases     map[string][]string // the "<version> <status>" of each release Secret, by <namespace>/<name>
	fail             map[string]string   // the error of a kubectl line that fails, by line
	want, kinds      string
	pathFirst        string // a folder the container restore finds its commands in first
}

func (f *rebuildFake) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	if msg, ok := f.fail[line]; ok {
		return nil, errors.New(msg)
	}
	switch {
	case line == "-n gitea get cronjobs -l catalyst.openova.io/component=git-bundle -o json":
		if r.ID == "region-b" {
			return []byte(f.cronJobs), nil
		}
		return []byte(`{"items": []}`), nil
	case r.ID != "region-b":
		return nil, errors.New("unexpected kubectl in " + r.ID + ": " + line)
	case line == "-n gitea get secret object-storage -o json":
		return []byte(restoreSecretJSON()), nil
	case len(args) == 3 && args[0] == "create" && args[1] == "namespace":
		f.created = append(f.created, args[2])
		return nil, nil
	case len(args) > 2 && args[0] == "delete" && args[1] == "namespace":
		f.deleted = append(f.deleted, args[2])
		return nil, nil
	case line == "get validatingadmissionpolicybindings.admissionregistration.k8s.io -l catalyst.openova.io/intent-lock-stage -o json":
		return []byte(`{"items": ` + f.bindings + `}`), nil
	case line == "api-resources --no-headers":
		return []byte(f.apiResources), nil
	case len(args) == 5 && args[0] == "get" && args[2] == "-A" && line == "get "+args[1]+" -A -o json":
		items, ok := f.lists[args[1]]
		if !ok {
			return nil, errors.New("error: the server doesn't have a resource type " + args[1])
		}
		return json.Marshal(map[string]any{"items": items})
	case line == "create --dry-run=client -o json -f -":
		return f.clientDryRun(stdin)
	case strings.HasPrefix(args[0], "--as=") && strings.Join(args[1:], " ") == "create --dry-run=server -o json -f -":
		return f.serverDryRun(strings.TrimPrefix(args[0], "--as="), stdin)
	case len(args) == 6 && line == "get "+args[1]+" "+args[2]+" --ignore-not-found -o json":
		for _, item := range f.lists[args[1]] {
			if o, _ := item.(map[string]any); kube.Object(o).Namespace() == "" && kube.Object(o).Name() == args[2] {
				return json.Marshal(o)
			}
		}
		return nil, nil
	case len(args) < 3 || args[0] != "-n":
		return nil, errors.New("unexpected kubectl " + line)
	}
	ns, rest := args[1], strings.Join(args[2:], " ")
	switch {
	case len(args) == 8 && rest == "get configmap "+args[4]+" --ignore-not-found -o json":
		return []byte(f.configMaps[ns+"/"+args[4]]), nil
	case len(args) == 8 && rest == "get "+args[3]+" "+args[4]+" --ignore-not-found -o json":
		for _, item := range f.lists[args[3]] {
			if o, _ := item.(map[string]any); kube.Object(o).Namespace() == ns && kube.Object(o).Name() == args[4] {
				return json.Marshal(o)
			}
		}
		return nil, nil
	case len(args) == 9 && rest == "get secrets -l "+args[5]+" -o custom-columns=VERSION:.metadata.labels.version,STATUS:.metadata.labels.status --no-headers":
		name, ok := strings.CutPrefix(args[5], "owner=helm,name=")
		if !ok || strings.Contains(name, ",") {
			return nil, errors.New("unexpected selector " + args[5])
		}
		var out string
		for _, rec := range f.helmReleases[ns+"/"+name] {
			out += rec + "\n"
		}
		return []byte(out), nil
	case rest == "create -f -":
		var o kube.Object
		body, _ := io.ReadAll(stdin)
		if err := json.Unmarshal(body, &o); err != nil || o.Namespace() != ns {
			f.t.Fatalf("create -f - got an object outside its namespace %s: %s", ns, body)
		}
		if o.Str("kind") == "Secret" {
			f.secret = o
			return nil, nil
		}
		f.runPod(o, body)
		return nil, nil
	case rest == "get pod "+rebuildPod+" -o json":
		// Kubernetes starts the container build only once the init container
		// restore has ended with 0.
		phase, build := "Succeeded", fmt.Sprintf(`{"terminated": {"exitCode": %d}}`, f.buildExit)
		if f.exit != 0 {
			build = `{"waiting": {"reason": "PodInitializing"}}`
		}
		if f.exit != 0 || f.buildExit != 0 {
			phase = "Failed"
		}
		return []byte(fmt.Sprintf(`{"status": {"phase": %q, "initContainerStatuses": [{"name": "restore", "state": {"terminated": {"exitCode": %d}}}],
		  "containerStatuses": [{"name": "build", "state": %s}]}}`, phase, f.exit, build)), nil
	case rest == "logs "+rebuildPod+" -c restore":
		return f.logs, nil
	case rest == "logs "+rebuildPod+" -c build" && f.exit == 0:
		return f.buildLogs, nil
	}
	return nil, errors.New("unexpected kubectl " + line)
}

// clientDryRun reads the documents of stdin as kubectl create does: one
// object prints as itself, more as a List. A document is JSON, or YAML of
// top-level keys whose values are JSON or plain words (the files a build
// reads).
func (f *rebuildFake) clientDryRun(stdin io.Reader) ([]byte, error) {
	body, _ := io.ReadAll(stdin)
	items := []any{}
	for _, doc := range rebuildFakeSplit.Split(string(body), -1) {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var o map[string]any
		if err := json.Unmarshal([]byte(doc), &o); err != nil {
			o = map[string]any{}
			for _, line := range strings.Split(strings.TrimSpace(doc), "\n") {
				k, value, ok := strings.Cut(line, ": ")
				if !ok || strings.HasPrefix(k, " ") {
					return nil, fmt.Errorf("error: error parsing STDIN: %v", err)
				}
				var x any
				if json.Unmarshal([]byte(value), &x) != nil {
					x = value
				}
				o[k] = x
			}
		}
		if kube.Object(o).Name() == "" {
			return nil, errors.New("error: resource name may not be empty")
		}
		items = append(items, o)
	}
	if len(items) == 1 {
		return json.Marshal(items[0])
	}
	return json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
}

// serverDryRun records the identity of the dry run and echoes the object with
// the defaults of the API server: a Namespace gets its finalizer, a spec gets
// suspend: false.
func (f *rebuildFake) serverDryRun(identity string, stdin io.Reader) ([]byte, error) {
	body, _ := io.ReadAll(stdin)
	var o kube.Object
	if err := json.Unmarshal(body, &o); err != nil {
		return nil, err
	}
	labels := rebuildLabels(o)
	if !strings.HasSuffix(o.Name(), "-rebuilt") || labels[rebuildKsName] == "" || labels[rebuildKsNS] == "" {
		f.t.Errorf("the server dry run got %s: want <name>-rebuilt labelled with its Kustomization", body)
	}
	if (o.Str("kind") == "Namespace") != (o.Namespace() == "") {
		f.t.Errorf("the server dry run got %s: want a namespace on every namespaced object and none on a Namespace", body)
	}
	f.identities[o.Namespace()+"/"+strings.TrimSuffix(o.Name(), "-rebuilt")] = identity
	spec, ok := o["spec"].(map[string]any)
	switch {
	case !ok && o.Str("kind") == "Namespace":
		o["spec"] = map[string]any{"finalizers": []any{"kubernetes"}}
	case ok:
		if _, set := spec["suspend"]; !set {
			spec["suspend"] = false
		}
	}
	return json.Marshal(o)
}

// rebuildStubKubectl stands in for kubectl kustomize in the container build:
// it prints the YAML files of the folder, fails with the text of a file FAIL,
// and refuses a folder with a file OUTSIDE unless the restrictor is
// LoadRestrictionsNone, as kustomize refuses a file outside the folder.
const rebuildStubKubectl = `#!/bin/sh
[ "$1" = kustomize ] || { echo "unexpected kubectl $*" >&2; exit 2; }
shift
none=0
if [ "$1" = --load-restrictor ] && [ "$2" = LoadRestrictionsNone ]; then none=1; shift 2; fi
if [ -f "$1/FAIL" ]; then cat "$1/FAIL" >&2; exit 1; fi
if [ -f "$1/OUTSIDE" ] && [ $none = 0 ]; then echo "Error: security; file '$1/../x.yaml' is not in or below '$1'" >&2; exit 1; fi
for f in "$1"/*.yaml "$1"/*.yml; do
	case ${f##*/} in kustomization.yaml | kustomization.yml) continue ;; esac
	[ -f "$f" ] || continue
	echo ---
	cat "$f"
done
`

// runPod checks the drill Pod and runs its two containers: the init
// container restore with the copied Secret, then, if it ended with 0, the
// container build with a stub kubectl.
func (f *rebuildFake) runPod(p kube.Object, body []byte) {
	inits, containers := p.Objects("spec", "initContainers"), p.Objects("spec", "containers")
	if p.Str("kind") != "Pod" || p.Name() != rebuildPod || len(inits) != 1 || inits[0].Str("name") != "restore" ||
		inits[0].Str("image") != "harbor.openova.io/proxy-dockerhub/gitea/gitea:1.22.3-rootless" || inits[0].Int("securityContext", "runAsUser") != 1000 {
		f.t.Fatalf("the drill Pod %s does not run the init container restore with the CronJob's image as user 1000: %s", rebuildPod, body)
	}
	if len(containers) != 1 || containers[0].Str("name") != "build" || containers[0].Str("image") != rebuildBuildImage ||
		containers[0].Int("securityContext", "runAsUser") != 1000 {
		f.t.Fatalf("the drill Pod %s does not run the container build with the kit's image as user 1000: %s", rebuildPod, body)
	}
	if mounts := containers[0].Objects("volumeMounts"); len(mounts) != 1 || mounts[0].Str("mountPath") != "/tmp" {
		f.t.Errorf("the container build mounts %v: want the work folder alone, never the copied Secret", mounts)
	}
	if strings.Contains(string(body), restoreFixtureSecret) {
		f.t.Errorf("the drill Pod carries the secret key: %s", body)
	}
	if vols := p.Objects("spec", "volumes"); len(vols) == 0 || vols[0].Str("secret", "secretName") != restoreBucketSecret {
		f.t.Errorf("the drill Pod does not mount the copied Secret %s: %s", restoreBucketSecret, body)
	}
	store, work := f.t.TempDir(), f.t.TempDir()
	data, _ := f.secret.Get("data").(map[string]any)
	for k, v := range data {
		s, _ := v.(string)
		value, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			f.t.Fatal(err)
		}
		hostFile(f.t, store, k, 0o600, value)
	}
	env := []string{}
	for _, e := range inits[0].Objects("env") {
		env = append(env, e.Str("name")+"="+e.Str("value"))
		switch e.Str("name") {
		case "WANT":
			f.want = e.Str("value")
		case "KINDS":
			f.kinds = e.Str("value")
		}
	}
	env = append(env, "HOME="+work, "GIT_CONFIG_NOSYSTEM=1")
	if f.pathFirst != "" {
		env = append(env, "PATH="+f.pathFirst+":"+f.bucket.bin+":"+os.Getenv("PATH"))
	}
	command, _ := inits[0].Get("command").([]any)
	f.logs, f.exit = runDrillScript(f.t, f.bucket, command, map[string]string{"/etc/object-storage": store, "/tmp": work}, env...)
	if f.editLogs != nil {
		f.logs = f.editLogs(f.logs)
	}
	if f.exit != 0 {
		return
	}
	stub := f.t.TempDir()
	hostFile(f.t, stub, "kubectl", 0o755, []byte(rebuildStubKubectl))
	env = []string{}
	for _, e := range containers[0].Objects("env") {
		env = append(env, e.Str("name")+"="+e.Str("value"))
	}
	env = append(env, "HOME="+work, "PATH="+stub+":"+os.Getenv("PATH"))
	command, _ = containers[0].Get("command").([]any)
	f.buildLogs, f.buildExit = runDrillScript(f.t, f.bucket, command, map[string]string{"/tmp": work}, env...)
	if f.editBuild != nil {
		f.buildLogs = f.editBuild(f.buildLogs)
	}
	if f.buildStop != 0 {
		f.buildExit = f.buildStop
	}
}

// rebuildScenario is one Sovereign of CTL-G08: the live objects of the
// writer region, the files of openova/fleet and a bucket whose listing has two
// pages, the newest bundle of openova/fleet on the second.
type rebuildScenario struct {
	fake        *rebuildFake
	files       map[string]string
	fleetBundle []byte
	head, first string
	siteBundle  []byte
	siteHead    string
	after       []func() // changes made once the bucket is served
}

func rebuildFrom(ks string) map[string]string {
	ns, name, _ := strings.Cut(ks, "/")
	return map[string]string{rebuildKsNS: ns, rebuildKsName: name}
}

func rebuildJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return m
}

func rebuildObj(t *testing.T, apiVersion, kind, ns, name string, labels map[string]string, spec string) any {
	meta := map[string]any{"name": name}
	if ns != "" {
		meta["namespace"] = ns
	}
	if len(labels) > 0 {
		l := map[string]any{}
		for k, v := range labels {
			l[k] = v
		}
		meta["labels"] = l
	}
	o := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
	if spec != "" {
		o["spec"] = rebuildJSON(t, spec)
	}
	return o
}

// rebuildLiveKs is the live Kustomization of a file: its spec with the
// default of the API server, applied by the root Kustomization.
func rebuildLiveKs(t *testing.T, content string) any {
	o := rebuildJSON(t, content)
	meta, _ := o["metadata"].(map[string]any)
	meta["labels"] = map[string]any{rebuildKsNS: "flux-system", rebuildKsName: "flux-system"}
	spec, _ := o["spec"].(map[string]any)
	spec["suspend"] = false
	return o
}

// rebuildIgnore sets spec.ignore of the live GitRepository flux-system.
func rebuildIgnore(t *testing.T, s *rebuildScenario, rules string) {
	spec, _ := s.live(t, rebuildGits, "flux-system")["spec"].(map[string]any)
	spec["ignore"] = rules
}

func newRebuildScenario(t *testing.T) *rebuildScenario {
	siteBundle, siteHead, _ := restoreGitRepo(t)
	hr, intent := "helm.toolkit.fluxcd.io/v2", rebuildFrom("flux-system/intent")
	f := &rebuildFake{t: t, bucket: newFakeBucket(t), cronJobs: restoreCronJob, bindings: rebuildBindings, apiResources: rebuildAPIResources,
		identities:   map[string]string{},
		helmReleases: map[string][]string{"flux-system/flux": {"1 superseded", "2 deployed"}},
		configMaps:   map[string]string{"flux-system/cluster-vars": `{"data": {"DOMAIN": "wrong", "ZONE": "z1"}}`},
		lists: map[string][]any{
			rebuildHRs: {
				// Crossplane writes spec.crossplane past Git: the digest leaves it out.
				rebuildObj(t, hr, "HelmRelease", "apps", "app", intent,
					`{"chart": "app", "values": {"host": "app.t07.omani.works", "zone": "z1", "tier": "gold", "keep": "${KEEP}"}, "suspend": false,
					  "crossplane": {"compositionRef": {"name": "c"}}}`),
				rebuildObj(t, hr, "HelmRelease", "apps", "web", intent, `{"chart": "web", "values": {"zone": "z1"}, "suspend": false}`),
				rebuildObj(t, hr, "HelmRelease", "apps", "raw", intent, `{"chart": "raw", "values": {"text": "${KEEP_RAW}"}, "suspend": false}`),
				rebuildObj(t, hr, "HelmRelease", "apps", "built", intent, `{"chart": "built", "values": {"zone": "z1"}, "suspend": false}`),
				rebuildObj(t, hr, "HelmRelease", "apps", "catalog-app", rebuildFrom("flux-system/catalog"), `{"chart": "c"}`),
				rebuildObj(t, hr, "HelmRelease", "apps", "chart-x", map[string]string{"helm.toolkit.fluxcd.io/name": "app", "helm.toolkit.fluxcd.io/namespace": "apps"}, `{"chart": "x"}`),
				map[string]any{"apiVersion": hr, "kind": "HelmRelease", "spec": map[string]any{"chart": "y"},
					"metadata": map[string]any{"name": "child", "namespace": "apps", "ownerReferences": []any{
						map[string]any{"apiVersion": hr, "kind": "HelmRelease", "name": "web", "uid": "u-web", "controller": true}}}},
			},
			rebuildKSs: {
				rebuildLiveKs(t, rebuildSyncKs),
				rebuildLiveKs(t, rebuildIntentKs),
				rebuildObj(t, "kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-system", "catalog", nil,
					`{"path": "./", "sourceRef": {"kind": "OCIRepository", "name": "catalog"}}`),
			},
			"namespaces": {
				rebuildObj(t, "v1", "Namespace", "", "apps", rebuildFrom("flux-system/flux-system"), `{"finalizers": ["kubernetes"]}`),
				map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "flux-system",
					"labels":      map[string]any{"app.kubernetes.io/managed-by": "Helm"},
					"annotations": map[string]any{"meta.helm.sh/release-name": "flux", "meta.helm.sh/release-namespace": "flux-system"}}},
				// Kubernetes makes these four itself: no Git holds them.
				map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "default"}},
				map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "kube-system"}},
				map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "kube-public"}},
				map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "kube-node-lease"}},
			},
			rebuildGits: {
				rebuildObj(t, "source.toolkit.fluxcd.io/v1", "GitRepository", "flux-system", "flux-system", nil,
					`{"url": "`+rebuildGitea+`/openova/fleet.git", "ref": {"branch": "main"}}`),
			},
		}}
	meta, _ := kube.Object(f.lists[rebuildHRs][1].(map[string]any))["metadata"].(map[string]any)
	meta["uid"] = "u-web"
	return &rebuildScenario{fake: f, files: rebuildFiles(), siteBundle: siteBundle, siteHead: siteHead}
}

// live is the live object name of resource.
func (s *rebuildScenario) live(t *testing.T, resource, name string) kube.Object {
	for _, item := range s.fake.lists[resource] {
		if o, _ := item.(map[string]any); kube.Object(o).Name() == name {
			return o
		}
	}
	t.Fatalf("no live %s %s", resource, name)
	return nil
}

func (s *rebuildScenario) fleetKey() string { return "git/openova/fleet/" + s.head + ".bundle" }

// run builds openova/fleet, serves the bucket, makes the changes of s.after
// and runs the check.
func (s *rebuildScenario) run(t *testing.T) *runner {
	s.fleetBundle, s.head, s.first = rebuildFleet(t, s.files)
	for _, item := range s.fake.lists[rebuildKSs] {
		if o, _ := item.(map[string]any); kube.Object(o).Name() != "catalog" {
			o["status"] = map[string]any{"lastAppliedRevision": "main@sha1:" + s.head}
		}
	}
	site := "git/acme/site/" + s.siteHead + ".bundle"
	b := s.fake.bucket
	b.serve(rebuildPage1, s3Listing(true, [2]string{site, "2026-11-30T11:00:00.000Z"}, [2]string{"git/acme/site/README", "2026-11-30T11:59:00.000Z"}))
	b.serve(rebuildPage2, s3Listing(false, [2]string{"git/openova/fleet/" + s.first + ".bundle", "2026-11-30T11:30:00.000Z"}, [2]string{s.fleetKey(), "2026-11-30T11:45:00.000Z"}))
	b.serve(rebuildBkt+site, s.siteBundle)
	b.serve(rebuildBkt+s.fleetKey(), s.fleetBundle)
	for _, change := range s.after {
		change()
	}
	c := rebuildCheck{kubectl: s.fake.kubectl, wait: restoreWaits{ready: time.Second, every: time.Millisecond, gone: time.Minute}}
	return runCheck(t, "rebuild-from-git", c, &CheckContext{})
}

// rebuildTwice prints the first line of the drill log that starts with prefix
// twice.
func rebuildTwice(prefix string) func([]byte) []byte {
	return func(logs []byte) []byte {
		lines := strings.Split(string(logs), "\n")
		for i, l := range lines {
			if strings.HasPrefix(l, prefix) {
				return []byte(strings.Join(append(lines[:i+1:i+1], lines[i:]...), "\n"))
			}
		}
		return logs
	}
}

// rebuildDropLine drops the first line of the drill log that starts with prefix.
func rebuildDropLine(prefix string) func([]byte) []byte {
	return func(logs []byte) []byte {
		lines := strings.Split(string(logs), "\n")
		for i, l := range lines {
			if strings.HasPrefix(l, prefix) {
				return []byte(strings.Join(append(lines[:i:i], lines[i+1:]...), "\n"))
			}
		}
		return logs
	}
}

// rebuildWord is the decoded last part of the first log line that starts with
// prefix, or "" without one.
func rebuildWord(logs []byte, prefix string) string {
	for _, l := range strings.Split(string(logs), "\n") {
		if rest, ok := strings.CutPrefix(l, prefix); ok {
			b, _ := base64.StdEncoding.DecodeString(rest)
			return string(b)
		}
	}
	return ""
}

func TestRebuildCheck_RebuildsTheLiveObjectsFromTheBundles(t *testing.T) {
	s := newRebuildScenario(t)
	r := s.run(t)
	if failed := failedSteps(r); r.run.Checks[0].Status != Pass || len(failed) != 0 || len(r.run.Steps) != 4 {
		t.Fatalf("want PASS in 4 steps, got %+v, %d steps and failed steps %q", r.run.Checks[0], len(r.run.Steps), failed)
	}
	ev := r.run.Steps[0].Evidence
	for k, want := range map[string]any{"live": 16, "from_git": 7, "catalogue": 2, "helm_owned": 2, "derived": 1, "kustomizations_from_git": 2,
		"cluster_made": 4, "unlabelled": 0, "git_host": "gitea-http.gitea.svc.cluster.local:3000",
		"bindings": "[audit=Audit+Warn enforce=Deny]", "unserved": "[widgets.example.io]",
		"locked_kinds": "[HelmRelease.helm.toolkit.fluxcd.io Kustomization.kustomize.toolkit.fluxcd.io Namespace.]"} {
		if got := ev[k]; got != want && fmt.Sprint(got) != want {
			t.Errorf("step 1 evidence %s = %v, want %v", k, got, want)
		}
	}
	ev = r.run.Steps[1].Evidence
	if restored := fmt.Sprint(ev["restored"]); restored != fmt.Sprint([]string{"acme/site@" + s.siteHead, "openova/fleet@" + s.head}) || ev["repositories"] != "2" ||
		ev["files"] != 6 || ev["builds"] != 1 || ev["buildFailed"] != 0 {
		t.Errorf("step 2 evidence %v: want both repositories restored at their heads, 5 files of locked kinds and the output of 1 build", ev)
	}
	// No ignore rule: Flux's default exclusions apply, and remove none of the
	// fleet's files.
	if ignore := fmt.Sprint(ev["ignore"]); ignore != "[GitRepository flux-system/flux-system (openova/fleet): Flux's default exclusions, 0 of 12 files removed]" {
		t.Errorf("step 2 ignore evidence %s: want the default exclusions of the fleet's GitRepository, 0 of its 12 files removed", ignore)
	}
	extra := base64.StdEncoding.EncodeToString([]byte("clusters/t/intent/extra"))
	if built := rebuildWord(s.fake.buildLogs, "built=flux-system/intent,"+extra+","); !strings.Contains(built, "kind: HelmRelease\n") || strings.Contains(built, "ConfigMap") {
		t.Errorf("the container build printed %q for clusters/t/intent/extra: want its HelmRelease alone", built)
	}
	wantWant := "flux-system/flux-system|openova/fleet|branch|main|clusters/t/root|\nflux-system/intent|openova/fleet|branch|main|clusters/t/intent|"
	if s.fake.want != wantWant || s.fake.kinds != `kind["']?[[:space:]]*:[[:space:]]*["']?(HelmRelease|Kustomization|Namespace)([^A-Za-z0-9]|$)` {
		t.Errorf("the drill Pod got WANT %q and KINDS %q", s.fake.want, s.fake.kinds)
	}
	ev = r.run.Steps[2].Evidence
	if ev["compared"] != 7 || ev["rebuilt"] != 7 || ev["difference_count"] != 0 || ev["snapshot_live"] != ev["snapshot_rebuilt"] || ev["snapshot_live"] == "" {
		t.Errorf("step 3 evidence %v: want 7 objects compared equal and equal snapshots", ev)
	}
	if revs := fmt.Sprint(ev["revisions"]); !strings.Contains(revs, "flux-system/intent restored="+s.head+" applied=main@sha1:"+s.head) {
		t.Errorf("step 3 revisions %s: want the restored and the applied revision of flux-system/intent", revs)
	}
	wantIDs := map[string]string{"apps/app": rebuildApply, "apps/web": rebuildApply, "apps/raw": rebuildApply, "apps/built": rebuildApply,
		"/apps": accG13Flux, "flux-system/flux-system": accG13Flux, "flux-system/intent": accG13Flux}
	if fmt.Sprint(s.fake.identities) != fmt.Sprint(wantIDs) {
		t.Errorf("server dry runs as %v, want %v", s.fake.identities, wantIDs)
	}
	if len(s.fake.created) != 1 || fmt.Sprint(s.fake.deleted) != fmt.Sprint(s.fake.created) || !strings.HasPrefix(s.fake.created[0], "ctl-g08-") {
		t.Errorf("namespaces created %q, deleted %q: want one ctl-g08-<run>, deleted", s.fake.created, s.fake.deleted)
	}
}

func TestRebuildCheck_Fails(t *testing.T) {
	ksSpec := func(t *testing.T, s *rebuildScenario) map[string]any {
		spec, _ := s.live(t, rebuildKSs, "intent")["spec"].(map[string]any)
		return spec
	}
	gitRef := func(t *testing.T, s *rebuildScenario, ref map[string]any) {
		spec, _ := s.live(t, rebuildGits, "flux-system")["spec"].(map[string]any)
		spec["ref"] = ref
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, s *rebuildScenario)
		step   int
		want   string
	}{
		{"a live spec that differs from Git", func(t *testing.T, s *rebuildScenario) {
			values, _ := s.live(t, rebuildHRs, "app").Get("spec", "values").(map[string]any)
			values["zone"] = "z2"
		}, 3, "HelmRelease.helm.toolkit.fluxcd.io/apps/app: the object rebuilt from Git differs from the live one"},
		{"a live object no Kustomization applies", func(t *testing.T, s *rebuildScenario) {
			meta, _ := s.live(t, rebuildHRs, "chart-x")["metadata"].(map[string]any)
			delete(meta, "labels")
		}, 3, "HelmRelease.helm.toolkit.fluxcd.io/apps/chart-x: no Git origin: no Kustomization applies it"},
		{"a file removed from Git", func(_ *testing.T, s *rebuildScenario) { delete(s.files, "clusters/t/intent/web.yaml") },
			3, "HelmRelease.helm.toolkit.fluxcd.io/apps/raw: live, but not in the restored Git"},
		{"an object only in Git", func(_ *testing.T, s *rebuildScenario) {
			s.files["clusters/t/intent/extra.yaml"] = `{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": {"name": "extra"}}`
		}, 3, "HelmRelease.helm.toolkit.fluxcd.io/apps/extra: only in Git, the live region lacks it"},
		{"an object twice in Git", func(_ *testing.T, s *rebuildScenario) {
			s.files["clusters/t/intent/dup.yaml"] = s.files["clusters/t/intent/app.yaml"]
		}, 3, "HelmRelease.helm.toolkit.fluxcd.io/apps/app: in Git of both flux-system/intent and flux-system/intent"},
		{"a live object applied by another Kustomization", func(t *testing.T, s *rebuildScenario) {
			meta, _ := s.live(t, rebuildHRs, "app")["metadata"].(map[string]any)
			meta["labels"] = map[string]any{rebuildKsNS: "flux-system", rebuildKsName: "flux-system"}
		}, 3, "apps/app: applied by flux-system/flux-system, but in Git of flux-system/intent"},
		{"a label that names no Kustomization", func(t *testing.T, s *rebuildScenario) {
			meta, _ := s.live(t, rebuildHRs, "chart-x")["metadata"].(map[string]any)
			meta["labels"] = map[string]any{rebuildKsNS: "flux-system", rebuildKsName: "gone"}
		}, 3, "its Kustomization flux-system/gone does not exist"},
		{"a Kustomization from a Bucket", func(t *testing.T, s *rebuildScenario) {
			s.fake.lists[rebuildKSs] = append(s.fake.lists[rebuildKSs], rebuildObj(t, "kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-system", "bucketed",
				rebuildFrom("flux-system/flux-system"), `{"path": "./", "sourceRef": {"kind": "Bucket", "name": "bucketed"}}`))
			meta, _ := s.live(t, rebuildHRs, "chart-x")["metadata"].(map[string]any)
			meta["labels"] = map[string]any{rebuildKsNS: "flux-system", rebuildKsName: "bucketed"}
		}, 3, "its Kustomization flux-system/bucketed applies from Bucket/flux-system/bucketed"},
		{"a ref that no bundle holds", func(t *testing.T, s *rebuildScenario) { gitRef(t, s, map[string]any{"branch": "release"}) },
			3, "Kustomization flux-system/intent: its revision is not in the restored bundles"},
		{"a repository that no bundle holds", func(t *testing.T, s *rebuildScenario) {
			spec, _ := s.live(t, rebuildGits, "flux-system")["spec"].(map[string]any)
			spec["url"] = rebuildGitea + "/openova/other.git"
		}, 3, "Kustomization flux-system/intent: its repository is not in the restored bundles"},
		{"a semver range", func(t *testing.T, s *rebuildScenario) { gitRef(t, s, map[string]any{"semver": ">=1.0.0"}) },
			3, "Kustomization flux-system/intent: its GitRepository follows a semver range"},
		{"no GitRepository", func(_ *testing.T, s *rebuildScenario) { s.fake.lists[rebuildGits] = []any{} },
			3, "Kustomization flux-system/flux-system: its GitRepository GitRepository/flux-system/flux-system does not exist"},
		{"patches on a Kustomization", func(t *testing.T, s *rebuildScenario) { ksSpec(t, s)["patches"] = []any{} },
			3, "Kustomization flux-system/intent: the drill does not rebuild what it sets spec.patches"},
		{"a postBuild from a Secret", func(t *testing.T, s *rebuildScenario) {
			pb, _ := ksSpec(t, s)["postBuild"].(map[string]any)
			pb["substituteFrom"] = append(pb["substituteFrom"].([]any), map[string]any{"kind": "Secret", "name": "vars"})
		}, 3, "the drill does not rebuild what its postBuild substitutes from the Secret vars"},
		{"a postBuild ConfigMap that does not exist", func(_ *testing.T, s *rebuildScenario) { delete(s.fake.configMaps, "flux-system/cluster-vars") },
			3, "Kustomization flux-system/intent: the ConfigMap cluster-vars of its postBuild does not exist"},
		{"a kustomization that does not build", func(_ *testing.T, s *rebuildScenario) {
			s.files["clusters/t/intent/extra/FAIL"] = "Error: accumulating resources: 'https://example.com/base': no network\n"
		}, 3, "Kustomization flux-system/intent: kustomize does not build clusters/t/intent/extra: Error: accumulating resources: 'https://example.com/base': no network"},
		{"a build the container build did not answer", func(_ *testing.T, s *rebuildScenario) { s.fake.editBuild = rebuildDropLine("built=") },
			2, "the container build did not answer the build flux-system/intent"},
		{"a build the restore asked for twice", func(_ *testing.T, s *rebuildScenario) { s.fake.editLogs = rebuildTwice("build=") },
			2, "the drill asked for the build flux-system/intent,"},
		{"a build answered twice", func(_ *testing.T, s *rebuildScenario) { s.fake.editBuild = rebuildTwice("built=") },
			2, ", which the restore asked for already"},
		{"restored trees left behind", func(_ *testing.T, s *rebuildScenario) { s.fake.editBuild = rebuildDropLine("trees=deleted") },
			2, "the container build did not delete the restored trees"},
		{"a container build that stops", func(_ *testing.T, s *rebuildScenario) {
			s.fake.editBuild = func([]byte) []byte { return []byte("error=no-builds\n") }
			s.fake.buildStop = 1
		}, 2, "the drill stopped with error=no-builds: "},
		// Flux leaves out what the ignore rules exclude: an object only in an
		// excluded file is lost, as Flux would lose it.
		{"a .sourceignore that excludes a file", func(_ *testing.T, s *rebuildScenario) { s.files[".sourceignore"] = "# no web\nweb.yaml\n" },
			3, "HelmRelease.helm.toolkit.fluxcd.io/apps/raw: live, but not in the restored Git"},
		{"a .sourceignore of a folder", func(_ *testing.T, s *rebuildScenario) { s.files["clusters/t/intent/.sourceignore"] = "web.yaml\n" },
			3, "HelmRelease.helm.toolkit.fluxcd.io/apps/web: live, but not in the restored Git"},
		{"spec.ignore that re-includes one folder", func(t *testing.T, s *rebuildScenario) { rebuildIgnore(t, s, "/*\n!/clusters/t/root\n") },
			3, "HelmRelease.helm.toolkit.fluxcd.io/apps/app: live, but not in the restored Git"},
		{"spec.ignore that removes the kustomization file of a path", func(t *testing.T, s *rebuildScenario) {
			s.files["clusters/t/root/kustomization.yaml"] = "resources: [namespace.yaml, sync.yaml, intent.yaml]\n"
			rebuildIgnore(t, s, "/clusters/t/root/kustomization.yaml\n")
		}, 3, "Kustomization flux-system/flux-system: the ignore rules of its GitRepository flux-system/flux-system (openova/fleet) remove the kustomization file of its path clusters/t/root"},
		{"ignore rules git refuses", func(t *testing.T, s *rebuildScenario) {
			gitPath, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			s.fake.pathFirst = t.TempDir()
			hostFile(t, s.fake.pathFirst, "git", 0o755, []byte("#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" != -i ] || exit 128; done\nexec "+gitPath+" \"$@\"\n"))
		}, 3, "Kustomization flux-system/intent: the drill could not apply the ignore rules of its GitRepository flux-system/flux-system (openova/fleet)"},
		{"a bundle that does not verify", func(_ *testing.T, s *rebuildScenario) {
			s.after = append(s.after, func() { s.fake.bucket.serve(rebuildBkt+s.fleetKey(), []byte("not a bundle")) })
		}, 3, "repository openova/fleet: its newest bundle does not verify or clone"},
		{"a bundle whose head is not the commit of its name", func(_ *testing.T, s *rebuildScenario) {
			s.after = append(s.after, func() {
				misnamed := "git/openova/fleet/" + s.first + ".bundle"
				s.fake.bucket.serve(rebuildPage2, s3Listing(false, [2]string{misnamed, "2026-11-30T11:50:00.000Z"}, [2]string{s.fleetKey(), "2026-11-30T11:45:00.000Z"}))
				s.fake.bucket.serve(rebuildBkt+misnamed, s.fleetBundle)
			})
		}, 3, "is not the commit"},
		{"a binding of every resource", func(_ *testing.T, s *rebuildScenario) {
			s.fake.bindings = strings.Replace(rebuildBindings, `"resources": ["kustomizations"]`, `"resources": ["*"]`, 1)
		}, 1, "matches every resource"},
		{"no binding", func(_ *testing.T, s *rebuildScenario) { s.fake.bindings = `[]` }, 1, "no kind is locked, nothing was measured"},
		{"no locked kind served", func(_ *testing.T, s *rebuildScenario) { s.fake.apiResources = "configmaps cm v1 true ConfigMap\n" },
			1, "serves none of the locked resources"},
		{"a locked kind with no object", func(_ *testing.T, s *rebuildScenario) {
			s.fake.apiResources = "widgets  wd  example.io/v1  true  Widget\n"
			s.fake.lists["widgets.example.io"] = []any{}
		}, 3, "no live object of a locked kind comes from Git: nothing was compared"},
		{"no bundle CronJob", func(_ *testing.T, s *rebuildScenario) { s.fake.cronJobs = `{"items": []}` }, 1, "nothing was measured"},
		{"a listing that fails", func(t *testing.T, s *rebuildScenario) {
			s.after = append(s.after, func() {
				if err := os.Remove(filepath.Join(s.fake.bucket.dir, fakeURLName(rebuildPage1))); err != nil {
					t.Fatal(err)
				}
			})
		}, 2, "the drill stopped with error=list-failed"},
		{"no bundle in the bucket", func(_ *testing.T, s *rebuildScenario) {
			s.after = append(s.after, func() {
				s.fake.bucket.serve(rebuildPage1, s3Listing(false, [2]string{"git/acme/site/README", "2026-11-30T11:59:00.000Z"}))
			})
		}, 2, "the drill stopped with error=no-bundle"},
		{"no bundle that verifies", func(_ *testing.T, s *rebuildScenario) {
			s.after = append(s.after, func() {
				s.fake.bucket.serve(rebuildBkt+s.fleetKey(), []byte("not a bundle"))
				s.fake.bucket.serve(rebuildBkt+"git/acme/site/"+s.siteHead+".bundle", []byte("not a bundle"))
			})
		}, 2, "no bundle of the bucket verifies and clones"},
		{"a log that lost a file", func(_ *testing.T, s *rebuildScenario) { s.fake.editLogs = rebuildDropLine("file=") }, 2, "its log lost lines"},
		{"a log that lost a revision", func(_ *testing.T, s *rebuildScenario) { s.fake.editLogs = rebuildDropLine("rev=") }, 2, "its log lost lines"},
		{"a scratch store left behind", func(_ *testing.T, s *rebuildScenario) { s.fake.editLogs = rebuildDropLine("scratch=deleted") },
			2, "the drill did not delete its scratch Git store"},
		{"a server dry run that is refused", func(_ *testing.T, s *rebuildScenario) {
			s.fake.fail = map[string]string{"--as=" + rebuildApply + " create --dry-run=server -o json -f -": "Error from server (Forbidden): denied"}
		}, 3, "HelmRelease.helm.toolkit.fluxcd.io/apps/app: the rebuild from Git cannot be created"},
		{"a manifest that cannot be read", func(_ *testing.T, s *rebuildScenario) {
			s.files["clusters/t/intent/bad.yaml"] = "{\"kind\": \"HelmRelease\", broken\n"
		}, 3, "clusters/t/intent/bad.yaml of flux-system/intent: "},
		{"an object in Git that the live object does not come from", func(_ *testing.T, s *rebuildScenario) {
			s.files["clusters/t/intent/chart-x.yaml"] = `{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": {"name": "chart-x"}, "spec": {"chart": "x"}}` + "\n"
		}, 3, "HelmRelease.helm.toolkit.fluxcd.io/apps/chart-x: in Git of flux-system/intent, but the live object does not come from it"},
		{"a namespace neither cluster-made nor in Git", func(t *testing.T, s *rebuildScenario) {
			s.fake.lists["namespaces"] = append(s.fake.lists["namespaces"], rebuildObj(t, "v1", "Namespace", "", "stray", nil, `{"finalizers": ["kubernetes"]}`))
		}, 3, "Namespace./-/stray: no Git origin: no Kustomization applies it"},
		{"a bootstrap namespace that differs from Git", func(t *testing.T, s *rebuildScenario) {
			s.fake.lists["namespaces"] = append(s.fake.lists["namespaces"], rebuildObj(t, "v1", "Namespace", "", "boot", nil, `{"finalizers": ["kubernetes", "x"]}`))
			s.files["clusters/t/root/boot.yaml"] = `{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "boot"}}` + "\n"
		}, 3, "Namespace./-/boot: the object rebuilt from Git differs from the live one"},
		{"a binding whose kinds cannot be determined", func(_ *testing.T, s *rebuildScenario) {
			s.fake.bindings = strings.Replace(strings.Replace(rebuildBindings, `{"apiGroups": [""], "resources": ["namespaces"]}, {"apiGroups": ["example.io"], "resources": ["widgets"]}`, "", 1),
				`"validationActions": ["Audit", "Warn"]`, `"policyName": "gone", "validationActions": ["Audit", "Warn"]`, 1)
		}, 3, "the binding intent-lock-audit: the kinds this binding locks cannot be determined"},
		{"a binding of every group", func(_ *testing.T, s *rebuildScenario) {
			s.fake.bindings = strings.Replace(rebuildBindings, `"apiGroups": ["kustomize.toolkit.fluxcd.io"]`, `"apiGroups": ["*"]`, 1)
		}, 1, "matches every resource"},
		{"a binding of a resource pattern", func(_ *testing.T, s *rebuildScenario) {
			s.fake.bindings = strings.Replace(rebuildBindings, `"resources": ["kustomizations"]`, `"resources": ["kustom*"]`, 1)
		}, 1, "matches every resource"},
		{"a log that lost a files count", func(_ *testing.T, s *rebuildScenario) { s.fake.editLogs = rebuildDropLine("files=") }, 2, "its log lost lines"},
		{"a GitRepository on another Git server", func(t *testing.T, s *rebuildScenario) {
			spec, _ := s.live(t, rebuildGits, "flux-system")["spec"].(map[string]any)
			spec["url"] = "https://gitea.t07.omani.works/openova/fleet.git"
		}, 3, "is not on the Git server gitea-http.gitea.svc.cluster.local:3000"},
		{"an applied revision of another commit in the long form", func(t *testing.T, s *rebuildScenario) {
			s.after = append(s.after, func() {
				s.live(t, rebuildKSs, "intent")["status"] = map[string]any{"lastAppliedRevision": "main@sha1:" + s.first}
			})
		}, 3, "Kustomization flux-system/intent: restored revision"},
		{"spec.crossplane keys Git states that differ", func(_ *testing.T, s *rebuildScenario) {
			s.files["clusters/t/intent/app.yaml"] = strings.Replace(s.files["clusters/t/intent/app.yaml"], `"spec": {"chart": "app",`,
				`"spec": {"crossplane": {"compositionRef": {"name": "other"}}, "chart": "app",`, 1)
		}, 3, "HelmRelease.helm.toolkit.fluxcd.io/apps/app: the object rebuilt from Git differs from the live one"},
		{"an unlabelled Kustomization not in Git", func(t *testing.T, s *rebuildScenario) {
			s.files["clusters/t/loose/cm.yaml"] = `{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "c"}, "data": {"a": "b"}}` + "\n"
			s.fake.lists[rebuildKSs] = append(s.fake.lists[rebuildKSs], rebuildObj(t, "kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-system", "loose", nil,
				`{"interval": "10m", "path": "./clusters/t/loose", "prune": true, "sourceRef": {"kind": "GitRepository", "name": "flux-system"}}`))
		}, 3, "Kustomization.kustomize.toolkit.fluxcd.io/flux-system/loose: no Git origin: no Kustomization applies it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRebuildScenario(t)
			tc.change(t, s)
			rebuildExpectFail(t, s, tc.step, tc.want)
		})
	}
}

// TestRebuildCheck_IgnoreRulesInOrder: the drill applies the ignore rules as
// Flux does. Each rule is matched alone and the last rule that matches a file
// decides: a negation or a re-include after a rule keeps what it names, the
// same before the rule keeps nothing, and an exclude after a re-include removes
// its file. A rule of a .sourceignore is anchored at its folder; Flux's default
// exclusions apply only when there is no rule; a rule holding shell text or a
// leading dash is a pattern, never a command or an option.
func TestRebuildCheck_IgnoreRulesInOrder(t *testing.T) {
	hr := func(name string) string {
		return "HelmRelease.helm.toolkit.fluxcd.io/apps/" + name + ": live, but not in the restored Git"
	}
	file := func(path, text string) func(*rebuildScenario) {
		return func(s *rebuildScenario) { s.files[path] = text }
	}
	move := func(from, to string) func(*rebuildScenario) {
		return func(s *rebuildScenario) { s.files[to] = s.files[from]; delete(s.files, from) }
	}
	for _, tc := range []struct {
		name, rules string
		change      func(*rebuildScenario)
		removed     string
		lost, kept  []string
	}{
		{"a negation after the rule", "/clusters/t/intent/*.yaml\n!/clusters/t/intent/app.yaml\n", nil,
			"2 rules, 2 of 12 files removed", []string{"web"}, []string{"app"}},
		{"a negation before the rule", "!/clusters/t/intent/app.yaml\n/clusters/t/intent/*.yaml\n", nil,
			"2 rules, 3 of 12 files removed", []string{"web", "app"}, nil},
		{"a re-include after /* keeps the files under it", "/*\n!/clusters/t/\n", nil,
			"2 rules, 0 of 12 files removed", nil, []string{"web", "app"}},
		{"a re-include before /* keeps nothing", "!/clusters/t/\n/*\n", nil,
			"2 rules, 12 of 12 files removed", []string{"web", "app"}, nil},
		{"an exclude after the re-include removes its file", "/*\n!/clusters/t/\n/clusters/t/intent/web.yaml\n", nil,
			"3 rules, 1 of 12 files removed", []string{"web"}, []string{"app"}},
		// Anchored at its folder: /web.yaml of clusters/t/intent is that file,
		// app.yaml of clusters/t/intent/extra is no file above that folder.
		{"a .sourceignore rule with a slash is anchored at its folder", "", file("clusters/t/intent/.sourceignore", "/web.yaml\n"),
			"1 rules, 1 of 13 files removed", []string{"web"}, []string{"app"}},
		{"a .sourceignore rule without a slash stays below its folder", "", file("clusters/t/intent/extra/.sourceignore", "app.yaml\n"),
			"1 rules, 0 of 13 files removed", nil, []string{"web", "app"}},
		// cloudbuild.yaml is a default exclusion at any depth.
		{"the default exclusions do not apply with a rule", "/nothing\n", move("clusters/t/intent/app.yaml", "clusters/t/intent/cloudbuild.yaml"),
			"1 rules, 0 of 12 files removed", nil, []string{"web", "app"}},
		{"the default exclusions apply without a rule", "", move("clusters/t/intent/app.yaml", "clusters/t/intent/cloudbuild.yaml"),
			"Flux's default exclusions, 1 of 12 files removed", []string{"app"}, []string{"web"}},
		// Read as shell text or split into words, the first four rules would
		// remove app.yaml or stop the drill; read as an option, the last two
		// would change git.
		{"a rule with shell text or a leading dash is a pattern",
			"/clusters/t/intent/$(echo app).yaml\n/clusters/t/intent/`echo app`.yaml\n/clusters/t/intent/app.yaml;false\n/clusters/t/intent/app.yaml *.yaml\n-web.yaml\n--others\n",
			move("clusters/t/intent/web.yaml", "clusters/t/intent/-web.yaml"),
			"6 rules, 1 of 12 files removed", []string{"web"}, []string{"app"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRebuildScenario(t)
			if tc.change != nil {
				tc.change(s)
			}
			if tc.rules != "" {
				rebuildIgnore(t, s, tc.rules)
			}
			var r *runner
			if len(tc.lost) == 0 {
				r = rebuildExpectPass(t, s)
			} else {
				r = rebuildExpectFail(t, s, 3, hr(tc.lost[0]))
			}
			diffs := fmt.Sprint(r.run.Steps[2].Evidence["differences"])
			for _, n := range tc.lost {
				if !strings.Contains(diffs, hr(n)) {
					t.Errorf("rules %q: differences %s, want %s lost", tc.rules, diffs, n)
				}
			}
			for _, n := range tc.kept {
				if strings.Contains(diffs, hr(n)) {
					t.Errorf("rules %q: differences %s, want %s kept", tc.rules, diffs, n)
				}
			}
			if ignore := fmt.Sprint(r.run.Steps[1].Evidence["ignore"]); ignore != "[GitRepository flux-system/flux-system (openova/fleet): "+tc.removed+"]" {
				t.Errorf("rules %q: step 2 ignore evidence %s, want %s", tc.rules, ignore, tc.removed)
			}
		})
	}
}

// TestRebuildCheck_AppliesTheTemplatesIgnoreRules: the GitRepository
// sovereign-region of the template reads the one repository of the regions and
// keeps, by spec.ignore, the folders of its three Kustomizations
// (sovereign-region, sovereign-intent, sovereign-dns-items). With the rules and
// the paths of the template, for a stand-in Sovereign t of region r1, the three
// paths still build and compare equal, and the files outside them are removed.
func TestRebuildCheck_AppliesTheTemplatesIgnoreRules(t *testing.T) {
	tpl := func(p string) string {
		b, err := os.ReadFile(filepath.Join("../../../../../clusters/_template", filepath.FromSlash(p)))
		if err != nil {
			t.Fatal(err)
		}
		return strings.NewReplacer("${SOVEREIGN_FQDN}", "t", "${SOVEREIGN_REGION_CANONICAL_LABEL}", "r1").Replace(string(b))
	}
	_, block, _ := strings.Cut(tpl("sovereign-region/base/gitrepository.yaml"), "  ignore: |\n")
	var rules strings.Builder
	for _, l := range strings.Split(block, "\n") {
		if !strings.HasPrefix(l, "    ") {
			break
		}
		rules.WriteString(strings.TrimSpace(l) + "\n")
	}
	pathOf := regexp.MustCompile(`(?m)^  path: \./(\S+)$`)
	var paths []string
	for _, f := range []string{"sovereign-region/base/region-kustomization.yaml", "sovereign-region/base/intent-kustomization.yaml", "root/multi-region-primary/dns-items.yaml"} {
		if m := pathOf.FindStringSubmatch(tpl(f)); m != nil {
			paths = append(paths, m[1])
		}
	}
	if fmt.Sprint(paths) != "[clusters/t/regions/r1 clusters/t/intent clusters/t/continuum/dns-items]" || !strings.HasPrefix(rules.String(), "/*\n") {
		t.Fatalf("the template's paths %q and ignore rules %q: want the three folders of the stand-in Sovereign and rules that start with /*", paths, rules.String())
	}
	region, intent, dns := paths[0], paths[1], paths[2]
	s := newRebuildScenario(t)
	if !strings.Contains(s.files["clusters/t/root/intent.yaml"], `"path": "./`+intent+`"`) {
		t.Fatalf("the fleet's Kustomization intent is not at %s", intent)
	}
	for _, f := range []string{"namespace.yaml", "sync.yaml", "intent.yaml"} {
		s.files[region+"/"+f] = strings.Replace(s.files["clusters/t/root/"+f], `"path": "./clusters/t/root"`, `"path": "./`+region+`"`, 1)
		delete(s.files, "clusters/t/root/"+f)
	}
	spec, _ := s.live(t, rebuildKSs, "flux-system")["spec"].(map[string]any)
	spec["path"] = "./" + region
	dnsKs := `{"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization", "metadata": {"name": "dns-items", "namespace": "flux-system"},
  "spec": {"interval": "10m", "path": "./` + dns + `", "prune": true, "sourceRef": {"kind": "GitRepository", "name": "flux-system"}}}
`
	s.files[region+"/dns-items.yaml"] = dnsKs
	s.files[dns+"/item.yaml"] = `{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": {"name": "dns-item", "namespace": "apps"}, "spec": {"chart": "dns"}}` + "\n"
	// Outside the three folders: removed with the stray file of intent-other.
	s.files["README.md"] = "kind: HelmRelease\n"
	s.files["clusters/t/regions/r2/sync.yaml"] = strings.Replace(rebuildSyncKs, "clusters/t/root", "clusters/t/regions/r2", 1)
	s.fake.lists[rebuildKSs] = append(s.fake.lists[rebuildKSs], rebuildLiveKs(t, dnsKs))
	s.fake.lists[rebuildHRs] = append(s.fake.lists[rebuildHRs], rebuildObj(t, "helm.toolkit.fluxcd.io/v2", "HelmRelease", "apps", "dns-item",
		rebuildFrom("flux-system/dns-items"), `{"chart": "dns", "suspend": false}`))
	rebuildIgnore(t, s, rules.String())
	r := rebuildExpectPass(t, s)
	if ignore := fmt.Sprint(r.run.Steps[1].Evidence["ignore"]); ignore != "[GitRepository flux-system/flux-system (openova/fleet): 4 rules, 3 of 16 files removed]" {
		t.Errorf("step 2 ignore evidence %s: want the template's 4 rules, removing the 3 files outside the three folders", ignore)
	}
	if ev := r.run.Steps[2].Evidence; ev["compared"] != 9 || ev["difference_count"] != 0 {
		t.Errorf("step 3 evidence %v: want 9 objects compared equal, the three Kustomizations and what their paths hold", ev)
	}
}

// rebuildExpectFail runs s and wants the check to fail in step with want: in
// the step error of step 1 or 2, in the differences of step 3.
func rebuildExpectFail(t *testing.T, s *rebuildScenario, step int, want string) *runner {
	t.Helper()
	r := s.run(t)
	failed := failedSteps(r)
	if r.run.Checks[0].Status != Fail || len(failed) != 1 {
		t.Fatalf("want FAIL in step %d with %q, got %+v and failed steps %q", step, want, r.run.Checks[0], failed)
	}
	created := 1
	switch step {
	case 1:
		created = 0
		if len(r.run.Steps) != 1 || !strings.Contains(failed[0], want) {
			t.Fatalf("want step 1 alone, failed with %q, got %d steps and %q", want, len(r.run.Steps), failed)
		}
	case 2:
		if len(r.run.Steps) != 4 || r.run.Steps[1].Status != Fail || r.run.Steps[2].Status != Skip || !strings.Contains(failed[0], want) {
			t.Fatalf("want step 2 failed with %q and step 3 skipped, got %d steps and %q", want, len(r.run.Steps), failed)
		}
	default:
		diffs := fmt.Sprint(r.run.Steps[2].Evidence["differences"])
		// A failure with no difference names its cause in the step error.
		named := strings.Contains(diffs, want) || diffs == "[]" && strings.Contains(failed[0], want)
		if len(r.run.Steps) != 4 || r.run.Steps[2].Status != Fail || !named {
			t.Fatalf("want step 3 failed with %q, got %d steps, %q and differences %s", want, len(r.run.Steps), failed, diffs)
		}
	}
	if len(s.fake.created) != created || fmt.Sprint(s.fake.deleted) != fmt.Sprint(s.fake.created) {
		t.Errorf("namespaces created %q, deleted %q: want %d, each deleted", s.fake.created, s.fake.deleted, created)
	}
	return r
}

// rebuildExpectPass runs s and wants the check to pass in 4 steps.
func rebuildExpectPass(t *testing.T, s *rebuildScenario) *runner {
	t.Helper()
	r := s.run(t)
	if failed := failedSteps(r); r.run.Checks[0].Status != Pass || len(failed) != 0 || len(r.run.Steps) != 4 {
		t.Fatalf("want PASS in 4 steps, got %+v, %d steps and failed steps %q", r.run.Checks[0], len(r.run.Steps), failed)
	}
	return r
}

// TestRebuildOrigin: an object counts as helm only when its release exists
// and as derived only when its owner exists; else it has no Git origin.
func TestRebuildOrigin(t *testing.T) {
	const hrKey = "HelmRelease.helm.toolkit.fluxcd.io/apps/"
	meta := func(t *testing.T, s *rebuildScenario, resource, name string) map[string]any {
		m, _ := s.live(t, resource, name)["metadata"].(map[string]any)
		return m
	}
	ownerRef := func(t *testing.T, s *rebuildScenario) map[string]any {
		refs, _ := meta(t, s, rebuildHRs, "child")["ownerReferences"].([]any)
		ref, _ := refs[0].(map[string]any)
		return ref
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, s *rebuildScenario)
		want   string
	}{
		{"a HelmRelease label that names no HelmRelease", func(t *testing.T, s *rebuildScenario) {
			labels, _ := meta(t, s, rebuildHRs, "chart-x")["labels"].(map[string]any)
			labels["helm.toolkit.fluxcd.io/name"] = "gone"
		}, hrKey + "chart-x: no Git origin: its HelmRelease apps/gone does not exist"},
		{"a HelmRelease label with no namespace", func(t *testing.T, s *rebuildScenario) {
			labels, _ := meta(t, s, rebuildHRs, "chart-x")["labels"].(map[string]any)
			delete(labels, "helm.toolkit.fluxcd.io/namespace")
		}, hrKey + "chart-x: no Git origin: its HelmRelease /app does not exist"},
		{"managed by Helm with no release annotations", func(t *testing.T, s *rebuildScenario) {
			delete(meta(t, s, "namespaces", "flux-system"), "annotations")
		}, "Namespace./-/flux-system: no Git origin: its Helm release / does not exist"},
		{"a Helm release with no release Secret", func(_ *testing.T, s *rebuildScenario) { s.fake.helmReleases = map[string][]string{} },
			"Namespace./-/flux-system: no Git origin: its Helm release flux-system/flux does not exist"},
		{"an uninstalled newest record over superseded ones", func(_ *testing.T, s *rebuildScenario) {
			s.fake.helmReleases = map[string][]string{"flux-system/flux": {"1 superseded", "3 uninstalled", "2 superseded"}}
		}, "Namespace./-/flux-system: no Git origin: its Helm release flux-system/flux does not exist"},
		{"a cluster-scoped object with a namespaced owner", func(t *testing.T, s *rebuildScenario) {
			s.fake.lists["namespaces"] = append(s.fake.lists["namespaces"], map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
				"name": "owned", "ownerReferences": []any{map[string]any{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "name": "web", "uid": "u-web", "controller": true}}}})
			// A HelmRelease web that a read with no namespace would find.
			s.fake.lists[rebuildHRs] = append(s.fake.lists[rebuildHRs], map[string]any{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
				"metadata": map[string]any{"name": "web", "uid": "u-web"}})
		}, "Namespace./-/owned: no Git origin: its owner HelmRelease/web does not exist"},
		{"an owner of the same kind in another group", func(t *testing.T, s *rebuildScenario) { ownerRef(t, s)["apiVersion"] = "example.io/v1" },
			hrKey + "child: no Git origin: its owner HelmRelease/web does not exist"},
		{"an owner that does not exist", func(t *testing.T, s *rebuildScenario) { ownerRef(t, s)["name"] = "gone" },
			hrKey + "child: no Git origin: its owner HelmRelease/gone does not exist"},
		{"an owner with another uid", func(t *testing.T, s *rebuildScenario) { ownerRef(t, s)["uid"] = "u-other" },
			hrKey + "child: no Git origin: its owner HelmRelease/web does not exist"},
		{"an owner of a kind not served", func(t *testing.T, s *rebuildScenario) {
			ref := ownerRef(t, s)
			ref["apiVersion"], ref["kind"], ref["name"] = "example.io/v1", "Y", "y"
		}, hrKey + "child: no Git origin: its owner Y/y does not exist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRebuildScenario(t)
			tc.change(t, s)
			rebuildExpectFail(t, s, 3, tc.want)
		})
	}
}

// TestRebuildDigest: of spec.crossplane the digest reads only the keys Git
// states; it reads every other key, inside spec and outside it.
func TestRebuildDigest(t *testing.T) {
	with := kube.Object{"spec": map[string]any{"a": 1.0, "crossplane": map[string]any{"compositionRef": map[string]any{"name": "c"}}}}
	d1, err1 := rebuildDigest(with, nil)
	d2, err2 := rebuildDigest(kube.Object{"spec": map[string]any{"a": 1.0}}, nil)
	d3, err3 := rebuildDigest(kube.Object{"spec": map[string]any{"a": 2.0}}, nil)
	d4, err4 := rebuildDigest(with, []string{"compositionRef"})
	d5, err5 := rebuildDigest(kube.Object{"spec": map[string]any{"a": 1.0}, "data": map[string]any{"k": "v"}}, nil)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		t.Fatal(err)
	}
	if d1 != d2 || d1 == d3 || d1 == d4 || d1 == d5 {
		t.Errorf("digests %s (with spec.crossplane), %s (without), %s (another a), %s (compositionRef stated in Git), %s (data outside spec):"+
			" want the first two equal, the others apart", d1, d2, d3, d4, d5)
	}
	if spec, _ := with["spec"].(map[string]any); spec["crossplane"] == nil {
		t.Errorf("rebuildDigest removed spec.crossplane from its input: %v", with)
	}
	s := newRebuildScenario(t)
	spec, _ := s.live(t, rebuildHRs, "app")["spec"].(map[string]any)
	if spec["crossplane"] == nil {
		t.Fatal("the live HelmRelease app has no spec.crossplane")
	}
	spec["extra"] = "x"
	rebuildExpectFail(t, s, 3, "HelmRelease.helm.toolkit.fluxcd.io/apps/app: the object rebuilt from Git differs from the live one")
}

// TestRebuildStepOneReads: step 1 fails with the error of each read it makes.
func TestRebuildStepOneReads(t *testing.T) {
	for _, line := range []string{
		"-n gitea get cronjobs -l catalyst.openova.io/component=git-bundle -o json",
		"get validatingadmissionpolicybindings.admissionregistration.k8s.io -l catalyst.openova.io/intent-lock-stage -o json",
		"api-resources --no-headers",
		"get " + rebuildKSs + " -A -o json",
		"get " + rebuildGits + " -A -o json",
		"-n flux-system get configmap cluster-vars --ignore-not-found -o json",
		"-n flux-system get configmap optional-vars --ignore-not-found -o json",
		"get " + rebuildHRs + " -A -o json",
		"get namespaces -A -o json",
		"-n apps get " + rebuildHRs + " app --ignore-not-found -o json",
		"-n apps get " + rebuildHRs + " web --ignore-not-found -o json",
		"-n flux-system get secrets -l owner=helm,name=flux -o custom-columns=VERSION:.metadata.labels.version,STATUS:.metadata.labels.status --no-headers",
	} {
		t.Run(line, func(t *testing.T) {
			s := newRebuildScenario(t)
			msg := "the read failed: " + line
			s.fake.fail = map[string]string{line: msg}
			rebuildExpectFail(t, s, 1, msg)
		})
	}
}

// TestRebuildDrillLog: a log that lost its bundle=, its repos= or a files=
// line fails.
func TestRebuildDrillLog(t *testing.T) {
	for _, prefix := range []string{"bundle=", "repos=", "files="} {
		t.Run(prefix, func(t *testing.T) {
			s := newRebuildScenario(t)
			s.fake.editLogs = rebuildDropLine(prefix)
			rebuildExpectFail(t, s, 2, "its log lost lines")
		})
	}
}

// TestRebuildBundleChoice: the newest bundle of a repository is the one of
// the largest time, of the largest key among equal times.
func TestRebuildBundleChoice(t *testing.T) {
	zeros := "git/openova/fleet/" + strings.Repeat("0", 40) + ".bundle"
	effs := "git/openova/fleet/" + strings.Repeat("f", 40) + ".bundle"
	for _, tc := range []struct {
		name    string
		listing func(s *rebuildScenario) []byte
		other   string
	}{
		{"equal times, the largest key wins", func(s *rebuildScenario) []byte {
			return s3Listing(false, [2]string{zeros, "2026-11-30T11:45:00.000Z"}, [2]string{s.fleetKey(), "2026-11-30T11:45:00.000Z"})
		}, zeros},
		{"the newer wins over a larger key", func(s *rebuildScenario) []byte {
			return s3Listing(false, [2]string{s.fleetKey(), "2026-11-30T11:50:00.000Z"}, [2]string{effs, "2026-11-30T11:40:00.000Z"})
		}, effs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRebuildScenario(t)
			s.after = append(s.after, func() {
				s.fake.bucket.serve(rebuildPage2, tc.listing(s))
				s.fake.bucket.serve(rebuildBkt+tc.other, []byte("not a bundle"))
			})
			r := rebuildExpectPass(t, s)
			if restored := fmt.Sprint(r.run.Steps[1].Evidence["restored"]); !strings.Contains(restored, "openova/fleet@"+s.head) {
				t.Errorf("step 2 restored %s: want openova/fleet@%s", restored, s.head)
			}
		})
	}
}

// TestRebuildPasses: a root-path Kustomization, a literal ${X} under a
// Kustomization with no postBuild, and a later substituteFrom over an earlier.
func TestRebuildPasses(t *testing.T) {
	for _, path := range []string{"./", ""} {
		t.Run("a root path "+strconv.Quote(path), func(t *testing.T) {
			s := newRebuildScenario(t)
			s.siteBundle, s.siteHead, _ = rebuildFleet(t, map[string]string{
				"site.yaml": `{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "site"}}` + "\n",
				"sub/hr.yaml": `{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": {"name": "site-app", "namespace": "site"},` +
					` "spec": {"chart": "s"}}` + "\n",
			})
			s.fake.lists[rebuildGits] = append(s.fake.lists[rebuildGits], rebuildObj(t, "source.toolkit.fluxcd.io/v1", "GitRepository", "flux-system", "site", nil,
				`{"url": "`+rebuildGitea+`/acme/site.git", "ref": {"branch": "main"}}`))
			siteKs := `{"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization", "metadata": {"name": "site", "namespace": "flux-system"},` +
				` "spec": {"interval": "10m", "path": ` + strconv.Quote(path) + `, "prune": true, "sourceRef": {"kind": "GitRepository", "name": "site"}}}` + "\n"
			s.files["clusters/t/root/site.yaml"] = siteKs
			site := rebuildFrom("flux-system/site")
			s.fake.lists[rebuildKSs] = append(s.fake.lists[rebuildKSs], rebuildLiveKs(t, siteKs))
			s.after = append(s.after, func() {
				s.live(t, rebuildKSs, "site")["status"] = map[string]any{"lastAppliedRevision": "main@sha1:" + s.siteHead}
			})
			s.fake.lists["namespaces"] = append(s.fake.lists["namespaces"], rebuildObj(t, "v1", "Namespace", "", "site", site, `{"finalizers": ["kubernetes"]}`))
			s.fake.lists[rebuildHRs] = append(s.fake.lists[rebuildHRs],
				rebuildObj(t, "helm.toolkit.fluxcd.io/v2", "HelmRelease", "site", "site-app", site, `{"chart": "s", "suspend": false}`))
			r := rebuildExpectPass(t, s)
			if got := r.run.Steps[2].Evidence["compared"]; got != 10 {
				t.Errorf("step 3 compared %v objects, want 10 with the Namespace and the HelmRelease of the root path", got)
			}
			if !rebuildHas(strings.Split(s.fake.want, "\n"), "flux-system/site|acme/site|branch|main||") {
				t.Errorf("the drill Pod got WANT %q: want the root path of flux-system/site as the empty folder", s.fake.want)
			}
		})
	}
	t.Run("a literal ${X} under a Kustomization with no postBuild", func(t *testing.T) {
		s := newRebuildScenario(t)
		s.files["clusters/t/root/lit.yaml"] = `{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": {"name": "lit", "namespace": "apps"},` +
			` "spec": {"chart": "lit", "values": {"text": "${X}"}}}` + "\n"
		s.fake.lists[rebuildHRs] = append(s.fake.lists[rebuildHRs], rebuildObj(t, "helm.toolkit.fluxcd.io/v2", "HelmRelease", "apps", "lit",
			rebuildFrom("flux-system/flux-system"), `{"chart": "lit", "values": {"text": "${X}"}, "suspend": false}`))
		rebuildExpectPass(t, s)
	})
	t.Run("optional-vars over cluster-vars", func(t *testing.T) {
		s := newRebuildScenario(t)
		s.fake.configMaps["flux-system/optional-vars"] = `{"data": {"ZONE": "z9"}}`
		for _, name := range []string{"app", "web", "built"} {
			values, _ := s.live(t, rebuildHRs, name).Get("spec", "values").(map[string]any)
			values["zone"] = "z9"
		}
		rebuildExpectPass(t, s)
	})
	t.Run("a bootstrap namespace equal to Git", func(t *testing.T) {
		s := newRebuildScenario(t)
		s.fake.lists["namespaces"] = append(s.fake.lists["namespaces"], rebuildObj(t, "v1", "Namespace", "", "boot", nil, `{"finalizers": ["kubernetes"]}`))
		s.files["clusters/t/root/boot.yaml"] = `{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "boot"}}` + "\n"
		r := rebuildExpectPass(t, s)
		if got := r.run.Steps[2].Evidence["compared"]; got != 8 {
			t.Errorf("step 3 compared %v objects, want 8 with the bootstrap namespace", got)
		}
	})
	t.Run("a bare applied revision", func(t *testing.T) {
		s := newRebuildScenario(t)
		s.after = append(s.after, func() { s.live(t, rebuildKSs, "intent")["status"] = map[string]any{"lastAppliedRevision": s.head} })
		rebuildExpectPass(t, s)
	})
	t.Run("the kinds of a binding from its policy", func(t *testing.T) {
		s := newRebuildScenario(t)
		s.fake.bindings = strings.Replace(strings.Replace(rebuildBindings, `{"apiGroups": [""], "resources": ["namespaces"]}, {"apiGroups": ["example.io"], "resources": ["widgets"]}`, "", 1),
			`"validationActions": ["Audit", "Warn"]`, `"policyName": "intent-lock", "validationActions": ["Audit", "Warn"]`, 1)
		s.fake.lists["validatingadmissionpolicies.admissionregistration.k8s.io"] = []any{map[string]any{"metadata": map[string]any{"name": "intent-lock"},
			"spec": map[string]any{"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"namespaces"}}}}}}}
		r := rebuildExpectPass(t, s)
		if got := r.run.Steps[2].Evidence["compared"]; got != 7 {
			t.Errorf("step 3 compared %v objects, want 7 with the namespaces the policy locks", got)
		}
	})
	t.Run("a locked OCIRepository of the catalogue", func(t *testing.T) {
		s := newRebuildScenario(t)
		s.fake.apiResources += "ocirepositories   ocirepo   source.toolkit.fluxcd.io/v1   true   OCIRepository\n"
		s.fake.bindings = strings.Replace(rebuildBindings, `{"apiGroups": ["kustomize.toolkit.fluxcd.io"]`,
			`{"apiGroups": ["source.toolkit.fluxcd.io"], "resources": ["ocirepositories"]}, {"apiGroups": ["kustomize.toolkit.fluxcd.io"]`, 1)
		s.fake.lists["ocirepositories.source.toolkit.fluxcd.io"] = []any{rebuildObj(t, "source.toolkit.fluxcd.io/v1", "OCIRepository", "flux-system", "catalog", nil, `{"url": "oci://x"}`)}
		r := rebuildExpectPass(t, s)
		got := any(nil)
		for _, step := range r.run.Steps {
			if v, ok := step.Evidence["catalogue"]; ok {
				got = v
			}
		}
		if got != 3 {
			t.Errorf("catalogue count %v, want 3 with the OCIRepository the catalogue applies from", got)
		}
	})
}

// TestRebuildDifferences: a Kustomization with problems that applies no
// locked object passes; the differences are sorted and capped at 50.
func TestRebuildDifferences(t *testing.T) {
	t.Run("problems of a Kustomization that applies no locked object", func(t *testing.T) {
		s := newRebuildScenario(t)
		configs := `{"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization", "metadata": {"name": "configs", "namespace": "flux-system"},` +
			` "spec": {"interval": "10m", "path": "./clusters/t/configs", "prune": true, "patches": [], "sourceRef": {"kind": "GitRepository", "name": "flux-system"}}}` + "\n"
		s.files["clusters/t/root/configs.yaml"] = configs
		s.files["clusters/t/configs/cm.yaml"] = `{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "cm"}, "data": {"k": "v"}}` + "\n"
		s.fake.lists[rebuildKSs] = append(s.fake.lists[rebuildKSs], rebuildLiveKs(t, configs))
		rebuildExpectPass(t, s)
	})
	t.Run("sorted and capped at 50", func(t *testing.T) {
		s := newRebuildScenario(t)
		for i := 54; i >= 0; i-- {
			s.fake.lists[rebuildHRs] = append(s.fake.lists[rebuildHRs],
				rebuildObj(t, "helm.toolkit.fluxcd.io/v2", "HelmRelease", "apps", fmt.Sprintf("orphan-%02d", i), nil, `{"chart": "o"}`))
		}
		r := rebuildExpectFail(t, s, 3, "apps/orphan-00")
		ev := r.run.Steps[2].Evidence
		diffs, _ := ev["differences"].([]string)
		if len(diffs) != 50 || ev["difference_count"] != 55 || !sort.StringsAreSorted(diffs) ||
			!strings.HasPrefix(diffs[0], "HelmRelease.helm.toolkit.fluxcd.io/apps/orphan-00: no Git origin") {
			t.Errorf("step 3 showed %d differences of %v, first %q: want 50 of 55, sorted, orphan-00 first", len(diffs), ev["difference_count"], diffs)
		}
	})
}

func TestRebuildSubstitute(t *testing.T) {
	vars := map[string]string{"A": "a", "E": ""}
	for doc, want := range map[string]string{
		"${A}": "a", "${B}": "", "${B:-d}": "d", "${E:-d}": "d", "${E}": "", "${A:=x}": "a", "${B:=x}": "x",
		"$${A}": "${A}", "${A:?x}": "${A:?x}", "${1A}": "${1A}", "${A": "${A", "x${A}y${B:-z}": "xayz", "$A": "$A",
	} {
		if got := rebuildSubstitute(doc, vars); got != want {
			t.Errorf("rebuildSubstitute(%q) = %q, want %q", doc, got, want)
		}
	}
}

func TestRebuildPlace(t *testing.T) {
	ns := rebuildKind{resource: "namespaces", kind: "Namespace"}
	hr := rebuildKind{resource: "helmreleases", group: "helm.toolkit.fluxcd.io", kind: "HelmRelease", namespaced: true}
	for _, tc := range []struct {
		kind         rebuildKind
		own, target  string
		wantNS, name string
	}{
		{ns, "x", "apps", "", "a cluster kind has no namespace"},
		{hr, "own", "apps", "apps", "the targetNamespace wins"},
		{hr, "own", "", "own", "its own namespace without a targetNamespace"},
		{hr, "", "", "default", "default without either"},
	} {
		o := kube.Object{"metadata": map[string]any{"name": "o"}}
		if tc.own != "" {
			o["metadata"].(map[string]any)["namespace"] = tc.own
		}
		rebuildPlace(o, tc.kind, &rebuildSource{target: tc.target})
		if o.Namespace() != tc.wantNS {
			t.Errorf("%s: got namespace %q, want %q", tc.name, o.Namespace(), tc.wantNS)
		}
	}
}

func TestRebuildRepo(t *testing.T) {
	for _, tc := range []struct {
		spec, repo, ref, blocked, problems string
	}{
		{`{"url": "https://g.example/o/r.git", "ref": {"branch": "b", "tag": "v1"}}`, "o/r", "tag v1", "", ""},
		{`{"url": "https://g.example/o/r/", "ref": {"branch": "b", "commit": "c"}}`, "o/r", "commit c", "", ""},
		{`{"url": "https://g.example/o/r", "ref": {"name": "refs/x"}, "include": [{"repository": {"name": "x"}}]}`, "o/r", "name refs/x", "", "[its GitRepository sets spec.include]"},
		{`{"url": "https://g.example/o/r"}`, "o/r", "branch master", "", ""},
		{`{"url": "https://g.example/o/r", "ref": {"branch": "a|b"}}`, "o/r", "branch a|b", `its GitRepository names the ref "a|b"`, ""},
		{`{"url": "https://g.example/o w/r"}`, "", " ", "names no <owner>/<repository>", ""},
		{`{"url": "https://h.example/o/r"}`, "", " ", "is not on the Git server g.example", ""},
		{`{"url": "https://G.Example/o/r"}`, "o/r", "branch master", "", ""},
	} {
		s := &rebuildSource{}
		rebuildRepo(kube.Object{"spec": rebuildJSON(t, tc.spec)}, s, "g.example")
		if s.repo != tc.repo || s.refKind+" "+s.ref != tc.ref || !strings.Contains(s.blocked, tc.blocked) || (tc.blocked == "") != (s.blocked == "") ||
			(tc.problems != "" && fmt.Sprint(s.problems) != tc.problems) || (tc.problems == "") != (len(s.problems) == 0) {
			t.Errorf("rebuildRepo(%s) = repo %q, ref %q %q, blocked %q, problems %q", tc.spec, s.repo, s.refKind, s.ref, s.blocked, s.problems)
		}
	}
	// spec.ignore is no problem: the drill applies it, as Flux reads it.
	s := &rebuildSource{}
	rebuildRepo(kube.Object{"spec": rebuildJSON(t, `{"url": "https://g.example/o/r", "ignore": "/*\n!/c/${X}\n"}`)}, s, "g.example")
	if s.ignore != "/*\n!/c/${X}\n" || len(s.problems) != 0 || s.blocked != "" {
		t.Errorf("rebuildRepo with spec.ignore = ignore %q, problems %q, blocked %q: want the rules unchanged and no problem", s.ignore, s.problems, s.blocked)
	}
}

func TestRebuildCheck_Registered(t *testing.T) {
	c, ok := registry[rebuildID].(rebuildCheck)
	if !ok || rebuildID != "CTL-G08" || c.kubectl == nil || c.wait != (restoreWaits{ready: 30 * time.Minute, every: 5 * time.Second, gone: 10 * time.Minute}) {
		t.Errorf("check %s is not registered with the kubectl of its region and its waits: %+v", rebuildID, c)
	}
}

// TestRebuildBuildImage_IsTheKitsJobImage: the container build runs the image
// the bootstrap kit pins and mirrors for its own Jobs, so a Sovereign that
// pulls the kit pulls the build too.
func TestRebuildBuildImage_IsTheKitsJobImage(t *testing.T) {
	for _, p := range []string{"platform/flux/chart/values.yaml", "clusters/_template/bootstrap-kit/04b-bp-kured.yaml",
		"clusters/_template/bootstrap-secrets/seed/job.yaml"} {
		data, err := os.ReadFile(filepath.Join("../../../../..", filepath.FromSlash(p)))
		if err != nil || !strings.Contains(string(data), rebuildBuildImage) {
			t.Errorf("%s does not pin %s (%v): the container build must run the image the kit pins", p, rebuildBuildImage, err)
		}
	}
}

// TestRebuildBuild_BuildsTheTemplatePaths runs the script of the container
// build, with the kubectl of the host, over a copy of clusters/_template:
// bootstrap-kit builds with the default load restrictor, the huawei kit
// profile and sovereign-object only with LoadRestrictionsNone (they name files
// outside their own folder), and the objects of a locked kind come out alone.
// A remote base, a git ref, helmCharts, a path above the tree and an absolute
// path each fail the build. The job unit of the foundation gate runs it; with
// no kubectl it fails, it never skips.
func TestRebuildBuild_BuildsTheTemplatePaths(t *testing.T) {
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Fatalf("the build step needs kubectl: %v", err)
	}
	work := t.TempDir()
	tree := filepath.Join(work, "src", "fleet", "rev")
	for _, p := range []string{"clusters/_template", "products/catalyst/chart/crds/sovereign.yaml"} {
		rebuildCopy(t, filepath.Join("../../../../..", filepath.FromSlash(p)), filepath.Join(tree, filepath.FromSlash(p)))
	}
	paths := map[string]string{"flux-system/kit": "clusters/_template/bootstrap-kit",
		"flux-system/profile": "clusters/_template/providers/huawei/kit-profiles/cce-standard-vpc",
		"flux-system/object":  "clusters/_template/sovereign-object"}
	for ks, dir := range paths {
		kustomize := exec.Command("kubectl", "kustomize", ".")
		kustomize.Dir = filepath.Join(tree, dir)
		out, err := kustomize.CombinedOutput()
		if needsNone := ks != "flux-system/kit"; needsNone != (err != nil && strings.Contains(string(out), "is not in or below")) {
			t.Errorf("kubectl kustomize %s with the default load restrictor: %v, %.300s; want a refusal %v", dir, err, out, needsNone)
		}
	}
	outside := filepath.Join(work, "outside.yaml")
	hostFile(t, work, "outside.yaml", 0o644, []byte(`{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "outside"}}`+"\n"))
	hostFile(t, work, "src/climb/outside.yaml", 0o644, []byte(`{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "climb"}}`+"\n"))
	fails := map[string][2]string{
		"remote":   {"resources:\n- https://github.com/kubernetes-sigs/kustomize//examples/helloWorld?ref=v5.4.2\n", "github.com"},
		"gitref":   {"resources:\n- git@github.com:kubernetes-sigs/kustomize.git//examples/helloWorld?ref=v5.4.2\n", "github.com"},
		"helm":     {"helmCharts: [{name: podinfo, repo: https://stefanprodan.github.io/podinfo, version: 6.7.0}]\n", "helm"},
		"climb":    {"resources: [../../outside.yaml]\n", "base/kustomization.yaml: ../../outside.yaml"},
		"absolute": {"resources: [" + outside + "]\n", "base/kustomization.yaml: " + outside},
	}
	var builds strings.Builder
	for ks, dir := range paths {
		fmt.Fprintf(&builds, "%s|%s|%s\n", ks, tree, dir)
	}
	for name, f := range fails {
		hostFile(t, work, "src/"+name+"/rev/base/kustomization.yaml", 0o644, []byte(f[0]))
		fmt.Fprintf(&builds, "flux-system/%s|%s|base\n", name, filepath.Join(work, "src", name, "rev"))
	}
	hostFile(t, work, "builds", 0o644, []byte(builds.String()))
	locked := []string{"HelmRelease", "Kustomization", "Namespace", "CustomResourceDefinition", "Job"}
	// The container passes its folder as $1; here the folder is the working
	// directory, so every argument is a constant (the script never changes it).
	cmd := exec.Command("sh", "-c", rebuildBuild, "build", ".")
	cmd.Dir = work
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	for _, e := range rebuildBuildEnv(locked) {
		m, _ := e.(map[string]any)
		cmd.Env = append(cmd.Env, fmt.Sprint(m["name"])+"="+fmt.Sprint(m["value"]))
	}
	cmd.Env = append(cmd.Env, "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.HasSuffix(string(out), "trees=deleted\n") {
		t.Fatalf("the container build ended with %v: %.2000s", err, out)
	}
	built, failed := map[string]string{}, map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		word, rest, _ := strings.Cut(l, "=")
		if f := strings.Split(rest, ","); (word == "built" || word == "buildfail") && len(f) == 3 {
			dir, _ := base64.StdEncoding.DecodeString(f[1])
			v, _ := base64.StdEncoding.DecodeString(f[2])
			if word == "built" {
				built[f[0]+" "+string(dir)] = string(v)
			} else {
				failed[f[0]+" "+string(dir)] = string(v)
			}
		}
	}
	kinds := regexp.MustCompile(`(?m)^kind:[ \t]*(\S+)`)
	for ks, dir := range paths {
		docs := built[ks+" "+dir]
		got := map[string]int{}
		for _, m := range kinds.FindAllStringSubmatch(docs, -1) {
			got[m[1]]++
		}
		t.Logf("%s builds to %v", dir, got)
		want := map[string]string{"flux-system/kit": "HelmRelease", "flux-system/profile": "HelmRelease", "flux-system/object": "CustomResourceDefinition"}[ks]
		if got[want] == 0 || failed[ks+" "+dir] != "" {
			t.Errorf("%s: no %s came out of the build (%v), failure %q", dir, want, got, failed[ks+" "+dir])
		}
		for kind := range got {
			if !rebuildHas(locked, kind) {
				t.Errorf("%s: the build printed an object of kind %s, which is not locked", dir, kind)
			}
		}
	}
	for name, f := range fails {
		msg, ok := failed["flux-system/"+name+" base"]
		t.Logf("a kustomization with %s fails the build: %.200q", name, msg)
		if !ok || !strings.Contains(msg, f[1]) || built["flux-system/"+name+" base"] != "" || strings.Contains(msg, work+"/src/") {
			t.Errorf("a kustomization with %s: buildfail %v %q, want a failure that says %q in the tree's own paths", name, ok, msg, f[1])
		}
	}
	if _, err := os.Stat(filepath.Join(work, "src")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the restored trees are still there: %v", err)
	}
}

// rebuildCopy copies a file or a folder of the repository, without its
// symbolic links, as the restore exports a tree.
func rebuildCopy(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		data, err := os.ReadFile(filepath.Clean(p))
		if err == nil {
			err = os.MkdirAll(filepath.Dir(filepath.Join(to, rel)), 0o750)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(to, rel), data, 0o600)
		}
		return err
	})
	if err != nil {
		t.Fatalf("copying %s: %v", from, err)
	}
}
