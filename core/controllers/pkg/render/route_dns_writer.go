package render

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// routeDNSWriterPatch names bp-powerdns zone-bootstrap as the DNS writer of
// every HTTPRoute of a release. external-dns (source gateway-httproute) skips
// a route whose annotation external-dns.alpha.kubernetes.io/controller is
// anything but "dns-controller"; the route of bp-openbao's region name carries
// the same value. With a target the patch's own name is not read.
const routeDNSWriterPatch = `apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: any
  annotations:
    external-dns.alpha.kubernetes.io/controller: bp-powerdns-zone-bootstrap
`

// SetRouteDNSWriter makes bp-powerdns the one writer of the names the
// HelmReleases of objs route: a Flux post-renderer marks each HTTPRoute the
// chart renders, so no chart has to know it. It is for an Application whose
// names have DNS items (ADR-0027 R9). Without it external-dns would publish a
// plain address record beside the item's record, fixed to one region, and the
// name would answer with both.
func SetRouteDNSWriter(objs []*unstructured.Unstructured) error {
	for _, o := range objs {
		if o.GetKind() != "HelmRelease" {
			continue
		}
		spec, _ := o.Object["spec"].(map[string]interface{})
		if spec == nil {
			return fmt.Errorf("render: HelmRelease %s/%s has no spec to name the DNS writer in", o.GetNamespace(), o.GetName())
		}
		standing, _ := spec["postRenderers"].([]interface{})
		spec["postRenderers"] = append(append([]interface{}(nil), standing...), map[string]interface{}{
			"kustomize": map[string]interface{}{
				"patches": []interface{}{map[string]interface{}{
					"target": map[string]interface{}{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute"},
					"patch":  routeDNSWriterPatch,
				}},
			},
		})
	}
	return nil
}
