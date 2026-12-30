// late_region.go: how long the post-back bearer lives after the hand-over.
//
// The hand-over is due when the primary region is ready. A second region may
// still be installing then, and the export to the Sovereign waits for its
// kubeconfig (FileWait). For exactly that wait, and only for a region of the
// record that had not reported in when the hand-over fired, the bearer is
// still admitted by the two kubeconfig routes. For the primary, the first-boot
// log and every other region it ends at the hand-over.
package kubeconfigroute

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// fileWaitBudget bounds how long the export to the Sovereign waits for the
// kubeconfig of a secondary region before it gives up on that region. The
// hand-over fires when the primary region is ready; a secondary region sends
// its kubeconfig when its own first boot completes, frequently one to three
// minutes later (#1760).
const fileWaitBudget = 10 * time.Minute

// FileWait is how long the export waits for the kubeconfig of a region: the
// budget, or the override CATALYST_D16_EXPORT_FILE_WAIT_SECONDS.
func FileWait() time.Duration {
	if v := os.Getenv("CATALYST_D16_EXPORT_FILE_WAIT_SECONDS"); v != "" {
		if d, err := time.ParseDuration(v + "s"); err == nil {
			return d
		}
	}
	return fileWaitBudget
}

// handedOver reports whether the hand-over of a deployment fired.
func handedOver(res *provisioner.Result) bool {
	return res != nil && (res.HandoverFiredAt != nil || res.HandoverCompletedAt != nil)
}

// exportWaits reports whether the export that the hand-over started may still
// be waiting for the kubeconfig of a region.
func exportWaits(res *provisioner.Result) bool {
	return res != nil && res.HandoverFiredAt != nil && time.Now().Before(res.HandoverFiredAt.Add(FileWait()))
}

// secondaryKeys are the names under which the region at position i posts back:
// its code or its cloud region, with the position.
func secondaryKeys(r provisioner.RegionSpec, i int) []string {
	var keys []string
	for _, name := range []string{r.Code, r.CloudRegion} {
		if name != "" {
			keys = append(keys, name+"-"+strconv.Itoa(i))
		}
	}
	return keys
}

// ExportKeys lists what the export to the Sovereign forwards: each key that is
// on disk, and for each secondary region with no file yet the names under
// which it may still report in. They are the names BearerHash admits.
func ExportKeys(regions []provisioner.RegionSpec, onDisk []string) [][]string {
	var out [][]string
	for _, key := range onDisk {
		out = append(out, []string{key})
	}
	for i, r := range regions {
		if i == 0 {
			continue
		}
		keys := secondaryKeys(r, i)
		if len(keys) > 0 && !slices.ContainsFunc(keys, func(k string) bool { return slices.Contains(onDisk, k) }) {
			out = append(out, keys)
		}
	}
	return out
}

// Unreported names each region after the first that has no kubeconfig among the
// stored ones, by the first name under which it may report in.
func Unreported(regions []provisioner.RegionSpec, stored map[string]string) []string {
	var out []string
	for i, r := range regions {
		if i == 0 {
			continue
		}
		keys := secondaryKeys(r, i)
		if len(keys) > 0 && !slices.ContainsFunc(keys, func(k string) bool { return stored[k] != "" }) {
			out = append(out, keys[0])
		}
	}
	return out
}

// LandedKey returns the key under which a kubeconfig is stored in dir, or the
// first key while there is none. The export asks it at each round of its wait.
func LandedKey(dir, depID string, keys []string) string {
	for _, key := range keys {
		if _, err := os.Stat(filepath.Join(dir, depID+"-"+key+".yaml")); err == nil {
			return key
		}
	}
	return keys[0]
}

// reportedBefore reports whether a kubeconfig of one of the keys was stored in
// one of the directories before the given moment.
func reportedBefore(depID string, keys []string, at time.Time, dirs []string) bool {
	for _, dir := range dirs {
		for _, key := range keys {
			fi, err := os.Stat(filepath.Join(dir, depID+"-"+key+".yaml"))
			if err == nil && fi.ModTime().Before(at) {
				return true
			}
		}
	}
	return false
}

// AwaitsRegion reports whether a region after the first had not stored its
// kubeconfig in one of the directories at the given moment.
func AwaitsRegion(req *provisioner.Request, depID string, at time.Time, dirs ...string) bool {
	for i, r := range req.Regions {
		if i > 0 && !reportedBefore(depID, secondaryKeys(r, i), at, dirs) {
			return true
		}
	}
	return false
}

// BearerHash is the hash that the bearer of a post-back for region is compared
// with; an empty region is the primary. It is hash until the hand-over. After
// it, it is hash only for a region the export still waits for, and empty for
// every other: the bearer has ended there.
func BearerHash(hash string, req *provisioner.Request, res *provisioner.Result, depID, region string, dirs ...string) string {
	if !handedOver(res) {
		return hash
	}
	if region == "" || !exportWaits(res) {
		return ""
	}
	for i, r := range req.Regions {
		if i == 0 {
			continue
		}
		keys := secondaryKeys(r, i)
		for _, key := range keys {
			if key == region && !reportedBefore(depID, keys, *res.HandoverFiredAt, dirs) {
				return hash
			}
		}
	}
	return ""
}

// StoredBearerHash is what a record read from disk keeps of its hash: all of
// it before the hand-over and while the export may wait for a second region,
// and nothing afterwards.
func StoredBearerHash(hash string, regions int, res *provisioner.Result) string {
	if handedOver(res) && (regions < 2 || !exportWaits(res)) {
		return ""
	}
	return hash
}
