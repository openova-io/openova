package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The disks the storage driver makes are not in the state of the destroy. The
// driver writes two tags on each at its creation: its own cluster tag, and
// the deployment tag the kit gives it (clusters/_template/bootstrap-kit/
// 55d-bp-aws-ebs-csi.yaml), the same key the module puts on everything it
// makes (infra/providers/aws/main.tf, default_tags).
const (
	volumeDeploymentTag = "plat/deployment"
	volumeDriverTag     = "ebs.csi.aws.com/cluster"
	volumeDriverValue   = "true"
	volumeFree          = "available"
	volumeKind          = "volumes"
	sweptKind           = "volumes of the storage driver" // in the kinds read
)

// A disk turns free a while after its machine is gone, and a deleted one is
// listed for a while longer: the sweep reads this many times, this far apart.
const (
	volumeSweepReads = 12
	volumeSweepPause = 10 * time.Second
)

// volumesAnswer is the part of a DescribeVolumes answer the sweep reads.
type volumesAnswer struct {
	XMLName   xml.Name    `xml:"DescribeVolumesResponse"`
	Volumes   []ec2Volume `xml:"volumeSet>item"`
	NextToken string      `xml:"nextToken"`
}

type ec2Volume struct {
	VolumeID string `xml:"volumeId"`
	State    string `xml:"status"`
	Tags     []struct {
		Key   string `xml:"key"`
		Value string `xml:"value"`
	} `xml:"tagSet>item"`
}

// of reports whether the storage driver of the deployment made the disk. Both
// tags are compared exactly: a filter value of the cloud may hold wildcards.
func (v ec2Volume) of(deploymentID string) bool {
	var deployment, driver bool
	for _, t := range v.Tags {
		deployment = deployment || t.Key == volumeDeploymentTag && t.Value == deploymentID
		driver = driver || t.Key == volumeDriverTag && t.Value == volumeDriverValue
	}
	return deployment && driver
}

// sweepVolumes deletes the disks the storage driver of the deployment left in
// the cloud regions of the record and writes into out what it deleted, what is
// left, and every region it could not read. It reports whether it read every
// region and left no disk. It runs only after a destroy that ended well.
func (p *Provider) sweepVolumes(ctx context.Context, spec providers.WipeSpec, out *providers.WipeResult, progress func(string)) bool {
	read := false
	defer func() {
		if read {
			out.KindsRead = append(out.KindsRead, sweptKind)
		} else {
			out.KindsNotRead = append(out.KindsNotRead, sweptKind)
		}
	}()
	var regions []string
	for _, r := range spec.Recorded.Regions {
		regions = appendNew(regions, strings.TrimSpace(r.CloudRegion))
	}
	if len(regions) == 0 {
		out.Errors = append(out.Errors, "sweep of the storage driver's disks not run: the record of the deployment names no cloud region")
		return false
	}
	c, err := credentialsOf(spec.Creds)
	if err != nil {
		out.Errors = append(out.Errors, "sweep of the storage driver's disks not run: "+err.Error())
		return false
	}
	clean := true
	read = true
	for _, region := range regions {
		deleted, left, err := p.sweepRegion(ctx, c, region, spec.DeploymentID)
		clean = clean && len(left) == 0 && err == nil
		if len(deleted) > 0 {
			out.ProviderPurge[volumeKind] = append(out.ProviderPurge[volumeKind], deleted...)
			progress(fmt.Sprintf("%s: %d disks of the storage driver deleted", region, len(deleted)))
		}
		if len(left) > 0 {
			if out.ResidualOrphans == nil {
				out.ResidualOrphans = map[string][]string{}
			}
			for _, id := range sortedKeys(left) {
				out.ResidualOrphans[volumeKind] = append(out.ResidualOrphans[volumeKind], id)
				out.Errors = append(out.Errors, fmt.Sprintf("%s: the disk %s of the storage driver is left: %s", region, id, left[id]))
			}
		}
		if err != nil {
			read = false
			out.Errors = append(out.Errors, fmt.Sprintf("%s: the disks of the storage driver are not known: %v", region, err))
		}
	}
	return clean
}

