package hetzner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	hcloudpurge "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/hetzner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

type projectItem struct {
	ID      int64             `json:"id"`
	Name    string            `json:"name"`
	Server  *int64            `json:"server"`
	Labels  map[string]string `json:"labels"`
	Created string            `json:"created"`
}

// projectCloud is a stand-in for the Cloud API with items of every kind.
type projectCloud struct {
	items map[string][]projectItem
	fail  string // the kind whose list cannot be read
	cut   string // the kind whose list answers without a body
	onGet func(kind string)
	calls int
	gone  []string
}

func (c *projectCloud) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls++
	answer := func(code int, v any) (*http.Response, error) {
		b, err := json.Marshal(v)
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(b))), Request: r}, err
	}
	kind, id, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	if r.Method == http.MethodGet {
		if kind == c.fail {
			return answer(http.StatusForbidden, nil)
		}
		if kind == c.cut {
			return answer(http.StatusOK, nil)
		}
		if c.onGet != nil {
			c.onGet(kind)
		}
		return answer(http.StatusOK, map[string]any{kind: append([]projectItem{}, c.items[kind]...)})
	}
	c.items[kind] = slices.DeleteFunc(c.items[kind], func(i projectItem) bool {
		if strconv.FormatInt(i.ID, 10) != id {
			return false
		}
		c.gone = append(c.gone, kind+"/"+i.Name)
		return true
	})
	return answer(http.StatusNoContent, nil)
}

const (
	endedID   = "aaaaaaaa11111111"
	reusedID  = "bbbbbbbb22222222"
	runningID = "cccccccc33333333"

	beforeTheEnd = "2026-03-01T08:00:00+00:00"
	afterTheEnd  = "2026-03-02T08:00:01+00:00"
)

var theEnd = time.Date(2026, 3, 2, 8, 0, 0, 500_000_000, time.UTC)

// onDomain is an item of every kind with the label of the ended installation's
// domain, made at created.
func (c *projectCloud) onDomain(name, created string) {
	for i, kind := range hcloudpurge.SweptKinds() {
		c.items[kind] = append(c.items[kind], projectItem{ID: int64(1000 + i), Name: name, Created: created,
			Labels: map[string]string{hcloudpurge.PurgeLabelKey: "ended.example.com"}})
	}
}

// project holds, for every kind, an item of an ended installation, one of a
// running installation, one of a domain no record names, and one without a
// label whose name looks like the ended installation's.
func project(t *testing.T) *projectCloud {
	t.Helper()
	c := &projectCloud{items: map[string][]projectItem{}}
	label := func(fqdn string) map[string]string { return map[string]string{hcloudpurge.PurgeLabelKey: fqdn} }
	id := int64(0)
	for _, kind := range hcloudpurge.SweptKinds() {
		for name, labels := range map[string]map[string]string{
			"ended": label("ended.example.com"), "running": label("running.example.com"),
			"unknown": label("unknown.example.com"), "catalyst-ended-example-com-x": nil,
		} {
			id++
			c.items[kind] = append(c.items[kind], projectItem{ID: id, Name: name, Labels: labels, Created: beforeTheEnd})
		}
	}
	orig := hcloudpurge.Transport
	t.Cleanup(func() { hcloudpurge.Transport = orig })
	hcloudpurge.Transport = c
	return c
}

func sweepInput(lines *[]string) providers.SweepInput {
	return providers.SweepInput{
		Creds:        providers.ProviderCreds{Raw: map[string]string{"hcloud_token": "t"}},
		ProtectedIDs: map[string]struct{}{runningID[:8]: {}},
		Ended: []providers.EndedInstallation{
			{ID: endedID, FQDN: "ended.example.com", FQDNIsOwn: true, EndedAt: theEnd},
			{ID: reusedID, FQDNIsOwn: true, EndedAt: theEnd},                               // its record names no domain
			{ID: runningID, FQDN: "running.example.com", FQDNIsOwn: true, EndedAt: theEnd}, // protected wins over ended
		},
		Destructive: true,
		Progress:    func(m string) { *lines = append(*lines, m) },
	}
}

func TestSweepOrphans_DeletesOnlyWhatAnEndedInstallationOwns(t *testing.T) {
	c := project(t)
	var lines []string
	res, err := New().SweepOrphans(context.Background(), sweepInput(&lines))
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, kind := range New().SweepKinds() {
		want = append(want, kind+"/ended")
		if res.Deleted[kind] != 1 {
			t.Errorf("deleted %d of %s, want 1", res.Deleted[kind], kind)
		}
		for _, line := range []string{
			"hetzner: 1 " + kind + " without the mark of an installation, not touched: catalyst-ended-example-com-x",
			"hetzner: 2 " + kind + " of an installation that has not ended or is not known here, not touched: running, unknown",
		} {
			if !slices.Contains(lines, line) {
				t.Errorf("the sweep does not say %q", line)
			}
		}
	}
	if !slices.Equal(c.gone, want) {
		t.Errorf("deleted %v, want %v", c.gone, want)
	}
	if len(res.Remaining) != 0 {
		t.Errorf("remaining = %v, want nothing", res.Remaining)
	}
	if len(res.NotSearched) != 2 || res.NotSearched[reusedID] == "" || res.NotSearched[runningID] == "" {
		t.Errorf("not searched = %v, want the one without a domain and the protected one", res.NotSearched)
	}
}

