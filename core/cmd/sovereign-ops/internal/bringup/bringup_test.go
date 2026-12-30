package bringup

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
)

// FakeAPI is one region's API: objects by their path, lists by their
// collection path. It answers the queries this package sends.
type fakeAPI struct {
	secrets  map[string]map[string]interface{} // ns/name -> object
	apps     map[string][]map[string]interface{}
	pods     map[string][]map[string]interface{} // ns -> pods
	puts     []string
	conflict bool
	cms      map[string]string // the data of the report ConfigMap ns/status; nil: absent
	gone     map[string]int    // namespaces that do not answer 200, with the code they give
}

func newAPI() *fakeAPI {
	return &fakeAPI{secrets: map[string]map[string]interface{}{}, apps: map[string][]map[string]interface{}{}, pods: map[string][]map[string]interface{}{}}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func (f *fakeAPI) secret(ns, name string, data map[string]string, changed time.Time) {
	d := map[string]interface{}{}
	for k, v := range data {
		d[k] = b64(v)
	}
	f.secrets[ns+"/"+name] = map[string]interface{}{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": name, "namespace": ns, "resourceVersion": "1", "labels": map[string]interface{}{"keep": "me"},
			"creationTimestamp": "2026-01-01T00:00:00Z", "managedFields": []interface{}{map[string]interface{}{"time": changed.UTC().Format(time.RFC3339)}}},
		"data": d, "type": "Opaque"}
}

func (f *fakeAPI) Get(_ context.Context, path string) (int, []byte, error) {
	p, q, _ := strings.Cut(path, "?")
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case len(parts) == 4 && parts[2] == "namespaces":
		if code := f.gone[parts[3]]; code != 0 {
			return code, []byte(`{"message":"no namespace"}`), nil
		}
		return http.StatusOK, []byte(`{}`), nil
	case len(parts) == 6 && parts[4] == "secrets":
		o, ok := f.secrets[parts[3]+"/"+parts[5]]
		if !ok {
			return http.StatusNotFound, []byte(`{"message":"not found"}`), nil
		}
		b, _ := json.Marshal(o)
		return http.StatusOK, b, nil
	case len(parts) == 5 && parts[4] == "secrets":
		v, _ := url.ParseQuery(q)
		name := strings.TrimPrefix(v.Get("fieldSelector"), "metadata.name=")
		var items []interface{}
		if o, ok := f.secrets[parts[3]+"/"+name]; ok {
			items = append(items, o)
		}
		b, _ := json.Marshal(map[string]interface{}{"items": items})
		return http.StatusOK, b, nil
	case path == "/api/v1/namespaces/ns/configmaps/status":
		if f.cms == nil {
			return http.StatusNotFound, nil, nil
		}
		b, _ := json.Marshal(map[string]interface{}{"data": f.cms})
		return http.StatusOK, b, nil
	case len(parts) == 6 && parts[0] == "apis":
		b, _ := json.Marshal(map[string]interface{}{"items": f.apps[parts[4]+"/"+parts[5]]})
		return http.StatusOK, b, nil
	case len(parts) == 5 && parts[4] == "pods":
		v, _ := url.ParseQuery(q)
		var items []interface{}
		for _, pod := range f.pods[parts[3]] {
			labels := pod["metadata"].(map[string]interface{})["labels"].(map[string]interface{})
			match := true
			for _, kv := range strings.Split(v.Get("labelSelector"), ",") {
				k, val, _ := strings.Cut(kv, "=")
				match = match && labels[k] == val
			}
			if match {
				items = append(items, pod)
			}
		}
		b, _ := json.Marshal(map[string]interface{}{"items": items})
		return http.StatusOK, b, nil
	}
	return http.StatusNotFound, nil, nil
}

func (f *fakeAPI) Put(_ context.Context, path string, body []byte) (int, []byte, error) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	id := parts[3] + "/" + parts[5]
	var o map[string]interface{}
	if err := json.Unmarshal(body, &o); err != nil {
		return http.StatusBadRequest, nil, nil
	}
	cur := f.secrets[id]
	if f.conflict || o["metadata"].(map[string]interface{})["resourceVersion"] != cur["metadata"].(map[string]interface{})["resourceVersion"] {
		return http.StatusConflict, []byte(`{"message":"the object has been modified"}`), nil
	}
	n, _ := strconv.Atoi(cur["metadata"].(map[string]interface{})["resourceVersion"].(string))
	o["metadata"].(map[string]interface{})["resourceVersion"] = strconv.Itoa(n + 1)
	f.secrets[id] = o
	f.puts = append(f.puts, path)
	return http.StatusOK, body, nil
}

