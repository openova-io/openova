// Package admissiongate is the subcommand api-admission-gate: it makes a region
// that was installed before the platform needed MutatingAdmissionPolicy
// converge at its upgrade to the state a fresh install has from its first boot.
//
// Cilium 1.20 creates the Service of every Gateway with type NodePort in
// host-network mode, and no setting of Cilium changes that. The chart
// bp-cilium therefore carries a MutatingAdmissionPolicy that takes the node
// ports off. Kubernetes serves that kind by default only from 1.36: in 1.34
// and 1.35 it is beta and off. First boot writes the two API server settings
// into the unit of k3s; nothing rewrites that unit on a running server.
//
// The Plan node of system-upgrade-controller runs the subcommand on one
// control-plane node after the other:
//
//  1. when the node's own API server does not serve the kind, it writes a
//     drop-in with the two settings and restarts k3s; a k3s that does not come
//     back gets its old configuration again;
//  2. when every API server of the region serves the kind and the policy is
//     absent, it asks Flux to render the chart once more, because the chart
//     leaves the policy out on a server without the kind;
//  3. it writes each Gateway's Service that still holds a node port once,
//     unchanged: the write passes the policy, which releases the ports.
//
// Every step reads first, so a second run changes nothing.
package admissiongate

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	usage = "usage: sovereign-ops api-admission-gate --host <mounted root of the node> --policy <MutatingAdmissionPolicy> --release <namespace>/<HelmRelease> --namespace <namespace of the Gateways>"

	// DropIn is the k3s configuration file the subcommand writes. k3s reads
	// every file of the directory at start; the "+" adds the two values to the
	// kube-apiserver arguments that other files and the unit give.
	DropIn = "/etc/rancher/k3s/config.yaml.d/admission-policy.yaml"

	// Settings is the content of DropIn: the pair that first boot gives a new
	// server on its command line.
	Settings = "kube-apiserver-arg+:\n" +
		"  - feature-gates=MutatingAdmissionPolicy=true\n" +
		"  - runtime-config=admissionregistration.k8s.io/v1beta1=true\n"

	// gatewayLabel is the label Cilium's operator gives a Gateway's Service.
	gatewayLabel = "io.cilium.gateway/owning-gateway"

	group     = "/apis/admissionregistration.k8s.io/"
	kind      = "mutatingadmissionpolicies"
	systemctl = "/usr/bin/systemctl"

	// firstMinor is the first Kubernetes 1.x that has the beta of the kind.
	firstMinor = 34
)

// Replaced by the tests.
var (
	serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"
	localServer    = "https://127.0.0.1:6443"
	pause          = 5 * time.Second
	restartWait    = 5 * time.Minute
	renderWait     = 10 * time.Minute
	portsWait      = 2 * time.Minute

	// restart restarts k3s through the node's own systemctl, in the node's
	// root. systemctl ignores a restart it is asked for inside a chroot unless
	// SYSTEMD_IGNORE_CHROOT is set; the socket it then uses is the node's,
	// because the root is the node's.
	restart = func(ctx context.Context, root string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, systemctl, "restart", "k3s")
		cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: root}
		cmd.Dir = "/"
		cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "SYSTEMD_IGNORE_CHROOT=1"}
		return cmd.CombinedOutput()
	}
)

// errAbsent is the answer 404 of an API server.
var errAbsent = errors.New("not found")

type options struct{ host, policy, releaseNamespace, releaseName, namespace string }

