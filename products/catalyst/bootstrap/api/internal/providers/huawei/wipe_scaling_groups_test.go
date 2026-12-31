package huawei

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const sgPrefix = bdBucket // the deployment's name prefix

// sgCloud is the scaling API. A group ends one read after its delete, and only
// when the delete asks for its machines too; a configuration is refused while
// its group stands. Every other request goes to the cloud behind it.
type sgCloud struct {
	t       *testing.T
	mu      sync.Mutex
	groups  map[string]string // name -> configuration
	leaving map[string]int
	configs map[string]bool
	order   []string // names as listed
	refuse  bool     // group deletes answer 500
	badFrom int      // this list and every later one answers 500; 0: none
	lists   int
	absent  bool   // the gateway publishes no scaling API
	own     string // the name prefix of the wiped deployment
	keep    bool   // configuration deletes answer 500
	// page, when set, answers a list call from item start on; false: the stand-in answers.
	page   func(w http.ResponseWriter, kind string, start int) bool
	log    []string
	behind http.Handler
}

func newSGCloud(t *testing.T) *sgCloud {
	c := &sgCloud{t: t, groups: map[string]string{}, leaving: map[string]int{}, configs: map[string]bool{}, own: sgPrefix}
	other := newBDCloud(t)
	other.lbs, other.nats = map[string]string{}, map[string]string{}
	c.behind = other
	c.add(sgPrefix+"-gpu-fd1b", sgPrefix+"-gpu-0a1b2c")
	c.add("catalyst-t1-omani-works-99887766-gpu-fd1b", "catalyst-t1-omani-works-99887766-gpu-0a1b2c")
	return c
}

func (c *sgCloud) add(group, config string) {
	c.groups[group], c.configs[config] = config, true
	c.order = append(c.order, group, config)
}

