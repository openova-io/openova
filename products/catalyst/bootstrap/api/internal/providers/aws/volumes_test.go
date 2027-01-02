package aws

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const sweptDeployment = "0a1b2c3d4e5f6071"

// fakeDisk is one disk of the stand-in cloud.
type fakeDisk struct {
	region, id, state, deployment string
	foreignDriver                 bool
	refuseDelete                  bool
	freeAfter                     int // the state turns free after this many waits
}

// diskCloud is a stand-in for the EC2 API of several regions: it lists the
// disks it holds, whatever the filter says, and deletes what it is told to.
type diskCloud struct {
	t       *testing.T
	disks   []*fakeDisk
	broken  string // a region whose reads are refused
	calls   int
	filters []string
	deletes []string
	waits   int
}

func (f *diskCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if answersNoPools(w, r) {
		return
	}
	f.calls++
	region := strings.Trim(r.URL.Path, "/")
	action := r.URL.Query().Get("Action")
	if empty := emptyAnswer(region, action); empty != "" && action != "DescribeVolumes" {
		_, _ = fmt.Fprint(w, empty)
		return
	}
	if err := r.ParseForm(); err != nil {
		f.t.Errorf("the request cannot be read: %v", err)
	}
	refuse := func(code string) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, "<Response><Errors><Error><Code>%s</Code><Message>refused</Message></Error></Errors></Response>", code)
	}
	switch action := r.Form.Get("Action"); action {
	case "DescribeVolumes":
		if region == f.broken {
			refuse("UnauthorizedOperation")
			return
		}
		for _, n := range []string{"Filter.1", "Filter.2"} {
			if name := r.Form.Get(n + ".Name"); name != "" {
				f.filters = append(f.filters, name+"="+r.Form.Get(n+".Value.1"))
			}
		}
		_, _ = fmt.Fprint(w, "<DescribeVolumesResponse><volumeSet>")
		for _, d := range f.disks {
			if d.region != region {
				continue
			}
			driver := volumeDriverTag
			if d.foreignDriver {
				driver = "Name"
			}
			_, _ = fmt.Fprintf(w, "<item><volumeId>%s</volumeId><status>%s</status><tagSet><item><key>%s</key><value>true</value></item><item><key>%s</key><value>%s</value></item></tagSet></item>",
				d.id, d.state, driver, volumeDeploymentTag, d.deployment)
		}
		_, _ = fmt.Fprint(w, "</volumeSet></DescribeVolumesResponse>")
	case "DeleteVolume":
		id := r.Form.Get("VolumeId")
		f.deletes = append(f.deletes, region+"/"+id)
		i := slices.IndexFunc(f.disks, func(d *fakeDisk) bool { return d.region == region && d.id == id })
		if i < 0 {
			refuse("InvalidVolume.NotFound")
			return
		}
		if f.disks[i].refuseDelete {
			refuse("UnauthorizedOperation")
			return
		}
		f.disks = slices.Delete(f.disks, i, i+1)
		_, _ = fmt.Fprint(w, "<DeleteVolumeResponse><return>true</return></DeleteVolumeResponse>")
	default:
		f.t.Errorf("unexpected action %q", action)
	}
}

