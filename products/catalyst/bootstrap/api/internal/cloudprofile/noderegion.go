package cloudprofile

import (
	"log/slog"
	"sort"
	"sync"
)

// NodeRegionLabels returns spec.compute.nodeRegionLabels of every cloud
// profile below dir, in pack-name order: the node labels a cloud sets with a
// node's region, which a reader consults after the two standard topology
// labels. The profiles below a dir are read once; a dir that cannot be read is
// logged, names no label and is read again at the next call.
func NodeRegionLabels(dir string) []string {
	if labels, ok := nodeRegionLabels.Load(dir); ok {
		return labels.([]string)
	}
	profiles, err := Load(dir)
	if err != nil {
		slog.Warn("cloud profiles unreadable: node region labels fall back to the standard topology labels", "dir", dir, "err", err)
		return nil
	}
	labels := nodeRegionLabelsOf(profiles)
	nodeRegionLabels.Store(dir, labels)
	return labels
}

// nodeRegionLabels caches NodeRegionLabels by dir: the node listing calls it
// once for every node.
var nodeRegionLabels sync.Map

// nodeRegionLabelsOf is the labels of profiles in pack-name order.
func nodeRegionLabelsOf(profiles map[string]*Profile) []string {
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	var labels []string
	for _, name := range names {
		labels = append(labels, profiles[name].Spec.Compute.NodeRegionLabels...)
	}
	return labels
}