var t0 = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

// workloadObj is a Deployment (replicas set) or a DaemonSet (desired set) that
// reads secret as a volume, its rollout complete when done.
func workloadObj(name, secret string, done bool) map[string]interface{} {
	st := map[string]interface{}{"observedGeneration": 2, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1,
		"desiredNumberScheduled": 2, "updatedNumberScheduled": 2, "numberAvailable": 2}
	if !done {
		st["updatedReplicas"], st["updatedNumberScheduled"] = 0, 0
	}
	return map[string]interface{}{"metadata": map[string]interface{}{"name": name, "generation": 2},
		"spec": map[string]interface{}{"replicas": 1, "selector": map[string]interface{}{"matchLabels": map[string]interface{}{"app": name}},
			"template": map[string]interface{}{"spec": map[string]interface{}{"volumes": []interface{}{map[string]interface{}{"name": "c", "secret": map[string]interface{}{"secretName": secret}}}}}},
		"status": st}
}

func pod(app string, created time.Time) map[string]interface{} {
	return map[string]interface{}{"metadata": map[string]interface{}{"name": app + "-" + created.Format("150405"), "labels": map[string]interface{}{"app": app},
		"creationTimestamp": created.UTC().Format(time.RFC3339)}}
}

func TestThePacksListsParse(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "..", "infra", "providers")
	for pack, want := range map[string][]string{
		"huawei":  {"huawei-evs-csi/cloud-config", "kube-system/vpc-podcidr-route-reconciler-credentials"},
		"hetzner": {"kube-system/hcloud-token", "hcloud-csi/hcloud-csi-token"},
		// Its drivers read the cloud with the role of their machine.
		"aws": {},
	} {
		rs, found, err := Load(filepath.Join(root, pack))
		if err != nil || !found {
			t.Fatalf("%s: %v %v", pack, found, err)
		}
		got := []string{}
		for _, r := range rs {
			got = append(got, r.Namespace+"/"+r.Secret)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s readers %v", pack, got)
		}
		enc, err := Encode(rs)
		if err != nil {
			t.Fatal(err)
		}
		if back, err := Decode(enc); err != nil || !reflect.DeepEqual(back, rs) {
			t.Fatalf("%s: the record does not read back: %v", pack, err)
		}
	}
	if rs, found, err := Load(filepath.Join(root, "local")); err != nil || found || rs != nil {
		t.Fatalf("the local pack lists readers: %v %v %v", rs, found, err)
	}
	for name, raw := range map[string]string{
		"no list":     "{}\n",
		"null list":   "readers:\n",
		"twice":       "readers:\n- {namespace: a, secret: s, fields: {f: k}}\n- {namespace: a, secret: s, fields: {f: k}}\n",
		"no field":    "readers:\n- {namespace: a, secret: s, fields: {}}\n",
		"bad name":    "readers:\n- {namespace: A_, secret: s, fields: {f: k}}\n",
		"unknown key": "readers:\n- {namespace: a, secret: s, fields: {f: k}, extra: 1}\n",
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Fatalf("%s: parsed", name)
		}
	}
}

