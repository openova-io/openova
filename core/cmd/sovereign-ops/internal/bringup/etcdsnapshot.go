package bringup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// The etcd snapshots of a region are uploaded by k3s itself, on each
// control-plane node, with the key pair in SnapshotFile (ADR-0036 B1 and B3).
// First boot writes that file and no step rewrites it. Where the object storage
// signs with the cloud key, a hand-over or a rotation that ends that key
// therefore ends the upload.
const (
	// SnapshotFile is the k3s configuration file with the key pair.
	SnapshotFile = "/etc/rancher/k3s/config.yaml.d/etcd-s3.yaml"
	// SnapshotMark is the annotation of a control-plane Node that says which
	// key pair, by its Fingerprint, SnapshotFile of the node holds. Only root of
	// the node can read the file, so whoever rewrites it sets the mark, once a
	// snapshot taken by hand has reached the bucket with the new pair. A node
	// without it holds the pair of its first boot.
	SnapshotMark = "catalyst.openova.io/etcd-snapshot-key"
	// SnapshotLoaded is the annotation of a control-plane Node that says which
	// key pair, by its Fingerprint, K3s of the node was started with. K3s takes
	// its scheduled snapshots with that pair until its next start.
	SnapshotLoaded = "catalyst.openova.io/etcd-snapshot-key-loaded"
	// StatusSnapshots is the key of the cutover's status ConfigMap that holds
	// the warning of SnapshotWarning. It stays until a run finds every node
	// marked with the key pair in use.
	StatusSnapshots = "etcdSnapshots.warning"
)

var controlPlaneNodes = "/api/v1/nodes?" + url.Values{"labelSelector": {"node-role.kubernetes.io/control-plane=true"}}.Encode()

// SnapshotWarning says, for a key pair that replaces the one of the object
// storage, which control-plane nodes of the regions still upload their etcd
// snapshots with the replaced one, what its deletion does to them and how the
// upload is restored; "" when every node is marked with pair. record is where
// the store keeps the key that holds pair. A region that lists no control-plane
// node is an error: nothing is then known of its snapshots.
func SnapshotWarning(ctx context.Context, regions []Region, pair map[string]string, record string) (string, error) {
	want := Fingerprint(pair)
	var held []string
	for _, g := range regions {
		nodes, err := NodesWithout(ctx, g.API, SnapshotMark, want)
		if err != nil {
			return "", fmt.Errorf("region %s: %w", g.Name, err)
		}
		if len(nodes) > 0 {
			held = append(held, "region "+g.Name+": "+strings.Join(nodes, ", "))
		}
	}
	if len(held) == 0 {
		return "", nil
	}
	return fmt.Sprintf("the etcd snapshot upload of the control-plane nodes (%s) still uses the replaced key, which first boot wrote into %s and no step rewrites; "+
		"it works only while that key is valid: once the key is deleted, the etcd snapshots stay on the nodes' own disks and none reaches the bucket. "+
		"To restore the upload, on one node after the other: put the key pair of %s into etcd-s3-access-key and etcd-s3-secret-key of that file, restart k3s, "+
		"take a snapshot by hand with k3s etcd-snapshot save and see it arrive under etcd/<region>/ in the bucket; only then record the node with: kubectl annotate node <node> --overwrite %s=%s", strings.Join(held, "; "), SnapshotFile, record, SnapshotMark, want), nil
}

// NodesWithout are the control-plane nodes of one region whose annotation mark
// is not want, by name: a node without the annotation is one of them.
func NodesWithout(ctx context.Context, api API, mark, want string) ([]string, error) {
	code, body, err := api.Get(ctx, controlPlaneNodes)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", controlPlaneNodes, err)
	}
	if code < 200 || code > 299 {
		return nil, apiError(http.MethodGet, controlPlaneNodes, code, body)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("GET %s: %w", controlPlaneNodes, err)
	}
	if len(list.Items) == 0 {
		return nil, errors.New("the API lists no control-plane node, so which key its etcd snapshots upload with is not known")
	}
	var out []string
	for _, n := range list.Items {
		if n.Metadata.Annotations[mark] != want {
			out = append(out, n.Metadata.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}
