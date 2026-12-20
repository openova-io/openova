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
}

// The huawei pack's readers: Secret and the key of the access key in it.
var upReaders = map[string]string{"huawei-evs-csi/cloud-config": "cloud-config", "kube-system/vpc-podcidr-route-reconciler-credentials": "HW_AK"}

func newUpRegion(name string, clock *time.Time, log *[]string) *upRegion {
	u := &upRegion{name: name, clock: clock, log: log, changed: map[string]time.Time{}, podsAt: clock.Add(-time.Hour),
		data: map[string]map[string]string{bringUpSecret: {"huawei-ak": bootKey["access_key"], "huawei-sk": bootKey["secret_key"], "huawei-project-id": bootKey["project_id"], "huawei-region": "r"}}}
	u.render()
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
	case len(parts) == 6 && parts[4] == "secrets":
		out = u.secretJSON(parts[3] + "/" + parts[5])
	case len(parts) == 5 && parts[4] == "secrets":
		v, _ := url.ParseQuery(q)
		out = map[string]interface{}{"items": []interface{}{u.secretJSON(parts[3] + "/" + strings.TrimPrefix(v.Get("fieldSelector"), "metadata.name="))}}
	case len(parts) == 6 && parts[5] == "deployments":
		var items []interface{}
		for id := range upReaders {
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
	case len(parts) == 5 && parts[4] == "pods":
		out = map[string]interface{}{"items": []interface{}{map[string]interface{}{"metadata": map[string]interface{}{"name": "d-1", "creationTimestamp": u.podsAt.UTC().Format(time.RFC3339)}}}}
	default:
		return http.StatusNotFound, nil, nil
	}
	b, _ := json.Marshal(out)
	return http.StatusOK, b, nil
}

func (u *upRegion) Put(_ context.Context, path string, body []byte) (int, []byte, error) {
	var o struct {
		Metadata struct {
			ResourceVersion string
			Labels          map[string]string
		}
		Data map[string][]byte
	}
	if err := json.Unmarshal(body, &o); err != nil || path != "/api/v1/namespaces/flux-system/secrets/cloud-credentials" {
		return http.StatusBadRequest, nil, nil
	}
	if o.Metadata.ResourceVersion != strconv.Itoa(u.rv+1) {
		return http.StatusConflict, nil, nil
	}
	u.rv++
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
