package release

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	sigyaml "sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/rotation"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

const (
	saPath    = "/api/v1/namespaces/kube-system/serviceaccounts/parent-bootstrap"
	statusKey = "catalyst/self-sovereign-cutover-status"
	bootPath  = "flux-system/cloud-credentials"
	// huaweiKeys is the record the ownership pivot writes for the huawei pack:
	// credential field to key of the bootstrap Secret.
	huaweiKeys = `{"access_key":"huawei-ak","secret_key":"huawei-sk"}`
)

type fakeCluster struct {
	cms     map[string]map[string]string
	data    map[string]map[string]string
	objects map[string]bool
	list    []secretItem
	created []string
	// The bring-up part of the region: its name, the run's log of writes and
	// cloud calls, the clock, when each Secret last changed and its version,
	// and when the Pods of the reader workload kube-system/routes started.
	// The region's releases render the bootstrap Secret into kube-system/routes
	// and Reloader rolls the workload as the Secret changes, unless frozen.
	name    string
	log     *[]string
	clock   *time.Time
	changed map[string]time.Time
	rv      map[string]int
	podsAt  time.Time
	frozen  bool
	failPut int // the next writes refused as written by another writer
	labels  map[string]map[string]string
	// The region's control-plane nodes, by name, with the mark that says which
	// key pair the k3s file of their etcd snapshots holds ("" none, as first
	// boot leaves them). The file follows the seed, as if a step rewrote it on
	// each node, unless firstBoot leaves the nodes as they are.
	cpNodes   map[string]string
	firstBoot bool
	// refusedAK is an access key the region's cloud controller reports the
	// cloud refuses, once rolled onto it.
	refusedAK string
	// rolls are the Deployments read by name; down is a region without answer.
	rolls map[string]*fakeRoll
	down  error
	// tokens are the logins the region accepts, with their account; a removed
	// account loses its logins unless keepsTokens. noTokens is a region whose
	// token controller fills no Secret, noRights are the accounts without
	// rights, and away is a region that answers no login.
	tokens      map[string]string
	keepsTokens bool
	keepsFirst  bool // a login outlives its deleted Secret
	noTokens    bool
	noRights    map[string]bool
	away        error
}

func newCluster() *fakeCluster {
	f := &fakeCluster{cms: map[string]map[string]string{}, data: map[string]map[string]string{}, objects: map[string]bool{},
		changed: map[string]time.Time{}, rv: map[string]int{}, log: &[]string{}, labels: map[string]map[string]string{}}
	for _, p := range parentObjects {
		f.objects[p] = true
	}
	return f
}

// readersRec is the pivot's record of the bring-up readers of the fixture's
// pack: one Secret, kube-system/routes, that one Deployment reads.
const readersRec = `[{"namespace":"kube-system","secret":"routes","fields":{"access_key":"HW_AK","secret_key":"HW_SK"}}]`

func (f *fakeCluster) secretJSON(id string, list bool) []byte {
	ns, name, _ := strings.Cut(id, "/")
	d := map[string]string{}
	for k, v := range f.data[id] {
		d[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	obj := map[string]interface{}{"apiVersion": "v1", "kind": "Secret", "data": d, "metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": f.labels[id],
		"resourceVersion": strconv.Itoa(f.rv[id] + 1), "creationTimestamp": "2026-01-01T00:00:00Z",
		"managedFields": []interface{}{map[string]interface{}{"time": f.changed[id].UTC().Format(time.RFC3339)}}}}
	if list {
		items := []interface{}{}
		if f.data[id] != nil {
			items = append(items, obj)
		}
		obj = map[string]interface{}{"items": items}
	}
	b, _ := json.Marshal(obj)
	return b
}

// Get answers the reads of the bring-up stages.
func (f *fakeCluster) Get(_ context.Context, path string) (int, []byte, error) {
	p, q, _ := strings.Cut(path, "?")
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case len(parts) == 6 && parts[4] == "secrets":
		if f.data[parts[3]+"/"+parts[5]] == nil {
			return http.StatusNotFound, []byte(`{"message":"not found"}`), nil
		}
		return http.StatusOK, f.secretJSON(parts[3]+"/"+parts[5], false), nil
	case len(parts) == 5 && parts[4] == "secrets":
		v, _ := url.ParseQuery(q)
		return http.StatusOK, f.secretJSON(parts[3]+"/"+strings.TrimPrefix(v.Get("fieldSelector"), "metadata.name="), true), nil
	case path == "/apis/apps/v1/namespaces/kube-system/deployments":
		return http.StatusOK, []byte(`{"items":[{"metadata":{"name":"routes","generation":1},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"routes"}},` +
			`"template":{"spec":{"containers":[{"envFrom":[{"secretRef":{"name":"routes"}}]}]}}},` +
			`"status":{"observedGeneration":1,"replicas":1,"updatedReplicas":1,"availableReplicas":1}}]}`), nil
	case len(parts) == 6 && parts[4] == "configmaps":
		if f.cms[parts[3]+"/"+parts[5]] == nil {
			return http.StatusNotFound, nil, nil
		}
		b, _ := json.Marshal(map[string]interface{}{"data": f.cms[parts[3]+"/"+parts[5]]})
		return http.StatusOK, b, nil
	case path == "/api/v1/namespaces/kube-system/pods?labelSelector=app%3Droutes":
		return http.StatusOK, []byte(`{"items":[{"metadata":{"name":"routes-1","creationTimestamp":"` + f.podsAt.UTC().Format(time.RFC3339) + `"}}]}`), nil
	case path == "/api/v1/nodes?labelSelector=node-role.kubernetes.io%2Fcontrol-plane%3Dtrue":
		items := []interface{}{}
		for name, mark := range f.cpNodes {
			meta := map[string]interface{}{"name": name}
			if mark != "" {
				meta["annotations"] = map[string]string{"catalyst.openova.io/etcd-snapshot-key": mark}
			}
			items = append(items, map[string]interface{}{"metadata": meta})
		}
		b, _ := json.Marshal(map[string]interface{}{"items": items})
		return http.StatusOK, b, nil
	case len(parts) == 7 && parts[5] == "deployments":
		if f.down != nil {
			return 0, nil, f.down
		}
		if d := f.rolls[p]; d != nil {
			return http.StatusOK, d.json(), nil
		}
	case len(parts) == 6 && parts[0] == "apis":
		return http.StatusOK, []byte(`{"items":[]}`), nil
	}
	return http.StatusNotFound, []byte(`{"message":"no such path in the fake"}`), nil
}

// Put replaces a Secret, refusing a stale version; a change of the bootstrap
// Secret is rendered and rolled at once unless the region is frozen.
func (f *fakeCluster) Put(_ context.Context, path string, body []byte) (int, []byte, error) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	id := parts[3] + "/" + parts[5]
	var o struct {
		Metadata struct {
			ResourceVersion string
			Labels          map[string]string
		}
		Data map[string][]byte
	}
	if err := json.Unmarshal(body, &o); err != nil || len(parts) != 6 || parts[4] != "secrets" {
		return http.StatusBadRequest, nil, nil
	}
	if f.failPut > 0 {
		f.failPut--
		return http.StatusConflict, []byte(`{"message":"the object has been modified"}`), nil
	}
	if o.Metadata.ResourceVersion != strconv.Itoa(f.rv[id]+1) {
		return http.StatusConflict, []byte(`{"message":"the object has been modified"}`), nil
	}
	f.rv[id]++
	f.labels[id] = o.Metadata.Labels
	f.data[id] = map[string]string{}
	for k, v := range o.Data {
		f.data[id][k] = string(v)
	}
	f.changed[id] = *f.clock
	*f.log = append(*f.log, f.name+" update "+id)
	if id == seedPath && !f.frozen {
		f.renderStorage()
	}
	if id == bootPath && !f.frozen {
		f.data["kube-system/routes"] = map[string]string{"HW_AK": f.data[id]["huawei-ak"], "HW_SK": f.data[id]["huawei-sk"]}
		f.changed["kube-system/routes"] = *f.clock
		f.podsAt = f.clock.Add(time.Second)
		// The rolled controller calls the cloud and reports the outcome.
		report := map[string]string{"reconciledAt": f.podsAt.Add(time.Second).UTC().Format(time.RFC3339), "error": ""}
		if f.refusedAK == f.data[id]["huawei-ak"] {
			report["error"] = `update members: status 401: {"error_code":"APIGW.0301"}`
		}
		b, _ := json.Marshal(report)
		f.cms["kube-system/cc-status"] = map[string]string{"gateway": string(b)}
	}
	return http.StatusOK, body, nil
}

const (
	seedPath    = "flux-system/bootstrap-seed"
	storagePath = "flux-system/object-storage"
	veleroPath  = "velero/velero-objectstorage-credentials"
)

