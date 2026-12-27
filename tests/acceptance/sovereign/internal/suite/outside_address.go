package suite

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The outside address of a region: where its Kubernetes API is reached from
// the Internet. Checks NET-G01 and NET-G02 judge it, and the gate workflow
// dials it from a second machine. Both take it from outsideAddresses, the
// checks through regionOutsideAddresses and the workflow through the
// subcommand outside-addresses, so the two cannot disagree.
//
//   - The Node object states it on a cloud whose cloud controller sets it: the
//     ExternalIP addresses of the nodes with the label
//     catalyst.openova.io/role=control-plane.
//   - On a cloud whose address translation the machine does not see, no Node
//     states it. Then the installation's own record counts, which comes from
//     the output of the cloud: control_plane_public_ips_json of the ConfigMap
//     catalyst-infra/infrastructure-facts, which the hand-over writes into
//     every region, and, for a region with a peer on another cloud,
//     siteTunnel.endpoint of its entry in the network registry. Two records
//     that differ are an error: one of them is old.
//
// A region without any of them is an error that says which address is missing.
// A recorded address may be old, so a check that uses one also calls
// foreignAPI: the address must answer with a certificate of this region's own
// authority.

const (
	outsideFactsNS     = "catalyst-infra"
	outsideFactsName   = "infrastructure-facts"
	outsideFactsFile   = "facts.auto.tfvars.json"
	outsideFactsKey    = "control_plane_public_ips_json"
	outsideRegistryNS  = "flux-system"
	outsideRegistry    = "sovereign-network-registry"
	outsideRegistryKey = "NETWORK_REGISTRY_JSON"
	outsideFromNode    = "ExternalIP of the Node"
)

// outsideAddress is what outsideAddresses found for one region.
type outsideAddress struct {
	Addresses []string // sorted, each once, in the form net.IP prints
	From      string   // the source, for the evidence
	Recorded  bool     // from the installation's record, not from a Node
}

// outsideAddresses are the outside addresses of the control plane of region,
// from its nodes, or from its ConfigMaps when no control-plane node states one.
// configMaps is called only then.
func outsideAddresses(region string, nodes []kube.Object, configMaps func() ([]kube.Object, error)) (outsideAddress, error) {
	seen, controlPlanes := map[string]bool{}, 0
	out := outsideAddress{Addresses: []string{}, From: outsideFromNode}
	for _, node := range nodes {
		if node.Str("metadata", "labels", peerPortsRoleLabel) != "control-plane" {
			continue
		}
		controlPlanes++
		for _, a := range node.Objects("status", "addresses") {
			if a.Str("type") != "ExternalIP" || a.Str("address") == "" {
				continue
			}
			ip := net.ParseIP(a.Str("address"))
			if ip == nil {
				return out, fmt.Errorf("region %s: the ExternalIP %q of node %s is not an IP address", region, a.Str("address"), node.Name())
			}
			if !seen[ip.String()] {
				seen[ip.String()] = true
				out.Addresses = append(out.Addresses, ip.String())
			}
		}
	}
	sort.Strings(out.Addresses)
	if len(out.Addresses) > 0 {
		return out, nil
	}
	maps, err := configMaps()
	if err != nil {
		return out, err
	}
	fact, factErr := outsideFact(maps)
	endpoint, endpointErr := outsideEndpoint(maps)
	if err := errors.Join(factErr, endpointErr); err != nil {
		return out, fmt.Errorf("region %s: %w", region, err)
	}
	facts := outsideFactsNS + "/" + outsideFactsName
	tunnel := outsideRegistryNS + "/" + outsideRegistry
	switch {
	case fact == "" && endpoint == "":
		return out, fmt.Errorf("no control-plane node of region %s has an ExternalIP address, and the installation records no outside address for the region: "+
			"the ConfigMap %s holds none under %s, and the ConfigMap %s names no siteTunnel.endpoint for it", region, facts, outsideFactsKey, tunnel)
	case fact != "" && endpoint != "" && fact != endpoint:
		return out, fmt.Errorf("region %s: the installation records two outside addresses, %s in %s and %s in %s: one of them is old", region, fact, facts, endpoint, tunnel)
	case controlPlanes != 1:
		// The record holds one address for each region.
		return out, fmt.Errorf("region %s has %d control-plane nodes without an ExternalIP address, and the installation records the outside address of one", region, controlPlanes)
	}
	out.Recorded = true
	if fact != "" {
		out.Addresses, out.From = []string{fact}, facts
	} else {
		out.Addresses, out.From = []string{endpoint}, tunnel
	}
	return out, nil
}

