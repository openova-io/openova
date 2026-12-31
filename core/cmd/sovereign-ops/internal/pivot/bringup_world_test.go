package pivot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
)

// upRegion is one region's API as the bring-up stages of a rotation read and
// write it: the bootstrap Secret and the two readers of the huawei pack. A
// write of the bootstrap Secret is rendered into both readers and their
// Deployments roll at once, unless the region is frozen. log is the world's
// log of writes and cloud calls.
type upRegion struct {
	name    string
	data    map[string]map[string]string // namespace/name: the data of a Secret
	labels  map[string]string            // of the bootstrap Secret
	changed map[string]time.Time
	rv      int
	podsAt  time.Time
	frozen  bool
	clock   *time.Time
	log     *[]string
	// report is the ConfigMap cloud-controller-status; refusedAK the access
	// key the cloud controller reports the cloud refuses.
	report    map[string]string
	refusedAK string
	// registryStuck leaves the registry's Pods as they are when its Secret changes.
	registryStuck bool
	registryAt    time.Time
	// providerStuck does the same for the OpenTofu provider's Pod.
	providerStuck bool
	absent        string // a Secret the region does not have
	// The region's control-plane nodes, by name, with the mark that says which
	// key pair the k3s file of their etcd snapshots holds ("" none, as first
	// boot leaves them). The file follows the seed, as if a step rewrote it on
	// each node, unless firstBoot leaves the nodes as they are.
	cpNodes   map[string]string
	firstBoot bool
	// The pair K3s of each node was started with, by the same mark. It follows
	// the file, unless notRestarted.
	loaded       map[string]string
	notRestarted bool
	// The ConfigMap that says which pair the nodes take, and the Workspaces of
	// the units; nil is an API without the kind.
	units  map[string]bool // name, and whether it is ready
	config map[string]string
}

// nodeList is the API's list of the nodes, each with its marks.
func nodeList(nodes, loaded map[string]string) map[string]interface{} {
	items := []interface{}{}
	for name, mark := range nodes {
		meta := map[string]interface{}{"name": name}
		notes := map[string]string{}
		if mark != "" {
			notes[bringup.SnapshotMark] = mark
		}
		if loaded[name] != "" {
			notes[bringup.SnapshotLoaded] = loaded[name]
		}
		meta["annotations"] = notes
		items = append(items, map[string]interface{}{"metadata": meta})
	}
	return map[string]interface{}{"items": items}
}

// pairMark is the mark of a node whose file holds the key pair of creds.
func pairMark(creds map[string]string) string {
	return bringup.Fingerprint(map[string]string{bringup.StorageAccessKey: creds["access_key"], bringup.StorageSecretKey: creds["secret_key"]})
}

// The huawei pack's readers: Secret and the key of the access key in it.
var upReaders = map[string]string{"huawei-evs-csi/cloud-config": "cloud-config", "kube-system/vpc-podcidr-route-reconciler-credentials": "HW_AK"}

func newUpRegion(name string, clock *time.Time, log *[]string) *upRegion {
	u := &upRegion{name: name, clock: clock, log: log, changed: map[string]time.Time{}, podsAt: clock.Add(-time.Hour),
		data: map[string]map[string]string{bringUpSecret: {"huawei-ak": bootKey["access_key"], "huawei-sk": bootKey["secret_key"], "huawei-project-id": bootKey["project_id"], "huawei-region": "r"}}}
	u.render()
	u.setSeed(bootKey["access_key"], bootKey["secret_key"])
	return u
}

func (u *upRegion) render() {
	d := u.data[bringUpSecret]
	u.data["huawei-evs-csi/cloud-config"] = map[string]string{"cloud-config": "[Global]\naccess-key=" + d["huawei-ak"] + "\nsecret-key=" + d["huawei-sk"] + "\nproject-id=" + d["huawei-project-id"] + "\n"}
	u.data["kube-system/vpc-podcidr-route-reconciler-credentials"] = map[string]string{"HW_AK": d["huawei-ak"], "HW_SK": d["huawei-sk"], "HW_PROJECT_ID": d["huawei-project-id"]}
	for id := range upReaders {
		u.changed[id] = *u.clock
	}
	u.podsAt = u.clock.Add(time.Second)
	// The rolled cloud controller calls the cloud and reports the outcome.
	report := map[string]string{"reconciledAt": u.podsAt.Add(time.Second).UTC().Format(time.RFC3339), "error": ""}
	if u.refusedAK != "" && u.refusedAK == d["huawei-ak"] {
		report["error"] = `update members: status 401: {"error_code":"APIGW.0301"}`
	}
	b, _ := json.Marshal(report)
	u.report = map[string]string{"gateway": string(b), "console": string(b)}
}