// regionsFix is SOVEREIGN_REGIONS_JSON of the regions r1, of huawei, and r2.
func regionsFix(peer string) string {
	return `[{"cloudRegion":"r1","provider":"huawei"},{"cloudRegion":"r2","provider":"` + peer + `"}]`
}

// setSeed puts a key pair of the object storage into the seed, as first boot
// does, and renderStorage is Flux rendering it into object-storage, the
// registry's and the backup's release that one into their own Secrets, and the
// reflector its two copies.
func (f *fakeCluster) setSeed(ak, sk string) {
	b := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	f.data[seedPath] = map[string]string{"OBJECT_STORAGE_ACCESS_KEY": b(ak), "OBJECT_STORAGE_SECRET_KEY": b(sk)}
	f.renderStorage()
}

func (f *fakeCluster) renderStorage() {
	d := func(k string) string {
		b, _ := base64.StdEncoding.DecodeString(f.data[seedPath][k])
		return string(b)
	}
	ak, sk := d("OBJECT_STORAGE_ACCESS_KEY"), d("OBJECT_STORAGE_SECRET_KEY")
	if !f.firstBoot {
		f.cpNodes = map[string]string{f.name + "-cp1": bringup.Fingerprint(map[string]string{bringup.StorageAccessKey: ak, bringup.StorageSecretKey: sk})}
	}
	f.data[storagePath] = map[string]string{"s3-access-key": ak, "s3-secret-key": sk}
	f.data["harbor/harbor-objectstorage-credentials"] = map[string]string{"REGISTRY_STORAGE_S3_ACCESSKEY": ak, "REGISTRY_STORAGE_S3_SECRETKEY": sk}
	for _, ns := range []string{"crossplane-system", "openbao", "shared-data", "gitea", "powerdns", "powerdns-admin", "cnpg", "org-services", "chargeback", "notification", "ops-records", "ate-system"} {
		f.data[ns+"/object-storage"] = f.data[storagePath]
	}
	f.data[veleroPath] = map[string]string{"cloud": "[default]\naws_access_key_id=" + ak + "\naws_secret_access_key=" + sk + "\n"}
}

// driversOn names the key the region's reader runs on: own when the rendered
// Secret holds the own key and its Pods started after it changed.
func (f *fakeCluster) driversOn() string {
	r := f.data["kube-system/routes"]
	switch {
	case r["HW_AK"] == "own-ak" && r["HW_SK"] == "own-sk" && !f.podsAt.Before(f.changed["kube-system/routes"]):
		return "own"
	case r["HW_AK"] == "own-ak":
		return "own key rendered, Pods not rolled"
	}
	return "boot"
}

func (f *fakeCluster) configMap(_ context.Context, ns, name string) (map[string]string, error) {
	m, ok := f.cms[ns+"/"+name]
	if !ok {
		return nil, nil
	}
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out, nil
}

