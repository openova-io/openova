// sweeper.go — the search for what an ended installation left on this cloud
// (providers.OrphanSweeper) and the check at the end of a wipe. Both run
// clearRegion.
//
// The mark is the module's default tag, <tag key prefix>/deployment = the
// deployment id. Only an item whose tag names an installation that has ended
// is deleted. An item of another installation and an item without the tag are
// reported and never touched, whatever their name says. A machine image and a
// snapshot are never deleted at all: no installation makes one, and one image
// can serve several installations (sharedReason).

package aws

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.OrphanSweeper = (*Provider)(nil)

// sweepKind is one kind of item. The identities are the account's and not a
// region's, so a sweep of several regions reads them once. A kind without
// remove is only ever reported.
type sweepKind struct {
	name    string
	account bool
	list    func(context.Context) ([]resource, error)
	remove  func(context.Context, resource) error
}

// kinds is every kind the module or the cluster of an installation makes, in
// the order in which one item lets go of the next.
func (s sweep) kinds() []sweepKind {
	elb := func(action, param string) func(context.Context, resource) error {
		return func(ctx context.Context, r resource) error {
			return s.change(ctx, elbService, elbVersion, action, param, r.arn)
		}
	}
	ec2 := func(action, param string) func(context.Context, resource) error {
		return func(ctx context.Context, r resource) error {
			return s.change(ctx, ec2Service, ec2Version, action, param, r.id)
		}
	}
	return []sweepKind{
		{name: "load_balancers", list: s.loadBalancers, remove: elb("DeleteLoadBalancer", "LoadBalancerArn")},
		{name: "target_groups", list: s.targetGroups, remove: elb("DeleteTargetGroup", "TargetGroupArn")},
		{name: "servers", list: s.ec2("DescribeInstances", "reservationSet/item/instancesSet/item", "instanceId", "", "instanceState/name", "terminated", ""), remove: ec2("TerminateInstances", "InstanceId.1")},
		{name: "images", list: s.ec2("DescribeImages", "imagesSet/item", "imageId", "name", "", "", "Owner.1=self")},
		{name: "snapshots", list: s.ec2("DescribeSnapshots", "snapshotSet/item", "snapshotId", "", "", "", "Owner.1=self")},
		{name: "nat_gateways", list: s.ec2("DescribeNatGateways", "natGatewaySet/item", "natGatewayId", "", "state", "deleted", ""), remove: ec2("DeleteNatGateway", "NatGatewayId")},
		{name: "endpoints", list: s.ec2("DescribeVpcEndpoints", "vpcEndpointSet/item", "vpcEndpointId", "", "state", "deleted", ""), remove: ec2("DeleteVpcEndpoints", "VpcEndpointId.1")},
		{name: "addresses", list: s.addresses, remove: ec2("ReleaseAddress", "AllocationId")},
		{name: volumeKind, list: s.volumes, remove: ec2("DeleteVolume", "VolumeId")},
		{name: "peerings", list: s.ec2("DescribeVpcPeeringConnections", "vpcPeeringConnectionSet/item", "vpcPeeringConnectionId", "", "status/code", "deleted|rejected|expired|failed", ""), remove: ec2("DeleteVpcPeeringConnection", "VpcPeeringConnectionId")},
		{name: "internet_gateways", list: s.ec2("DescribeInternetGateways", "internetGatewaySet/item", "internetGatewayId", "", "", "", ""), remove: s.removeInternetGateway},
		{name: "subnets", list: s.ec2("DescribeSubnets", "subnetSet/item", "subnetId", "", "", "", ""), remove: ec2("DeleteSubnet", "SubnetId")},
		{name: "route_tables", list: s.ec2("DescribeRouteTables", "routeTableSet/item", "routeTableId", "", "", "", "MaxResults=100"), remove: ec2("DeleteRouteTable", "RouteTableId")},
		{name: "security_groups", list: s.ec2("DescribeSecurityGroups", "securityGroupInfo/item", "groupId", "groupName", "", "", ""), remove: ec2("DeleteSecurityGroup", "GroupId")},
		{name: "networks", list: s.ec2("DescribeVpcs", "vpcSet/item", "vpcId", "", "", "", ""), remove: ec2("DeleteVpc", "VpcId")},
		{name: "key_pairs", list: s.ec2("DescribeKeyPairs", "keySet/item", "keyPairId", "keyName", "", "", onePage), remove: ec2("DeleteKeyPair", "KeyPairId")},
		{name: "buckets", list: s.buckets, remove: s.removeBucket},
		{name: "instance_profiles", account: true, list: s.identities("ListInstanceProfiles", "InstanceProfiles", "InstanceProfileName", "ListInstanceProfileTags"), remove: s.removeIdentity("InstanceProfileName", "DeleteInstanceProfile",
			identityPart{"GetInstanceProfile", "InstanceProfile/Roles", "RoleName", "RoleName", "RemoveRoleFromInstanceProfile"})},
		{name: "roles", account: true, list: s.identities("ListRoles", "Roles", "RoleName", "ListRoleTags"), remove: s.removeIdentity("RoleName", "DeleteRole",
			identityPart{"ListRolePolicies", "PolicyNames", "", "PolicyName", "DeleteRolePolicy"},
			identityPart{"ListAttachedRolePolicies", "AttachedPolicies", "PolicyArn", "PolicyArn", "DetachRolePolicy"})},
		{name: "users", account: true, list: s.identities("ListUsers", "Users", "UserName", "ListUserTags"), remove: s.removeIdentity("UserName", "DeleteUser",
			identityPart{"ListAccessKeys", "AccessKeyMetadata", "AccessKeyId", "AccessKeyId", "DeleteAccessKey"},
			identityPart{"ListUserPolicies", "PolicyNames", "", "PolicyName", "DeleteUserPolicy"},
			identityPart{"ListAttachedUserPolicies", "AttachedPolicies", "PolicyArn", "PolicyArn", "DetachUserPolicy"})},
	}
}

