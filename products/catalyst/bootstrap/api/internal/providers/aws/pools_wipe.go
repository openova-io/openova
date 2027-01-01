package aws

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The additional node pools of an installation are not in the state of the
// destroy: their Workspaces, inside the installation, made them
// (infra/providers/aws/day2/nodepool). A pool with bounds is a scaling group,
// which starts a machine for each one that ends, and the installation itself
// makes a group again that is gone: its node autoscaler and its Workspaces run
// until its machines end. So a wipe first ends the machines and the groups
// together, and runs the destroy only when one look found neither.
const (
	// groupMember is the tag the cloud itself puts on a machine of a group.
	groupMember = "aws:autoscaling:groupName"
	// poolPolicyPrefix begins the name of the policy each pool with bounds puts
	// on the control plane's role (scaling.tf); the cloud deletes no role that
	// still holds one.
	poolPolicyPrefix = "node-group-"

	machineKind = "servers"
)

// A machine takes a few minutes to end, and a group is listed until its last
// machine has: the wipe looks this many times, scalingPause apart.
const poolLooks = 60

// endPools ends every machine and every scaling group of the deployment in the
// cloud regions of the record, then removes the groups' launch templates. It
// returns an error when a machine or a group is left or could not be read: the
// destroy must not run then, because a machine would start in a network that is
// being taken apart. Every deletion is judged by a later look, never by the
// answer to its call.
//
// Three things do not hold the destroy up, because the look after it
// (removeScaling) reports them and keeps the record: groups the key may not
// read while no machine of one is seen, templates, and a record without a region.
func (p *Provider) endPools(ctx context.Context, spec providers.WipeSpec, out *providers.WipeResult, progress func(string)) error {
	var regions []string
	for _, r := range spec.Recorded.Regions {
		if region := strings.TrimSpace(r.CloudRegion); region != "" {
			regions = appendNew(regions, region)
		}
	}
	c, err := credentialsOf(spec.Creds)
	if err != nil || len(regions) == 0 {
		return nil
	}
	w := &poolWipe{
		p: p, c: c, deployment: spec.DeploymentID, progress: progress, denied: map[string]bool{},
		seen: map[string][]string{}, regions: map[string]string{},
		account: sweep{p: p, creds: c, region: regions[0], tagKey: deploymentTagKey(spec.Creds)},
	}
	left, err := w.end(ctx, regions)
	if err != nil {
		return err
	}
	var said []string
	for _, kind := range []string{machineKind, groupKind} {
		var gone []string
		for _, id := range w.seen[kind] {
			if left[kind][id] == "" {
				gone = append(gone, id)
			}
		}
		if len(gone) > 0 {
			out.ProviderPurge[kind] = append(out.ProviderPurge[kind], gone...)
			progress(fmt.Sprintf("%d %s of the installation ended", len(gone), strings.ReplaceAll(kind, "_", " ")))
		}
		for _, id := range sortedKeys(left[kind]) {
			if out.ResidualOrphans == nil {
				out.ResidualOrphans = map[string][]string{}
			}
			out.ResidualOrphans[kind] = append(out.ResidualOrphans[kind], id)
			said = append(said, fmt.Sprintf("%s: %s not verified: %s is left: %s", w.regions[id], strings.ReplaceAll(kind, "_", " "), id, left[kind][id]))
		}
	}
	if len(said) > 0 {
		return errors.New(strings.Join(said, "; "))
	}
	// Nothing of the installation runs any more, so nothing puts these back.
	w.dropPolicies(ctx)
	for _, region := range regions {
		w.dropTemplates(ctx, region, out)
	}
	return nil
}

// poolWipe is one run of endPools.
type poolWipe struct {
	p          *Provider
	c          credentials
	deployment string
	progress   func(string)
	account    sweep               // the calls for the roles, which are of no region
	denied     map[string]bool     // regions whose groups the key may not read
	seen       map[string][]string // every machine and group a look found, by kind
	regions    map[string]string   // the region of each of them
}

type regionItem struct{ region, id string }

