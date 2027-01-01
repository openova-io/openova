package huawei

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// FND-713: a wipe is finished only when a whole list of the scaling groups and
// one of their configurations held none of the deployment. The cloud is a
// stand-in: no call leaves the test.

const (
	leftGroup         = owPA + "-gpu-fd1b"
	leftConfiguration = owPA + "-gpu-0a1b2c"
)

// scalingWipe wipes the account of wipe_gates_test.go with cloud as its
// scaling API; destroy runs in the place of the destroy.
func scalingWipe(t *testing.T, cloud *sgCloud, destroy func()) (out wipeJudgement) {
	t.Helper()
	cloud.own = owPA
	gateServe(t, gateAccount(t), func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "/autoscaling-api/") {
			return false
		}
		cloud.ServeHTTP(w, r)
		return true
	})
	poll, before, pass, orig := beforeDestroyPoll, beforeDestroyScalingWait, purgeScalingWait, tofuDestroy
	beforeDestroyPoll, beforeDestroyScalingWait, purgeScalingWait = time.Millisecond, 50*time.Millisecond, 20*time.Millisecond
	tofuDestroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error {
		cloud.mu.Lock()
		defer cloud.mu.Unlock()
		destroy()
		return nil
	}
	t.Cleanup(func() {
		beforeDestroyPoll, beforeDestroyScalingWait, purgeScalingWait, tofuDestroy = poll, before, pass, orig
	})
	res, _ := gateWipe(t)
	if res.NotEmpty == res.VerifiedZeroOrphans {
		t.Errorf("not empty %v and verified %v: what is left or unread keeps the record", res.NotEmpty, res.VerifiedZeroOrphans)
	}
	return wipeJudgement{res.VerifiedZeroOrphans, res.DisksLeft, res.ResidualOrphans, strings.Join(res.Errors, "\n"), res.ProviderPurge}
}

type wipeJudgement struct {
	verified, recordStays bool // recordStays: DisksLeft, by which the handler keeps the record
	left                  map[string][]string
	errors                string
	purged                map[string][]string
}

func emptySGCloud(t *testing.T) *sgCloud {
	return &sgCloud{t: t, groups: map[string]string{}, leaving: map[string]int{}, configs: map[string]bool{}}
}

