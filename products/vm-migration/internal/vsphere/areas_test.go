package vsphere

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
)

// The recorded responses under testdata/ are vSphere's wire form of the calls
// Areas makes: the session check, the snapshot's devices and the changed-area
// queries. The disk is 8 GiB and its change identifier in the snapshot is
// currentID.
const (
	currentID = "52 3c 9b 1a 7e 44 0f 21-8d 6a 55 b0 c2 19 e7 4d/14"
	prior     = "52 3c 9b 1a 7e 44 0f 21-8d 6a 55 b0 c2 19 e7 4d/13"
	staleID   = "52 3c 9b 1a 7e 44 0f 21-8d 6a 55 b0 c2 19 e7 4d/9"
	lostID    = "52 3c 9b 1a 7e 44 0f 21-8d 6a 55 b0 c2 19 e7 4d/8"
)

var (
	thisRE     = regexp.MustCompile(`<_this type="VirtualMachine">([^<]*)</_this>`)
	snapshotRE = regexp.MustCompile(`<snapshot type="VirtualMachineSnapshot">([^<]*)</snapshot>`)
	keyRE      = regexp.MustCompile(`<deviceKey>([^<]*)</deviceKey>`)
	offsetRE   = regexp.MustCompile(`<startOffset>([^<]*)</startOffset>`)
	changeRE   = regexp.MustCompile(`<changeId>([^<]*)</changeId>`)
)

// replay answers each request with the recorded response its content names.
// A changed-area query is named "machine snapshot disk change offset". When
// devices is set it is the answer for the snapshot's devices instead of the
// recorded one.
type replay struct {
	t       *testing.T
	queries map[string]string
	asked   []string
	devices []byte
}

func (r *replay) RoundTrip(req *http.Request) (*http.Response, error) {
	b, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	if err := req.Body.Close(); err != nil {
		return nil, err
	}
	body := string(b)
	var name string
	switch {
	case strings.Contains(body, "currentSession"):
		name = "session.xml"
	case strings.Contains(body, "config.hardware.device") && strings.Contains(body, ">snapshot-7<"):
		name = "snapshot-devices.xml"
	case strings.Contains(body, "<QueryChangedDiskAreas"):
		q := strings.Join([]string{field(thisRE, body), field(snapshotRE, body), field(keyRE, body), field(changeRE, body), field(offsetRE, body)}, " ")
		r.asked = append(r.asked, q)
		name = r.queries[q]
	}
	if name == "" {
		r.t.Errorf("no recorded response for %s", body)
		return nil, fmt.Errorf("no recorded response")
	}
	data, err := fs.ReadFile(os.DirFS("testdata"), name)
	if err != nil {
		return nil, err
	}
	if name == "snapshot-devices.xml" && r.devices != nil {
		data = r.devices
	}
	status := http.StatusOK
	if strings.HasPrefix(name, "fault-") {
		status = http.StatusInternalServerError
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": []string{"text/xml; charset=utf-8"}},
		Body:       io.NopCloser(bytes.NewReader(data)),
		Request:    req,
	}, nil
}

func field(re *regexp.Regexp, body string) string {
	if m := re.FindStringSubmatch(body); m != nil {
		return m[1]
	}
	return "-"
}

func replayClient(t *testing.T, queries map[string]string) (*Client, *replay) {
	t.Helper()
	u, err := soap.ParseURL("https://vcenter.lab.example/sdk")
	if err != nil {
		t.Fatal(err)
	}
	sc := soap.NewClient(u, false)
	r := &replay{t: t, queries: queries}
	sc.Transport = r
	vc := &vim25.Client{
		Client:       sc,
		RoundTripper: sc,
		ServiceContent: types.ServiceContent{
			PropertyCollector: types.ManagedObjectReference{Type: "PropertyCollector", Value: "propertyCollector"},
			SessionManager:    &types.ManagedObjectReference{Type: "SessionManager", Value: "SessionManager"},
		},
	}
	return &Client{vc: vc, sm: session.NewManager(vc)}, r
}

var disk = reader.Disk{Key: 2000, CapacityBytes: 1 << 20}

func TestAreasFirstCopy(t *testing.T) {
	c, r := replayClient(t, map[string]string{
		"vm-21 snapshot-7 2000 * 0":          "areas-first-0.xml",
		"vm-21 snapshot-7 2000 * 4294967296": "areas-first-1.xml",
	})
	areas, now, err := c.Areas(context.Background(), "vm-21", "snapshot-7", disk, "")
	if err != nil {
		t.Fatalf("Areas: %v", err)
	}
	want := []reader.Area{{Offset: 0, Length: 1 << 20}, {Offset: 2 << 20, Length: 64 << 10}, {Offset: 6 << 30, Length: 4096}}
	if !reflect.DeepEqual(areas, want) {
		t.Errorf("areas = %v, want %v", areas, want)
	}
	if now != currentID {
		t.Errorf("now = %q, want the snapshot's change identifier %q", now, currentID)
	}
	if len(r.asked) != 2 {
		t.Errorf("queries = %q; want one per 4 GiB page of the 8 GiB disk", r.asked)
	}
}