// sharedReason is why an item of a kind without remove stays.
const sharedReason = "it can serve other installations and is never deleted by a search: a person decides"

// change sends one call that deletes or detaches. A call for an item without
// an id is never sent.
func (s sweep) change(ctx context.Context, service, version, action string, params ...string) error {
	q := url.Values{}
	for i := 0; i+1 < len(params); i += 2 {
		if params[i+1] == "" {
			return fmt.Errorf("%s:%s not sent: %s is empty", service, action, params[i])
		}
		q.Set(params[i], params[i+1])
	}
	_, err := s.query(ctx, call{service: service, version: version, action: action}, q)
	return err
}

func (s sweep) removeInternetGateway(ctx context.Context, r resource) error {
	if r.network != "" {
		if err := s.change(ctx, ec2Service, ec2Version, "DetachInternetGateway", "InternetGatewayId", r.id, "VpcId", r.network); err != nil {
			return err
		}
	}
	return s.change(ctx, ec2Service, ec2Version, "DeleteInternetGateway", "InternetGatewayId", r.id)
}

// identityPart is what must leave an identity before it can be deleted: the
// call that lists the parts, the path of the list, the field of a part that
// names it (empty: the part is its own name), and the call that takes it away.
type identityPart struct{ list, items, field, param, remove string }

// removeIdentity takes the parts from an identity and deletes it. It reads every
// part before the first change, so an identity that is refused stays whole. The
// user whose access key signs these calls is the engine's own and is refused. A
// policy is only detached: it can be another owner's.
func (s sweep) removeIdentity(nameKey, remove string, parts ...identityPart) func(context.Context, resource) error {
	return func(ctx context.Context, r resource) error {
		names := make([][]string, len(parts))
		for i, p := range parts {
			found, err := s.iamPages(ctx, p.list, url.Values{nameKey: {r.name}}, p.items)
			if err != nil {
				return err
			}
			for _, it := range found {
				name := strings.TrimSpace(it.Text)
				if p.field != "" {
					name = it.text(p.field)
				}
				if name == s.creds.accessKey {
					return fmt.Errorf("iam:%s not sent: %s is the user these calls are signed with", remove, r.name)
				}
				names[i] = append(names[i], name)
			}
		}
		for i, p := range parts {
			for _, name := range names[i] {
				if err := s.change(ctx, iamService, iamVersion, p.remove, nameKey, r.name, p.param, name); err != nil {
					return err
				}
			}
		}
		return s.change(ctx, iamService, iamVersion, remove, nameKey, r.name)
	}
}

type objectVersion struct {
	Key       string
	VersionID string `xml:"VersionId,omitempty"`
}

type objectDelete struct {
	XMLName xml.Name `xml:"Delete"`
	Quiet   bool
	Objects []objectVersion `xml:"Object"`
}

