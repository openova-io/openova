package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The inventory is read from DescribeInstances of the EC2 query API, one
// network (VPC) of the scope after the other, every page of each.
const (
	ec2Service     = "ec2"
	ec2Version     = "2016-11-15"
	ec2PageSize    = "1000"
	maxPages       = 100
	maxAnswerBytes = 64 << 20
)

// listedStates are the instance states the inventory reads: every state of a
// machine that still exists. A terminated machine is gone and is not listed.
var listedStates = []string{"pending", "running", "shutting-down", "stopping", "stopped"}

var _ providers.InventoryLister = (*Provider)(nil)

// describeAnswer is the part of a DescribeInstances answer the inventory
// reads. The tags name local elements only, so the namespace of the answer
// does not matter.
type describeAnswer struct {
	XMLName      xml.Name `xml:"DescribeInstancesResponse"`
	Reservations []struct {
		Instances []ec2Instance `xml:"instancesSet>item"`
	} `xml:"reservationSet>item"`
	NextToken string `xml:"nextToken"`
}

type ec2Instance struct {
	InstanceID   string `xml:"instanceId"`
	ImageID      string `xml:"imageId"`
	InstanceType string `xml:"instanceType"`
	State        string `xml:"instanceState>name"`
	PrivateIP    string `xml:"privateIpAddress"`
	PublicIP     string `xml:"ipAddress"`
	CoreCount    int    `xml:"cpuOptions>coreCount"`
	Threads      int    `xml:"cpuOptions>threadsPerCore"`
	Interfaces   []struct {
		MAC        string   `xml:"macAddress"`
		PrivateIPs []string `xml:"privateIpAddressesSet>item>privateIpAddress"`
	} `xml:"networkInterfaceSet>item"`
	Tags []struct {
		Key   string `xml:"key"`
		Value string `xml:"value"`
	} `xml:"tagSet>item"`
}

// ListMachines reads the machines of the scope: every instance of each
// network of the scope, in the scope's order, whose Name tag the scope owns.
// An incomplete scope is refused before any request. Any request that fails,
// is refused, is rate limited or cannot be read makes the whole answer not
// known (providers.InventoryNotKnown); a partial listing is never returned.
func (p *Provider) ListMachines(ctx context.Context, creds providers.ProviderCreds, scope providers.InventoryScope) (providers.InventoryResult, error) {
	if err := scope.Check(); err != nil {
		return providers.InventoryResult{}, err
	}
	c, err := credentialsOf(creds)
	if err != nil {
		return providers.InventoryNotKnown(scope, err)
	}
	client := &http.Client{Transport: providers.InventoryTransport(ctx, p.client.Transport), Timeout: p.client.Timeout}
	var machines []providers.InventoryMachine
	for _, network := range scope.NetworkIDs {
		token := ""
		for page := 0; ; page++ {
			if page == maxPages {
				return providers.InventoryNotKnown(scope, fmt.Errorf("the network %s has more than %d pages of machines", network, maxPages))
			}
			answer, err := p.describe(ctx, client, c, scope.CloudRegion, network, token)
			if err != nil {
				return providers.InventoryNotKnown(scope, fmt.Errorf("network %s: %w", network, err))
			}
			for _, r := range answer.Reservations {
				for _, in := range r.Instances {
					if m, ok := machineOf(in, scope, network); ok {
						machines = append(machines, m)
					}
				}
			}
			if answer.NextToken == "" {
				break
			}
			token = answer.NextToken
		}
	}
	return providers.InventoryComplete(scope, machines), nil
}

