// Package listenerca is the sovereign-ops subcommand listener-ca (SEC-330):
// the writer of the ConfigMaps that carry the certificate authority of the
// OpenBao listener to the store's clients.
//
// ConfigMap openbao-listener-ca (key ca.crt) holds this region's listener
// authority, read from the ca.crt of the listener's own certificate (the
// Secret openbao-listener-tls the chart bp-openbao issues). ConfigMap
// openbao-listener-peer-ca (key ca.crt, and <peer>.crt per peer region)
// holds that authority and each peer region's: the peer's authority is read
// from https://bao-<peer>.<sovereign domain>/v1/pki/issuer/openbao-listener/pem,
// the unauthenticated issuer the peer's PKI bootstrap imports, through the
// gateway's public certificate and the system roots (the trust SEC-252
// decided for the peer path). While that name does not answer, the peer's
// authority is the one the network registry of the region carries
// (flux-system/sovereign-network-registry, key PEER_LISTENER_AUTHORITIES_JSON):
// the regions of a new Sovereign need the trust before any public name exists.
//
// Both ConfigMaps reach the client namespaces the way the kit copies its
// other trust bundles (platform/k8s-ws-proxy/chart/templates/certs.yaml):
// the reflector annotations with an explicit list of namespaces, and a
// mirror (annotated reflects) in any other client namespace. Only
// certificates of an authority are copied, never another PEM block.
package listenerca

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/sovereignobject"
)

// The names this subcommand writes and reads.
const (
	OwnName  = "openbao-listener-ca"
	PeerName = "openbao-listener-peer-ca"
	Key      = "ca.crt"
	// RegistryKey is the network registry's key with a JSON object of each
	// peer region's listener authority. The delivery of the parent writes it
	// (products/catalyst/bootstrap/api/internal/lifecycle, PeerAuthoritiesKey)
	// after the registry's document, so a registry without it is complete.
	RegistryKey = "PEER_LISTENER_AUTHORITIES_JSON"
	// IssuerPath is the peer's listener authority, unauthenticated.
	IssuerPath = "/v1/pki/issuer/openbao-listener/pem"
	reflector  = "reflector.v1.k8s.emberstack.com/"
	maxBody    = 64 << 10
)

const usage = "usage: listener-ca [--ca-file <file>] [--namespace <ns>] [--reflect-to <ns>,...] [--peers <region>,... --domain <fqdn>]"