// The object storage of a region: the seed first boot wrote, the Secret Flux
// renders from it, the two the kit's releases render from that one, and the
// three copies of the reflector.
const (
	seedObject   = "flux-system/bootstrap-seed"
	bucketCopy   = "flux-system/object-storage"
	registryCopy = "harbor/harbor-objectstorage-credentials"
	backupCopy   = "velero/velero-objectstorage-credentials"
	stateCopy    = "crossplane-system/object-storage"
	vaultCopy    = "openbao/object-storage"
	databaseCopy = "shared-data/object-storage"
)

// setSeed puts a key pair into the seed, as first boot does, and renders it.
func (u *upRegion) setSeed(ak, sk string) {
	b := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	u.data[seedObject] = map[string]string{"HARBOR_ROBOT_TOKEN": b("robot"), "OBJECT_STORAGE_ACCESS_KEY": b(ak), "OBJECT_STORAGE_SECRET_KEY": b(sk)}
	u.renderStorage()
}

// renderStorage is Flux and helm-controller after a change of the seed: each
// Secret down the chain, then Reloader's roll of the registry.
func (u *upRegion) renderStorage() {
	d := func(k string) string {
		b, _ := base64.StdEncoding.DecodeString(u.data[seedObject][k])
		return string(b)
	}
	ak, sk := d("OBJECT_STORAGE_ACCESS_KEY"), d("OBJECT_STORAGE_SECRET_KEY")
	u.data[bucketCopy] = map[string]string{"s3-access-key": ak, "s3-secret-key": sk, "access-key": ak, "secret-key": sk,
		"s3-endpoint": "obs.example.test", "s3-region": "r", "s3-bucket": "bucket-" + u.name}
	u.data[registryCopy] = map[string]string{"REGISTRY_STORAGE_S3_ACCESSKEY": ak, "REGISTRY_STORAGE_S3_SECRETKEY": sk}
	u.data[backupCopy] = map[string]string{"cloud": "[default]\naws_access_key_id=" + ak + "\naws_secret_access_key=" + sk + "\n"}
	u.data[stateCopy], u.data[vaultCopy], u.data[databaseCopy] = u.data[bucketCopy], u.data[bucketCopy], u.data[bucketCopy]
	// The databases of the platform's own charts; the namespaces of slots 13,
	// 13f and 83 are absent here, as in a secondary region.
	for _, ns := range []string{"gitea", "powerdns", "powerdns-admin", "cnpg", "ate-system"} {
		u.data[ns+"/object-storage"] = u.data[bucketCopy]
	}
	u.changed[registryCopy], u.changed[stateCopy] = *u.clock, *u.clock
	if !u.firstBoot {
		u.cpNodes = map[string]string{u.name + "-cp1": pairMark(map[string]string{"access_key": ak, "secret_key": sk})}
		if !u.notRestarted {
			u.loaded = u.cpNodes
		}
	}
	if !u.registryStuck {
		u.registryAt = u.clock.Add(time.Second)
	}
}

// storageOn names the access key each Secret of the object storage holds.
func (u *upRegion) storageOn() string {
	_, ak, _ := strings.Cut(u.data[backupCopy]["cloud"], "aws_access_key_id=")
	ak, _, _ = strings.Cut(ak, "\n")
	return u.data[bucketCopy]["s3-access-key"] + " " + u.data[registryCopy]["REGISTRY_STORAGE_S3_ACCESSKEY"] + " " + ak
}