// What stands or cannot be read keeps the wipe open and is named.
func TestWipe_IsNotFinishedWhileScalingIsLeftOrUnread(t *testing.T) {
	other := "catalyst-t9-omani-works-99887766"
	full := func(c *sgCloud) { // a full first page of another deployment, the wiped one's group behind it
		for i := 0; i < scalingPageSize; i++ {
			c.add(fmt.Sprintf("%s-p%d-g", other, i), fmt.Sprintf("%s-p%d-c", other, i))
		}
		c.add(leftGroup, leftConfiguration)
	}
	secondPage := func(kind string, status int, body string) func(http.ResponseWriter, string, int) bool {
		return func(w http.ResponseWriter, k string, start int) bool {
			if k != kind || start == 0 {
				return false
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return true
		}
	}
	configurationLeft := map[string][]string{"scaling_configurations": {leftConfiguration}}
	for name, tc := range map[string]struct {
		set         func(c *sgCloud)
		left        map[string][]string
		recordStays bool
		named       string
	}{
		"a group that stays": {func(c *sgCloud) { c.add(leftGroup, leftConfiguration); c.refuse = true },
			map[string][]string{"scaling_groups": {leftGroup}, "scaling_configurations": {leftConfiguration}}, true,
			"scaling groups still stand and start servers by themselves: " + leftGroup},
		"a configuration that stays": {func(c *sgCloud) {
			c.configs[leftConfiguration], c.order, c.keep = true, []string{leftConfiguration}, true
		},
			configurationLeft, false, leftConfiguration},
		"the second page of groups answers 500": {func(c *sgCloud) { full(c); c.page = secondPage("scaling_group", 500, `{}`) },
			configurationLeft, true, "scaling groups could not be listed"},
		"the second page of groups is not found": {func(c *sgCloud) { full(c); c.page = secondPage("scaling_group", 404, noIdentityBody) },
			configurationLeft, true, "scaling groups could not be listed"},
		"the second page of groups is empty": {func(c *sgCloud) {
			full(c)
			c.page = secondPage("scaling_group", 200, `{"total_number":101,"scaling_groups":[]}`)
		}, configurationLeft, true, "the answer counts 101 and lists 100"},
		"the second page of configurations answers 503": {func(c *sgCloud) { full(c); c.page = secondPage("scaling_configuration", 503, `{}`) },
			nil, false, "scaling configurations could not be listed"},
	} {
		t.Run(name, func(t *testing.T) {
			cloud := emptySGCloud(t)
			tc.set(cloud)
			got := scalingWipe(t, cloud, func() {})
			if got.verified || got.recordStays != tc.recordStays || !reflect.DeepEqual(got.left, tc.left) || !strings.Contains(got.errors, tc.named) {
				t.Errorf("verified %v, record stays %v, left %v, errors:\n%s\nwant false, %v, %v and %q", got.verified, got.recordStays, got.left, got.errors, tc.recordStays, tc.left, tc.named)
			}
		})
	}
}

// The Workspace makes the group again after the first step: the passes after
// the destroy remove it, and only then is the wipe finished.
func TestWipe_APassRemovesAGroupThatCameBack(t *testing.T) {
	cloud := emptySGCloud(t)
	got := scalingWipe(t, cloud, func() { cloud.add(leftGroup, leftConfiguration) })
	want := []string{"scaling_group/" + leftGroup, "scaling_configuration/" + leftConfiguration}
	if !got.verified || got.recordStays || got.errors != "" || !reflect.DeepEqual(got.purged["scaling_groups"], want) || len(cloud.groups)+len(cloud.configs) != 0 {
		t.Errorf("verified %v, record stays %v, purged %v, errors %q, the cloud holds %v %v; want true, false, %v and none", got.verified, got.recordStays, got.purged["scaling_groups"], got.errors, cloud.groups, cloud.configs, want)
	}
}

// Only the gateway's "not published" says that a cloud has no scaling API. An
// answer that is not the whole list is an error, never a short list.
func TestAllScalingObjects_OnlyAWholeListIsAnAnswer(t *testing.T) {
	item := func(ids ...string) string {
		var s []string
		for _, id := range ids {
			s = append(s, `{"scaling_group_id":"`+id+`","scaling_group_name":"n-`+id+`"}`)
		}
		return `"scaling_groups":[` + strings.Join(s, ",") + `]`
	}
	for name, tc := range map[string]struct {
		pages   map[int]string // by start_number; "!<status>" first for another status
		n       int
		offered bool
		err     string // a part of it; empty: none
	}{
		"none":                         {map[int]string{0: `{"total_number":0,` + item() + `}`}, 0, true, ""},
		"none, as null":                {map[int]string{0: `{"total_number":0,"scaling_groups":null}`}, 0, true, ""},
		"pages shorter than asked":     {map[int]string{0: `{"total_number":3,` + item("a", "b") + `}`, 2: `{"total_number":3,` + item("c") + `}`}, 3, true, ""},
		"no count: up to an empty one": {map[int]string{0: `{` + item("a", "b") + `}`, 2: `{` + item("c") + `}`, 3: `{` + item() + `}`}, 3, true, ""},
		"not published":                {map[int]string{0: "!404 " + noIdentityBody}, 0, false, ""},
		"another not-found":            {map[int]string{0: `!404 {"error_code":"AS.0007"}`}, 0, true, "status 404"},
		"refused":                      {map[int]string{0: `!403 {}`}, 0, true, "status 403"},
		"not published on page two":    {map[int]string{0: `{"total_number":2,` + item("a") + `}`, 1: "!404 " + noIdentityBody}, 0, true, "status 404"},
		"no list":                      {map[int]string{0: `{"total_number":0}`}, 0, true, "has no list"},
		"a list that is null":          {map[int]string{0: `{"total_number":2,"scaling_groups":null}`}, 0, true, "has no list"},
		"an item without an id":        {map[int]string{0: `{"total_number":1,"scaling_groups":[{"scaling_group_name":"n"}]}`}, 0, true, "no id or no name"},
		"an item without a name":       {map[int]string{0: `{"total_number":1,"scaling_groups":[{"scaling_group_id":"a"}]}`}, 0, true, "no id or no name"},
		"a page that repeats":          {map[int]string{0: `{` + item("a") + `}`, 1: `{` + item("a") + `}`}, 0, true, "listed twice"},
		"the count changes":            {map[int]string{0: `{"total_number":2,` + item("a") + `}`, 1: `{"total_number":1,` + item() + `}`}, 0, true, "changed while it was read"},
		"more than counted":            {map[int]string{0: `{"total_number":1,` + item("a", "b") + `}`}, 0, true, "counts 1 and lists 2"},
		"a count that is no number":    {map[int]string{0: `{"total_number":"1",` + item("a") + `}`}, 0, true, "total_number"},
	} {
		t.Run(name, func(t *testing.T) {
			cloud := emptySGCloud(t)
			cloud.page = func(w http.ResponseWriter, _ string, start int) bool {
				body, ok := tc.pages[start]
				if !ok {
					t.Errorf("asked from item %d", start)
				}
				if code, rest, bad := strings.Cut(body, " "); bad && strings.HasPrefix(code, "!") {
					var status int
					_, _ = fmt.Sscanf(code, "!%d", &status)
					w.WriteHeader(status)
					body = rest
				}
				_, _ = w.Write([]byte(body))
				return true
			}
			sgServe(t, cloud)
			all, offered, err := allScalingObjects(httpClientFor(testHW), testHWOf("proj"), testRegion, scalingGroups)
			if len(all) != tc.n || offered != tc.offered || (err == nil) != (tc.err == "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("%d objects, offered %v, error %v; want %d, %v and %q", len(all), offered, err, tc.n, tc.offered, tc.err)
			}
		})
	}
}

// The lister names no leftover from a list it could not read, and says when
// the cloud has no such API.
func TestListLeftovers_ReadsTheScalingListsWhole(t *testing.T) {
	a := cleanAnswers()
	a["/scaling_group"] = "!404 " + noIdentityBody
	fakeCloud(t, a)
	r, err := New().ListLeftovers(context.Background(), leftoverSpec)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range r.Kinds {
		if (k.Kind == "scaling_groups") != (k.Note == noScalingNote) {
			t.Errorf("kind %s has the note %q", k.Kind, k.Note)
		}
	}
	a["/scaling_group"] = `{"total_number":2,"scaling_groups":[]}`
	if r, err := New().ListLeftovers(context.Background(), leftoverSpec); err == nil || !strings.Contains(err.Error(), "list scaling_groups") {
		t.Errorf("report %+v, error %v; want no report and an error that names the groups", r, err)
	}
}