func (f *fakeCluster) patchConfigMap(_ context.Context, ns, name string, data map[string]string) error {
	m, ok := f.cms[ns+"/"+name]
	if !ok {
		return errors.New("no such ConfigMap")
	}
	for k, v := range data {
		if v == "" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	return nil
}

func (f *fakeCluster) secretData(_ context.Context, ns, name string) (map[string]string, error) {
	return f.data[ns+"/"+name], nil
}

func (f *fakeCluster) exists(_ context.Context, path string) (bool, error) {
	return f.objects[path], nil
}

func (f *fakeCluster) remove(_ context.Context, path string) error {
	delete(f.objects, path)
	if account, ok := strings.CutPrefix(path, kubeSystem+"/serviceaccounts/"); ok && !f.keepsTokens {
		for tok, of := range f.tokens {
			if of == account {
				delete(f.tokens, tok)
			}
		}
	}
	if name, ok := strings.CutPrefix(path, kubeSystem+"/secrets/"); ok {
		if !f.keepsFirst && !f.keepsTokens {
			delete(f.tokens, f.data["kube-system/"+name]["token"])
		}
		delete(f.data, "kube-system/"+name)
	}
	return nil
}

// create stands in for the token controller too: the new token Secret is
// filled at once, always with the same token for its name. An object that
// exists is left as it is.
func (f *fakeCluster) create(_ context.Context, path string, body []byte) error {
	var o struct {
		Metadata struct {
			Name, Namespace string
			Annotations     map[string]string
		}
	}
	if err := json.Unmarshal(body, &o); err != nil {
		return err
	}
	path += "/" + o.Metadata.Name
	if f.objects[path] {
		return nil
	}
	f.objects[path] = true
	f.created = append(f.created, path)
	if account := o.Metadata.Annotations["kubernetes.io/service-account.name"]; account != "" && !f.noTokens {
		tok := map[string]string{regionPeerFirst: firstTokenFix, regionPeerToken: ownTokenFix}[o.Metadata.Name]
		f.data[o.Metadata.Namespace+"/"+o.Metadata.Name] = map[string]string{"token": tok}
		f.tokens[tok] = account
	}
	return nil
}

func (f *fakeCluster) secrets(context.Context) ([]secretItem, error) { return f.list, nil }

// fakeStore holds OpenBao's records and refuses what the policy sovereign-ops
// of the openbao chart (platform/openbao/chart/templates/_config.tpl) refuses
// the Job: it reads and writes below catalyst/tofu/ and catalyst/cloud/ and
// reads the custody bundle. It has no delete: the step deletes nothing.
type fakeStore struct {
	data map[string]map[string]interface{}
}

func policyAllows(path string, write bool) bool {
	if path == custodyPath || strings.HasPrefix(path, custodyPath+"/") {
		return !write
	}
	return strings.HasPrefix(path, "catalyst/tofu/") || strings.HasPrefix(path, "catalyst/cloud/")
}

func (s *fakeStore) get(_ context.Context, path string) (map[string]interface{}, error) {
	if !policyAllows(path, false) {
		return nil, fmt.Errorf("read %s: permission denied", path)
	}
	return s.data[path], nil
}

func (s *fakeStore) put(_ context.Context, path string, data map[string]interface{}) error {
	if !policyAllows(path, true) {
		return fmt.Errorf("write %s: permission denied", path)
	}
	s.data[path] = data
	return nil
}

func (s *fakeStore) update(ctx context.Context, path string, change func(map[string]interface{}) (map[string]interface{}, error)) error {
	held, err := s.get(ctx, path)
	if err != nil {
		return err
	}
	next, err := change(held)
	if err != nil || next == nil {
		return err
	}
	// As OpenBao gives it back: a list of any values.
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	var kept map[string]interface{}
	if err := json.Unmarshal(b, &kept); err != nil {
		return err
	}
	return s.put(ctx, path, kept)
}

// fakeIdentity answers provider-identity: the probe accepts the key until it
// is revoked, unless accepted says otherwise. probes keeps the key of every
// probe.
type fakeIdentity struct {
	calls    []string
	probes   []map[string]string
	revoked  bool
	accepted bool
	// log and drivers write each call into the run's log with the key the
	// bring-up drivers of every region run on at that moment.
	log     *[]string
	drivers func() string
	refuse  map[string]bool // access keys the cloud never accepts
	// What a cloud, by its provider, does with the access the creation opened
	// for the parent: closed once the close was called, unless it is in stays;
	// the first slow reads after the close still say open. silent names the
	// verb the cloud gives no answer to.
	closed, stays map[string]bool
	slow          map[string]int
	silent        map[string]string
	access        map[string][]string // the input of each parent-access call
	each          []string            // each call as "<verb> <provider>"
}

// parentAccess answers the two parent-access verbs.
func (f *fakeIdentity) parentAccess(verb, provider string, stdin []byte) ([]byte, []byte, int, error) {
	if f.access == nil {
		f.access, f.closed = map[string][]string{}, map[string]bool{}
	}
	f.access[provider] = append(f.access[provider], string(stdin))
	if verb == "parent-access-close" {
		f.closed[provider] = true
		return []byte("{}\n"), nil, 0, nil
	}
	if f.closed[provider] && !f.stays[provider] {
		if f.slow[provider] == 0 {
			return []byte(`{"open":[]}`), nil, 0, nil
		}
		f.slow[provider]--
	}
	return []byte(`{"open":["the filter of ` + provider + ` lets 192.0.2.10/32 reach port 6443"]}`), nil, 0, nil
}

func (f *fakeIdentity) run(_ context.Context, _ string, _ []string, stdin []byte, args ...string) ([]byte, []byte, int, error) {
	f.calls = append(f.calls, args[0])
	f.each = append(f.each, args[0]+" "+args[2])
	if f.log != nil {
		*f.log = append(*f.log, args[0]+" ("+f.drivers()+")")
	}
	if f.silent[args[2]] == args[0] {
		return nil, []byte("no answer"), 1, nil
	}
	switch args[0] {
	case "parent-access-close", "parent-access-read":
		return f.parentAccess(args[0], args[2], stdin)
	case "revoke":
		var in struct{ KeyID string }
		if err := json.Unmarshal(stdin, &in); err != nil || in.KeyID != "boot-ak" {
			return nil, []byte("wrong key id"), 1, nil
		}
		f.revoked = true
		return []byte("{}"), nil, 0, nil
	case "probe":
		var in struct{ Credentials map[string]string }
		if err := json.Unmarshal(stdin, &in); err != nil {
			return nil, []byte("bad input"), 1, nil
		}
		// The pack whose cloud has an address of its own gets it with the region
		// and the TLS setting beside the key, another pack gets the key alone.
		for name, want := range callFix {
			got, given := in.Credentials[name]
			if (args[2] == "huawei" && got != want) || (args[2] != "huawei" && given) {
				return nil, []byte("the setting " + name + " is wrong for " + args[2]), 1, nil
			}
			delete(in.Credentials, name)
		}
		f.probes = append(f.probes, in.Credentials)
		// The cloud rejects a key it never had (refuse) and, once revoked or
		// deleted, the bootstrap key; it accepts every other key.
		boot := in.Credentials["access_key"] == "boot-ak" || in.Credentials["hcloud_token"] == "boot-tok"
		if !f.refuse[in.Credentials["access_key"]] && !f.refuse[in.Credentials["aws_access_key"]] && (f.accepted || !f.revoked || !boot) {
			return []byte(`{"accepted":true}`), nil, 0, nil
		}
		return []byte(`{"accepted":false}`), nil, 3, nil
	}
	return nil, nil, 4, nil
}

type fixture struct {
	own, peer *fakeCluster
	store     *fakeStore
	identity  *fakeIdentity
	api       *fakeAPI
	calls     int
	query     string                 // the query of the last call to the parent
	body      map[string]interface{} // the body of that call
	stored    []pivot.StoredState    // the states of the Sovereign's bucket; nil: as the bundle has them
	answer    int
	reply     string
	cfg       config
	d         deps
	git       *fake.Writer // the regions repository in the Sovereign's Gitea
	gitCalls  int
	log       *[]string // the bring-up writes and the cloud calls, in order
	peerFile  string    // the key of the further region's kubeconfig
}

const (
	// regionsRepo and inputsPath are where ownership-pivot committed the plain
	// inputs of the bootstrap unit provisioner-access for the region r1.
	regionsRepo = "openova/sovereign-regions"
	inputsPath  = "clusters/t1.omani.works/regions/r1/platform/root/provisioner-access-inputs.yaml"
	unitVars    = `{"admin_cidrs":["198.51.100.0/24"],"provisioner_cidrs":["192.0.2.10/32"]}`
)

// inputsDoc is the ConfigMap of the unit's plain inputs with vars as its JSON.
func inputsDoc(vars string) []byte {
	b, _ := json.Marshal(vars)
	return []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: provisioner-access-inputs\n  namespace: catalyst-infra\ndata:\n  inputs.auto.tfvars.json: " + string(b) + "\n")
}

// committedVars is the JSON of the unit's inputs as the repository holds them.
func (f *fixture) committedVars(t *testing.T) map[string]interface{} {
	t.Helper()
	g, err := pivot.RegionGit(f.git, "t1.omani.works", "r1", regionsRepo)
	if err != nil {
		t.Fatal(err)
	}
	raw, _, err := f.git.Read(context.Background(), g.Scope, g.Repo, inputsPath)
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	var vars map[string]interface{}
	if err := sigyaml.Unmarshal(raw, &cm); err != nil || json.Unmarshal([]byte(cm.Data["inputs.auto.tfvars.json"]), &vars) != nil {
		t.Fatalf("the committed inputs %s: %v", raw, err)
	}
	return vars
}

// released is a report of the parent's lifecycle.Report as the parent writes
// it for a released Sovereign: every field, every place empty.
const released = `{"deploymentId":"dep-1","sovereignFQDN":"t1.omani.works","state":"released","holds":{"tofuWorkdir":false,"stateFile":false,"variablesFile":false,"kubeconfigs":0,"peerTokens":0,"otherFiles":0,"clusterClients":0,"cacheSnapshots":0,"jobRecords":0,"cloudCredential":false,"standingLoops":0,"releaseToken":false,"deploymentRecord":"tombstone"},"cloudAccount":"owner-held","generatedAt":"2026-12-17T10:00:00Z","found":[],"notKnown":[],"nothingHeld":true}`

func newFixture(t *testing.T, mode string) *fixture {
	t.Helper()
	f := &fixture{own: newCluster(), peer: newCluster(), identity: &fakeIdentity{}, answer: http.StatusOK, reply: released}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls++
		f.query = r.URL.RawQuery
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.body = body
		if r.URL.Path != "/api/v1/handover/finalise/dep-1" || r.Header.Get("Authorization") != "Bearer rel-tok" ||
			body["bootstrapAccessRevoked"] != true || body["cloudCredentialRevoked"] != true || body["stateLineage"] != "lin-1" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(f.answer)
		if f.answer == http.StatusOK || f.reply != released {
			_, _ = w.Write([]byte(f.reply))
		}
	}))
	t.Cleanup(srv.Close)
	f.own.cms["flux-system/sovereign-variables"] = map[string]string{"PROVIDER": "huawei", "SOVEREIGN_DEPLOYMENT_ID": "dep-1",
		"CLOUD_CREDENTIAL_MODE": mode, "ORIGIN_PARENT_API_URL": srv.URL, "SOVEREIGN_REGION_CANONICAL_LABEL": "r1",
		"SOVEREIGN_FQDN": "t1.omani.works", "SOVEREIGN_REGIONS_JSON": regionsFix("huawei")}
	f.own.cms["flux-system/sovereign-release"] = map[string]string{"GITOPS_REVISION": "main"}
	f.own.cms[statusKey] = map[string]string{"pivot.stateSerial": "3", "pivot.stateLineage": "lin-1", "pivot.plan-gate": "done",
		pivot.KeyBootstrapSecretKeys: huaweiKeys, pivot.KeyBootstrapUnits: `["provisioner-access"]`, pivot.KeyBringUpReaders: readersRec,
		pivot.KeyObjectStorageFields: `{"access-key":"access_key","secret-key":"secret_key"}`}
	// Both regions: the bootstrap Secret with the bootstrap key, the reader
	// rendered from it, its Pods started an hour before; one log, one clock.
	clock := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	log := []string{}
	f.log = &log
	f.own.name, f.peer.name = "r1", "r2"
	for _, c := range []*fakeCluster{f.own, f.peer} {
		c.log, c.clock = f.log, &clock
		c.data[bootPath] = map[string]string{"huawei-ak": "boot-ak", "huawei-sk": "boot-sk", "huawei-project-id": "p-1"}
		c.data["kube-system/routes"] = map[string]string{"HW_AK": "boot-ak", "HW_SK": "boot-sk"}
		c.setSeed("boot-ak", "boot-sk")
		c.changed[bootPath], c.changed["kube-system/routes"] = clock.Add(-2*time.Hour), clock.Add(-2*time.Hour)
		c.podsAt = clock.Add(-time.Hour)
	}
	f.identity.log = f.log
	f.identity.drivers = func() string { return "r1 " + f.own.driversOn() + ", r2 " + f.peer.driversOn() }
	f.git = fake.New()
	t.Cleanup(f.git.Close)
	f.git.Put(gitwrite.Repo{Owner: "openova", Name: "sovereign-regions"}, inputsPath, inputsDoc(unitVars))
	f.own.data[bootPath] = map[string]string{"huawei-ak": "boot-ak", "huawei-sk": "boot-sk", "huawei-project-id": "p-1"}
	f.store = &fakeStore{data: map[string]map[string]interface{}{
		"catalyst/cloud/huawei/sovereign":  {"credentials": map[string]interface{}{"access_key": "own-ak", "secret_key": "own-sk"}},
		"catalyst/cloud/hetzner/sovereign": {"credentials": map[string]interface{}{"hcloud_token": "own-tok"}},
		"catalyst/cloud/aws/sovereign":     {"credentials": map[string]interface{}{"aws_access_key": "aws-own-ak", "aws_secret_key": "aws-own-sk"}},
		custodyPath:                        {"deploymentId": "dep-1", "releaseToken": "rel-tok"},
	}}
	f.withFiles("terraform.tfstate")
	f.cfg = config{statusNS: "catalyst", statusName: "self-sovereign-cutover-status", workdir: t.TempDir(), peerSecret: "cutover-secondary-kubeconfigs",
		bootSecret: bootPath, keyIDField: "access_key", repo: regionsRepo, propagateDeadline: 10 * time.Minute, propagateInterval: 30 * time.Second, readLimit: readLimit}
	f.d = deps{
		git: func(_ context.Context, fqdn string) (gitwrite.Writer, string, error) {
			f.gitCalls++
			if fqdn != "t1.omani.works" {
				return nil, "", fmt.Errorf("the Gitea of %s", fqdn)
			}
			return f.git, "git-tok", nil
		},
		cluster:  f.own,
		login:    func(context.Context) (store, string, error) { return f.store, "bao-token", nil },
		identity: f.identity,
		http:     srv.Client(),
		now:      func() time.Time { return *f.own.clock },
		sleep: func(_ context.Context, d time.Duration) error {
			*f.own.clock = f.own.clock.Add(d)
			return nil
		},
	}
	f.d.states = f.bucketStates
	f.withPeer("r2.yaml")
	newAPI(t, f)
	return f
}