// removeBucket deletes every version of every object and then the bucket, as
// the module's destroy does (force_destroy).
func (s sweep) removeBucket(ctx context.Context, r resource) error {
	if r.id == "" {
		return errors.New("s3:DeleteBucket not sent: the bucket has no name")
	}
	for range maxPages {
		page, _, err := s.s3(ctx, "ListBucketVersions "+r.id, "/"+r.id, url.Values{"versions": {""}, "max-keys": {"1000"}}, "ListVersionsResult", "")
		if err != nil {
			return err
		}
		del := objectDelete{Quiet: true}
		for _, v := range slices.Concat(page.all("Version"), page.all("DeleteMarker")) {
			for _, key := range v.all("Key") {
				del.Objects = append(del.Objects, objectVersion{Key: key.Text, VersionID: v.text("VersionId")})
			}
		}
		if len(del.Objects) == 0 {
			status, body, err := s.s3Send(ctx, http.MethodDelete, "/"+r.id, url.Values{}, nil)
			if err == nil && status != http.StatusNoContent {
				err = fmt.Errorf("status %d: %s", status, snippet(body))
			}
			if err != nil {
				return fmt.Errorf("s3:DeleteBucket %s: %w", r.id, err)
			}
			return nil
		}
		if err := s.deleteObjects(ctx, r.id, del); err != nil {
			return fmt.Errorf("s3:DeleteObjects %s: %w", r.id, err)
		}
	}
	return fmt.Errorf("the bucket still holds objects after %d pages", maxPages)
}

func (s sweep) deleteObjects(ctx context.Context, bucket string, del objectDelete) error {
	body, err := xml.Marshal(del)
	if err != nil {
		return err
	}
	status, answer, err := s.s3Send(ctx, http.MethodPost, "/"+bucket, url.Values{"delete": {""}}, body)
	if err != nil {
		return err
	}
	root, err := parse(status, answer, "DeleteResult")
	if err != nil {
		return err
	}
	if refused := root.all("Error"); len(refused) > 0 {
		return fmt.Errorf("%d objects refused, the first with %s: %s", len(refused), refused[0].text("Code"), refused[0].text("Message"))
	}
	return nil
}