// wipeWith runs a wipe over the cloud of f whose destroy answers destroyed.
func wipeWith(t *testing.T, f *diskCloud, destroyed error, regions ...string) *providers.WipeResult {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	defer srv.Close()
	p := New()
	p.client, p.ec2 = onlyLocal(srv.Client()), func(region string) string { return srv.URL + "/" + region }
	p.autoscaling = p.ec2
	p.iam = func() string { return srv.URL + "/iam" }
	kept := leftoverEndpoint
	defer func() { leftoverEndpoint = kept }()
	leftoverEndpoint = func(service, _ string) string { return srv.URL + "/" + service }
	p.destroy = func(context.Context, provisioner.Request, chan<- provisioner.Event) error { return destroyed }
	p.wait = func(context.Context, time.Duration) error {
		f.waits++
		for _, d := range f.disks {
			if d.freeAfter > 0 && f.waits >= d.freeAfter {
				d.state = volumeFree
			}
		}
		return nil
	}
	spec := providers.WipeSpec{DeploymentID: sweptDeployment, SovereignFQDN: "t01.omani.works", Creds: fixtureCreds()}
	for _, r := range regions {
		spec.Recorded.Regions = append(spec.Recorded.Regions, providers.RegionSpec{CloudRegion: r})
	}
	res, err := p.Wipe(context.Background(), spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if clean := len(res.Errors) == 0 && len(res.ResidualOrphans) == 0; res.VerifiedZeroOrphans != clean {
		t.Fatalf("verified %t with the errors %v and the remains %v", res.VerifiedZeroOrphans, res.Errors, res.ResidualOrphans)
	}
	return res
}

func namesError(res *providers.WipeResult, parts ...string) bool {
	return slices.ContainsFunc(res.Errors, func(e string) bool {
		return !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(e, p) })
	})
}

// A wipe deletes the free disks of its own deployment in every region of the
// record, waits for one that is still attached, and touches no other disk. A
// disk that the storage driver did not make is deleted by the search at the end.
func TestWipe_DeletesTheDisksOfTheStorageDriver(t *testing.T) {
	f := &diskCloud{disks: []*fakeDisk{
		{region: "eu-west-1", id: "vol-free", state: volumeFree, deployment: sweptDeployment},
		{region: "eu-west-1", id: "vol-late", state: "in-use", deployment: sweptDeployment, freeAfter: 2},
		{region: "eu-central-1", id: "vol-second", state: volumeFree, deployment: sweptDeployment},
		{region: "eu-west-1", id: "vol-neighbour", state: volumeFree, deployment: "ffffffffffffffff"},
		{region: "eu-west-1", id: "vol-module", state: volumeFree, deployment: sweptDeployment, foreignDriver: true},
		{region: "us-east-1", id: "vol-elsewhere", state: volumeFree, deployment: sweptDeployment},
	}}
	res := wipeWith(t, f, nil, "eu-west-1", "eu-central-1", "eu-west-1")

	if want := []string{"vol-free", "vol-late", "vol-second", "vol-module"}; !slices.Equal(res.ProviderPurge[volumeKind], want) {
		t.Errorf("deleted %v, want %v", res.ProviderPurge[volumeKind], want)
	}
	if want := []string{"eu-west-1/vol-free", "eu-west-1/vol-late", "eu-central-1/vol-second", "eu-west-1/vol-module"}; !slices.Equal(f.deletes, want) {
		t.Errorf("delete calls %v, want %v", f.deletes, want)
	}
	if want := append(append(slices.Clone(poolKinds), sweptKind), New().SweepKinds()...); !slices.Equal(res.KindsRead, want) || len(res.KindsNotRead) != 0 || res.NotEmpty {
		t.Errorf("read %v, not read %v, not empty %v; want every kind read and nothing left", res.KindsRead, res.KindsNotRead, res.NotEmpty)
	}
	if len(res.ResidualOrphans) != 0 || res.DisksLeft {
		t.Errorf("left %v (DisksLeft %v), want none", res.ResidualOrphans, res.DisksLeft)
	}
	for i, got := range f.filters {
		if want := []string{"tag:" + volumeDeploymentTag + "=" + sweptDeployment, "tag:" + volumeDriverTag + "=true"}[i%2]; got != want {
			t.Errorf("filter %d is %q, want %q", i, got, want)
		}
	}
}