// callFix are the settings of a call to the fixture's huawei cloud.
var callFix = map[string]string{"region": "cloud-region-1", "cloud_api_domain": "cloud.example.test", "cloud_api_insecure_tls": "true"}

// firstCloudVars are the variables of the first cloud's bootstrap run, with an
// API address when its pack declares one.
func (f *fixture) firstCloudVars() string {
	vars := map[string]interface{}{"region": "r-1", "regions": []map[string]string{{"code": "r1", "cloud_region": callFix["region"]}}}
	if f.own.cms["flux-system/sovereign-variables"]["PROVIDER"] == "huawei" {
		vars["cloud_api_domain"], vars["cloud_api_insecure_tls"] = callFix["cloud_api_domain"], callFix["cloud_api_insecure_tls"]
	}
	b, _ := json.Marshal(vars)
	return base64.StdEncoding.EncodeToString(b)
}

// peerVars are the variables of each run on the second cloud: the parent's
// address range and the sovereign-admin's, and a number a rewrite must keep.
const peerVars = `{"admin_cidrs":["198.51.100.0/24"],"aws_access_key":"aws-own-ak","budget":12345678901234567890,"provisioner_cidrs":["192.0.2.10/32"],"regions":[{"cloud_region":"eu-central-1","code":"r2"}]}`

// withFiles makes the custody bundle hold these files, each a small state, and
// the variables of the first cloud's run and of the run of each further state.
func (f *fixture) withFiles(names ...string) {
	files := map[string]string{varsName: f.firstCloudVars()}
	for _, n := range names {
		files[n] = base64.StdEncoding.EncodeToString([]byte(`{"version":4,"serial":3,"lineage":"lin-1"}`))
		if dir := strings.TrimSuffix(n, stateName); dir != "" && dir != n {
			vars := unitVars
			if strings.Contains(dir, "~r1/") {
				vars = peerVars
			}
			files[dir+varsName] = base64.StdEncoding.EncodeToString([]byte(vars))
		}
	}
	b, _ := json.Marshal(files)
	f.store.data[custodyPath]["files"] = string(b)
}

// tookOver records what the ownership pivot records of a second cloud (aws, whose
// first region is the second one) with the bootstrap units units, for the states
// withFiles stores.
func (f *fixture) tookOver(units ...string) {
	rec, _ := json.Marshal([]pivot.CloudGroup{{Name: "r1", Provider: "aws", Units: units}})
	st := f.status()
	st[pivot.KeyCloudGroups], st["pivot.state-push"] = string(rec), "done"
	st["pivot.cloud.r1.stateSerial"], st["pivot.cloud.r1.stateLineage"], st["pivot.cloud.r1.planSerial"] = "3", "lin-1", "3"
	st["pivot.cloud.r1.planKey"] = cloudkey.Fingerprint("aws", map[string]string{"aws_access_key": "aws-own-ak", "aws_secret_key": "aws-own-sk"})
	for _, name := range append([]string{""}, units...) {
		if name != "" {
			name = "-" + name
		}
		f.store.data[pivot.GroupInputsPath("sovereign-base-r1"+name)] = map[string]interface{}{"variables": peerVars, "deploymentId": "dep-1"}
	}
	for _, u := range units {
		st["pivot.cloud.r1.unit."+u+".stateSerial"], st["pivot.cloud.r1.unit."+u+".stateLineage"] = "3", "lin-1"
	}
}

func (f *fixture) status() map[string]string { return f.own.cms[statusKey] }

// releaser is the step as run builds it, for a test of one sub-step.
func (f *fixture) releaser(t *testing.T) *releaser {
	t.Helper()
	k, err := readKit(context.Background(), f.own)
	if err != nil {
		t.Fatal(err)
	}
	return &releaser{cfg: f.cfg, d: f.d, kit: k, bao: f.store, status: f.status(), red: &redactor{}}
}