// end looks at every region until one look finds no machine and no group. The
// machines are read before the groups: when no machine is left, nothing of the
// installation runs that could make a group, so the groups read then are the
// last ones. It returns what the last look found, by kind, with the reason.
func (w *poolWipe) end(ctx context.Context, regions []string) (map[string]map[string]string, error) {
	// First, so that the autoscaler changes no group any more.
	w.dropPolicies(ctx)
	refused := map[string]string{} // what the cloud last answered to a call to end it
	for look := 1; ; look++ {
		left := map[string]map[string]string{machineKind: {}, groupKind: {}}
		var machines, groups []regionItem
		for _, region := range regions {
			found, err := w.machines(ctx, region)
			if err != nil {
				return nil, fmt.Errorf("%s: servers not verified: they cannot be read: %w", region, err)
			}
			for _, m := range found {
				id, state := m.text("instanceId"), m.text("instanceState/name")
				left[machineKind][id] = "its state is " + state
				w.seen[machineKind], w.regions[id] = appendNew(w.seen[machineKind], id), region
				// A machine of a group is ended by its group.
				if state != "shutting-down" && m.tags("tagSet/item", "key", "value")[groupMember] == "" {
					machines = append(machines, regionItem{region, id})
				}
			}
		}
		for _, region := range regions {
			found, err := w.groups(ctx, region)
			if err != nil {
				return nil, fmt.Errorf("%s: scaling groups not verified: they cannot be read: %w", region, err)
			}
			for _, g := range found {
				left[groupKind][g.id] = cmp.Or(g.status, "it is still listed")
				w.seen[groupKind], w.regions[g.id] = appendNew(w.seen[groupKind], g.id), region
				if g.status == "" {
					groups = append(groups, regionItem{region, g.id})
				}
			}
		}
		if len(left[machineKind])+len(left[groupKind]) == 0 {
			return left, nil
		}
		if look == poolLooks {
			for _, items := range left {
				for id := range items {
					if refused[id] != "" {
						items[id] += ", " + refused[id]
					}
				}
			}
			return left, nil
		}
		refused = map[string]string{}
		for _, m := range machines {
			q := url.Values{"Action": {"TerminateInstances"}, "Version": {ec2Version}, "InstanceId.1": {m.id}}
			if _, err := w.p.query(ctx, w.p.client, w.c, m.region, q); err != nil {
				refused[m.id] = err.Error()
			}
		}
		for _, g := range groups {
			if err := w.p.deleteGroup(ctx, w.c, g.region, g.id); err != nil {
				refused[g.id] = err.Error()
			}
		}
		if err := w.p.wait(ctx, scalingPause); err != nil {
			return nil, err
		}
	}
}

// machines reads every machine of the region and returns the deployment's. The
// tag is compared exactly: a filter value of the cloud may hold wildcards.
func (w *poolWipe) machines(ctx context.Context, region string) ([]node, error) {
	s := w.account
	s.region = region
	found, err := s.ec2Items(ctx, "DescribeInstances", "reservationSet/item/instancesSet/item", "")
	if err != nil {
		return nil, err
	}
	var own []node
	for _, m := range found {
		if m.tags("tagSet/item", "key", "value")[s.tagKey] != w.deployment || m.text("instanceState/name") == "terminated" {
			continue
		}
		if m.text("instanceId") == "" {
			return nil, errors.New("the answer names a server without an id")
		}
		own = append(own, m)
	}
	return own, nil
}

// groups reads the deployment's scaling groups. A key that may not read them
// does not hold the wipe up, or no later try could ever end it: that is said
// once, and the look after the destroy keeps the record.
func (w *poolWipe) groups(ctx context.Context, region string) ([]scalingObject, error) {
	if w.denied[region] {
		return nil, nil
	}
	found, err := w.p.groupsOf(ctx, w.c, region, w.deployment)
	if isDenied(err) {
		w.denied[region] = true
		w.progress(fmt.Sprintf("before the destroy: %s: the key may not read scaling groups: %v", region, err))
		return nil, nil
	}
	return found, err
}

func isDenied(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "<Code>AccessDenied</Code>") || strings.Contains(err.Error(), "UnauthorizedOperation"))
}

// dropTemplates deletes the launch templates of the deployment. One that is
// left starts nothing by itself, and the look after the destroy reports it.
func (w *poolWipe) dropTemplates(ctx context.Context, region string, out *providers.WipeResult) {
	found, err := w.p.templatesOf(ctx, w.c, region, w.deployment)
	if err != nil {
		w.progress(fmt.Sprintf("before the destroy: %s: the launch templates cannot be read: %v", region, err))
		return
	}
	for _, t := range found {
		if err := w.p.deleteTemplate(ctx, w.c, region, t.id); err != nil {
			w.progress(fmt.Sprintf("before the destroy: %s: the launch template %s is left: %v", region, t.id, err))
			continue
		}
		out.ProviderPurge[templateKind] = append(out.ProviderPurge[templateKind], t.id)
	}
}

// dropPolicies removes the policies the pools put on the roles of the
// installation. Without them the autoscaler changes no group any more. The
// roles are found by their tag and not through a machine, so a retried wipe,
// which finds no machine, finds them too. A policy that is left makes the cloud
// refuse the end of its role, which the destroy then reports.
func (w *poolWipe) dropPolicies(ctx context.Context) {
	s := w.account
	roles, err := s.identities("ListRoles", "Roles", "RoleName", "ListRoleTags")(ctx)
	if err != nil {
		w.progress(fmt.Sprintf("before the destroy: the roles cannot be read: %v", err))
		return
	}
	for _, role := range roles {
		if role.tags[s.tagKey] != w.deployment {
			continue
		}
		policies, err := s.iamPages(ctx, "ListRolePolicies", url.Values{"RoleName": {role.name}}, "PolicyNames")
		if err != nil {
			w.progress(fmt.Sprintf("before the destroy: the policies of the role %s cannot be read: %v", role.name, err))
			continue
		}
		for _, policy := range policies {
			name := strings.TrimSpace(policy.Text)
			if !strings.HasPrefix(name, poolPolicyPrefix) {
				continue
			}
			if err := s.change(ctx, iamService, iamVersion, "DeleteRolePolicy", "RoleName", role.name, "PolicyName", name); err != nil {
				w.progress(fmt.Sprintf("before the destroy: the policy %s of the role %s is left: %v", name, role.name, err))
			}
		}
	}
}