var (
	label    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	hostname = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$`)
)

// Cluster is the part of the Kubernetes API listener-ca uses.
type Cluster = sovereignobject.Cluster

// Fetch reads the body of an https URL.
type Fetch func(ctx context.Context, url string) ([]byte, error)

// Config is what listener-ca writes.
type Config struct {
	CAFile    string
	Namespace string
	ReflectTo []string
	Peers     []string
	Domain    string
}

// Main runs listener-ca against the cluster the Pod runs in.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	cfg, err := Parse(args, stderr)
	if err != nil {
		return nil, err
	}
	c, err := sovereignobject.InCluster()
	if err != nil {
		return nil, err
	}
	return Run(ctx, cfg, c, SystemRoots(20*time.Second))
}

// Parse reads the flags. Every namespace and region is a DNS label, so no
// list can name a pattern; peer regions need the Sovereign's domain.
func Parse(args []string, stderr io.Writer) (Config, error) {
	var cfg Config
	var reflect, peers string
	fs := flag.NewFlagSet("listener-ca", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.CAFile, "ca-file", "/etc/openbao-listener-tls/ca.crt", "the ca.crt of the listener's certificate")
	fs.StringVar(&cfg.Namespace, "namespace", "openbao", "the namespace of the ConfigMaps")
	fs.StringVar(&reflect, "reflect-to", "", "the namespaces the reflector copies the ConfigMaps to, comma separated")
	fs.StringVar(&peers, "peers", "", "the peer regions, comma separated")
	fs.StringVar(&cfg.Domain, "domain", "", "the Sovereign's domain: the peer's store is bao-<peer>.<domain>")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return Config{}, errors.New(usage)
	}
	var err error
	if cfg.ReflectTo, err = labels("--reflect-to", reflect); err != nil {
		return Config{}, err
	}
	if cfg.Peers, err = labels("--peers", peers); err != nil {
		return Config{}, err
	}
	if !label.MatchString(cfg.Namespace) {
		return Config{}, fmt.Errorf("--namespace %q is not a namespace name", cfg.Namespace)
	}
	if len(cfg.Peers) > 0 && !hostname.MatchString(cfg.Domain) {
		return Config{}, fmt.Errorf("--peers needs --domain, a host name; got %q", cfg.Domain)
	}
	return cfg, nil
}

func labels(name, list string) ([]string, error) {
	if list == "" {
		return nil, nil
	}
	var out []string
	for _, v := range strings.Split(list, ",") {
		if !label.MatchString(v) {
			return nil, fmt.Errorf("%s: %q is not a DNS label", name, v)
		}
		out = append(out, v)
	}
	return out, nil
}

// Run writes openbao-listener-ca and, when the region has peers,
// openbao-listener-peer-ca. A peer whose public name does not answer keeps the
// authority the ConfigMap already holds and gets the one of the network
// registry, and Run returns a transient error that names it after writing.
func Run(ctx context.Context, cfg Config, c Cluster, fetch Fetch) ([]string, error) {
	raw, err := os.ReadFile(filepath.Clean(cfg.CAFile))
	if err != nil {
		return nil, ops.Transient(fmt.Errorf("read the listener authority: %w", err))
	}
	own, err := Authorities(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfg.CAFile, err)
	}
	if err := apply(ctx, c, cfg, OwnName, map[string]string{Key: own}); err != nil {
		return nil, err
	}
	evidence := []string{fmt.Sprintf("ConfigMap %s/%s written, reflected to [%s]", cfg.Namespace, OwnName, strings.Join(cfg.ReflectTo, " "))}
	if len(cfg.Peers) == 0 {
		return evidence, nil
	}
	last, err := c.Get(ctx, path(cfg.Namespace, PeerName))
	if err != nil {
		return evidence, err
	}
	data := map[string]string{}
	bundle := own
	var failed []string
	var delivered map[string]string
	for _, p := range cfg.Peers {
		ca, ferr := peer(ctx, fetch, p, cfg.Domain)
		if ferr != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", p, ferr))
			if delivered == nil {
				if delivered, ferr = registry(ctx, c); ferr != nil {
					failed = append(failed, ferr.Error())
				}
			}
			if ca = held(value(last, p+".crt"), delivered[p]); ca == "" {
				continue
			}
		}
		data[p+".crt"] = ca
		bundle += ca
	}
	data[Key] = bundle
	if err := apply(ctx, c, cfg, PeerName, data); err != nil {
		return evidence, err
	}
	evidence = append(evidence, fmt.Sprintf("ConfigMap %s/%s written with %d of %d peer regions", cfg.Namespace, PeerName, len(data)-1, len(cfg.Peers)))
	if len(failed) > 0 {
		return evidence, ops.Transient(fmt.Errorf("the listener authority of peer region(s) not read from its public name, the one kept or in the network registry used: %s", strings.Join(failed, "; ")))
	}
	return evidence, nil
}

func peer(ctx context.Context, fetch Fetch, region, domain string) (string, error) {
	body, err := fetch(ctx, "https://bao-"+region+"."+domain+IssuerPath)
	if err != nil {
		return "", err
	}
	return Authorities(body)
}

// registry returns the authorities the region's network registry carries, by
// peer region; none when the registry or its key is not there. The map is
// never nil, so one Run reads the registry once.
func registry(ctx context.Context, c Cluster) (map[string]string, error) {
	none := map[string]string{}
	cm, err := c.Get(ctx, path(sovereignobject.Namespace, sovereignobject.RegistryName))
	if err != nil {
		return none, fmt.Errorf("the network registry: %w", err)
	}
	raw := value(cm, RegistryKey)
	if raw == "" {
		return none, nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return none, fmt.Errorf("the network registry: %s is not an object of certificates: %v", RegistryKey, err)
	}
	return out, nil
}

// held joins the authority last written for a peer and the one the registry
// carries. Which of two different ones the peer serves is not known before its
// public name answers: a peer that was made again has the registry's, a peer
// that renewed its authority after the last delivery has the one kept.
func held(kept, delivered string) string {
	k, _ := Authorities([]byte(kept))
	d, _ := Authorities([]byte(delivered))
	if strings.Contains(k, d) {
		return k
	}
	return k + d
}

// Authorities returns the certificates of an authority in raw, PEM encoded
// again, and drops every other block (a private key among them).
func Authorities(raw []byte) (string, error) {
	var out strings.Builder
	for {
		var b *pem.Block
		b, raw = pem.Decode(raw)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(b.Bytes)
		if err != nil || !cert.IsCA {
			continue
		}
		out.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: b.Bytes}))
	}
	if out.Len() == 0 {
		return "", errors.New("no certificate of an authority in it")
	}
	return out.String(), nil
}

func path(ns, name string) string { return "/api/v1/namespaces/" + ns + "/configmaps/" + name }

func value(obj map[string]interface{}, key string) string {
	data, _ := obj["data"].(map[string]interface{})
	s, _ := data[key].(string)
	return s
}

func apply(ctx context.Context, c Cluster, cfg Config, name string, data map[string]string) error {
	meta := map[string]interface{}{
		"name":      name,
		"namespace": cfg.Namespace,
		"labels": map[string]string{
			"app.kubernetes.io/managed-by":  sovereignobject.FieldManager,
			"catalyst.openova.io/component": "openbao",
		},
	}
	// Any namespace may hold a mirror (a ConfigMap annotated reflects): the
	// data is an authority's certificate, public by nature, and the mirrors
	// replace the per-namespace Certificates of the listener issuer, which
	// only the store's own namespace may use. The automatic copies go to the
	// explicit list alone.
	annotations := map[string]string{reflector + "reflection-allowed": "true"}
	if len(cfg.ReflectTo) > 0 {
		list := strings.Join(cfg.ReflectTo, ",")
		annotations[reflector+"reflection-auto-enabled"] = "true"
		annotations[reflector+"reflection-auto-namespaces"] = list
	}
	meta["annotations"] = annotations
	body, err := json.Marshal(map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta, "data": data})
	if err != nil {
		return err
	}
	if err := c.Apply(ctx, path(cfg.Namespace, name), body); err != nil {
		return fmt.Errorf("write ConfigMap %s/%s: %w", cfg.Namespace, name, err)
	}
	return nil
}

// SystemRoots reads an https URL, trusting only the system's roots: a
// server those roots did not sign is refused, and verification is never
// skipped.
func SystemRoots(timeout time.Duration) Fetch {
	return fetcher(&http.Client{Timeout: timeout, Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}})
}

// fetcher reads an https URL with client; it accepts only an answer 200
// and reads at most maxBody bytes of it.
func fetcher(client *http.Client) Fetch {
	return func(ctx context.Context, url string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, maxBody))
	}
}