// mutate is the released report with fn applied to its JSON.
func mutate(t *testing.T, fn func(m map[string]interface{})) string {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(released), &m); err != nil {
		t.Fatal(err)
	}
	fn(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func holdsOf(m map[string]interface{}) map[string]interface{} {
	h, _ := m["holds"].(map[string]interface{})
	return h
}

// jsonNames are the JSON names of the fields of a struct, sorted.
func jsonNames(v interface{}) []string {
	typ := reflect.TypeOf(v)
	var out []string
	for i := 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func TestReleaseRunsEveryStepInOrder(t *testing.T) {
	f := newFixture(t, "minted")
	ev, err := run(context.Background(), f.cfg, f.d)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(ev) != 5 || f.calls != 1 {
		t.Fatalf("evidence %q, parent calls %d", ev, f.calls)
	}
	// The probe of the own key before any bring-up write, then revoke-old,
	// verify-old-dead and custody-proof's own probe, each with the bootstrap
	// key read under the pack's keys.
	if got := strings.Join(f.identity.calls, ","); got != "probe,revoke,probe,probe" {
		t.Fatalf("provider-identity calls %s", got)
	}
	if !reflect.DeepEqual(f.identity.probes[0], map[string]string{"access_key": "own-ak", "secret_key": "own-sk"}) {
		t.Fatalf("the first probe is of %v, not the own key", f.identity.probes[0])
	}
	for _, p := range f.identity.probes[1:] {
		if !reflect.DeepEqual(p, map[string]string{"access_key": "boot-ak", "secret_key": "boot-sk"}) {
			t.Fatalf("probe key %v", p)
		}
	}
	st := f.status()
	for _, k := range []string{"credential-revoke", "access-revoke", "session-key-renew", "release-call", "custody-proof"} {
		if st[subKey(k)] != "done" {
			t.Fatalf("%s not done: %v", k, st)
		}
	}
	if st["custodyHolder"] != "self" || st["cloudAccount"] != "owner-held" || len(st["custodyReportDigest"]) != 64 || st[keyDeletionOwed] != custodyPath {
		t.Fatalf("status %v", st)
	}
	// The custody bundle is kept: the cutover's retry and its internal trigger
	// read it to see the handover sealed until the chain is complete.
	rec, err := f.store.get(context.Background(), custodyPath)
	if err != nil || rec["deploymentId"] != "dep-1" {
		t.Fatalf("the custody bundle after a full pass: %v %v", rec, err)
	}
	for _, c := range []*fakeCluster{f.own, f.peer} {
		for _, p := range parentObjects {
			if c.objects[p] {
				t.Fatalf("%s left", p)
			}
		}
	}
	if tok := f.store.data[peerTokenPath+"r2"]["token"]; tok != ownTokenFix {
		t.Fatalf("peer token %v", tok)
	}
	if f.peer.tokens[formerTokenFix] != "" || f.carries() != ownTokenFix {
		t.Fatalf("the region accepts %v, the Sovereign's own kubeconfig carries %q", f.peer.tokens, f.carries())
	}
	for _, e := range ev {
		if strings.Contains(e, "rel-tok") || strings.Contains(e, "peer-token") || strings.Contains(e, "boot-sk") || strings.Contains(e, "git-tok") {
			t.Fatalf("evidence carries a secret: %s", e)
		}
	}
	// access-revoke committed the unit's address list empty, every other input
	// as it was, in one commit of that file alone.
	want := map[string]interface{}{"admin_cidrs": []interface{}{"198.51.100.0/24"}, "provisioner_cidrs": []interface{}{}}
	if got := f.committedVars(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("the committed inputs %v", got)
	}
	if c := f.git.Commits(); len(c) != 1 || !reflect.DeepEqual(c[0].Paths, []string{inputsPath}) {
		t.Fatalf("commits %+v", c)
	}
	if !strings.Contains(strings.Join(ev, "\n"), "emptied provisioner_cidrs of provisioner-access in ") {
		t.Fatalf("evidence %q", ev)
	}
	// A later step that fails is retried: this step runs again, passes without a second call and keeps the bundle.
	if ev, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 || len(ev) != 1 {
		t.Fatalf("second run: %q %v", ev, err)
	}
	if f.store.data[custodyPath] == nil {
		t.Fatal("the custody bundle went on a second run")
	}
	if c := f.git.Commits(); len(c) != 1 {
		t.Fatalf("a second run committed again: %+v", c)
	}
}

// TestAccessRevokeEmptiesTheUnitsAddressList: the parent's address list goes
// with the bootstrap unit's managed Workspace. A list filled again in Git is
// seen by access-revoke's check and emptied by its next run; custody-proof
// fails while it is not empty.
func TestAccessRevokeEmptiesTheUnitsAddressList(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	r := f.releaser(t)
	if ok, msg, err := r.accessHolds(ctx); err != nil || ok || !strings.Contains(msg, "provisioner_cidrs of the bootstrap unit provisioner-access is not empty in "+inputsPath) {
		t.Fatalf("before the revoke: %v %q %v", ok, msg, err)
	}
	if _, _, err := r.accessRevoke(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, msg, err := r.accessHolds(ctx); err != nil || !ok {
		t.Fatalf("after the revoke: %v %q %v", ok, msg, err)
	}
	if f.gitCalls != 1 {
		t.Fatalf("the Gitea writer was made %d times in one run", f.gitCalls)
	}
	if _, err := run(ctx, f.cfg, f.d); err != nil {
		t.Fatalf("run: %v", err)
	}
	// Someone commits the parent's address again.
	f.git.Put(gitwrite.Repo{Owner: "openova", Name: "sovereign-regions"}, inputsPath, inputsDoc(unitVars))
	r = f.releaser(t)
	if ok, _, err := r.accessHolds(ctx); err != nil || ok {
		t.Fatalf("a filled list holds: %v %v", ok, err)
	}
	if ev, _, err := r.custodyProof(ctx); err == nil || !strings.Contains(err.Error(), "provisioner_cidrs of the bootstrap unit provisioner-access") {
		t.Fatalf("custody-proof with a filled list: %q %v", ev, err)
	}
	ev, _, err := r.accessRevoke(ctx)
	if err != nil || !strings.Contains(ev, "emptied provisioner_cidrs of provisioner-access in ") {
		t.Fatalf("second revoke: %q %v", ev, err)
	}
	if got := f.committedVars(t)["provisioner_cidrs"]; !reflect.DeepEqual(got, []interface{}{}) {
		t.Fatalf("provisioner_cidrs %v", got)
	}
	// Emptied already: no commit.
	n := len(f.git.Commits())
	if ev, _, err := r.accessRevoke(ctx); err != nil || !strings.Contains(ev, "provisioner_cidrs of provisioner-access already empty") || len(f.git.Commits()) != n {
		t.Fatalf("third revoke: %q %v, commits %d", ev, err, len(f.git.Commits())-n)
	}
}

// TestAccessRevokeRefusesWhatItCannotEmpty: a unit the hand-over knows no
// input of, a bad record, a file base-commit never committed and a Gitea that
// cannot be reached each stop access-revoke before it reports done, with no
// commit and no token in the message. With no unit the Gitea is not reached.
func TestAccessRevokeRefusesWhatItCannotEmpty(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		set  func(f *fixture)
		want string
	}{
		"unknown unit": {func(f *fixture) { f.status()[pivot.KeyBootstrapUnits] = `["dns-delegation"]` }, "knows no access input of the bootstrap unit dns-delegation"},
		"bad record":   {func(f *fixture) { f.status()[pivot.KeyBootstrapUnits] = `provisioner-access` }, pivot.KeyBootstrapUnits},
		"no record":    {func(f *fixture) { delete(f.status(), pivot.KeyBootstrapUnits) }, "state-push has not recorded"},
		"no file": {func(f *fixture) {
			f.git = fake.New()
			t.Cleanup(f.git.Close)
		}, inputsPath + " is not in the repository"},
		"no gitea": {func(f *fixture) {
			f.d.git = func(context.Context, string) (gitwrite.Writer, string, error) {
				return nil, "git-tok", errors.New("login git-tok refused")
			}
		}, "login"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "minted")
			tc.set(f)
			r := f.releaser(t)
			_, _, err := r.accessRevoke(ctx)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("access-revoke: %v", err)
			}
			if strings.Contains(r.red.clean(err.Error()), "git-tok") {
				t.Fatalf("the token is not redacted: %v", err)
			}
			if len(f.git.Commits()) != 0 {
				t.Fatalf("commits %+v", f.git.Commits())
			}
		})
	}
	f := newFixture(t, "minted")
	f.status()[pivot.KeyBootstrapUnits] = `[]`
	r := f.releaser(t)
	if _, _, err := r.accessRevoke(ctx); err != nil || f.gitCalls != 0 {
		t.Fatalf("with no unit: %v, Gitea reached %d times", err, f.gitCalls)
	}
	if ok, msg, err := r.accessHolds(ctx); err != nil || !ok {
		t.Fatalf("with no unit: %v %q %v", ok, msg, err)
	}
}

func TestProofFailsOnStrayParentSecret(t *testing.T) {
	f := newFixture(t, "minted")
	f.own.list = []secretItem{{Namespace: "flux-system", Name: "pdm-basicauth", Keys: []string{"username"}},
		{Namespace: "flux-system", Name: "ghcr-pull", Keys: []string{"ghcr_pull_token"}},
		// The Sovereign's own PowerDNS, mail and Harbor credentials.
		{Namespace: "powerdns", Name: "powerdns-api-credentials", Keys: []string{"api-key"}},
		{Namespace: "catalyst-system", Name: "sovereign-smtp-credentials", Keys: []string{"password"}},
		{Namespace: "flux-system", Name: "bootstrap-seed", Keys: []string{"HARBOR_ROBOT_TOKEN", "GHCR_PULL_DOCKERCONFIGJSON"}}}
	f.peer.list = []secretItem{{Namespace: "dns", Name: "copied", Keys: []string{"POWERDNS_API_KEY"}},
		{Namespace: "apps", Name: "plain", Keys: []string{"password"}}}
	_, err := run(context.Background(), f.cfg, f.d)
	if err == nil {
		t.Fatal("custody-proof passed with a parent Secret in the Sovereign")
	}
	for _, want := range []string{"flux-system/pdm-basicauth", "dns/copied"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the failure does not name %s: %v", want, err)
		}
	}
	for _, not := range []string{"ghcr-pull", "apps/plain", "powerdns-api-credentials", "sovereign-smtp-credentials", "bootstrap-seed"} {
		if strings.Contains(err.Error(), not) {
			t.Fatalf("the failure names %s: %v", not, err)
		}
	}
	st := f.status()
	if f.store.data[custodyPath] == nil || st["custodyHolder"] == "self" || st[keyDeletionOwed] != "" || st[subKey("custody-proof")] == "done" {
		t.Fatalf("the custody proof passed with a stray Secret: status %v", st)
	}
	if !strings.Contains(st["rotation.lastError"], "custody-proof") {
		t.Fatalf("lastError %q", st["rotation.lastError"])
	}
	// The Secret removed, a later run passes without calling the parent again.
	f.own.list, f.peer.list = nil, nil
	if _, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 || f.status()["custodyHolder"] != "self" {
		t.Fatalf("rerun: %v, parent calls %d", err, f.calls)
	}
}

