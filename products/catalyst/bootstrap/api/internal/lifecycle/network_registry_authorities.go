package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// PeerAuthoritiesKey is the key of the registry's ConfigMap that carries the
// public OpenBao listener authority of the region's peers: a JSON object,
// region id to PEM certificates. The addresses of a peer are known before any
// region runs, its authority only once its store does, so this key arrives
// later than the document, and a registry without it is complete. The document
// and its revision never change with it. The reader is the region's own
// CronJob openbao-listener-ca (sovereign-ops listener-ca).
//
// It has a field manager of its own: a server-side apply of the document then
// leaves the key alone, and this one leaves the document alone.
const (
	PeerAuthoritiesKey     = "PEER_LISTENER_AUTHORITIES_JSON"
	peerAuthoritiesManager = "catalyst-api/peer-listener-authorities"
)

// DeliverPeerAuthorities adds authorities to the registry one region holds and
// returns the regions whose entry it changed. An entry the caller does not name
// stays. A region without a registry yet gets none here: the error is the API
// server's NotFound, and the caller comes again.
func DeliverPeerAuthorities(ctx context.Context, dyn dynamic.Interface, authorities map[string]string) ([]string, error) {
	live, err := dyn.Resource(configMapsGVR).Namespace(NetworkRegistryNamespace).Get(ctx, NetworkRegistryName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	held := map[string]string{}
	raw, _, err := unstructured.NestedString(live.Object, "data", PeerAuthoritiesKey)
	if err != nil {
		return nil, fmt.Errorf("key %s of the network registry: %w", PeerAuthoritiesKey, err)
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &held); err != nil {
			return nil, fmt.Errorf("key %s of the network registry: %w", PeerAuthoritiesKey, err)
		}
	}
	if held == nil { // the JSON text null
		held = map[string]string{}
	}
	var changed []string
	for region, authority := range authorities {
		if held[region] != authority {
			held[region] = authority
			changed = append(changed, region)
		}
	}
	if len(changed) == 0 {
		return nil, nil
	}
	sort.Strings(changed)
	doc, err := json.Marshal(held)
	if err != nil {
		return nil, err
	}
	meta := map[string]any{"name": NetworkRegistryName, "namespace": NetworkRegistryNamespace}
	if uid := string(live.GetUID()); uid != "" {
		// Of this very object: one deleted since the read is not made anew
		// without its document.
		meta["uid"] = uid
	}
	return changed, applyConfigMapAs(ctx, dyn, peerAuthoritiesManager, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   meta,
		"data":       map[string]any{PeerAuthoritiesKey: string(doc)},
	}})
}