func (u *upRegion) secretJSON(id string) map[string]interface{} {
	ns, name, _ := strings.Cut(id, "/")
	d := map[string]string{}
	for k, v := range u.data[id] {
		d[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	meta := map[string]interface{}{"name": name, "namespace": ns, "resourceVersion": strconv.Itoa(u.rv + 1), "creationTimestamp": "2026-01-01T00:00:00Z",
		"managedFields": []interface{}{map[string]interface{}{"time": u.changed[id].UTC().Format(time.RFC3339)}}}
	if id == bringUpSecret {
		meta["labels"] = u.labels
	}
	return map[string]interface{}{"metadata": meta, "data": d}
}

func (u *upRegion) Get(_ context.Context, path string) (int, []byte, error) {
	p, q, _ := strings.Cut(path, "?")
	parts := strings.Split(strings.Trim(p, "/"), "/")
	var out interface{}
	switch {
	case len(parts) == 6 && parts[4] == "secrets" && u.data[parts[3]+"/"+parts[5]] == nil:
		return http.StatusNotFound, nil, nil
	case len(parts) == 6 && parts[4] == "secrets":
		out = u.secretJSON(parts[3] + "/" + parts[5])
	case len(parts) == 5 && parts[4] == "secrets":
		v, _ := url.ParseQuery(q)
		items := []interface{}{}
		if id := parts[3] + "/" + strings.TrimPrefix(v.Get("fieldSelector"), "metadata.name="); u.data[id] != nil && id != u.absent {
			items = append(items, u.secretJSON(id))
		}
		out = map[string]interface{}{"items": items}
	case len(parts) == 6 && parts[5] == "deployments":
		var items []interface{}
		for _, id := range []string{"huawei-evs-csi/cloud-config", "kube-system/vpc-podcidr-route-reconciler-credentials", registryCopy, stateCopy} {
			if ns, name, _ := strings.Cut(id, "/"); ns == parts[4] {
				items = append(items, map[string]interface{}{"metadata": map[string]interface{}{"name": "d", "generation": 1},
					"spec":   map[string]interface{}{"replicas": 1, "selector": map[string]interface{}{"matchLabels": map[string]string{"app": "d"}}, "template": map[string]interface{}{"spec": map[string]interface{}{"volumes": []interface{}{map[string]interface{}{"secret": map[string]string{"secretName": name}}}}}},
					"status": map[string]interface{}{"observedGeneration": 1, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1}})
			}
		}
		out = map[string]interface{}{"items": items}
	case path == "/api/v1/namespaces/kube-system/configmaps/cloud-controller-status":
		out = map[string]interface{}{"data": u.report}
	case len(parts) == 6 && parts[5] == "daemonsets":
		out = map[string]interface{}{"items": []interface{}{}}
	case path == "/api/v1/nodes?labelSelector=node-role.kubernetes.io%2Fcontrol-plane%3Dtrue":
		out = nodeList(u.cpNodes, u.loaded)
	case path == "/api/v1/namespaces/catalyst-infra/configmaps/etcd-snapshot-key" && u.config != nil:
		out = map[string]interface{}{"metadata": map[string]interface{}{"name": "etcd-snapshot-key"}, "data": u.config}
	case path == unitsPath && u.units != nil:
		items := []interface{}{}
		for name, ready := range u.units {
			st := map[bool]string{true: "True", false: "False"}[ready]
			items = append(items, map[string]interface{}{"metadata": map[string]string{"namespace": "catalyst-infra", "name": name},
				"status": map[string]interface{}{"conditions": []map[string]string{{"type": "Synced", "status": "True"}, {"type": "Ready", "status": st}}}})
		}
		out = map[string]interface{}{"items": items}
	case len(parts) == 5 && parts[4] == "pods" && (parts[3] == "harbor" || parts[3] == "crossplane-system"):
		at := u.registryAt
		if parts[3] == "harbor" && u.registryStuck || parts[3] != "harbor" && u.providerStuck {
			at = u.changed[registryCopy].Add(-time.Hour)
		}
		out = map[string]interface{}{"items": []interface{}{map[string]interface{}{"metadata": map[string]interface{}{"name": "d-1", "creationTimestamp": at.UTC().Format(time.RFC3339)}}}}
	case len(parts) == 5 && parts[4] == "pods":
		out = map[string]interface{}{"items": []interface{}{map[string]interface{}{"metadata": map[string]interface{}{"name": "d-1", "creationTimestamp": u.podsAt.UTC().Format(time.RFC3339)}}}}
	default:
		return http.StatusNotFound, nil, nil
	}
	b, _ := json.Marshal(out)
	return http.StatusOK, b, nil
}

// Post creates the one object the regions do not have from first boot.
func (u *upRegion) Post(_ context.Context, path string, body []byte) (int, []byte, error) {
	if path != "/api/v1/namespaces/catalyst-infra/configmaps" || u.config != nil {
		return http.StatusConflict, nil, nil
	}
	return u.putConfig(body)
}

func (u *upRegion) putConfig(body []byte) (int, []byte, error) {
	var o struct{ Data map[string]string }
	if err := json.Unmarshal(body, &o); err != nil {
		return http.StatusBadRequest, nil, nil
	}
	u.config = o.Data
	*u.log = append(*u.log, u.name+" etcd "+o.Data["version"])
	return http.StatusOK, body, nil
}

func (u *upRegion) Put(_ context.Context, path string, body []byte) (int, []byte, error) {
	if path == "/api/v1/namespaces/catalyst-infra/configmaps/etcd-snapshot-key" && u.config != nil {
		return u.putConfig(body)
	}
	var o struct {
		Metadata struct {
			ResourceVersion string
			Labels          map[string]string
		}
		Data map[string][]byte
	}
	if err := json.Unmarshal(body, &o); err != nil ||
		path != "/api/v1/namespaces/flux-system/secrets/cloud-credentials" && path != "/api/v1/namespaces/flux-system/secrets/bootstrap-seed" {
		return http.StatusBadRequest, nil, nil
	}
	if o.Metadata.ResourceVersion != strconv.Itoa(u.rv+1) {
		return http.StatusConflict, nil, nil
	}
	u.rv++
	if strings.HasSuffix(path, "bootstrap-seed") {
		u.data[seedObject] = map[string]string{}
		for k, v := range o.Data {
			u.data[seedObject][k] = string(v)
		}
		*u.log = append(*u.log, u.name+" seed")
		if !u.frozen {
			u.renderStorage()
		}
		return http.StatusOK, body, nil
	}
	u.labels = o.Metadata.Labels
	u.data[bringUpSecret] = map[string]string{}
	for k, v := range o.Data {
		u.data[bringUpSecret][k] = string(v)
	}
	*u.log = append(*u.log, u.name+" update")
	if !u.frozen {
		u.render()
	}
	return http.StatusOK, body, nil
}

// on names the key the region's drivers run on, by its access key.
func (u *upRegion) on() string {
	ak := u.data["kube-system/vpc-podcidr-route-reconciler-credentials"]["HW_AK"]
	if u.podsAt.Before(u.changed["kube-system/vpc-podcidr-route-reconciler-credentials"]) {
		return "not rolled"
	}
	return ak
}

// upRegions are the world's bring-up regions, the own region and its peer,
// made at the first rotation.
func (w *world) upRegions(log *[]string) func(context.Context, store, kit) ([]bringup.Region, error) {
	return func(_ context.Context, _ store, k kit) ([]bringup.Region, error) {
		if w.up == nil {
			clock := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
			w.up = map[string]*upRegion{}
			for _, id := range k.regions {
				w.up[id] = newUpRegion(id, &clock, log)
			}
		}
		out := []bringup.Region{{Name: k.self, API: w.up[k.self]}}
		for _, id := range k.regions {
			if id != k.self {
				out = append(out, bringup.Region{Name: id, API: w.up[id]})
			}
		}
		return out, nil
	}
}

// TestRotationRollsBringUpBeforeRevoke: a rotation records the bootstrap key
// once, writes the new key into the bootstrap Secret of every region and
// revokes the old key only when the drivers of every region run on the new
// key; a region that does not render holds the revoke back.
func TestRotationRollsBringUpBeforeRevoke(t *testing.T) {
	w, id, c := newRotWorld(t, "minted")
	_, _, err := w.rotate(id, c, "credential-rotation-a")
	must(t, err)
	if len(w.up) != 2 {
		t.Fatalf("the rotation reached %d regions", len(w.up))
	}
	for name, u := range w.up {
		if u.on() != newKeyFix["access_key"] || u.data[bringUpSecret]["huawei-region"] != "r" || u.labels[bringup.WatchLabel] != bringup.WatchValue {
			t.Errorf("region %s: the drivers run on %s; the bootstrap Secret %v %v", name, u.on(), u.data[bringUpSecret], u.labels)
		}
	}
	log := strings.Join(w.upLog, "|")
	revoke := "revoke (" + newKeyFix["access_key"] + "," + newKeyFix["access_key"] + ")"
	if strings.Count(log, " update") != 2 || !strings.Contains(log, revoke) || strings.Index(log, revoke) < strings.LastIndex(log, " update") {
		t.Errorf("the order of the writes and the revoke: %q", log)
	}
	rec := w.kv[BootRecordPath("huawei")]
	if creds, _ := rec["credentials"].(map[string]interface{}); creds["access_key"] != bootKey["access_key"] {
		t.Errorf("the bootstrap key is not recorded: %v", rec)
	}

	w, id, c = newRotWorld(t, "minted")
	w.upFrozen = selfFix
	_, _, err = w.rotate(id, c, "credential-rotation-a")
	if err == nil || !strings.Contains(err.Error(), "region "+selfFix+": Secret huawei-evs-csi/cloud-config and the workloads that read it") || strings.Contains(strings.Join(id.calls, " "), "revoke") {
		t.Errorf("a region that does not render: %v, calls %v", err, id.calls)
	}
}

// TestRotationMovesTheObjectStorage: where the object storage signs with the
// cloud key, a rotation gives the new key to it in both regions of the one
// cloud: the seed, object-storage, the registry and the backups hold it, and the
// registry has rolled, before the old key is revoked. A registry that does not
// roll holds the revoke back, and a refused new key puts the old one back.
func TestRotationMovesTheObjectStorage(t *testing.T) {
	want := func(k map[string]string) string {
		return k["access_key"] + " " + k["access_key"] + " " + k["access_key"]
	}
	w, id, c := newRotWorld(t, "minted")
	ev, _, err := w.rotate(id, c, "credential-rotation-a")
	must(t, err)
	if len(w.up) != 2 {
		t.Fatalf("the rotation reached %d regions", len(w.up))
	}
	for name, u := range w.up {
		if u.storageOn() != want(newKeyFix) {
			t.Errorf("region %s: object-storage, the registry and the backups hold %s, not the new key", name, u.storageOn())
		}
		if b, _ := base64.StdEncoding.DecodeString(u.data[seedObject]["HARBOR_ROBOT_TOKEN"]); string(b) != "robot" {
			t.Errorf("region %s: another value of the seed changed: %q", name, b)
		}
	}
	log := strings.Join(w.upLog, "|")
	if strings.Count(log, " seed") != 2 || strings.Index(log, "revoke (") < strings.LastIndex(log, " seed") {
		t.Errorf("the order of the writes and the revoke: %q", log)
	}
	if !strings.Contains(strings.Join(ev, "\n"), "the object storage has the new key in 2 regions, written in 2") {
		t.Errorf("evidence %q", ev)
	}

	w, id, c = newRotWorld(t, "minted")
	_, _ = w.upRegions(&w.upLog)(context.Background(), nil, kit{self: selfFix, regions: []string{selfFix, peerID}})
	w.up[peerID].registryStuck = true
	_, _, err = w.rotate(id, c, "credential-rotation-a")
	if err == nil || !strings.Contains(err.Error(), "region "+peerID+": Secret harbor/harbor-objectstorage-credentials and the workloads that read it") ||
		strings.Contains(strings.Join(id.calls, " "), "revoke") {
		t.Errorf("a registry that does not roll: %v, calls %v", err, id.calls)
	}

	// The OpenTofu provider's Pod takes the pair as environment too: one that
	// does not roll, or a copy of the pair that is not there, holds the revoke
	// back until the limit, and nothing is revoked.
	for name, c := range map[string]struct {
		break_ func(*upRegion)
		want   string
	}{
		"the provider's Pod does not roll": {func(u *upRegion) { u.providerStuck = true },
			"region " + peerID + ": Secret crossplane-system/object-storage and the workloads that read it (Deployment crossplane-system/d has 1 of 1 Pods that started before the Secret object-storage changed"},
		"the provider's copy is not there": {func(u *upRegion) { u.absent = stateCopy },
			"region " + peerID + ": Secret crossplane-system/object-storage and the workloads that read it (the rendered Secret crossplane-system/object-storage does not exist)"},
		"the backups' copy is not there": {func(u *upRegion) { u.absent = backupCopy },
			"region " + peerID + ": Secret " + backupCopy + " (the rendered Secret " + backupCopy + " does not exist)"},
	} {
		w, id, clock := newRotWorld(t, "minted")
		_, _ = w.upRegions(&w.upLog)(context.Background(), nil, kit{self: selfFix, regions: []string{selfFix, peerID}})
		c.break_(w.up[peerID])
		_, code, err := w.rotate(id, clock, "credential-rotation-a")
		if code != 75 || !strings.Contains(err.Error(), c.want) || strings.Contains(strings.Join(id.calls, " "), "revoke") {
			t.Errorf("%s: exit code %d, %v, calls %v", name, code, err, id.calls)
		}
	}

	w, id, c = newRotWorld(t, "minted")
	_, _ = w.upRegions(&w.upLog)(context.Background(), nil, kit{self: selfFix, regions: []string{selfFix, peerID}})
	w.up[peerID].refusedAK = newKeyFix["access_key"]
	if _, _, err = w.rotate(id, c, "credential-rotation-a"); err == nil || !strings.Contains(err.Error(), "CredentialRefused") {
		t.Fatalf("a refused key: %v", err)
	}
	for name, u := range w.up {
		if u.storageOn() != want(ownKeyFix) {
			t.Errorf("region %s after the rollback: the object storage holds %s", name, u.storageOn())
		}
	}
}
