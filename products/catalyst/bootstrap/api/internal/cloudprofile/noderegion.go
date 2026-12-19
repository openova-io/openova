package cloudprofile

import (
	"sort"
	"sync"
)

// NodeRegionLabels returns spec.compute.nodeRegionLabels of every cloud
// profile below dir, in pack-name order: the node labels a cloud sets with a
// node's region, which a reader consults after the two standard topology
// labels. The profiles below a dir are read once; a dir that cannot be read
// names no label.
func NodeRegionLabels(dir string) []string {
	if labels, ok := nodeRegionLabels.Load(dir); ok {
		return labels.([]string)
	}
	var labels []string
	if profiles, err := Load(dir); err == nil {
		labels = nodeRegionLabelsOf(profiles)
	}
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