// describe sends one signed DescribeInstances of one network and page.
func (p *Provider) describe(ctx context.Context, client *http.Client, c credentials, region, network, token string) (describeAnswer, error) {
	q := url.Values{}
	q.Set("Action", "DescribeInstances")
	q.Set("Version", ec2Version)
	q.Set("MaxResults", ec2PageSize)
	q.Set("Filter.1.Name", "instance-state-name")
	for i, s := range listedStates {
		q.Set("Filter.1.Value."+strconv.Itoa(i+1), s)
	}
	q.Set("Filter.2.Name", "vpc-id")
	q.Set("Filter.2.Value.1", network)
	if token != "" {
		q.Set("NextToken", token)
	}
	body, err := p.query(ctx, client, c, region, q)
	if err != nil {
		return describeAnswer{}, err
	}
	var answer describeAnswer
	if err := xml.Unmarshal(body, &answer); err != nil {
		return describeAnswer{}, fmt.Errorf("the answer cannot be read: %w", err)
	}
	if answer.XMLName.Local == "" {
		return describeAnswer{}, errors.New("the answer cannot be read: no DescribeInstancesResponse element")
	}
	return answer, nil
}

// query sends one signed request of the EC2 query API and returns the body of
// a status 200; any other answer, or none, is an error.
func (p *Provider) query(ctx context.Context, client *http.Client, c credentials, region string, q url.Values) ([]byte, error) {
	return p.call(ctx, client, c, p.ec2(region), ec2Service, region, q)
}

// call is query for the service of the cloud at the address base.
func (p *Provider) call(ctx context.Context, client *http.Client, c credentials, base, service, region string, q url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/", nil)
	if err != nil {
		return nil, fmt.Errorf("build the request: %w", err)
	}
	req.URL.RawQuery = canonicalQuery(q.Encode())
	if _, err := sign(req, nil, c, region, service, p.now()); err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the cloud did not answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return nil, fmt.Errorf("the answer cannot be read: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("rate limited by the cloud (status %d): %s", resp.StatusCode, snippet(body))
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, snippet(body))
	}
	return body, nil
}

// machineOf maps one instance to a machine of the inventory. It is false for
// an instance whose Name tag the scope does not own. A field the answer does
// not carry is named in NotKnown and keeps its zero value: DescribeInstances
// never carries the memory or a machine UUID.
func machineOf(in ec2Instance, scope providers.InventoryScope, network string) (providers.InventoryMachine, bool) {
	tags := map[string]string{}
	for _, t := range in.Tags {
		tags[t.Key] = t.Value
	}
	name := tags["Name"]
	if !scope.Owns(name) {
		return providers.InventoryMachine{}, false
	}
	m := providers.InventoryMachine{
		ID:           in.InstanceID,
		Name:         name,
		Region:       scope.CloudRegion,
		Network:      network,
		Status:       statusOf(in.State),
		Flavor:       in.InstanceType,
		ImageID:      in.ImageID,
		PrivateIPs:   []string{},
		PublicIPs:    []string{},
		MACs:         []string{},
		Tags:         tags,
		NotKnown:     []string{providers.FieldInstanceUUID, providers.FieldMemoryMiB},
		InstanceUUID: "",
	}
	m.PrivateIPs = appendNew(m.PrivateIPs, in.PrivateIP)
	for _, n := range in.Interfaces {
		m.MACs = appendNew(m.MACs, n.MAC)
		for _, ip := range n.PrivateIPs {
			m.PrivateIPs = appendNew(m.PrivateIPs, ip)
		}
	}
	m.PublicIPs = appendNew(m.PublicIPs, in.PublicIP)
	if in.CoreCount > 0 && in.Threads > 0 {
		m.VCPU = in.CoreCount * in.Threads
	} else {
		m.NotKnown = append(m.NotKnown, providers.FieldVCPU)
	}
	if m.Flavor == "" {
		m.NotKnown = append(m.NotKnown, providers.FieldFlavor)
	}
	if m.ImageID == "" {
		m.NotKnown = append(m.NotKnown, providers.FieldImageID)
	}
	slices.Sort(m.NotKnown)
	return m, true
}

// statusOf maps an instance state to the status of the inventory.
func statusOf(state string) string {
	switch state {
	case "running":
		return providers.StatusRunning
	case "stopped":
		return providers.StatusStopped
	default:
		return providers.StatusOther
	}
}

// appendNew appends v to list when v is not empty and not already in list.
func appendNew(list []string, v string) []string {
	if v == "" || slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}
