package hetzner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	hcloudpurge "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/hetzner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

type cloudVolume struct {
	ID     int64             `json:"id"`
	Name   string            `json:"name"`
	Server *int64            `json:"server"`
	Labels map[string]string `json:"labels"`
}

// volumeCloud is a stand-in for the Cloud API. The destroy of a wipe takes its
// servers: from then on every disk is free.
type volumeCloud struct {
	servers  map[int64]string // id to the Sovereign its label names
	volumes  []*cloudVolume
	labelled int
	refuse   bool   // refuse every change of a disk
	gone     bool   // a disk is gone when its label is written
	broken   string // the kind whose lists are refused
	standing string // the kind of which one of the Sovereign stands whatever is asked
	destroys int
	deletes  []string
}

func (c *volumeCloud) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := func(code int, v any) (*http.Response, error) {
		b, err := json.Marshal(v)
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(b))), Request: r}, err
	}
	if r.URL.Host != "api.hetzner.cloud" { // the object storage
		if c.broken == bucketKind {
			return answer(http.StatusForbidden, nil)
		}
		names := ""
		if c.standing == bucketKind {
			names = "<Bucket><Name>someone-else</Name></Bucket><Bucket><Name>" + hcloudpurge.BucketNamePrefixForSovereign("t01.omani.works") + "-db</Name></Bucket>"
		}
		if r.Method != http.MethodGet || strings.Trim(r.URL.Path, "/") != "" {
			return answer(http.StatusForbidden, nil) // a bucket that stands refuses what is asked of it
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/xml"}}, Request: r,
			Body: io.NopCloser(strings.NewReader("<ListAllMyBucketsResult><Buckets>" + names + "</Buckets></ListAllMyBucketsResult>"))}, nil
	}
	kind, id, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	key, want, _ := strings.Cut(r.URL.Query().Get("label_selector"), "=")
	switch {
	case r.Method == http.MethodGet && kind == c.broken:
		return answer(http.StatusForbidden, nil)
	case r.Method == http.MethodGet && kind == "servers":
		list := []map[string]any{}
		for n, sovereign := range c.servers {
			if want == "" || sovereign == want {
				list = append(list, map[string]any{"id": n, "name": "s" + strconv.FormatInt(n, 10)})
			}
		}
		return answer(http.StatusOK, map[string]any{kind: list})
	case r.Method == http.MethodGet && kind == "volumes":
		list := []cloudVolume{}
		for _, v := range c.volumes {
			if key != "" && v.Labels[key] != want {
				continue
			}
			list = append(list, *v)
		}
		return answer(http.StatusOK, map[string]any{kind: list})
	case r.Method == http.MethodGet && kind == c.standing && want == "t01.omani.works":
		return answer(http.StatusOK, map[string]any{kind: []any{map[string]any{"id": 21, "name": "left-over"}}})
	case r.Method == http.MethodGet:
		return answer(http.StatusOK, map[string]any{kind: []any{}})
	case kind == "volumes":
		i := slices.IndexFunc(c.volumes, func(v *cloudVolume) bool { return strconv.FormatInt(v.ID, 10) == id })
		if c.gone && i >= 0 {
			c.volumes = slices.Delete(c.volumes, i, i+1)
			return answer(http.StatusNotFound, nil)
		}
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
	p := New()
	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error {
		c.destroys++
		for id, sovereign := range c.servers {
			if sovereign != "t01.omani.works" {
				continue
			}
			delete(c.servers, id)
			for _, v := range c.volumes {
				if v.Server != nil && *v.Server == id {
					v.Server = nil
				}
			}
		}
		return nil
	}
	res, err := p.Wipe(context.Background(), providers.WipeSpec{
		DeploymentID:  "0a1b2c3d4e5f6071",
		SovereignFQDN: "t01.omani.works",
		Creds: providers.ProviderCreds{Raw: map[string]string{"hcloud_token": "fixture-not-a-secret",
			"object_storage_access_key": "fixture", "object_storage_secret_key": "fixture", "object_storage_region": "fsn1"}},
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
	errs := strings.Join(res.Errors, "\n")
	if !strings.Contains(errs, "pvc-claimed") {
		t.Errorf("no error names the disk with another Sovereign's label: %s", errs)
	}
	if !strings.Contains(errs, "pvc-free of a storage driver was attached to no server") || strings.Contains(errs, "pvc-other") {
		t.Errorf("the disk that nothing tells whose it is must be named, and only that one: %s", errs)
	}
	if c.destroys != 1 || !res.TofuDestroyed || res.DisksLeft {
		t.Errorf("%d destroys, TofuDestroyed %v, DisksLeft %v: a disk that no later wipe can settle must not hold this one up", c.destroys, res.TofuDestroyed, res.DisksLeft)
	}
}

// A disk that cannot be labelled, or a list that cannot be read, stops the wipe
// before the destroy, which would take away the only sign of whose disk it is.
// The same wipe asked again finds the disk and deletes it.
func TestWipe_StopsBeforeTheDestroyWhenADiskCannotBeLabelled(t *testing.T) {
	for name, tc := range map[string]struct {
		refuse       bool
		broken, want string
	}{
		"the label is refused":       {refuse: true, want: "label volume pvc-own: status 403"},
		"the servers cannot be read": {broken: "servers", want: "list servers"},
		"the disks cannot be read":   {broken: "volumes", want: "list volumes"},
	} {
		t.Run(name, func(t *testing.T) {
			own := int64(1)
			c := &volumeCloud{
				servers: map[int64]string{own: "t01.omani.works"},
				volumes: []*cloudVolume{{ID: 11, Name: "pvc-own", Server: &own}},
				refuse:  tc.refuse,
				broken:  tc.broken,
			}
			res := wipeVolumes(t, c)
			if errs := strings.Join(res.Errors, "\n"); !strings.Contains(errs, tc.want) || !strings.Contains(errs, "tofu destroy not run") {
				t.Errorf("errors %s, want %q and that the destroy did not run", errs, tc.want)
			}
			if c.destroys != 0 || res.TofuDestroyed || res.VerifiedZeroOrphans || len(c.servers) != 1 || len(c.deletes) != 0 {
				t.Errorf("%d destroys, result %+v, servers %v, deletes %v: want nothing touched", c.destroys, res, c.servers, c.deletes)
			}

			c.refuse, c.broken = false, ""
			if res = wipeVolumes(t, c); c.destroys != 1 || !res.VerifiedZeroOrphans || res.DisksLeft || len(c.volumes) != 0 {
				t.Errorf("the second wipe: %d destroys, result %+v, disks %v", c.destroys, res, c.volumes)
			}
		})
	}
}

// A disk the storage driver deleted between the list and the label is no
// failure: the drain before the wipe asks it to.
func TestWipe_ADiskGoneBeforeItsLabelIsNoFailure(t *testing.T) {
	own := int64(1)
	c := &volumeCloud{
		servers: map[int64]string{own: "t01.omani.works"},
		volumes: []*cloudVolume{{ID: 11, Name: "pvc-own", Server: &own}},
		gone:    true,
	}
	if res := wipeVolumes(t, c); c.destroys != 1 || !res.VerifiedZeroOrphans {
		t.Errorf("%d destroys, result %+v", c.destroys, res)
	}
}

// A labelled disk whose deletion is refused, or a list of the disks that
// cannot be read after the destroy, is a disk left.
func TestWipe_SaysThatADiskMayBeLeft(t *testing.T) {
	labels := map[string]string{hcloudpurge.PurgeLabelKey: "t01.omani.works"}
	left := &volumeCloud{volumes: []*cloudVolume{{ID: 11, Name: "pvc-own", Labels: labels}}, refuse: true}
	if res := wipeVolumes(t, left); !res.DisksLeft || !slices.Equal(res.ResidualOrphans["volumes"], []string{"pvc-own"}) {
		t.Errorf("a disk whose deletion is refused: %+v", res)
	}
	if res := wipeVolumes(t, &volumeCloud{broken: "volumes"}); !res.TofuDestroyed || !res.DisksLeft {
		t.Errorf("disks that cannot be read: %+v", res)
	}
}

// The account is read after the destroy: a resource that still stands, and a
// kind whose list failed, are both an account not found empty, so the record
// stays. The result names the kinds read and not read, the buckets among them.
func TestWipe_SaysWhatItReadOfTheAccount(t *testing.T) {
	for name, tc := range map[string]struct {
		cloud    volumeCloud
		notEmpty bool
		left     map[string][]string
		says     string
		read     int
		notRead  []string
	}{
		"nothing stands":            {volumeCloud{}, false, nil, "", 9, nil},
		"a network stands":          {volumeCloud{standing: "networks"}, true, map[string][]string{"networks": {"left-over"}}, "1 catalyst-* Hetzner resource(s) survived", 9, nil},
		"the networks are not read": {volumeCloud{broken: "networks"}, true, nil, "verify list networks: ", 8, []string{"networks"}},
		"a bucket stands":           {volumeCloud{standing: bucketKind}, true, map[string][]string{bucketKind: {"BUCKET"}}, "buckets of the deployment still stand", 9, nil},
		"the buckets are not read":  {volumeCloud{broken: bucketKind}, true, nil, "verify list s3_buckets: ", 8, []string{bucketKind}},
	} {
		t.Run(name, func(t *testing.T) {
			if b := tc.left[bucketKind]; b != nil {
				b[0] = hcloudpurge.BucketNamePrefixForSovereign("t01.omani.works") + "-db"
			}
			res := wipeVolumes(t, &tc.cloud)
			if res.VerifiedZeroOrphans == tc.notEmpty {
				t.Errorf("VerifiedZeroOrphans %v", res.VerifiedZeroOrphans)
			}
			if !res.TofuDestroyed || res.NotEmpty != tc.notEmpty || res.DisksLeft {
				t.Errorf("TofuDestroyed %v, NotEmpty %v, DisksLeft %v; want true, %v, false", res.TofuDestroyed, res.NotEmpty, res.DisksLeft, tc.notEmpty)
			}
			if !reflect.DeepEqual(res.ResidualOrphans, tc.left) || !strings.Contains(strings.Join(res.Errors, "\n"), tc.says) {
				t.Errorf("left %v, errors %q; want %v and %q", res.ResidualOrphans, res.Errors, tc.left, tc.says)
			}
			if len(res.KindsRead) != tc.read || !slices.Equal(res.KindsNotRead, tc.notRead) {
				t.Errorf("read %v, not read %v; want %d kinds and %v", res.KindsRead, res.KindsNotRead, tc.read, tc.notRead)
			}
		})
	}
}
