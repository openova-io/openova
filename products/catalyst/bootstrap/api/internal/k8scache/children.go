package k8scache

import (
	"slices"
	"strings"
)

// A Sovereign that is itself a parent holds the clusters of its children in
// the cache beside its own: every kubeconfig of the folder is registered
// (LoadClustersFromDir, rescanOnce), under "<deployment id>" for a first
// region and "<deployment id>-<region>" for every other one. A page, a count
// or a fallback of the Sovereign itself reads Scope(""), never Clusters().

// BelongsTo reports whether the cluster id is the first region of one of the
// deployments, or another region of it.
func BelongsTo(deployments []string, id string) bool {
	return slices.ContainsFunc(deployments, func(d string) bool {
		return d != "" && (id == d || strings.HasPrefix(id, d+"-"))
	})
}

// SetChildren tells the cache how to learn the ids of the deployments this
// Sovereign holds a record of and does not run on. It is asked on every read:
// a child is created and removed while the process runs.
func (f *Factory) SetChildren(ids func() []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.children = ids
}

// IsChild reports whether id is a cluster, or the deployment id, of a child.
func (f *Factory) IsChild(id string) bool { return BelongsTo(f.childIDs(), id) }

func (f *Factory) childIDs() []string {
	f.mu.RLock()
	ids := f.children
	f.mu.RUnlock()
	if ids == nil {
		return nil
	}
	return ids() // outside the lock: it reads the deployment records
}

// Scoped is the cache as the pages of one deployment see it: Clusters names
// that deployment's clusters, every other method is the Factory's.
type Scoped struct {
	*Factory
	id string
}

// Scope is the cache for the deployment (or cluster) id: a child's own
// clusters for the id of a child, and for every other id, the empty one too,
// all clusters but the children's. It must not be nil.
func (f *Factory) Scope(id string) Scoped { return Scoped{Factory: f, id: id} }

// Clusters returns the ids of the scope's clusters (sorted).
func (s Scoped) Clusters() []string {
	children := s.childIDs()
	child := BelongsTo(children, s.id)
	return slices.DeleteFunc(s.Factory.Clusters(), func(c string) bool {
		if child {
			return !BelongsTo([]string{s.id}, c)
		}
		return BelongsTo(children, c)
	})
}

// OwnFirst returns every cluster id, this Sovereign's own before those of its
// children, for a caller that takes the first one when a path names none.
func (f *Factory) OwnFirst() []string {
	out := f.Scope("").Clusters()
	for _, c := range f.Clusters() {
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}
