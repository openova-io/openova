package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
)

// statusGroup is the group a Continuum's own status names: the last one whose
// lease file was known to hold what is recorded of it.
func statusGroup(pm member) string {
	if pm.cr == nil {
		return ""
	}
	g, _, _ := unstructured.NestedString(pm.cr.Object, "status", "transition", "group")
	return g
}

// formerGroups is, by member key, the group each stateful member was in before,
// when that is another one than group.
func formerGroups(members []member, group string) map[string]string {
	out := map[string]string{}
	for _, pm := range members {
		if f := statusGroup(pm); pm.m.Stateful && f != "" && f != group {
			out[pm.m.Key()] = f
		}
	}
	return out
}

// carry adds to lease what the lease files of the former groups say of the
// members that came from them (transition.LeaseFile.Carry). pending names the
// members whose former group still has to be remembered: after the lease is
// written, only those of unread, whose former file could not be read.
func (c *Controller) carry(ctx context.Context, repo Repo, lease transition.LeaseFile, former map[string]string) (next transition.LeaseFile, pending, unread map[string]string) {
	pending, unread = map[string]string{}, map[string]string{}
	for key, group := range former {
		was, err := c.readLease(ctx, repo, repo.Layout().LeasePath(group))
		if err != nil {
			c.log().Warn("the lease of a member's former group cannot be read", "member", key, "former", group, "err", err)
			pending[key], unread[key] = group, group
			continue
		}
		var moved bool
		if lease, moved = lease.Carry(key, was.LeaseFile); moved {
			pending[key] = group
		}
	}
	return lease, pending, unread
}