// checksum is the value of the header x-amz-checksum-sha256, which the
// deletion of several objects must carry.
func checksum(body []byte) string {
	sum := sha256.Sum256(body)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// owners says whose an item is.
type owners struct {
	ended     map[string]bool     // the ids of the installations that have ended
	protected map[string]struct{} // the first 8 characters of the ids of those that have not
	// namePrefix names, at the end of a wipe, items without the tag that may
	// still be the installation's. They are reported and never deleted.
	namePrefix string
}

func shortID(id string) string { return id[:min(8, len(id))] }

// clearing is what clearRegion found. Each map is by kind.
type clearing struct {
	deleted   map[string][]string
	would     map[string]int               // what one read alone would have deleted
	left      map[string]map[string]string // item to the reason
	remaining map[string][]string          // id of an ended installation to "kind item"
	byName    map[string][]string
	others    map[string][]string // of an installation that has not ended or is not known
	unmarked  map[string][]string
	errs      []string
	unread    map[string]bool // the kinds whose last list failed
}

// clearRegion reads every kind of one region, deletes what the ended
// installations own, and reads again until nothing of theirs is left or the
// reads are used up. An item counts as deleted only once a later read no
// longer lists it. The last read deletes nothing, so one read alone only
// reports. A list that fails is read again; errs holds the failures of the
// last read, and then the result does not say that nothing is left.
func (s sweep) clearRegion(ctx context.Context, own owners, reads int, account bool) clearing {
	out := clearing{deleted: map[string][]string{}, would: map[string]int{}}
	asked := map[string]map[string]string{} // item to the last refusal of its deletion
	for read := 1; ; read++ {
		out.left, out.remaining = map[string]map[string]string{}, map[string][]string{}
		out.byName, out.others, out.unmarked = map[string][]string{}, map[string][]string{}, map[string][]string{}
		out.errs, out.unread = nil, map[string]bool{}
		for _, k := range s.kinds() {
			if k.account && !account {
				continue
			}
			found, err := k.list(ctx)
			if err != nil {
				out.errs = append(out.errs, fmt.Sprintf("the %s are not known: %v", k.name, err))
				out.unread[k.name] = true
				continue
			}
			listed := map[string]bool{}
			for _, r := range found {
				listed[r.id] = true
				id := r.tags[s.tagKey]
				name := cmp.Or(r.name, r.tags["Name"])
				_, protected := own.protected[shortID(id)]
				switch {
				case id == "" && own.namePrefix != "" && (sweep{namePrefix: own.namePrefix}).ownsName(name):
					out.byName[k.name] = append(out.byName[k.name], r.label())
				case id == "":
					out.unmarked[k.name] = append(out.unmarked[k.name], r.label())
				case !own.ended[id] || protected:
					out.others[k.name] = append(out.others[k.name], r.label()+" of "+id)
				default:
					if asked[k.name] == nil {
						asked[k.name] = map[string]string{}
					}
					if out.left[k.name] == nil {
						out.left[k.name] = map[string]string{}
					}
					if k.remove == nil {
						r.busy = sharedReason
					}
					if read < reads && r.busy == "" {
						refusal := ""
						if err := k.remove(ctx, r); err != nil {
							refusal = err.Error()
						}
						asked[k.name][r.id] = refusal
					}
					if reads == 1 && r.busy == "" {
						out.would[k.name]++
					}
					reason, was := asked[k.name][r.id]
					if r.busy != "" {
						reason = r.busy
					} else if !was {
						reason = "no deletion was asked"
					} else if reason == "" {
						reason = "it is still listed after its deletion"
					}
					out.left[k.name][r.id] = reason
					out.remaining[id] = append(out.remaining[id], k.name+" "+r.id)
				}
			}
			for _, id := range sortedKeys(asked[k.name]) {
				if !listed[id] {
					out.deleted[k.name] = append(out.deleted[k.name], id)
					delete(asked[k.name], id)
				}
			}
		}
		if read >= reads || len(out.left) == 0 && len(out.errs) == 0 {
			return out
		}
		if err := s.p.wait(ctx, volumeSweepPause); err != nil {
			out.errs = append(out.errs, err.Error())
			return out
		}
	}
}

// SweepKinds implements providers.OrphanSweeper.
func (p *Provider) SweepKinds() []string {
	var names []string
	for _, k := range (sweep{p: p}).kinds() {
		names = append(names, k.name)
	}
	return names
}

// SweepOrphans implements providers.OrphanSweeper. It looks in the cloud
// regions of the installations that have ended. Without Destructive it reads
// once and deletes nothing.
func (p *Provider) SweepOrphans(ctx context.Context, in providers.SweepInput) (providers.SweepResult, error) {
	out := providers.SweepResult{Deleted: map[string]int{}, Remaining: map[string][]string{}, NotSearched: map[string]string{}}
	if in.ProtectedIDs == nil {
		return out, errors.New("aws: orphan sweep refused: no protected deployment prefixes")
	}
	progress := in.Progress
	if progress == nil {
		progress = func(string) {}
	}
	own := owners{ended: map[string]bool{}, protected: in.ProtectedIDs}
	var regions []string
	for _, e := range in.Ended {
		if err := providers.CheckDeploymentID(e.ID); err != nil {
			out.NotSearched[e.ID] = err.Error()
			continue
		}
		if _, inUse := in.ProtectedIDs[shortID(e.ID)]; inUse {
			out.NotSearched[e.ID] = "it is protected"
			continue
		}
		own.ended[e.ID] = true
		known := false
		for _, r := range e.CloudRegions {
			if r = strings.TrimSpace(r); r != "" {
				regions, known = appendNew(regions, r), true
			}
		}
		if !known {
			out.NotSearched[e.ID] = "its record names no cloud region"
		}
	}
	if len(regions) == 0 {
		return out, nil
	}
	c, err := credentialsOf(in.Creds)
	if err != nil {
		return out, fmt.Errorf("aws: orphan sweep: %w", err)
	}
	reads := 1
	if in.Destructive {
		reads = volumeSweepReads
	}
	var errs []error
	for i, region := range regions {
		s := sweep{p: p, creds: c, region: region, tagKey: deploymentTagKey(in.Creds)}
		found := s.clearRegion(ctx, own, reads, i == 0)
		for kind, ids := range found.deleted {
			out.Deleted[kind] += len(ids)
			progress(fmt.Sprintf("aws %s: deleted %s of an ended installation: %s", region, kind, strings.Join(ids, ", ")))
		}
		for kind, n := range found.would {
			out.Deleted[kind] += n
		}
		for id, items := range found.remaining {
			for _, item := range items {
				out.Remaining[id] = append(out.Remaining[id], region+" "+item)
			}
		}
		for _, kind := range sortedKeys(found.left) {
			for _, id := range sortedKeys(found.left[kind]) {
				progress(fmt.Sprintf("aws %s: %s %s of an ended installation is left: %s", region, kind, id, found.left[kind][id]))
			}
		}
		found.reportOthers(region, progress)
		for _, e := range found.errs {
			errs = append(errs, fmt.Errorf("aws %s: %s", region, e))
		}
	}
	return out, errors.Join(errs...)
}

// reportOthers names what the sweep leaves alone.
func (c clearing) reportOthers(region string, progress func(string)) {
	for _, group := range []struct {
		what  string
		items map[string][]string
	}{{providers.OfAnother, c.others}, {providers.WithoutMark, c.unmarked}} {
		for _, kind := range slices.Sorted(maps.Keys(group.items)) {
			progress("aws " + region + ": " + providers.NotTouched(kind, group.what, group.items[kind]))
		}
	}
}

// verifyWipe looks for everything the wiped installation may have left in the
// cloud regions of its record, deletes what carries its tag, and writes into
// out what it deleted and what is left. Only a wipe without any error, whose
// last read of every region found nothing, is verified. It returns true when
// the volumes of every region were read and none of the deployment's is left.
// A kind counts as read when the last list of every region answered.
func (p *Provider) verifyWipe(ctx context.Context, spec providers.WipeSpec, out *providers.WipeResult, progress func(string)) bool {
	kinds, unread := p.SweepKinds(), map[string]bool{}
	notRun := func(why string) {
		out.Errors = append(out.Errors, "verification not run: "+why)
		out.KindsNotRead = append(out.KindsNotRead, kinds...)
	}
	var regions []string
	for _, r := range spec.Recorded.Regions {
		if region := strings.TrimSpace(r.CloudRegion); region != "" {
			regions = appendNew(regions, region)
		}
	}
	if len(regions) == 0 {
		notRun("the record of the deployment names no cloud region")
		return false
	}
	if err := providers.CheckDeploymentID(spec.DeploymentID); err != nil {
		notRun(err.Error())
		return false
	}
	c, err := credentialsOf(spec.Creds)
	if err != nil {
		notRun(err.Error())
		return false
	}
	own := owners{ended: map[string]bool{spec.DeploymentID: true}, namePrefix: deploymentNamePrefix(spec.Creds, spec.SovereignFQDN, spec.DeploymentID)}
	left := func(kind, item, line string) {
		if out.ResidualOrphans == nil {
			out.ResidualOrphans = map[string][]string{}
		}
		out.ResidualOrphans[kind] = appendNew(out.ResidualOrphans[kind], item)
		out.Errors = append(out.Errors, line)
	}
	disksGone := true
	for i, region := range regions {
		s := sweep{p: p, creds: c, region: region, tagKey: deploymentTagKey(spec.Creds)}
		found := s.clearRegion(ctx, own, volumeSweepReads, i == 0)
		for _, kind := range sortedKeys(found.deleted) {
			out.ProviderPurge[kind] = append(out.ProviderPurge[kind], found.deleted[kind]...)
			progress(fmt.Sprintf("%s: %d %s deleted that the destroy left", region, len(found.deleted[kind]), kind))
		}
		for _, kind := range sortedKeys(found.left) {
			for _, id := range sortedKeys(found.left[kind]) {
				left(kind, id, fmt.Sprintf("%s: %s %s of the deployment is left: %s", region, kind, id, found.left[kind][id]))
			}
		}
		for _, kind := range sortedKeys(found.byName) {
			for _, item := range found.byName[kind] {
				left(kind, item, fmt.Sprintf("%s: %s %s has the name of the deployment and not its tag: it is not deleted", region, kind, item))
			}
		}
		if found.unread[volumeKind] || len(found.left[volumeKind])+len(found.byName[volumeKind]) > 0 {
			disksGone = false
		}
		found.reportOthers(region, progress)
		maps.Copy(unread, found.unread)
		for _, e := range found.errs {
			out.Errors = append(out.Errors, region+": verification not complete: "+e)
		}
	}
	for _, kind := range kinds {
		if unread[kind] {
			out.KindsNotRead = append(out.KindsNotRead, kind)
		} else {
			out.KindsRead = append(out.KindsRead, kind)
		}
	}
	out.VerifiedZeroOrphans = len(out.Errors) == 0 && len(out.ResidualOrphans) == 0
	return disksGone
}
