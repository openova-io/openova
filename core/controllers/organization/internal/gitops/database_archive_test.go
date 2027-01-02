package gitops

import (
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"
)

type archivePort struct {
	Port     string `json:"port"`
	Protocol string `json:"protocol"`
}

type archiveRule struct {
	FromEndpoints []fenceSelector `json:"fromEndpoints,omitempty"`
	ToEndpoints   []fenceSelector `json:"toEndpoints,omitempty"`
	ToEntities    []string        `json:"toEntities,omitempty"`
	ToPorts       []struct {
		Ports []archivePort `json:"ports"`
	} `json:"toPorts"`
}

type archivePolicy struct {
	APIVersion string    `json:"apiVersion"`
	Kind       string    `json:"kind"`
	Metadata   fenceMeta `json:"metadata"`
	Spec       struct {
		EndpointSelector metav1.LabelSelector `json:"endpointSelector"`
		Ingress          []archiveRule        `json:"ingress"`
		Egress           []archiveRule        `json:"egress"`
	} `json:"spec"`
}

// The databases of an Organization reach the store of their backups, in the
// cluster and in the cloud, and the collector reads their metrics, which say
// that an archive fails. No other Pod of the namespace does by this rule.
func TestDatabaseArchive(t *testing.T) {
	t.Parallel()
	for _, plan := range []string{"s", "m", "l", "xl", "flexi"} {
		out := fenceRender(t, plan, nil)
		for _, dir := range []string{SharedHostAppsDir, RegionBaselineHostAppsDir} {
			var p archivePolicy
			if err := yaml.UnmarshalStrict(out[dir+"/"+databaseArchiveDoc], &p); err != nil {
				t.Fatalf("plan %s, %s: %v", plan, dir, err)
			}
			if p.Kind != "CiliumNetworkPolicy" || p.Metadata.Namespace != "apps" {
				t.Errorf("plan %s, %s: %s in %q", plan, dir, p.Kind, p.Metadata.Namespace)
			}
			if k := string(out[dir+"/kustomization.yaml"]); strings.Count(k, "\n  - "+databaseArchiveDoc+"\n") != 1 {
				t.Errorf("plan %s: %s/kustomization.yaml does not list %s once\n%s", plan, dir, databaseArchiveDoc, k)
			}
			sel, err := metav1.LabelSelectorAsSelector(&p.Spec.EndpointSelector)
			if err != nil {
				t.Fatal(err)
			}
			for what, c := range map[string]struct {
				pod  labels.Set
				want bool
			}{
				"an instance":           {labels.Set{"cnpg.io/cluster": "shop-db", "cnpg.io/podRole": "instance"}, true},
				"the restoring Job":     {labels.Set{"cnpg.io/cluster": "shop-db", "cnpg.io/jobRole": "full-recovery"}, true},
				"a connection pool":     {labels.Set{"cnpg.io/cluster": "shop-db", "cnpg.io/podRole": "pooler"}, false},
				"an Application's Pod":  {labels.Set{"app.kubernetes.io/name": "shop"}, false},
				"a Pod of the vCluster": {labels.Set{"cnpg.io/cluster": "shop-db", "cnpg.io/podRole": "instance", "vcluster.loft.sh/managed-by": "vcluster"}, false},
			} {
				if got := sel.Matches(c.pod); got != c.want {
					t.Errorf("plan %s, %s: %s selected %v, want %v", plan, dir, what, got, c.want)
				}
			}
			ports := func(r archiveRule) []archivePort {
				if len(r.ToPorts) != 1 {
					t.Fatalf("plan %s, %s: a rule that does not state its ports once: %+v", plan, dir, r)
				}
				return r.ToPorts[0].Ports
			}
			collector := []fenceSelector{{MatchLabels: map[string]string{"k8s:io.kubernetes.pod.namespace": "opentelemetry"}}}
			if len(p.Spec.Ingress) != 1 || !reflect.DeepEqual(p.Spec.Ingress[0].FromEndpoints, collector) || !reflect.DeepEqual(ports(p.Spec.Ingress[0]), []archivePort{{"9187", "TCP"}}) {
				t.Errorf("plan %s, %s: the collector's way to the metrics is %+v", plan, dir, p.Spec.Ingress)
			}
			if len(p.Spec.Egress) != 2 {
				t.Fatalf("plan %s, %s: %d egress rules, want 2", plan, dir, len(p.Spec.Egress))
			}
			inside, cloud := p.Spec.Egress[0], p.Spec.Egress[1]
			store := []fenceSelector{{MatchLabels: map[string]string{"k8s:io.kubernetes.pod.namespace": "seaweedfs", "k8s:app.kubernetes.io/component": "s3"}}}
			if !reflect.DeepEqual(inside.ToEndpoints, store) || len(inside.ToEntities) != 0 || !reflect.DeepEqual(ports(inside), []archivePort{{"8333", "TCP"}}) {
				t.Errorf("plan %s, %s: the way to the store in the cluster is %+v", plan, dir, inside)
			}
			if !reflect.DeepEqual(cloud.ToEntities, []string{"world"}) || len(cloud.ToEndpoints) != 0 || !reflect.DeepEqual(ports(cloud), []archivePort{{"443", "TCP"}}) {
				t.Errorf("plan %s, %s: the way to the store of the cloud is %+v", plan, dir, cloud)
			}
		}
	}
}