func (c *sgCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, rest, ok := strings.Cut(r.URL.Path, "/autoscaling-api/v1/proj/")
	if !ok {
		c.behind.ServeHTTP(w, r)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	kind, id, one := strings.Cut(rest, "/")
	c.log = append(c.log, r.Method+" "+rest)
	name := strings.TrimPrefix(id, "id-")
	if r.Method == http.MethodDelete && !strings.HasPrefix(name, c.own+"-") {
		c.t.Errorf("deleted %s of another deployment", rest)
	}
	if r.Method == http.MethodGet {
		if c.lists++; c.badFrom != 0 && c.lists >= c.badFrom {
			bdAnswer(w, 500, nil)
			return
		}
	}
	switch {
	case c.absent:
		w.WriteHeader(404)
		_, _ = w.Write([]byte(noIdentityBody))
	case r.Method == http.MethodGet && !one:
		var all []map[string]string
		for _, n := range c.order {
			_, isGroup := c.groups[n]
			if kind == "scaling_group" && isGroup {
				if left, going := c.leaving[n]; going && left == 0 {
					delete(c.groups, n)
					continue
				} else if going {
					c.leaving[n]--
				}
			} else if kind != "scaling_configuration" || !c.configs[n] {
				continue
			}
			all = append(all, map[string]string{kind + "_id": "id-" + n, kind + "_name": n})
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("start_number"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if c.page != nil && c.page(w, kind, start) {
			return
		}
		page := []map[string]string{}
		for i := start; i < len(all) && i < start+limit; i++ {
			page = append(page, all[i])
		}
		bdAnswer(w, 200, map[string]any{kind + "s": page, "total_number": len(all), "start_number": start, "limit": limit})
	case r.Method == http.MethodDelete && kind == "scaling_group":
		if c.refuse {
			bdAnswer(w, 500, map[string]string{"error_msg": "internal"})
			return
		}
		if r.URL.Query().Get("force_delete") != "yes" {
			c.t.Errorf("group %s deleted without its machines", name)
		}
		if _, going := c.leaving[name]; !going {
			c.leaving[name] = 1
		}
		bdAnswer(w, 204, nil)
	case r.Method == http.MethodDelete && kind == "scaling_configuration" && c.keep:
		bdAnswer(w, 500, map[string]string{"error_msg": "internal"})
	case r.Method == http.MethodDelete && kind == "scaling_configuration":
		for _, used := range c.groups {
			if used == name {
				c.t.Errorf("configuration %s deleted while its group stands", name)
			}
		}
		delete(c.configs, name)
		bdAnswer(w, 204, nil)
	default:
		c.t.Errorf("unexpected %s %s", r.Method, rest)
		bdAnswer(w, 405, nil)
	}
}

func sgServe(t *testing.T, cloud *sgCloud) {
	bdServe(t, newBDCloud(t), false)
	api, orig := httptest.NewTLSServer(cloud), endpointFor
	endpointFor = func(service, _, _ string) string { return api.URL }
	t.Cleanup(func() {
		endpointFor = orig
		api.Close()
	})
}

func sgRun(t *testing.T, cloud *sgCloud) ([]string, error) {
	sgServe(t, cloud)
	return removeScalingGroupsBeforeDestroy(context.Background(), beforeDestroyCloud{client: httpClientFor(testHW), hw: testHWOf("proj"),
		region: testRegion, sovereignFQDN: bdFQDN, deployment: bdDep, scope: bdScope(t), progress: func(string) {}})
}

func testHWOf(project string) hwCreds {
	hw := testHW
	hw.ProjectID = project
	return hw
}

// The group of the deployment goes with its machines, then its configuration;
// those of another deployment of the same Sovereign name stay.
func TestRemoveScalingGroups_TheGroupThenItsConfiguration(t *testing.T) {
	cloud := newSGCloud(t)
	removed, err := sgRun(t, cloud)
	want := []string{"scaling_group/" + sgPrefix + "-gpu-fd1b", "scaling_configuration/" + sgPrefix + "-gpu-0a1b2c"}
	if err != nil || !reflect.DeepEqual(removed, want) {
		t.Fatalf("removed %v, error %v; want %v and none", removed, err, want)
	}
	if len(cloud.groups) != 1 || len(cloud.configs) != 1 {
		t.Errorf("left groups %v, configurations %v; want those of the other deployment", cloud.groups, cloud.configs)
	}
}

// The deployment's group stands behind a full page of others.
func TestRemoveScalingGroups_ReadsEveryPage(t *testing.T) {
	cloud := newSGCloud(t)
	cloud.order = nil
	for i := 0; i < scalingPageSize; i++ {
		cloud.add(fmt.Sprintf("other-%d", i), fmt.Sprintf("other-%d-c", i))
	}
	cloud.add(sgPrefix+"-gpu-fd1b", sgPrefix+"-gpu-0a1b2c")
	if removed, err := sgRun(t, cloud); err != nil || len(removed) != 2 {
		t.Fatalf("removed %v, error %v; want the group and the configuration of the second page", removed, err)
	}
}

// A group that stays is named, never reported as removed, and its
// configuration is left alone.
func TestRemoveScalingGroups_AGroupThatStaysIsNamed(t *testing.T) {
	cloud := newSGCloud(t)
	cloud.refuse = true
	removed, err := sgRun(t, cloud)
	if len(removed) != 0 || err == nil || !strings.Contains(err.Error(), sgPrefix+"-gpu-fd1b") || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("removed %v, error %v; want none, and an error with the group and the answer 500", removed, err)
	}
	if strings.Contains(strings.Join(cloud.log, " "), "DELETE scaling_configuration") {
		t.Errorf("a configuration was deleted while its group stands: %v", cloud.log)
	}
}

// A list that fails proves nothing gone: the first one ends the step before a
// delete, a later one is read again until the wait ends.
func TestRemoveScalingGroups_AFailedListIsNotGone(t *testing.T) {
	for badFrom, want := range map[int]string{1: "scaling_group: list: ", 2: "last listed [" + sgPrefix + "-gpu-fd1b]"} {
		cloud := newSGCloud(t)
		cloud.badFrom = badFrom
		removed, err := sgRun(t, cloud)
		if len(removed) != 0 || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("lists fail from %d: removed %v, error %v; want none, and an error with %q", badFrom, removed, err, want)
		}
	}
}

func TestRemoveScalingGroups_ACloudWithoutScaling(t *testing.T) {
	cloud := newSGCloud(t)
	cloud.absent = true
	if removed, err := sgRun(t, cloud); err != nil || len(removed) != 0 {
		t.Fatalf("removed %v, error %v; want neither", removed, err)
	}
}

// When the destroy of a wipe starts, no group of the deployment is left that
// would start a machine again, and the report names what went.
func TestWipe_RemovesTheScalingGroupsBeforeTheDestroy(t *testing.T) {
	cloud := newSGCloud(t)
	sgServe(t, cloud)
	orig, settle := tofuDestroy, purgeSettle
	purgeSettle = func(int) time.Duration { return 0 }
	tofuDestroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error {
		cloud.mu.Lock()
		defer cloud.mu.Unlock()
		if _, there := cloud.groups[sgPrefix+"-gpu-fd1b"]; there {
			t.Error("the destroy starts while the scaling group stands")
		}
		return nil
	}
	t.Cleanup(func() { tofuDestroy, purgeSettle = orig, settle })
	out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: bdDep, SovereignFQDN: bdFQDN, Creds: bdCreds}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := out.ProviderPurge[beforeDestroyScalingGroups]; len(got) != 2 {
		t.Errorf("report %v, errors %v; want the group and its configuration", out.ProviderPurge, out.Errors)
	}
}
