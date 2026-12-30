package seedrepo

import (
	"context"
	"encoding/base64"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

// recorder notes every object the seed asks the API server for, in the words
// of a Role: <namespace> <api group>/<resource>/<name>.
type recorder struct {
	Cluster
	reads map[string]bool
}

func (r recorder) Get(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]interface{}, error) {
	group, _, grouped := strings.Cut(apiVersion, "/")
	if !grouped {
		group = ""
	}
	r.reads[namespace+" "+group+"/"+plurals[kind]+"/"+name] = true
	return r.Cluster.Get(ctx, apiVersion, kind, namespace, name)
}

// TestSeedAccessMatchesTheReads: the Roles of the seed Job grant exactly the
// objects the seed reads. The API server answers a read without a right with
// 403 whether or not the object exists, so an optional object needs its right
// too: without it the Job fails and no region gets a root.
func TestSeedAccessMatchesTheReads(t *testing.T) {
	gate, _ := seedObjects(t, render(t, regionTemplate+"base"))
	granted := map[string]bool{}
	for _, o := range render(t, repoRoot+str(gate, "spec", "path")) {
		rules, _ := o["rules"].([]interface{})
		for _, r := range rules {
			rule := r.(map[string]interface{})
			for _, group := range toStrings(rule["apiGroups"]) {
				for _, resource := range toStrings(rule["resources"]) {
					for _, name := range toStrings(rule["resourceNames"]) {
						granted[str(o, "metadata", "namespace")+" "+group+"/"+resource+"/"+name] = true
					}
				}
			}
		}
	}
	for name, wired := range map[string]bool{"one region, no wiring": false, "wired to a peer": true} {
		t.Run(name, func(t *testing.T) {
			w := fake.New()
			defer w.Close()
			c := newCluster()
			if wired {
				wire(c, finishedWiring("mesh-b"))
			}
			c.objects["Secret/catalyst-gitea-token"] = map[string]interface{}{
				"data": map[string]interface{}{"token": base64.StdEncoding.EncodeToString([]byte("test"))}}
			r := recorder{c, map[string]bool{}}
			if _, err := gitToken(context.Background(), r, "", "catalyst-system/catalyst-gitea-token"); err != nil {
				t.Fatal(err)
			}
			if _, err := seed(r, w); err != nil {
				t.Fatal(err)
			}
			if got, want := keys(granted), keys(r.reads); !reflect.DeepEqual(got, want) {
				t.Fatalf("the Roles of seed-repo grant\n  %s\nthe seed reads\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
			}
		})
	}
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
