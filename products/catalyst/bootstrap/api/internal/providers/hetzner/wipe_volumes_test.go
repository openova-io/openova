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

	hcloudpurge "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/hetzner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

type cloudVolume struct {
	ID     int64             `json:"id"`
	Name   string            `json:"name"`
	Server *int64            `json:"server"`
	Labels map[string]string `json:"labels"`
}

// volumeCloud is a stand-in for the Cloud API. Its servers go with the first
// read after a disk was labelled, as the destroy of a wipe takes them: from
// then on every disk is free.
type volumeCloud struct {
	servers  map[int64]string // id to the Sovereign its label names
	volumes  []*cloudVolume
	labelled int
	refuse   bool // refuse every change of a disk
	deletes  []string
}

func (c *volumeCloud) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := func(code int, v any) (*http.Response, error) {
		b, err := json.Marshal(v)
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(b))), Request: r}, err
	}
	if r.URL.Host != "api.hetzner.cloud" {
		return answer(http.StatusNotFound, nil)
	}
	kind, id, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	key, want, _ := strings.Cut(r.URL.Query().Get("label_selector"), "=")
	switch {
	case r.Method == http.MethodGet && kind == "servers":
		list := []map[string]any{}
		if c.labelled == 0 {
			for n, sovereign := range c.servers {
				if want == "" || sovereign == want {
					list = append(list, map[string]any{"id": n, "name": "s" + strconv.FormatInt(n, 10)})
				}
			}
		}
		return answer(http.StatusOK, map[string]any{kind: list})
	case r.Method == http.MethodGet && kind == "volumes":
		list := []cloudVolume{}
		for _, v := range c.volumes {
			if key != "" && v.Labels[key] != want {
				continue
			}
			seen := *v
			if key != "" {
				seen.Server = nil // the sweep reads by label, after the destroy
			}
			list = append(list, seen)
		}
		return answer(http.StatusOK, map[string]any{kind: list})
	case r.Method == http.MethodGet:
		return answer(http.StatusOK, map[string]any{kind: []any{}})
	case kind == "volumes":
		i := slices.IndexFunc(c.volumes, func(v *cloudVolume) bool { return strconv.FormatInt(v.ID, 10) == id })
		if i < 0 || c.refuse {
			return answer(http.StatusForbidden, nil)
		}
		if r.Method == http.MethodDelete {
			c.deletes = append(c.deletes, c.volumes[i].Name)
			c.volumes = slices.Delete(c.volumes, i, i+1)
			return answer(http.StatusNoContent, nil)
		}
		var body struct {
			Labels map[string]string `json:"labels"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		c.volumes[i].Labels = body.Labels
		c.labelled++
		return answer(http.StatusOK, nil)
	}
	return answer(http.StatusNoContent, nil)
}

func wipeVolumes(t *testing.T, c *volumeCloud) *providers.WipeResult {
	t.Helper()
	previous := hcloudpurge.Transport
	hcloudpurge.Transport = c
	t.Cleanup(func() { hcloudpurge.Transport = previous })
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	res, err := New().Wipe(context.Background(), providers.WipeSpec{
		DeploymentID:  "0a1b2c3d4e5f6071",
		SovereignFQDN: "t01.omani.works",
		Creds:         providers.ProviderCreds{Raw: map[string]string{"hcloud_token": "fixture-not-a-secret"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A wipe deletes the disks the storage driver made for its own Sovereign, which
// carry no label of it, and leaves every other disk of the account alone.
func TestWipe_DeletesTheDisksOfTheStorageDriver(t *testing.T) {
	own, other := int64(1), int64(2)
	neighbour := map[string]string{hcloudpurge.PurgeLabelKey: "t02.omani.works"}
	c := &volumeCloud{
		servers: map[int64]string{own: "t01.omani.works", other: "t02.omani.works"},
		volumes: []*cloudVolume{
			{ID: 11, Name: "pvc-own", Server: &own, Labels: map[string]string{"kept": "yes"}},
			{ID: 12, Name: "pvc-other", Server: &other},
			{ID: 13, Name: "pvc-free"},
			{ID: 14, Name: "pvc-claimed", Server: &own, Labels: neighbour},
		},
	}
	res := wipeVolumes(t, c)

	if want := []string{"pvc-own"}; !slices.Equal(res.ProviderPurge["volumes"], want) || !slices.Equal(c.deletes, want) {
		t.Errorf("deleted %v (calls %v), want %v", res.ProviderPurge["volumes"], c.deletes, want)
	}
	if c.labelled != 1 {
		t.Errorf("%d disks labelled, want 1", c.labelled)
	}
	if got := c.volumes[len(c.volumes)-1].Labels[hcloudpurge.PurgeLabelKey]; got != "t02.omani.works" {
		t.Errorf("the label of another Sovereign was overwritten with %q", got)
	}
	if errs := strings.Join(res.Errors, "\n"); !strings.Contains(errs, "pvc-claimed") {
		t.Errorf("no error names the disk with another Sovereign's label: %s", errs)
	}
}

// A disk that cannot be labelled is named in the result of the wipe.
func TestWipe_NamesADiskItCannotLabel(t *testing.T) {
	own := int64(1)
	c := &volumeCloud{
		servers: map[int64]string{own: "t01.omani.works"},
		volumes: []*cloudVolume{{ID: 11, Name: "pvc-own", Server: &own}},
		refuse:  true,
	}
	if errs := strings.Join(wipeVolumes(t, c).Errors, "\n"); !strings.Contains(errs, "label volume pvc-own: status 403") {
		t.Errorf("no error names the disk: %s", errs)
	}
}