func parse(args []string, stderr io.Writer) (options, error) {
	var o options
	var release string
	set := flag.NewFlagSet("api-admission-gate", flag.ContinueOnError)
	set.SetOutput(stderr)
	set.StringVar(&o.host, "host", "", "mounted root of the node")
	set.StringVar(&o.policy, "policy", "", "name of the MutatingAdmissionPolicy")
	set.StringVar(&release, "release", "", "namespace/name of the HelmRelease that carries the policy")
	set.StringVar(&o.namespace, "namespace", "", "namespace of the Gateways")
	if err := set.Parse(args); err != nil {
		return o, errors.New(usage)
	}
	var ok bool
	o.releaseNamespace, o.releaseName, ok = strings.Cut(release, "/")
	if set.NArg() != 0 || !filepath.IsAbs(o.host) || o.policy == "" || o.namespace == "" ||
		!ok || o.releaseNamespace == "" || o.releaseName == "" || strings.Contains(o.releaseName, "/") {
		return o, errors.New(usage)
	}
	return o, nil
}

// Main runs the subcommand.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	o, err := parse(args, stderr)
	if err != nil {
		return nil, err
	}
	c, err := inCluster()
	if err != nil {
		return nil, err
	}
	return converge(ctx, c, o)
}

func converge(ctx context.Context, c *client, o options) ([]string, error) {
	var evidence []string
	ok, err := c.served(ctx, localServer)
	if err != nil {
		return nil, err
	}
	if ok {
		evidence = append(evidence, "this API server serves "+kind)
	} else {
		minor, err := c.minor(ctx)
		if err != nil {
			return nil, err
		}
		if minor < firstMinor {
			return []string{fmt.Sprintf("Kubernetes 1.%d has no beta of %s: nothing changed", minor, kind)}, nil
		}
		if err := c.enable(ctx, o.host); err != nil {
			return nil, err
		}
		evidence = append(evidence, DropIn+" written and k3s restarted: this API server serves "+kind)
	}

	servers, err := c.servers(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range servers {
		ok, err := c.served(ctx, s)
		if err != nil {
			return nil, err
		}
		if !ok {
			return append(evidence, "another API server of the region does not serve it yet: the run on the last control-plane node completes the change"), nil
		}
	}
	evidence = append(evidence, fmt.Sprintf("%d of %d API servers serve it", len(servers), len(servers)))

	ev, err := c.render(ctx, o)
	if err != nil {
		return nil, err
	}
	evidence = append(evidence, ev)
	ev, err = c.release(ctx, o.namespace)
	if err != nil {
		return nil, err
	}
	return append(evidence, ev), nil
}

// enable writes the drop-in, restarts k3s and waits until this API server
// serves the kind. A k3s that does not get there is started again without the
// drop-in, so a node never stays without its API server because of this file.
func (c *client) enable(ctx context.Context, host string) error {
	to := filepath.Join(host, DropIn)
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	if err := write(to, []byte(Settings), 0o600); err != nil {
		return err
	}
	out, err := restart(ctx, host)
	if err != nil {
		err = fmt.Errorf("systemctl restart k3s: %w: %s", err, strings.TrimSpace(string(out)))
	} else {
		err = until(ctx, restartWait, func() (bool, error) { return c.served(ctx, localServer) })
		if err != nil {
			err = fmt.Errorf("k3s does not serve %s after its restart with %s: %w", kind, DropIn, err)
		}
	}
	if err == nil {
		return nil
	}
	if rerr := os.Remove(to); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		return errors.Join(err, rerr)
	}
	if out, rerr := restart(ctx, host); rerr != nil {
		return errors.Join(err, fmt.Errorf("systemctl restart k3s without the file: %w: %s", rerr, strings.TrimSpace(string(out))))
	}
	return fmt.Errorf("%w; the file is removed and k3s is restarted without it", err)
}