// TestBundleDeletedOnlyAfterProof: the custody bundle is never deleted by this
// step. The proof keeps it, and only once every condition holds records its
// deletion as owed for the end of the chain.
func TestBundleDeletedOnlyAfterProof(t *testing.T) {
	f := newFixture(t, "minted")
	f.identity.revoked = true
	r := f.releaser(t)
	at, err := r.replacePeerLogins(context.Background(), f.peers(t, r))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range formerObjects {
		_ = f.peer.remove(context.Background(), p)
	}
	if _, err := r.renewPeerLogins(context.Background(), f.peers(t, r), at); err != nil {
		t.Fatal(err)
	}
	for _, p := range parentObjects {
		delete(f.own.objects, p)
		delete(f.peer.objects, p)
	}
	stored := func(rep string) func() {
		return func() { f.store.data[reportPath] = map[string]interface{}{"report": rep} }
	}
	inputs := func(vars string) func() {
		return func() {
			f.git.Put(gitwrite.Repo{Owner: "openova", Name: "sovereign-regions"}, inputsPath, inputsDoc(vars))
		}
	}
	emptied := strings.Replace(unitVars, `["192.0.2.10/32"]`, `[]`, 1)
	inputs(emptied)()
	r.status[keySessionKey] = f.api.key()
	cases := []struct {
		name   string
		break_ func()
		heal   func()
		want   string
	}{
		{"service account left in a peer", func() { f.peer.objects[saPath] = true }, func() { delete(f.peer.objects, saPath) }, "r2 still has " + saPath},
		{"address list of the parent", inputs(unitVars), inputs(emptied), "provisioner_cidrs of the bootstrap unit provisioner-access is not empty"},
		{"address list unset", inputs(`{"admin_cidrs":[]}`), inputs(emptied), "provisioner_cidrs of the bootstrap unit provisioner-access is not empty"},
		{"no stored report", func() {}, stored(released), "no custody report"},
		{"report without cloud account", stored(strings.Replace(released, `"owner-held"`, `""`, 1)), stored(released), "names no cloud account"},
		{"stored report holds", stored(strings.Replace(released, `"kubeconfigs":0`, `"kubeconfigs":2`, 1)), stored(released), "the parent still holds kubeconfigs"},
		{"bootstrap key still accepted", func() { f.identity.accepted = true }, func() { f.identity.accepted = false }, "still accepts the bootstrap key"},
		{"another session key in use", func() { f.api.n = 2 }, func() { f.api.n = 1 }, `signs sessions with "kid-2"`},
		{"peer token missing", func() { delete(f.store.data, peerTokenPath+"r2") }, func() {
			f.store.data[peerTokenPath+"r2"] = map[string]interface{}{"token": ownTokenFix, "secret": regionPeerToken, "afterParent": "t"}
		}, "r2 has no login of the installation's own in OpenBao"},
		{"the parent's login accepted again", func() { f.peer.tokens[formerTokenFix] = formerPeer }, func() { delete(f.peer.tokens, formerTokenFix) }, stillAccepted},
		{"the parent's account left", func() { f.peer.objects[formerObjects[1]] = true }, func() { delete(f.peer.objects, formerObjects[1]) }, "r2 still has " + formerObjects[1]},
		{"a kubeconfig with another login", func() { f.own.data[peerSecretID][f.peerFile] = peerKubeconfig("other") }, func() {
			f.own.data[peerSecretID][f.peerFile] = peerKubeconfig(ownTokenFix)
		}, "r2: the installation's kubeconfig does not carry its own login"},
		{"the own login refused", func() { delete(f.peer.tokens, ownTokenFix) }, func() { f.peer.tokens[ownTokenFix] = regionPeer }, "r2 refuses the installation's own login"},
	}
	for _, c := range cases {
		c.break_()
		_, facts, err := r.custodyProof(context.Background())
		if err == nil || !strings.Contains(err.Error(), c.want) || facts != nil {
			t.Fatalf("%s: %v %v", c.name, err, facts)
		}
		if f.store.data[custodyPath] == nil {
			t.Fatalf("%s: the custody bundle was deleted", c.name)
		}
		c.heal()
	}
	_, facts, err := r.custodyProof(context.Background())
	if err != nil {
		t.Fatalf("proof: %v", err)
	}
	if f.store.data[custodyPath] == nil || facts["custodyHolder"] != "self" || facts["cloudAccount"] != "owner-held" || facts[keyDeletionOwed] != custodyPath {
		t.Fatalf("bundle %v facts %v", f.store.data[custodyPath], facts)
	}
	// The proof holds only with the deletion recorded as owed.
	r.status["custodyHolder"] = "self"
	if ok, _, _ := r.proofHolds(context.Background()); ok {
		t.Fatal("the proof holds without the deletion of the custody bundle recorded as owed")
	}
	r.status[keyDeletionOwed] = custodyPath
	if ok, _, _ := r.proofHolds(context.Background()); !ok {
		t.Fatal("the proof does not hold with every fact recorded")
	}
	// It goes on holding when the used bundle is removed.
	delete(r.status, keyDeletionOwed)
	r.status[pivot.KeyBundleDeletedAt] = "2026-12-31T10:00:00Z"
	if ok, _, _ := r.proofHolds(context.Background()); !ok {
		t.Fatal("the proof does not hold once the used custody bundle is removed")
	}
}

func TestNoReleaseCallBeforeRevocation(t *testing.T) {
	// revoked: whether the bootstrap key is revoked before the failure; it is
	// only once a plan with the own key passed.
	for name, c := range map[string]struct {
		prep    func(f *fixture)
		revoked bool
	}{
		"old key still accepted": {func(f *fixture) { f.identity.accepted = true }, true},
		"no plan with own key":   {func(f *fixture) { delete(f.status(), "pivot.plan-gate") }, false},
		"own key is the bootstrap key": {func(f *fixture) {
			f.own.data[bootPath] = map[string]string{"huawei-ak": "own-ak", "huawei-sk": "own-sk"}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "minted")
			c.prep(f)
			_, err := run(context.Background(), f.cfg, f.d)
			if err == nil || f.calls != 0 || f.identity.revoked != c.revoked || f.store.data[custodyPath] == nil {
				t.Fatalf("err %v, parent calls %d, revoked %v", err, f.calls, f.identity.revoked)
			}
			// A refusal before the revocation never reaches the cloud.
			if !c.revoked && len(f.identity.calls) != 0 {
				t.Fatalf("provider-identity called: %v", f.identity.calls)
			}
			if f.status()[subKey("release-call")] != "" || f.status()[subKey("credential-revoke")] != "" {
				t.Fatalf("status %v", f.status())
			}
		})
	}
	f := newFixture(t, "minted")
	f.identity.accepted = true
	f.identity.revoked = true
	if _, err := run(context.Background(), f.cfg, f.d); !errors.Is(err, rotation.ErrOldCredentialStillValid) {
		t.Fatalf("err %v", err)
	}
}

// The bootstrap key is read under the keys the ownership pivot recorded for
// the pack: a key absent or empty is an error that names it, never a key with
// nothing to revoke.
func TestBootKeyReadThroughThePivotsMapping(t *testing.T) {
	ctx := context.Background()
	// A hetzner Sovereign with a supplied key: the probes carry the token.
	f := newFixture(t, "supplied")
	f.own.cms["flux-system/sovereign-variables"]["PROVIDER"] = "hetzner"
	f.withFiles("terraform.tfstate")
	f.own.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = strings.ReplaceAll(regionsFix("hetzner"), "huawei", "hetzner")
	f.status()[pivot.KeyBootstrapSecretKeys] = `{"hcloud_token":"hcloud-token"}`
	f.status()[pivot.KeyBringUpReaders] = "[]"
	f.own.data[bootPath] = map[string]string{"hcloud-token": "boot-tok"}
	f.peer.data[bootPath] = map[string]string{"hcloud-token": "boot-tok"}
	f.identity.revoked = true
	if _, err := run(ctx, f.cfg, f.d); err != nil {
		t.Fatalf("hetzner: %v", err)
	}
	// Mode supplied asks only whether the cloud accepts the own key.
	if got := strings.Join(f.identity.calls, ","); got != "probe" || len(f.identity.probes) != 1 {
		t.Fatalf("hetzner provider-identity calls %q, probes %v", got, f.identity.probes)
	}
	if !reflect.DeepEqual(f.identity.probes[0], map[string]string{"hcloud_token": "own-tok"}) {
		t.Fatalf("hetzner: the first probe is of %v, not the own key", f.identity.probes[0])
	}

	for name, c := range map[string]struct {
		prep func(f *fixture)
		want string
	}{
		"secret key missing": {func(f *fixture) { delete(f.own.data[bootPath], "huawei-sk") },
			"the Secret flux-system/cloud-credentials has no value under the key huawei-sk (credential field secret_key)"},
		"secret key empty": {func(f *fixture) { f.own.data[bootPath]["huawei-sk"] = "  " },
			"the Secret flux-system/cloud-credentials has no value under the key huawei-sk (credential field secret_key)"},
		"keys under other names": {func(f *fixture) {
			f.own.data[bootPath] = map[string]string{"access_key": "boot-ak", "secret_key": "boot-sk"}
		}, "the Secret flux-system/cloud-credentials has no value under the key huawei-ak (credential field access_key)"},
		"no Secret": {func(f *fixture) { delete(f.own.data, bootPath) },
			"the Secret flux-system/cloud-credentials does not exist"},
		"no record of the pivot": {func(f *fixture) { delete(f.status(), pivot.KeyBootstrapSecretKeys) },
			"the status holds no pivot.bootstrapSecretKeys"},
		"record not a mapping": {func(f *fixture) { f.status()[pivot.KeyBootstrapSecretKeys] = `["huawei-ak"]` },
			"is not a mapping of credential field to Secret key"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "minted")
			c.prep(f)
			_, err := run(ctx, f.cfg, f.d)
			if err == nil || !strings.Contains(err.Error(), "credential-revoke: cannot read the bootstrap key: ") ||
				!strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "nothing to revoke") {
				t.Fatalf("run: %v", err)
			}
			if f.calls != 0 || len(f.identity.calls) != 0 || f.status()[subKey("credential-revoke")] != "" {
				t.Fatalf("parent calls %d, provider-identity %v, status %v", f.calls, f.identity.calls, f.status())
			}
			r := f.releaser(t)
			if _, _, err := r.credentialHolds(ctx); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("credentialHolds: %v", err)
			}
			if _, _, err := r.custodyProof(ctx); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("custodyProof: %v", err)
			}
			if len(f.identity.calls) != 0 {
				t.Fatalf("provider-identity called: %v", f.identity.calls)
			}
		})
	}

	// A pack that declares no bootstrap key has nothing to revoke, and no
	// bootstrap Secret to read.
	f = newFixture(t, "minted")
	f.status()[pivot.KeyBootstrapSecretKeys] = `{}`
	delete(f.own.data, bootPath)
	ev, err := run(ctx, f.cfg, f.d)
	if err != nil || len(ev) != 5 || ev[0] != "credential-revoke: the pack declares no bootstrap key: nothing to revoke" {
		t.Fatalf("no bootstrap key: %q %v", ev, err)
	}
	// A rerun that checks every step again still reaches no cloud.
	delete(f.status(), "custodyHolder")
	if _, err := run(ctx, f.cfg, f.d); err != nil || len(f.identity.calls) != 0 || f.calls != 1 {
		t.Fatalf("no bootstrap key, rerun: %v, provider-identity %v, parent calls %d", err, f.identity.calls, f.calls)
	}
}

