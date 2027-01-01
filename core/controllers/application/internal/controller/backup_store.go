package controller

import (
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// withBackupStores adds to every release of files whose Application orders the
// backup of its database the ExternalSecret of the bucket's login
// (render.BackupStore) and wires the release to it. files is keyed by the
// canonical region id. A file without such a release stays as it is, byte for
// byte.
func withBackupStores(files map[string][]byte) (map[string][]byte, error) {
	out := make(map[string][]byte, len(files))
	for region, data := range files {
		objs, err := regionfile.Parse(data)
		if err != nil {
			return nil, err
		}
		var stores []*unstructured.Unstructured
		for _, o := range objs {
			if o.GetKind() != "HelmRelease" {
				continue
			}
			store, err := topo.BackupStore(o, region)
			if err != nil {
				return nil, err
			}
			if store != nil {
				stores = append(stores, store)
			}
		}
		if len(stores) == 0 {
			out[region] = data
			continue
		}
		if out[region], err = regionfile.Marshal(append(objs, stores...)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// backupNotice is the part of the status message that says what the install
// route recorded about the place of app's backup
// (spec.parameters.bindings.<alias>.notice): a bucket inside the cluster does
// not outlive the cluster. Empty when there is nothing to say.
func backupNotice(app *unstructured.Unstructured) string {
	bindings, _, _ := unstructured.NestedMap(app.Object, "spec", "parameters", "bindings")
	var notices []string
	for _, v := range bindings {
		b, _ := v.(map[string]interface{})
		if n, _ := b["notice"].(string); n != "" {
			notices = append(notices, n)
		}
	}
	sort.Strings(notices)
	out := ""
	for _, n := range notices {
		out += "; " + n
	}
	return out
}
