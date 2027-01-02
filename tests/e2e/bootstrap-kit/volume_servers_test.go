package bootstrapkit

// The volume servers of the object store (slot 18). The vendored chart keeps
// two of them off one machine, so the kit's number is a number of machines: a
// pack whose region is one machine names one server, and gives that one the
// places for volumes that three hold elsewhere.

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	volumeServersKey    = "SEAWEEDFS_VOLUME_SERVERS"
	volumesPerServerKey = "SEAWEEDFS_VOLUMES_PER_SERVER"
	// A bucket takes one place at its first write. kitPlaces is what the kit's
	// own buckets took on SeaweedFS 4.59; an Organization takes one for the
	// archive of each of its databases: the agent runtime, one website, one
	// workflow engine.
	kitPlaces             = 20
	placesPerOrganization = 3
	// organizations is for how many of them the shipped places hold.
	organizations = 80
	// volumePlaces leaves a place for what the archives grow into (30 GB each).
	volumePlaces = kitPlaces + placesPerOrganization*organizations + 40
)

// volumeSetup is the part of the values that sets the volume servers up.
type volumeSetup struct {
	Replicas int `yaml:"replicas"`
	DataDirs []struct {
		Name         string `yaml:"name"`
		Type         string `yaml:"type"`
		Size         string `yaml:"size"`
		StorageClass string `yaml:"storageClass"`
		MaxVolumes   int    `yaml:"maxVolumes"`
	} `yaml:"dataDirs"`
}

// slotVolumeSetup is that part of slot 18 once Flux has substituted keys.
func slotVolumeSetup(t *testing.T, keys map[string]string) volumeSetup {
	t.Helper()
	b, err := yaml.Marshal(ppGet(sdSlotValues(t, keys), "seaweedfs", "volume"))
	if err != nil {
		t.Fatal(err)
	}
	var v volumeSetup
	if err := yaml.Unmarshal(b, &v); err != nil {
		t.Fatalf("slot 18, seaweedfs.volume: %v\n%s", err, b)
	}
	return v
}

func TestVolumeServers_TheSlotsDefaultIsTheCharts(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(sdChart), "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var chart struct {
		Seaweedfs struct {
			Volume volumeSetup `yaml:"volume"`
		} `yaml:"seaweedfs"`
	}
	if err := yaml.Unmarshal(b, &chart); err != nil {
		t.Fatal(err)
	}
	if got := slotVolumeSetup(t, nil); !reflect.DeepEqual(got, chart.Seaweedfs.Volume) {
		t.Errorf("slot 18 without the two keys gives %+v, the chart's own values are %+v", got, chart.Seaweedfs.Volume)
	}
}

func TestVolumeServers_OnlyThePackOfOneMachineNamesOne(t *testing.T) {
	slot, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(sdSlot)))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{volumeServersKey, volumesPerServerKey} {
		if n := len(regexp.MustCompile(`: \$\{`+key+`:=[0-9]+\}\n`).FindAll(slot, -1)); n != 1 {
			t.Errorf("slot 18 reads %s %d times, want once with a default", key, n)
		}
	}
	for _, name := range stPacks(ppRead(t)) {
		data := porRead(t, name).data
		servers, set := data[volumeServersKey]
		if set != (name == "given-server") || set && servers != "1" {
			t.Errorf("%s: %s is %q (set: %t), want \"1\" in the pack of one machine and no key elsewhere", name, volumeServersKey, servers, set)
		}
		got, places := slotVolumeSetup(t, data), 0
		for _, d := range got.DataDirs {
			places += got.Replicas * d.MaxVolumes
		}
		if places < volumePlaces {
			t.Errorf("%s: %d volume servers with %+v hold %d places for volumes, want %d or more", name, got.Replicas, got.DataDirs, places, volumePlaces)
		}
	}
}