// An address of the parent that is not https is refused before the step logs
// in to OpenBao or sends the release token.
func TestParentAddressMustBeHTTPS(t *testing.T) {
	plain := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plain++
		_, _ = w.Write([]byte(released))
	}))
	t.Cleanup(srv.Close)
	for _, addr := range []string{srv.URL, "https:///api", "parent.example"} {
		f := newFixture(t, "supplied")
		f.identity.revoked = true
		logins := 0
		login := f.d.login
		f.d.login = func(ctx context.Context) (store, string, error) {
			logins++
			return login(ctx)
		}
		f.d.http = srv.Client()
		f.own.cms["flux-system/sovereign-variables"]["ORIGIN_PARENT_API_URL"] = addr
		_, err := run(context.Background(), f.cfg, f.d)
		if err == nil || !strings.Contains(err.Error(), "ORIGIN_PARENT_API_URL is not an https address") {
			t.Fatalf("%s: %v", addr, err)
		}
		if plain != 0 || logins != 0 || f.calls != 0 || len(f.identity.calls) != 0 {
			t.Fatalf("%s: plain calls %d, logins %d, parent calls %d, provider-identity %v", addr, plain, logins, f.calls, f.identity.calls)
		}
	}
}

// The release tells the parent which mail service the Sovereign uses from then
// on. The address of the parent's service alone does not say so: the create
// gives it to a child in every mail mode. The parent's service is used in the
// mode parent, and in the mode local (the kit's default) by a Sovereign that
// offers no service itself (ADR-0045).
func TestReleaseTellsTheMailService(t *testing.T) {
	const absent, addr, offer = "absent", "https://notification.parent.example.net", "mail.child.example.net"
	for _, tc := range []struct{ addr, mode, offer, want string }{
		{absent, absent, absent, "own"},
		{"", "local", "", "own"},
		{" ", "local", "", "own"},
		{"", "parent", "", "own"},
		{addr, absent, absent, "parent"},
		{addr, "", "", "parent"},
		{addr, "local", "", "parent"},
		{addr, "parent", "", "parent"},
		{addr, "parent", offer, "parent"},
		{addr, "relay", "", "own"},
		{addr, "none", "", "own"},
		{addr, "local", offer, "own"},
		{addr, absent, offer, "own"},
	} {
		f := newFixture(t, "supplied")
		f.identity.revoked = true
		vars := f.own.cms["flux-system/sovereign-variables"]
		for key, v := range map[string]string{"ORIGIN_PARENT_NOTIFY_URL": tc.addr, "MAIL_MODE": tc.mode, "NOTIFY_OFFER_DOMAIN": tc.offer} {
			delete(vars, key)
			if v != absent {
				vars[key] = v
			}
		}
		if _, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 || f.query != "mailService="+tc.want+"&credential=adopted" {
			t.Errorf("address %q, mode %q, offer %q: query %q, want %q (calls %d, err %v)", tc.addr, tc.mode, tc.offer, f.query, tc.want, f.calls, err)
		}
	}
}

func TestReleaseCallAnswers(t *testing.T) {
	for code, transient := range map[int]bool{http.StatusUnauthorized: false, http.StatusConflict: false,
		http.StatusBadRequest: false, http.StatusInternalServerError: true, http.StatusTooManyRequests: true} {
		f := newFixture(t, "supplied")
		f.identity.revoked = true
		f.answer = code
		_, err := run(context.Background(), f.cfg, f.d)
		if err == nil || errors.Is(err, ops.ErrTransient) != transient || !strings.Contains(err.Error(), "release-call") {
			t.Fatalf("HTTP %d: %v", code, err)
		}
		st := f.status()
		if st[subKey("access-revoke")] != "done" || st[subKey("release-call")] != "" || f.store.data[custodyPath] == nil {
			t.Fatalf("HTTP %d: status %v", code, st)
		}
	}
}

func TestReportLeft(t *testing.T) {
	var full report
	if err := json.Unmarshal([]byte(released), &full); err != nil || len(full.left()) != 0 {
		t.Fatalf("released report: %v %v", err, full.left())
	}
	var two report
	if err := json.Unmarshal([]byte(mutate(t, func(m map[string]interface{}) {
		holdsOf(m)["kubeconfigs"] = 1
		holdsOf(m)["deploymentRecord"] = "live"
	})), &two); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(two.left(), ","); got != "the parent still holds deploymentRecord,the parent still holds kubeconfigs" {
		t.Fatal(got)
	}
	// A report of nothing says nothing released.
	want := []string{`the report's state is "", not released`, "the report does not say nothingHeld", "the report does not list found",
		"the report does not list notKnown", "the report lists no holds"}
	sort.Strings(want)
	if got := (report{}).left(); !reflect.DeepEqual(got, want) {
		t.Fatalf("empty report: %q", got)
	}
	if got := (holds{}).held(); len(got) != len(jsonNames(holds{})) {
		t.Fatalf("empty holds: %q", got)
	}
}