func TestWriteChangesTheMappedKeysOnly(t *testing.T) {
	ctx := context.Background()
	api := newAPI()
	api.secret("flux-system", "cloud-credentials", map[string]string{"huawei-ak": "boot-ak", "huawei-sk": "boot-sk", "huawei-region": "r-1"}, t0)
	keys := map[string]string{"access_key": "huawei-ak", "secret_key": "huawei-sk"}
	own := map[string]string{"access_key": "own-ak", "secret_key": "own-sk"}
	wrote, err := Write(ctx, api, "flux-system", "cloud-credentials", keys, own)
	if err != nil || !wrote || len(api.puts) != 1 {
		t.Fatalf("write: %v %v %v", wrote, err, api.puts)
	}
	got, err := Values(ctx, api, "flux-system", "cloud-credentials", map[string]string{"a": "huawei-ak", "s": "huawei-sk", "r": "huawei-region"})
	if err != nil || !reflect.DeepEqual(got, map[string]string{"a": "own-ak", "s": "own-sk", "r": "r-1"}) {
		t.Fatalf("after the write: %v %v", got, err)
	}
	labels := api.secrets["flux-system/cloud-credentials"]["metadata"].(map[string]interface{})["labels"].(map[string]interface{})
	if labels[WatchLabel] != WatchValue || labels["keep"] != "me" {
		t.Fatalf("labels %v", labels)
	}
	// A Secret that holds the key is not written again.
	if wrote, err := Write(ctx, api, "flux-system", "cloud-credentials", keys, own); err != nil || wrote || len(api.puts) != 1 {
		t.Fatalf("second write: %v %v %v", wrote, err, api.puts)
	}
	// A writer in between: the write is refused, as a failure a later run gets past.
	api.conflict = true
	_, err = Write(ctx, api, "flux-system", "cloud-credentials", keys, map[string]string{"access_key": "next-ak", "secret_key": "next-sk"})
	if !errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "another writer changed the Secret") {
		t.Fatalf("conflict: %v", err)
	}
	if _, err := Write(ctx, api, "flux-system", "cloud-credentials", keys, map[string]string{"access_key": "x"}); err == nil {
		t.Fatal("a key without a field was written")
	}
	if _, err := Write(ctx, api, "flux-system", "absent", keys, own); err == nil {
		t.Fatal("an absent Secret was written")
	}
}

// The judgement of every step of a region, one condition at a time.
func TestConsumersJudgeRenderAndRoll(t *testing.T) {
	ctx := context.Background()
	keys := map[string]string{"access_key": "huawei-ak", "secret_key": "huawei-sk"}
	own := map[string]string{"access_key": "own-ak", "secret_key": "own-sk"}
	fp := Fingerprint(own)
	readers := []Reader{
		{Namespace: "huawei-evs-csi", Secret: "cloud-config", INIKey: "cloud-config", Fields: map[string]string{"access_key": "access-key", "secret_key": "secret-key"}},
		{Namespace: "kube-system", Secret: "routes", Fields: map[string]string{"access_key": "HW_AK", "secret_key": "HW_SK"}},
	}
	changed := t0.Add(time.Minute)
	api := newAPI()
	api.secret("flux-system", "cloud-credentials", map[string]string{"huawei-ak": "own-ak", "huawei-sk": "own-sk"}, t0)
	api.secret("huawei-evs-csi", "cloud-config", map[string]string{"cloud-config": "[Global]\naccess-key=own-ak\nsecret-key = own-sk\nregion=r-1\n"}, changed)
	api.secret("kube-system", "routes", map[string]string{"HW_AK": "own-ak", "HW_SK": "boot-sk"}, changed)
	api.apps["huawei-evs-csi/deployments"] = []map[string]interface{}{workloadObj("controller", "cloud-config", true)}
	api.apps["huawei-evs-csi/daemonsets"] = []map[string]interface{}{workloadObj("node", "cloud-config", false)}
	api.apps["kube-system/deployments"] = []map[string]interface{}{workloadObj("routes", "routes", true), workloadObj("other", "unrelated", false)}
	api.pods["huawei-evs-csi"] = []map[string]interface{}{pod("controller", changed.Add(-time.Second)), pod("node", changed), pod("node", changed)}
	api.pods["kube-system"] = []map[string]interface{}{pod("routes", changed.Add(time.Second))}
	cs, err := Consumers([]Region{{Name: "r1", API: api}}, "flux-system", "cloud-credentials", keys, readers)
	if err != nil || len(cs) != 3 {
		t.Fatalf("consumers: %d %v", len(cs), err)
	}
	judge := func() []string {
		var out []string
		for _, c := range cs {
			ok, err := c.Carries(ctx, fp)
			switch {
			case err != nil:
				out = append(out, c.Name()+": "+err.Error())
			case !ok:
				out = append(out, c.Name()+": holds another key")
			}
		}
		return out
	}
	got := strings.Join(judge(), "\n")
	for _, want := range []string{
		"Secret kube-system/routes and the workloads that read it: holds another key",
		"Deployment huawei-evs-csi/controller has 1 of 1 Pods that started before the Secret cloud-config changed",
		"DaemonSet huawei-evs-csi/node has 0 of 2 node Pods on its last template",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("lags %q lack %q", got, want)
		}
	}
	if strings.Contains(got, "the bring-up Secret") || strings.Contains(got, "kube-system/other") {
		t.Fatalf("lags %q", got)
	}
	// Each condition met in turn: nothing lags.
	api.secret("kube-system", "routes", map[string]string{"HW_AK": "own-ak", "HW_SK": "own-sk"}, changed)
	api.pods["huawei-evs-csi"][0] = pod("controller", changed.Add(time.Minute))
	api.apps["huawei-evs-csi/daemonsets"] = []map[string]interface{}{workloadObj("node", "cloud-config", true)}
	if lags := judge(); len(lags) != 0 {
		t.Fatalf("lags after every roll: %v", lags)
	}
	// The bring-up Secret with the old key lags; a reader no workload reads lags.
	api.secret("flux-system", "cloud-credentials", map[string]string{"huawei-ak": "boot-ak", "huawei-sk": "boot-sk"}, t0)
	api.apps["kube-system/deployments"] = nil
	got = strings.Join(judge(), "\n")
	if !strings.Contains(got, "region r1: the bring-up Secret flux-system/cloud-credentials: holds another key") ||
		!strings.Contains(got, "no Deployment or DaemonSet of namespace kube-system reads the Secret routes") {
		t.Fatalf("lags %q", got)
	}
	// A reader whose fields are not the bring-up Secret's is refused.
	if _, err := Consumers(nil, "flux-system", "cloud-credentials", map[string]string{"hcloud_token": "hcloud-token"}, readers); err == nil {
		t.Fatal("a reader with other fields was accepted")
	}
}