// What a wipe could not delete or could not read is named, and a disk in use
// is never sent a delete.
func TestWipe_NamesTheDisksItLeaves(t *testing.T) {
	f := &diskCloud{broken: "eu-central-1", disks: []*fakeDisk{
		{region: "eu-west-1", id: "vol-used", state: "in-use", deployment: sweptDeployment},
		{region: "eu-west-1", id: "vol-refused", state: volumeFree, deployment: sweptDeployment, refuseDelete: true},
	}}
	res := wipeWith(t, f, nil, "eu-central-1", "eu-west-1")

	if want := []string{"vol-refused", "vol-used"}; !slices.Equal(res.ResidualOrphans[volumeKind], want) {
		t.Errorf("left %v, want %v", res.ResidualOrphans[volumeKind], want)
	}
	if len(res.ProviderPurge[volumeKind]) != 0 {
		t.Errorf("deleted %v, want none", res.ProviderPurge[volumeKind])
	}
	if slices.Contains(f.deletes, "eu-west-1/vol-used") {
		t.Error("a disk in use was sent a delete")
	}
	// The disks of the driver in one region, then the search in both.
	if want := 3 * (volumeSweepReads - 1); f.waits != want {
		t.Errorf("%d waits, want %d: the sweep is bounded", f.waits, want)
	}
	for _, parts := range [][]string{
		{"eu-west-1", "vol-used", "in-use"},
		{"eu-west-1", "vol-refused"},
		{"eu-central-1", "not known", "UnauthorizedOperation"},
	} {
		if !namesError(res, parts...) {
			t.Errorf("no error names %v: %v", parts, res.Errors)
		}
	}
}

// One disk left, or one region that could not be read, is enough to say so.
func TestWipe_SaysThatADiskMayBeLeft(t *testing.T) {
	used := &diskCloud{disks: []*fakeDisk{{region: "eu-west-1", id: "vol-used", state: "in-use", deployment: sweptDeployment}}}
	if res := wipeWith(t, used, nil, "eu-west-1", "eu-central-1"); !res.TofuDestroyed || !res.DisksLeft {
		t.Errorf("a disk in use: %+v", res)
	}
	if res := wipeWith(t, &diskCloud{broken: "eu-west-1"}, nil, "eu-west-1", "eu-central-1"); !res.TofuDestroyed || !res.DisksLeft || !res.NotEmpty || slices.Contains(res.KindsRead, volumeKind) || !slices.Contains(res.KindsNotRead, volumeKind) || !slices.Contains(res.KindsNotRead, sweptKind) {
		t.Errorf("a region that cannot be read: %+v", res)
	}
}

// Without a destroy that ended well, or without a region, no disk is asked
// of the cloud and the result says that the sweep did not run.
func TestWipe_SweepsNothingItMayNot(t *testing.T) {
	disk := func() []*fakeDisk {
		return []*fakeDisk{{region: "eu-west-1", id: "vol-free", state: volumeFree, deployment: sweptDeployment}}
	}
	f := &diskCloud{disks: disk()}
	if res := wipeWith(t, f, context.DeadlineExceeded, "eu-west-1"); len(f.filters)+len(f.deletes) != 0 || !namesError(res, "sweep", "the destroy did not end well") {
		t.Errorf("after a failed destroy: disks asked %v, deleted %v, errors %v", f.filters, f.deletes, res.Errors)
	}
	f = &diskCloud{disks: disk()}
	if res := wipeWith(t, f, nil); f.calls != 0 || !res.DisksLeft || !res.NotEmpty || len(res.KindsRead) != 0 || !slices.Contains(res.KindsNotRead, groupKind) || !slices.Contains(res.KindsNotRead, templateKind) || !namesError(res, "sweep", "names no cloud region") {
		t.Errorf("without a region: %d calls, errors %v", f.calls, res.Errors)
	}
}

// The tag the sweep reads is the one the module writes on everything it makes
// and the one the kit gives the storage driver.
func TestVolumeDeploymentTag_IsTheOneTheKitWrites(t *testing.T) {
	if want := packProfile(t).Spec.Naming.TagKeyPrefix + "/deployment"; volumeDeploymentTag != want {
		t.Errorf("the sweep reads the tag %q, the module writes %q", volumeDeploymentTag, want)
	}
	slot, err := os.ReadFile(filepath.Join(moduleDir(), "..", "..", "..", "clusters", "_template", "bootstrap-kit", "55d-bp-aws-ebs-csi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if line := volumeDeploymentTag + `: "${SOVEREIGN_DEPLOYMENT_ID}"`; !strings.Contains(string(slot), line) {
		t.Errorf("slot 55d gives the storage driver no %s", line)
	}
}
