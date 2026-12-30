package release

import (
	_ "embed" // the table
	"strconv"
	"strings"
)

// OnDemandLimitMiB is the size, compressed and for one architecture, above
// which an image is not carried through the parent registry. Between the
// largest image below it and the smallest above it lie 276 MiB (measured on
// 182 images), so no image changes its class by a small update.
const OnDemandLimitMiB = 512

// ondemandTable names the images above the limit, one per line: the repository
// at its origin, the size in MiB, what it is, separated by tabs. The image
// lists of scripts/check-mothership-proxy-image-path.sh, which the warmup, the
// cut and the pre-flight check take, read the same file and leave these out.
//
//go:embed ondemand.tsv
var ondemandTable string

// OnDemand returns the size of the image of repository, <registry>/<path> at
// its origin, when the release does not carry it through the parent registry:
// an installation fetches it at its origin (Artifact.Fetch).
func OnDemand(repository string) (int, bool) {
	for _, line := range strings.Split(ondemandTable, "\n") {
		if f := strings.Split(line, "\t"); len(f) == 3 && f[0] == repository {
			size, err := strconv.Atoi(f[1])
			return size, err == nil
		}
	}
	return 0, false
}