// TestRolloutJudgement: each condition of a rolled workload alone holds it
// back, and an OnDelete DaemonSet names the nodes to drain.
func TestRolloutJudgement(t *testing.T) {
	ctx := context.Background()
	keys := map[string]string{"access_key": "huawei-ak"}
	readers := []Reader{{Namespace: "ns", Secret: "s", Fields: map[string]string{"access_key": "AK"}}}
	changed := t0.Add(time.Minute)
	judge := func(api *fakeAPI) string {
		cs, err := Consumers([]Region{{Name: "r1", API: api}}, "flux-system", "cloud-credentials", keys, readers)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cs[1].Carries(ctx, Fingerprint(map[string]string{"access_key": "own"}))
		if err == nil {
			return ""
		}
		return err.Error()
	}
	base := func() *fakeAPI {
		api := newAPI()
		api.secret("ns", "s", map[string]string{"AK": "own"}, changed)
		api.pods["ns"] = []map[string]interface{}{pod("d", changed.Add(time.Second))}
		return api
	}
	api := base()
	api.apps["ns/deployments"] = []map[string]interface{}{workloadObj("d", "s", true)}
	if got := judge(api); got != "" {
		t.Fatalf("a rolled Deployment lags: %s", got)
	}
	// The controller has not observed the last change (observedGeneration 1 of 2).
	w := workloadObj("d", "s", true)
	w["status"].(map[string]interface{})["observedGeneration"] = 1
	api.apps["ns/deployments"] = []map[string]interface{}{w}
	if got := judge(api); !strings.Contains(got, "Deployment ns/d has not observed its last change") {
		t.Fatalf("observedGeneration: %s", got)
	}
	// Every Pod is new, and one replica is not updated yet.
	w = workloadObj("d", "s", true)
	w["spec"].(map[string]interface{})["replicas"] = 2
	w["status"].(map[string]interface{})["replicas"], w["status"].(map[string]interface{})["availableReplicas"] = 2, 2
	api.apps["ns/deployments"] = []map[string]interface{}{w}
	if got := judge(api); !strings.Contains(got, "Deployment ns/d has 1 of 2 Pods updated and 2 available, 2 in all") {
		t.Fatalf("updatedReplicas: %s", got)
	}
	// An OnDelete DaemonSet names the nodes whose Pod runs on the old key.
	api = base()
	ds := workloadObj("node", "s", false)
	ds["spec"].(map[string]interface{})["updateStrategy"] = map[string]interface{}{"type": "OnDelete"}
	api.apps["ns/daemonsets"] = []map[string]interface{}{ds}
	old := []map[string]interface{}{pod("node", changed.Add(-time.Hour)), pod("node", changed.Add(-2*time.Hour)), pod("node", changed.Add(time.Second))}
	for i, n := range []string{"worker-b", "worker-a", "worker-c"} {
		old[i]["spec"] = map[string]interface{}{"nodeName": n}
	}
	api.pods["ns"] = old
	if got := judge(api); !strings.Contains(got, "DaemonSet ns/node updates OnDelete and its Pods on the nodes worker-a, worker-b still run on the old key: drain one of these nodes at a time") {
		t.Fatalf("OnDelete: %s", got)
	}
}