// outsideMap is the ConfigMap namespace/name of maps, or nil.
func outsideMap(maps []kube.Object, namespace, name string) kube.Object {
	for _, m := range maps {
		if m.Namespace() == namespace && m.Name() == name {
			return m
		}
	}
	return nil
}

// outsideIP is address in the form net.IP prints, "" for an empty one. where
// names the record in the error.
func outsideIP(address, where string) (string, error) {
	if address == "" {
		return "", nil
	}
	ip := net.ParseIP(address)
	if ip == nil {
		return "", fmt.Errorf("%s records %q, which is not an IP address", where, address)
	}
	return ip.String(), nil
}

// outsideFact is the address the infrastructure facts of maps hold for the
// region they were delivered to, or "" when they hold none.
func outsideFact(maps []kube.Object) (string, error) {
	m := outsideMap(maps, outsideFactsNS, outsideFactsName)
	if m == nil {
		return "", nil
	}
	where := "the ConfigMap " + outsideFactsNS + "/" + outsideFactsName
	var facts map[string]any
	if err := json.Unmarshal([]byte(m.Str("data", outsideFactsFile)), &facts); err != nil {
		return "", fmt.Errorf("%s of %s is not a JSON object: %w", outsideFactsFile, where, err)
	}
	text, _ := facts[outsideFactsKey].(string)
	if text == "" {
		return "", nil // an installation whose module did not give it yet
	}
	perRegion := map[string]string{}
	if err := json.Unmarshal([]byte(text), &perRegion); err != nil {
		return "", fmt.Errorf("%s of %s does not map a region to an address: %w", outsideFactsKey, where, err)
	}
	code, _ := facts["region_code"].(string)
	return outsideIP(perRegion[code], where)
}

// outsideEndpoint is siteTunnel.endpoint of the region's own entry in the
// network registry of maps, or "" when there is none. The entry is the one
// whose clusterName and clusterID are those of the region's cilium-config.
func outsideEndpoint(maps []kube.Object) (string, error) {
	m := outsideMap(maps, outsideRegistryNS, outsideRegistry)
	own := outsideMap(maps, "kube-system", "cilium-config")
	if m == nil || own == nil {
		return "", nil
	}
	where := "the ConfigMap " + outsideRegistryNS + "/" + outsideRegistry
	var doc struct {
		Regions []struct {
			ClusterName string `json:"clusterName"`
			ClusterID   int    `json:"clusterID"`
			SiteTunnel  struct {
				Endpoint string `json:"endpoint"`
			} `json:"siteTunnel"`
		} `json:"regions"`
	}
	if err := json.Unmarshal([]byte(m.Str("data", outsideRegistryKey)), &doc); err != nil {
		return "", fmt.Errorf("%s of %s cannot be read: %w", outsideRegistryKey, where, err)
	}
	for _, r := range doc.Regions {
		if r.ClusterName == own.Str("data", "cluster-name") && strconv.Itoa(r.ClusterID) == own.Str("data", "cluster-id") {
			return outsideIP(r.SiteTunnel.Endpoint, where)
		}
	}
	return "", nil
}

// regionOutsideAddresses are outsideAddresses of a region the run can read.
func regionOutsideAddresses(ctx context.Context, region kube.Region) (outsideAddress, error) {
	nodes, err := region.GetList(ctx, "nodes", "")
	if err != nil {
		return outsideAddress{Addresses: []string{}}, err
	}
	return outsideAddresses(region.ID, nodes, func() ([]kube.Object, error) {
		var all []kube.Object
		for _, namespace := range []string{"kube-system", outsideRegistryNS, outsideFactsNS} {
			maps, err := region.GetList(ctx, "configmaps", namespace)
			if err != nil {
				return nil, err
			}
			all = append(all, maps...)
		}
		return all, nil
	})
}