// render makes sure that the region holds the policy: absent, it asks Flux for
// one more upgrade of the release that carries it and waits.
func (c *client) render(ctx context.Context, o options) (string, error) {
	ok, err := c.hasPolicy(ctx, o.policy)
	if err != nil {
		return "", err
	}
	if ok {
		return "the policy " + o.policy + " is installed", nil
	}
	token := time.Now().UTC().Format(time.RFC3339Nano)
	patch := map[string]any{"metadata": map[string]any{"annotations": map[string]string{
		"reconcile.fluxcd.io/requestedAt": token,
		"reconcile.fluxcd.io/forceAt":     token,
	}}}
	path := "/apis/helm.toolkit.fluxcd.io/v2/namespaces/" + url.PathEscape(o.releaseNamespace) + "/helmreleases/" + url.PathEscape(o.releaseName)
	if err := c.do(ctx, http.MethodPatch, localServer+path, patch, nil); err != nil {
		return "", fmt.Errorf("ask for an upgrade of HelmRelease %s/%s: %w", o.releaseNamespace, o.releaseName, err)
	}
	if err := until(ctx, renderWait, func() (bool, error) { return c.hasPolicy(ctx, o.policy) }); err != nil {
		return "", ops.Transient(fmt.Errorf("HelmRelease %s/%s has not installed the policy %s: %w", o.releaseNamespace, o.releaseName, o.policy, err))
	}
	return "HelmRelease " + o.releaseNamespace + "/" + o.releaseName + " upgraded: the policy " + o.policy + " is installed", nil
}

func (c *client) hasPolicy(ctx context.Context, name string) (bool, error) {
	for _, v := range []string{"v1", "v1beta1"} {
		err := c.do(ctx, http.MethodGet, localServer+group+v+"/"+kind+"/"+url.PathEscape(name), nil, nil)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, errAbsent) {
			return false, err
		}
	}
	return false, nil
}

type service struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Type                string `json:"type"`
		HealthCheckNodePort int    `json:"healthCheckNodePort"`
		Ports               []struct {
			NodePort int `json:"nodePort"`
		} `json:"ports"`
	} `json:"spec"`
}

func (s service) holdsNodePort() bool {
	if s.Spec.Type == "NodePort" || s.Spec.HealthCheckNodePort != 0 {
		return true
	}
	for _, p := range s.Spec.Ports {
		if p.NodePort != 0 {
			return true
		}
	}
	return false
}

// release writes every Gateway's Service that holds a node port once, as the
// operator writes it (type NodePort): the policy answers that write. It is
// repeated for a while, because an API server learns of a new policy through a
// watch.
func (c *client) release(ctx context.Context, namespace string) (string, error) {
	base := localServer + "/api/v1/namespaces/" + url.PathEscape(namespace) + "/services"
	changed := map[string]bool{}
	total := 0
	err := until(ctx, portsWait, func() (bool, error) {
		var list struct {
			Items []service `json:"items"`
		}
		if err := c.do(ctx, http.MethodGet, base+"?labelSelector="+url.QueryEscape(gatewayLabel), nil, &list); err != nil {
			return false, err
		}
		total = len(list.Items)
		done := true
		for _, s := range list.Items {
			if !s.holdsNodePort() {
				continue
			}
			var after service
			patch := map[string]any{"spec": map[string]string{"type": "NodePort"}}
			if err := c.do(ctx, http.MethodPatch, base+"/"+url.PathEscape(s.Metadata.Name), patch, &after); err != nil {
				return false, err
			}
			if after.holdsNodePort() {
				done = false
				continue
			}
			changed[s.Metadata.Name] = true
		}
		return done, nil
	})
	if err != nil {
		return "", ops.Transient(fmt.Errorf("a Gateway's Service in %s still holds a node port: %w", namespace, err))
	}
	if len(changed) == 0 {
		return fmt.Sprintf("none of the %d Gateway Services in %s holds a node port", total, namespace), nil
	}
	names := make([]string, 0, len(changed))
	for n := range changed {
		names = append(names, n)
	}
	sort.Strings(names)
	return "node ports released: " + strings.Join(names, ", "), nil
}

// until calls f every pause until it is true, for at most limit. An error of f
// is kept and reported at the end: an API server that restarts refuses
// connections for a while.
func until(ctx context.Context, limit time.Duration, f func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		ok, err := f()
		if ok && err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(pause):
		}
	}
}

type client struct {
	http  *http.Client
	token string
}