// TestReportJudgement: a reader with a report carries the key only after a
// call of the cloud since the roll without an error; a refusal ends the wait.
func TestReportJudgement(t *testing.T) {
	ctx := context.Background()
	keys := map[string]string{"access_key": "huawei-ak"}
	readers := []Reader{{Namespace: "ns", Secret: "s", Fields: map[string]string{"access_key": "AK"},
		Report: &Report{ConfigMap: "ns/status", Keys: []string{"gateway"}, Refusals: []string{"status 401: "}}}}
	changed := t0.Add(time.Minute)
	rolled := changed.Add(time.Second)
	api := newAPI()
	api.secret("ns", "s", map[string]string{"AK": "own"}, changed)
	api.apps["ns/deployments"] = []map[string]interface{}{workloadObj("d", "s", true)}
	api.pods["ns"] = []map[string]interface{}{pod("d", rolled)}
	cs, err := Consumers([]Region{{Name: "r1", API: api}}, "flux-system", "cloud-credentials", keys, readers)
	if err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint(map[string]string{"access_key": "own"})
	for name, c := range map[string]struct {
		report string
		ok     bool
		want   string
	}{
		"no report yet":        {"", false, "the ConfigMap ns/status does not exist yet"},
		"a call before roll":   {`{"reconciledAt":"` + changed.Format(time.RFC3339) + `","error":""}`, false, "reports no call of the cloud under gateway since the roll"},
		"another error":        {`{"reconciledAt":"` + rolled.Add(time.Minute).Format(time.RFC3339) + `","error":"status 500: busy"}`, false, "reports an error under gateway: status 500: busy"},
		"the cloud refuses it": {`{"reconciledAt":"` + rolled.Add(time.Minute).Format(time.RFC3339) + `","error":"update: status 401: denied"}`, false, "CredentialRefused"},
		"a call that worked":   {`{"reconciledAt":"` + rolled.Add(time.Minute).Format(time.RFC3339) + `","error":""}`, true, ""},
	} {
		api.cms = nil
		if c.report != "" {
			api.cms = map[string]string{"gateway": c.report}
		}
		ok, err := cs[1].Carries(ctx, fp)
		if ok != c.ok || (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Fatalf("%s: %v %v", name, ok, err)
		}
		if name == "the cloud refuses it" && !errors.Is(err, rotation.ErrRefused) {
			t.Fatalf("a refusal is not rotation.ErrRefused: %v", err)
		}
	}
}

func TestPodSpecReadsEveryForm(t *testing.T) {
	for form, spec := range map[string]string{
		"volume":    `{"volumes":[{"secret":{"secretName":"s"}}]}`,
		"projected": `{"volumes":[{"projected":{"sources":[{"secret":{"name":"s"}}]}}]}`,
		"env":       `{"containers":[{"env":[{"valueFrom":{"secretKeyRef":{"name":"s"}}}]}]}`,
		"envFrom":   `{"initContainers":[{"envFrom":[{"secretRef":{"name":"s"}}]}]}`,
	} {
		var p podSpec
		if err := json.Unmarshal([]byte(spec), &p); err != nil || !p.reads("s") || p.reads("t") {
			t.Fatalf("%s: %v", form, err)
		}
	}
}