// foreignAPI says why the API that answers at target is not the one of
// region, or "" when it is. Only a recorded address needs it: a record can be
// older than the cloud, and an address that now belongs to another machine
// must not pass for the region's.
func (o outsideAddress) foreignAPI(ctx context.Context, region kube.Region, target string) string {
	if !o.Recorded {
		return ""
	}
	maps, err := region.GetList(ctx, "configmaps", "default")
	if err != nil {
		return err.Error()
	}
	authority := outsideMap(maps, "default", "kube-root-ca.crt").Str("data", "ca.crt")
	if authority == "" {
		return fmt.Sprintf("%s is a recorded address, and region %s has no ConfigMap default/kube-root-ca.crt to compare its certificate with", target, region.ID)
	}
	if err := outsideAPIServes(ctx, target, authority); err != nil {
		return fmt.Sprintf("%s, recorded in %s, does not serve the API of region %s, so the record is old or wrong: %v", target, o.From, region.ID, err)
	}
	return ""
}

// outsideAPIServes makes a TLS handshake with target and returns an error
// unless its certificate comes from authority (PEM). It sends no request and
// no credential. The tests of the checks replace it.
var outsideAPIServes = func(ctx context.Context, target, authority string) error {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(authority)) {
		return errors.New("the region's authority is not a PEM certificate")
	}
	dialer := tls.Dialer{
		NetDialer: &net.Dialer{Timeout: peerPortsDialTimeout},
		Config: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// The certificate need not name the outside address: the machine may
			// not know it. Its authority is verified below, on every connection.
			InsecureSkipVerify: true, //nolint:gosec // G402: VerifyConnection verifies the chain against the region's own authority
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) == 0 {
					return errors.New("no certificate")
				}
				intermediates := x509.NewCertPool()
				for _, c := range state.PeerCertificates[1:] {
					intermediates.AddCert(c)
				}
				_, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates})
				return err
			},
		},
	}
	ctx, cancel := context.WithTimeout(ctx, 2*peerPortsDialTimeout)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		return err
	}
	return conn.Close()
}

// WriteOutsideAddresses writes the outside addresses of every region of files
// on one line, joined by commas, sorted, each once. Each file is one region,
// named by the file, and holds the outputs of kubectl one after another: `get
// nodes -o json` and the ConfigMaps kube-system/cilium-config,
// flux-system/sovereign-network-registry and catalyst-infra/infrastructure-facts,
// each of which may be absent.
func WriteOutsideAddresses(files []string, w io.Writer) error {
	if len(files) == 0 {
		return errors.New("name one file for each region")
	}
	seen, all := map[string]bool{}, []string{}
	for _, path := range files {
		region := strings.TrimSuffix(filepath.Base(path), ".json")
		nodes, maps, err := readOutsideDocuments(path)
		if err != nil {
			return fmt.Errorf("region %s: %w", region, err)
		}
		found, err := outsideAddresses(region, nodes, func() ([]kube.Object, error) { return maps, nil })
		if err != nil {
			return err
		}
		for _, ip := range found.Addresses {
			if !seen[ip] {
				seen[ip] = true
				all = append(all, ip)
			}
		}
	}
	sort.Strings(all)
	_, err := fmt.Fprintln(w, strings.Join(all, ","))
	return err
}

// readOutsideDocuments reads one file of WriteOutsideAddresses.
func readOutsideDocuments(path string) (nodes, maps []kube.Object, err error) {
	f, err := os.Open(path) //nolint:gosec // G304: the caller names the file it wrote
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	for d := json.NewDecoder(f); ; {
		var doc kube.Object
		err := d.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return nodes, maps, nil
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%s is not a list of JSON objects: %w", path, err)
		}
		if doc.Str("kind") == "ConfigMap" {
			maps = append(maps, doc)
			continue
		}
		nodes = append(nodes, doc.Objects("items")...)
	}
}