// sweepRegion reads the deployment's disks of one region, deletes the free
// ones and reads again until none is left or the reads are used up. A disk
// that is in use is never detached or deleted. A disk counts as deleted only
// once a later read no longer lists it. It returns the deleted disks, the
// disks left with the reason, and the error that ended the sweep early.
func (p *Provider) sweepRegion(ctx context.Context, c credentials, region, deploymentID string) (deleted []string, left map[string]string, err error) {
	asked := map[string]bool{}
	left = map[string]string{}
	for read := 0; ; read++ {
		found, err := p.volumesOf(ctx, c, region, deploymentID)
		if err != nil {
			return deleted, left, err
		}
		listed := map[string]bool{}
		for _, v := range found {
			listed[v.VolumeID] = true
		}
		for _, id := range sortedKeys(asked) {
			if !listed[id] {
				deleted = append(deleted, id)
				delete(asked, id)
			}
		}
		left = map[string]string{}
		for _, v := range found {
			left[v.VolumeID] = "its state is " + v.State
			if v.State != volumeFree || read == volumeSweepReads-1 {
				continue
			}
			if err := p.deleteVolume(ctx, c, region, v.VolumeID); err != nil {
				left[v.VolumeID] = err.Error()
				continue
			}
			asked[v.VolumeID] = true
		}
		if len(found) == 0 || read == volumeSweepReads-1 {
			return deleted, left, nil
		}
		if err := p.wait(ctx, volumeSweepPause); err != nil {
			return deleted, left, err
		}
	}
}

// volumesOf reads every page of the deployment's disks of one region.
func (p *Provider) volumesOf(ctx context.Context, c credentials, region, deploymentID string) ([]ec2Volume, error) {
	var found []ec2Volume
	token := ""
	for page := 0; page < maxPages; page++ {
		q := url.Values{}
		q.Set("Action", "DescribeVolumes")
		q.Set("Version", ec2Version)
		q.Set("MaxResults", ec2PageSize)
		for i, f := range [][2]string{{volumeDeploymentTag, deploymentID}, {volumeDriverTag, volumeDriverValue}} {
			filter := "Filter." + strconv.Itoa(i+1)
			q.Set(filter+".Name", "tag:"+f[0])
			q.Set(filter+".Value.1", f[1])
		}
		if token != "" {
			q.Set("NextToken", token)
		}
		body, err := p.query(ctx, p.client, c, region, q)
		if err != nil {
			return nil, err
		}
		var answer volumesAnswer
		if err := xml.Unmarshal(body, &answer); err != nil {
			return nil, fmt.Errorf("the answer cannot be read: %w", err)
		}
		if answer.XMLName.Local == "" {
			return nil, errors.New("the answer cannot be read: no DescribeVolumesResponse element")
		}
		for _, v := range answer.Volumes {
			if v.VolumeID != "" && v.of(deploymentID) {
				found = append(found, v)
			}
		}
		if answer.NextToken == "" {
			return found, nil
		}
		token = answer.NextToken
	}
	return nil, fmt.Errorf("more than %d pages of disks", maxPages)
}

// deleteVolume deletes one disk. A disk that is already gone is no error.
func (p *Provider) deleteVolume(ctx context.Context, c credentials, region, id string) error {
	q := url.Values{}
	q.Set("Action", "DeleteVolume")
	q.Set("Version", ec2Version)
	q.Set("VolumeId", id)
	_, err := p.query(ctx, p.client, c, region, q)
	if err != nil && strings.Contains(err.Error(), "InvalidVolume.NotFound") {
		return nil
	}
	return err
}

// waitFor returns after d, or with the error of ctx when that ends first.
func waitFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// sortedKeys returns the keys of m in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