func inCluster() (*client, error) {
	token, err := os.ReadFile(filepath.Join(serviceAccount, "token")) // #nosec G304 -- the projected token of the Job's own ServiceAccount
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(filepath.Join(serviceAccount, "ca.crt")) // #nosec G304 -- the authority of the API server, projected with the token
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("the ServiceAccount's ca.crt holds no certificate")
	}
	return &client{token: strings.TrimSpace(string(token)), http: &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}}, nil
}

// served tells whether the API server at base serves the kind, in v1 or in
// v1beta1.
func (c *client) served(ctx context.Context, base string) (bool, error) {
	for _, v := range []string{"v1", "v1beta1"} {
		var list struct {
			Resources []struct {
				Name string `json:"name"`
			} `json:"resources"`
		}
		err := c.do(ctx, http.MethodGet, base+group+v, nil, &list)
		if errors.Is(err, errAbsent) {
			continue
		}
		if err != nil {
			return false, err
		}
		for _, r := range list.Resources {
			if r.Name == kind {
				return true, nil
			}
		}
	}
	return false, nil
}

// minor returns the minor version of this API server.
func (c *client) minor(ctx context.Context) (int, error) {
	var v struct {
		GitVersion string `json:"gitVersion"`
	}
	if err := c.do(ctx, http.MethodGet, localServer+"/version", nil, &v); err != nil {
		return 0, err
	}
	parts := strings.Split(v.GitVersion, ".")
	if len(parts) < 3 || parts[0] != "v1" {
		return 0, fmt.Errorf("the API server's version %q is not v1.x.y", v.GitVersion)
	}
	return strconv.Atoi(parts[1])
}

// servers returns the address of every API server of the region.
func (c *client) servers(ctx context.Context) ([]string, error) {
	var list struct {
		Items []struct {
			Endpoints []struct {
				Addresses []string `json:"addresses"`
			} `json:"endpoints"`
			Ports []struct {
				Port int `json:"port"`
			} `json:"ports"`
		} `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, localServer+"/apis/discovery.k8s.io/v1/namespaces/default/endpointslices?labelSelector="+url.QueryEscape("kubernetes.io/service-name=kubernetes"), nil, &list); err != nil {
		return nil, err
	}
	var servers []string
	for _, s := range list.Items {
		for _, p := range s.Ports {
			for _, e := range s.Endpoints {
				for _, a := range e.Addresses {
					servers = append(servers, "https://"+net.JoinHostPort(a, strconv.Itoa(p.Port)))
				}
			}
		}
	}
	if len(servers) == 0 {
		return nil, ops.Transient(errors.New("the Service default/kubernetes has no address"))
	}
	return servers, nil
}

// do sends one request with the ServiceAccount's token; a body is a merge
// patch. An answer that a later call may not get again is transient.
func (c *client) do(ctx context.Context, method, target string, body, into any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return ops.Transient(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return ops.Transient(err)
	}
	switch {
	case res.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%s %s: %w", method, req.URL.Path, errAbsent)
	case res.StatusCode == http.StatusUnauthorized, res.StatusCode == http.StatusForbidden,
		res.StatusCode == http.StatusConflict, res.StatusCode == http.StatusTooManyRequests, res.StatusCode >= 500:
		return ops.Transient(fmt.Errorf("%s %s: %s", method, req.URL.Path, res.Status))
	case res.StatusCode != http.StatusOK:
		return fmt.Errorf("%s %s: %s", method, req.URL.Path, res.Status)
	case into == nil:
		return nil
	}
	return json.Unmarshal(b, into)
}

// write puts body at to with mode through a hidden temporary file in the same
// directory, renamed over to once its bytes are on disk. k3s reads only names
// that end in .yaml or .yml, never the temporary one.
func write(to string, body []byte, mode fs.FileMode) error {
	dir, base := filepath.Split(to)
	tmp, err := os.CreateTemp(dir, "."+base+".")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(body)
	if werr == nil {
		werr = tmp.Chmod(mode)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), to)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}