// Every field of the parent's report that does not say released holds, at
// the answer 200 and at the answer 500 held-after-release: absent, null or
// not empty, the release call fails for good with the report stored.
func TestReleaseCallJudgesEveryField(t *testing.T) {
	type tc struct {
		name string
		fn   func(m map[string]interface{})
		want string
	}
	cases := []tc{
		{"found not empty", func(m map[string]interface{}) { m["found"] = []string{"kubeconfigs"} }, "the parent still holds kubeconfigs"},
		{"found absent", func(m map[string]interface{}) { delete(m, "found") }, "the report does not list found"},
		{"found null", func(m map[string]interface{}) { m["found"] = nil }, "the report does not list found"},
		{"notKnown not empty", func(m map[string]interface{}) { m["notKnown"] = []string{"cacheSnapshots"} }, "the parent could not read cacheSnapshots"},
		{"notKnown absent", func(m map[string]interface{}) { delete(m, "notKnown") }, "the report does not list notKnown"},
		{"notKnown null", func(m map[string]interface{}) { m["notKnown"] = nil }, "the report does not list notKnown"},
		{"unreadable", func(m map[string]interface{}) { m["unreadable"] = map[string]string{"jobRecords": "permission denied"} }, "the parent could not read jobRecords"},
		{"failed", func(m map[string]interface{}) { m["failed"] = []string{"otherFiles"} }, "the parent could not purge otherFiles"},
		{"nothingHeld absent", func(m map[string]interface{}) { delete(m, "nothingHeld") }, "the report does not say nothingHeld"},
		{"nothingHeld null", func(m map[string]interface{}) { m["nothingHeld"] = nil }, "the report does not say nothingHeld"},
		{"nothingHeld false", func(m map[string]interface{}) { m["nothingHeld"] = false }, "the report says nothingHeld false"},
		{"state", func(m map[string]interface{}) { m["state"] = "handed-over" }, `the report's state is "handed-over", not released`},
		{"holds absent", func(m map[string]interface{}) { delete(m, "holds") }, "the report lists no holds"},
		{"holds null", func(m map[string]interface{}) { m["holds"] = nil }, "the report lists no holds"},
	}
	for _, n := range jsonNames(holds{}) {
		cases = append(cases,
			tc{"holds." + n + " absent", func(m map[string]interface{}) { delete(holdsOf(m), n) }, "the report does not say what the parent holds at " + n},
			tc{"holds." + n + " null", func(m map[string]interface{}) { holdsOf(m)[n] = nil }, "the report does not say what the parent holds at " + n},
			tc{"holds." + n + " not empty", func(m map[string]interface{}) {
				h := holdsOf(m)
				switch h[n].(type) {
				case bool:
					h[n] = true
				case float64:
					h[n] = 2
				case string:
					h[n] = "live"
				}
			}, "the parent still holds " + n})
	}
	at500 := []tc{{"held-after-release alone", func(map[string]interface{}) {}, `the report carries the error "held-after-release"`}}
	for _, code := range []int{http.StatusOK, http.StatusInternalServerError} {
		list := cases
		if code == http.StatusOK {
			list = append(list, tc{"error", func(m map[string]interface{}) { m["error"] = "purge-failed" }, `the report carries the error "purge-failed"`})
		} else {
			list = append(list, at500...)
		}
		for _, c := range list {
			t.Run(fmt.Sprintf("%d %s", code, c.name), func(t *testing.T) {
				reply := mutate(t, func(m map[string]interface{}) {
					c.fn(m)
					if code != http.StatusOK {
						m["error"] = "held-after-release"
					}
				})
				f := newFixture(t, "supplied")
				f.identity.revoked = true
				f.answer, f.reply = code, reply
				_, err := run(context.Background(), f.cfg, f.d)
				if err == nil || errors.Is(err, ops.ErrTransient) ||
					!strings.Contains(err.Error(), "release-call: the parent used the release token, its report is stored, and ") ||
					!strings.Contains(err.Error(), c.want) {
					t.Fatalf("err %v", err)
				}
				if f.calls != 1 || f.store.data[reportPath]["report"] != reply || f.status()[subKey("release-call")] != "" {
					t.Fatalf("parent calls %d, report %v, status %v", f.calls, f.store.data[reportPath], f.status())
				}
			})
		}
	}
}

// The step reads every field of the parent's lifecycle.Report and
// lifecycle.Holds: a field the parent gains, or loses, fails this test.
func TestReportMatchesTheParentsType(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "..", "products", "catalyst", "bootstrap", "api", "internal", "lifecycle", "custody.go")
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	parent := map[string][]string{}
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok || (ts.Name.Name != "Holds" && ts.Name.Name != "Report") {
			return true
		}
		names := []string{}
		for _, fld := range st.Fields.List {
			for _, id := range fld.Names {
				if !id.IsExported() {
					continue
				}
				name := id.Name
				if fld.Tag != nil {
					tag, err := strconv.Unquote(fld.Tag.Value)
					if err != nil {
						t.Fatal(err)
					}
					j, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
					if j == "-" {
						continue
					}
					if j != "" {
						name = j
					}
				}
				names = append(names, name)
			}
		}
		sort.Strings(names)
		parent[ts.Name.Name] = names
		return false
	})
	for typ, mine := range map[string]interface{}{"Holds": holds{}, "Report": report{}} {
		if len(parent[typ]) == 0 {
			t.Fatalf("%s names no type %s", path, typ)
		}
		if got, want := strings.Join(jsonNames(mine), ","), strings.Join(parent[typ], ","); got != want {
			t.Fatalf("the step's %s reads %s, the parent's lifecycle.%s has %s", typ, got, typ, want)
		}
	}
}

// What the parent still removes by itself is no hold: the release is done.
func TestARemovalOfTheParentsOwnHoldsNothingUp(t *testing.T) {
	var rep report
	if err := json.Unmarshal([]byte(strings.TrimSuffix(released, "}")+`,"toRemove":["notify-caller"]}`), &rep); err != nil || len(rep.ToRemove) != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if left := rep.left(); len(left) != 0 {
		t.Fatalf("the report still holds %v", left)
	}
}

// The time the parent freed the cloud key is no hold: the report is stored as
// the parent gave it, and the release is done.
func TestAFreedCloudKeyHoldsNothingUp(t *testing.T) {
	const at = "2026-12-31T00:00:00Z"
	reply := strings.TrimSuffix(released, "}") + `,"credentialFreedAt":"` + at + `"}`
	var rep report
	if err := json.Unmarshal([]byte(reply), &rep); err != nil || rep.CredentialFreedAt != at || len(rep.left()) != 0 {
		t.Fatalf("%+v, %v, left %v", rep, err, rep.left())
	}
	f := newFixture(t, "supplied")
	f.identity.revoked = true
	f.reply = reply
	if _, err := run(context.Background(), f.cfg, f.d); err != nil {
		t.Fatal(err)
	}
	if f.calls != 1 || f.store.data[reportPath]["report"] != reply || f.status()[subKey("release-call")] != "done" {
		t.Fatalf("parent calls %d, report %v, status %v", f.calls, f.store.data[reportPath], f.status())
	}
}

func TestReleaseCallRefusesAReportThatHolds(t *testing.T) {
	// The parent used the token with 200 or 500 held-after-release: the report
	// is stored, the step fails for good, and a rerun judges the stored report
	// instead of calling the parent with a used token.
	held := strings.Replace(released, `"kubeconfigs":0`, `"kubeconfigs":2`, 1)
	for code, reply := range map[int]string{http.StatusOK: held,
		http.StatusInternalServerError: strings.TrimSuffix(held, "}") + `,"error":"held-after-release"}`} {
		f := newFixture(t, "supplied")
		f.identity.revoked = true
		f.answer, f.reply = code, reply
		for i := 0; i < 2; i++ {
			_, err := run(context.Background(), f.cfg, f.d)
			if err == nil || errors.Is(err, ops.ErrTransient) || !strings.Contains(err.Error(), "release-call: the parent used the release token, its report is stored, and the parent still holds kubeconfigs") {
				t.Fatalf("HTTP %d run %d: err %v", code, i, err)
			}
		}
		st := f.status()
		if f.calls != 1 || st[subKey("release-call")] != "" || f.store.data[reportPath]["report"] != reply || f.store.data[custodyPath] == nil {
			t.Fatalf("HTTP %d: parent calls %d status %v report %v", code, f.calls, st, f.store.data[reportPath])
		}
	}
}

func TestCustodyHolderAloneIsNotProof(t *testing.T) {
	f := newFixture(t, "minted")
	// custodyHolder without a custody proof done: the release still runs.
	f.status()["custodyHolder"] = "self"
	if _, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 || f.status()[subKey("custody-proof")] != "done" {
		t.Fatalf("run: %v, parent calls %d, status %v", err, f.calls, f.status())
	}
	// custody-proof done without custodyHolder: the proof runs again and
	// records it, the parent is not called again.
	delete(f.status(), "custodyHolder")
	if _, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 || f.status()["custodyHolder"] != "self" {
		t.Fatalf("rerun: %v, parent calls %d, status %v", err, f.calls, f.status())
	}
}

// The secondary kubeconfigs Secret is keyed by region key and holds one
// kubeconfig for each peer region, which the step names by its canonical id.
func TestLoadPeersReadsTheRegionKeyFiles(t *testing.T) {
	dir := t.TempDir()
	kc := "contexts: [{name: c, context: {cluster: k, user: u}}]\ncurrent-context: c\nclusters: [{name: k, cluster: {server: 'https://peer.example.test:6443'}}]\nusers: [{name: u, user: {token: t1}}]\n"
	if err := os.WriteFile(filepath.Join(dir, "me-east-215-b-1.yaml"), []byte(kc), 0o600); err != nil {
		t.Fatal(err)
	}
	const a, b = "hw-me-east-215-a-rtz-prod", "hw-me-east-215-b-rtz-prod"
	k := kit{self: a, regions: []string{a, b}}
	got, err := loadPeers(dir, k)
	if err != nil || len(got) != 1 || got[0].name != b {
		t.Fatalf("peers %v: %v", got, err)
	}
	for _, other := range []kit{{self: b, regions: []string{a, b}}, {self: "r1", regions: []string{"r1", "r2"}}} {
		if got, err := loadPeers(dir, other); err == nil {
			t.Fatalf("the file of %s was taken for a peer of %s: %v", b, other.self, got)
		}
	}
	k.regions = append(k.regions, "r3")
	if _, err := loadPeers(dir, k); err == nil {
		t.Fatal("one kubeconfig was taken for two peer regions")
	}
}