func TestAreasDelta(t *testing.T) {
	c, r := replayClient(t, map[string]string{
		"vm-21 snapshot-7 2000 " + prior + " 0": "areas-delta.xml",
	})
	areas, now, err := c.Areas(context.Background(), "vm-21", "snapshot-7", disk, prior)
	if err != nil {
		t.Fatalf("Areas: %v", err)
	}
	if want := []reader.Area{{Offset: 1 << 20, Length: 8192}}; !reflect.DeepEqual(areas, want) {
		t.Errorf("areas = %v, want %v", areas, want)
	}
	if now != currentID || len(r.asked) != 1 {
		t.Errorf("now = %q after %q", now, r.asked)
	}
}

func TestAreasInvalidChangeID(t *testing.T) {
	c, _ := replayClient(t, map[string]string{
		"vm-21 snapshot-7 2000 " + staleID + " 0": "fault-invalid-argument.xml",
		"vm-21 snapshot-7 2000 " + lostID + " 0":  "fault-file-not-found.xml",
		"vm-21 snapshot-7 2000 * 0":               "fault-file-not-found.xml",
	})
	for _, since := range []string{staleID, lostID} {
		_, _, err := c.Areas(context.Background(), "vm-21", "snapshot-7", disk, since)
		if !errors.Is(err, reader.ErrChangeIDInvalid) {
			t.Errorf("Areas since %q = %v; want ErrChangeIDInvalid", since, err)
		}
	}
	_, _, err := c.Areas(context.Background(), "vm-21", "snapshot-7", disk, "")
	if err == nil || errors.Is(err, reader.ErrChangeIDInvalid) {
		t.Errorf("Areas of every allocated area = %v; want a failure that is not ErrChangeIDInvalid", err)
	}
}

func TestAreasUnknownDiskAndBackings(t *testing.T) {
	c, _ := replayClient(t, nil)
	_, _, err := c.Areas(context.Background(), "vm-21", "snapshot-7", reader.Disk{Key: 2001}, "")
	if err == nil || !strings.Contains(err.Error(), "no disk 2001") {
		t.Errorf("Areas of an unknown disk = %v", err)
	}
	if got := changeID(&types.VirtualDiskFlatVer1BackingInfo{}); got != "" {
		t.Errorf("changeID of a backing without one = %q", got)
	}
	for _, b := range []types.BaseVirtualDeviceBackingInfo{
		&types.VirtualDiskRawDiskMappingVer1BackingInfo{ChangeId: "x"},
		&types.VirtualDiskSparseVer2BackingInfo{ChangeId: "x"},
		&types.VirtualDiskSeSparseBackingInfo{ChangeId: "x"},
	} {
		if changeID(b) != "x" {
			t.Errorf("changeID(%T) is empty", b)
		}
	}
	t.Run("a capacity neither source gives is an error, not a disk without areas", func(t *testing.T) {
		recorded, err := os.ReadFile("testdata/snapshot-devices.xml")
		if err != nil {
			t.Fatal(err)
		}
		devices := string(recorded)
		for _, size := range []string{"<capacityInKB>8388608</capacityInKB>", "<capacityInBytes>8589934592</capacityInBytes>"} {
			if !strings.Contains(devices, size) {
				t.Fatalf("the recorded devices no longer carry %s", size)
			}
		}
		devices = strings.NewReplacer(
			"<capacityInKB>8388608</capacityInKB>", "<capacityInKB>0</capacityInKB>",
			"<capacityInBytes>8589934592</capacityInBytes>", "<capacityInBytes>0</capacityInBytes>",
		).Replace(devices)
		c, r := replayClient(t, nil)
		r.devices = []byte(devices)
		areas, _, err := c.Areas(context.Background(), "vm-21", "snapshot-7", reader.Disk{Key: 2000}, "")
		if err == nil || !strings.Contains(err.Error(), "capacity") {
			t.Errorf("Areas of a disk of no known size = %v, %v; want an error that names the capacity", areas, err)
		}
		if len(r.asked) != 0 {
			t.Errorf("queries = %q; want none for a disk of no known size", r.asked)
		}
	})
}