// TestSweepOrphans_KeepsALaterInstallationOnTheSameDomain: a domain is used
// again after a wipe. Nothing of the later installation is removed, whether no
// record names it any more or it is made while the sweep runs, and what the
// ended one left goes all the same.
func TestSweepOrphans_KeepsALaterInstallationOnTheSameDomain(t *testing.T) {
	for name, arrange := range map[string]func(c *projectCloud){
		"no record names it": func(c *projectCloud) { c.onDomain("later", afterTheEnd) },
		"it is made while the sweep runs": func(c *projectCloud) {
			c.onGet = func(kind string) {
				if kind == "load_balancers" {
					c.onGet = nil
					c.onDomain("later", afterTheEnd)
				}
			}
		},
		"it is made in the second of the end": func(c *projectCloud) { c.onDomain("later", theEnd.Format(time.RFC3339)) },
	} {
		t.Run(name, func(t *testing.T) {
			c := project(t)
			arrange(c)
			var lines []string
			res, err := New().SweepOrphans(context.Background(), sweepInput(&lines))
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, kind := range New().SweepKinds() {
				want = append(want, kind+"/ended")
			}
			if !slices.Equal(c.gone, want) {
				t.Errorf("deleted %v, want %v", c.gone, want)
			}
			if len(res.Remaining) != 0 {
				t.Errorf("remaining = %v: what is of the later one is not of the ended one", res.Remaining)
			}
		})
	}
}

// TestSweepOrphans_WithoutProofReportsAndKeeps: without the time of the item or
// of the end, and while another installation has the domain, nothing goes and
// everything is named as remaining.
func TestSweepOrphans_WithoutProofReportsAndKeeps(t *testing.T) {
	setCreated := func(created string) func(*projectCloud, *providers.EndedInstallation) {
		return func(c *projectCloud, _ *providers.EndedInstallation) {
			for _, items := range c.items {
				for i := range items {
					items[i].Created = created
				}
			}
		}
	}
	for name, arrange := range map[string]func(*projectCloud, *providers.EndedInstallation){
		"the item has no time":                 setCreated(""),
		"the time of the item is not readable": setCreated("yesterday"),
		"the end has no time":                  func(_ *projectCloud, e *providers.EndedInstallation) { e.EndedAt = time.Time{} },
		"another one has the domain":           func(_ *projectCloud, e *providers.EndedInstallation) { e.FQDNIsOwn = false },
	} {
		t.Run(name, func(t *testing.T) {
			c := project(t)
			var lines []string
			in := sweepInput(&lines)
			arrange(c, &in.Ended[0])
			res, err := New().SweepOrphans(context.Background(), in)
			if err != nil || len(c.gone) != 0 || len(res.Deleted) != 0 {
				t.Errorf("err %v, deleted %v, counted %v, want nothing deleted", err, c.gone, res.Deleted)
			}
			if got := res.Remaining[endedID]; len(got) != len(New().SweepKinds()) || !strings.Contains(got[0], "servers/ended (") {
				t.Errorf("remaining = %v, want one item of every kind with its reason", got)
			}
		})
	}
}

// An answer without the list is not an empty list.
func TestSweepOrphans_AnAnswerWithoutTheListIsAnError(t *testing.T) {
	c := project(t)
	c.cut = "networks"
	var lines []string
	if _, err := New().SweepOrphans(context.Background(), sweepInput(&lines)); err == nil || !strings.Contains(err.Error(), "list networks") {
		t.Errorf("err = %v, want the list of the networks", err)
	}
}

func TestSweepOrphans_WithoutDestructiveOnlyReads(t *testing.T) {
	c := project(t)
	var lines []string
	in := sweepInput(&lines)
	in.Destructive = false
	res, err := New().SweepOrphans(context.Background(), in)
	if err != nil || len(c.gone) != 0 {
		t.Fatalf("err %v, deleted %v", err, c.gone)
	}
	for _, kind := range New().SweepKinds() {
		if res.Deleted[kind] != 1 {
			t.Errorf("%s: %d would go, want 1", kind, res.Deleted[kind])
		}
	}
	if got := res.Remaining[endedID]; len(got) != len(New().SweepKinds()) {
		t.Errorf("remaining = %v, want one item of every kind", got)
	}
}

// An attached disk is kept and named; a list that cannot be read is an error.
func TestSweepOrphans_NamesWhatItCouldNotFinish(t *testing.T) {
	c := project(t)
	server := int64(99)
	for i := range c.items["volumes"] {
		c.items["volumes"][i].Server = &server
	}
	c.fail = "networks"
	var lines []string
	res, err := New().SweepOrphans(context.Background(), sweepInput(&lines))
	if err == nil || !strings.Contains(err.Error(), "list networks") {
		t.Errorf("err = %v, want the list of the networks", err)
	}
	if got := res.Remaining[endedID]; !slices.Equal(got, []string{"volumes/ended"}) {
		t.Errorf("remaining = %v, want the attached disk", got)
	}
	if slices.Contains(c.gone, "volumes/ended") {
		t.Error("an attached disk was deleted")
	}
}

func TestSweepOrphans_RefusesWithoutTheProtectedList(t *testing.T) {
	c := project(t)
	var lines []string
	in := sweepInput(&lines)
	in.ProtectedIDs = nil
	if _, err := New().SweepOrphans(context.Background(), in); err == nil || c.calls != 0 {
		t.Errorf("err %v after %d calls, want a refusal before the first", err, c.calls)
	}
}

// An id that is empty or only the start of one selects nothing.
func TestSweepOrphans_PassesOverAnIDThatIsNotWhole(t *testing.T) {
	for _, id := range []string{"", endedID[:8]} {
		c := project(t)
		var lines []string
		in := sweepInput(&lines)
		in.Ended = in.Ended[:1]
		in.Ended[0].ID = id
		res, err := New().SweepOrphans(context.Background(), in)
		if err != nil || len(c.gone) != 0 || res.NotSearched[id] == "" {
			t.Errorf("%q: err %v, deleted %v, not searched %v", id, err, c.gone, res.NotSearched)
		}
	}
}
