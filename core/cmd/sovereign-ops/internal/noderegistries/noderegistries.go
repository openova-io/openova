// Package noderegistries is the subcommand node-registries: it renders the
// node registry file /etc/rancher/k3s/registries.yaml that a region's nodes
// use once the Sovereign consumes its own registry, and installs it on a node
// or puts the node's own file back.
//
//	sovereign-ops node-registries --to /render/registries.yaml [--self-to /render/sovereign-ops] [--hosted-rewrites <json>] [--namespace flux-system] [--name sovereign-variables]
//	sovereign-ops node-registries keep --node /host/etc/rancher/k3s/registries.yaml
//	sovereign-ops node-registries install --from /render/registries.yaml --node /host/etc/rancher/k3s/registries.yaml
//	sovereign-ops node-registries compare --from /render/registries.yaml --node /host/etc/rancher/k3s/registries.yaml
//	sovereign-ops node-registries restore --node /host/etc/rancher/k3s/registries.yaml
//	sovereign-ops node-registries own --node /host/etc/rancher/k3s/registries.yaml
//
// Without an action it reads the variables document (the data of ConfigMap
// flux-system/sovereign-variables of the region it runs in), sets it to
// consume the local registry (upstream.Variables.Flipped) and writes the
// file the rule of contract C5 gives (upstream.Variables.RegistriesYAML):
// every name lists the region's own registry and no origin. The Dragonfly
// proxy is never in the list. --hosted-rewrites is the rewrite map of the
// names whose images live in a hosted project, as the born file has it.
// For each name of that map it also writes <directory of --to>/<name>.hosts.toml:
// the local registry's block of containerd's hosts.toml with the same rules
// (upstream.Variables.HostedHosts). k3s turns registries.yaml into hosts.toml
// only at its start, so on a running node the pivot writes hosts.toml itself,
// and puts this block in.
// --self-to also places this binary, for a container that runs the actions.
// A document that cannot give the file (missing or invalid) leaves an EMPTY
// file, which install refuses: no node acks local-only, while the other
// states still run. A transient failure, a refused token among them, fails
// the run and writes nothing, so the init container reads again.
//
// Each action is its own run with its own exit code (ops.Finish: 0 done, 1
// failed, 75 transient), and the node script branches on it:
//   - keep copies the node's own file once to <node>.pre-pivot (an empty
//     copy when the node had none); a kept copy is never replaced.
//   - install makes the node's file the rendered one; it refuses an empty
//     rendered file and a node whose own file is not kept yet, and does not
//     rewrite an identical file.
//   - compare fails unless the node's file is the rendered one.
//   - restore puts the kept file back (removes both when the node had none).
//   - own fails while a copy is kept, that is while the node does not run
//     its own file.
//
// k3s reads the file at its next start: nothing is restarted.
//
// Every file is written to a hidden temporary file beside the destination
// and renamed over it, so a reader sees the old file or the new one. The
// registry-pivot DaemonSet runs the render as an init container and the
// actions from its script.
package noderegistries

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/fileplace"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

const (
	usage       = "usage: node-registries --to <file> [--self-to <file>] [--hosted-rewrites <json>] [--namespace <ns>] [--name <configmap>]"
	actionUsage = "usage: node-registries install|compare --from <file> --node <file> | node-registries keep|restore|own --node <file>"
	// Kept is the suffix of the node's own file that keep keeps.
	Kept = ".pre-pivot"
)

// actions are the actions on a node's file, and whether each reads the
// rendered file (--from).
var actions = map[string]bool{"keep": false, "install": true, "compare": true, "restore": false, "own": false}

// serviceAccount is where Kubernetes mounts the Pod's token and the
// cluster's certificate authority; a test points it at its own directory.
var serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

// config is what the flags of node-registries say.
type config struct {
	to, self, rewrites, namespace, name string
}

func parse(args []string, stderr io.Writer) (config, error) {
	var c config
	set := flag.NewFlagSet("node-registries", flag.ContinueOnError)
	set.SetOutput(stderr)
	set.StringVar(&c.to, "to", "", "the file to write; its directory must exist")
	set.StringVar(&c.self, "self-to", "", "also place this binary at this file")
	set.StringVar(&c.rewrites, "hosted-rewrites", "", "the rewrite map of the hosted names, as JSON: {name: {regexp: path}}")
	set.StringVar(&c.namespace, "namespace", upstream.Namespace, "the namespace of the variables document")
	set.StringVar(&c.name, "name", upstream.Name, "the ConfigMap of the variables document")
	if err := set.Parse(args); err != nil || set.NArg() != 0 || c.to == "" || c.namespace == "" || c.name == "" {
		return c, errors.New(usage)
	}
	return c, nil
}

// Main runs an action on a node's file, or reads the variables document of
// the cluster the Pod runs in and writes the local-only node registry file
// to --to.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	if len(args) > 0 {
		if _, ok := actions[args[0]]; ok {
			return action(args[0], args[1:], stderr)
		}
	}
	c, err := parse(args, stderr)
	if err != nil {
		return nil, err
	}
	api, err := inCluster()
	if err != nil {
		return nil, err
	}
	var evidence []string
	if c.self != "" {
		if evidence, err = placeSelf(c.self); err != nil {
			return nil, err
		}
	}
	data, err := api.configMapData(ctx, c.namespace, c.name)
	var body []byte
	var hosts map[string][]byte
	if err == nil {
		if body, hosts, err = renderBoth(data, []byte(c.rewrites)); err != nil {
			err = fmt.Errorf("ConfigMap %s/%s: %w", c.namespace, c.name, err)
		}
	}
	if errors.Is(err, ops.ErrTransient) {
		return nil, err
	}
	if werr := write(c.to, body, 0o644); werr != nil {
		return nil, werr
	}
	if err != nil {
		return append(evidence, fmt.Sprintf("wrote an EMPTY %s: %v; install refuses it, so no node acks local-only", c.to, err)), nil
	}
	sum := sha256.Sum256(body)
	evidence = append(evidence, fmt.Sprintf("wrote %s from %s/%s: every name pulls from the local registry only (sha256 %s)",
		c.to, c.namespace, c.name, hex.EncodeToString(sum[:])))
	for _, name := range slices.Sorted(maps.Keys(hosts)) {
		file := filepath.Join(filepath.Dir(c.to), name+".hosts.toml")
		if err := write(file, hosts[name], 0o644); err != nil {
			return nil, err
		}
		evidence = append(evidence, fmt.Sprintf("wrote %s: the hosted and proxy project rules of %s for containerd", file, name))
	}
	return evidence, nil
}

// action parses the flags of an action on a node's file and runs it.
func action(name string, args []string, stderr io.Writer) ([]string, error) {
	set := flag.NewFlagSet("node-registries "+name, flag.ContinueOnError)
	set.SetOutput(stderr)
	from := set.String("from", "", "the rendered file")
	node := set.String("node", "", "the node's registries.yaml")
	if err := set.Parse(args); err != nil || set.NArg() != 0 || *node == "" || (*from != "") != actions[name] {
		return nil, errors.New(actionUsage)
	}
	switch name {
	case "keep":
		return Keep(*node)
	case "install":
		return Install(*from, *node)
	case "compare":
		return Compare(*from, *node)
	case "restore":
		return Restore(*node)
	}
	return Own(*node)
}

// Render returns the node registry file of the variables document data once
// the region consumes its own registry, with no Dragonfly proxy.
func Render(data map[string]string, hostedRewrites []byte) ([]byte, error) {
	body, _, err := renderBoth(data, hostedRewrites)
	return body, err
}

// renderBoth is Render, and for each name of hostedRewrites the local
// registry's block of hosts.toml with that name's rules.
func renderBoth(data map[string]string, hostedRewrites []byte) ([]byte, map[string][]byte, error) {
	v, err := upstream.FromMap(data)
	if err != nil {
		return nil, nil, err
	}
	v = v.Flipped()
	body, err := v.RegistriesYAML("", hostedRewrites)
	if err != nil {
		return nil, nil, err
	}
	hosts, err := v.HostedHosts(hostedRewrites)
	if err != nil {
		return nil, nil, err
	}
	return body, hosts, nil
}

// Keep copies the node's own file to node+Kept with its mode, or an empty
// file with mode 0600 when the node has none. A kept copy is never replaced:
// it is the node's own file however often the node file changes after.
func Keep(node string) ([]string, error) {
	kept := node + Kept
	if _, err := os.Lstat(kept); err == nil {
		return []string{"already kept " + kept}, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	old, err := os.ReadFile(filepath.Clean(node))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	mode := fs.FileMode(0o600)
	if fi, serr := os.Stat(node); serr == nil {
		mode = fi.Mode().Perm()
	}
	if err := write(kept, old, mode); err != nil {
		return nil, err
	}
	return []string{fmt.Sprintf("kept the node's own %s as %s (%d bytes)", node, kept, len(old))}, nil
}

// Install makes node the file from. It refuses an empty from (the render
// refused the document) and a node whose own file is not kept yet (Keep),
// leaving node as it is; an identical node file is not rewritten.
func Install(from, node string) ([]string, error) {
	body, err := os.ReadFile(filepath.Clean(from))
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return nil, fmt.Errorf("%s is empty (the render refused the variables document, see its log): %s left as it is", from, node)
	}
	if _, kerr := os.Lstat(node + Kept); kerr != nil {
		return nil, fmt.Errorf("the node's own file is not kept (keep first): %s left as it is: %w", node, kerr)
	}
	old, err := os.ReadFile(filepath.Clean(node))
	if err == nil && bytes.Equal(old, body) {
		return []string{"unchanged " + node}, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := write(node, body, 0o600); err != nil {
		return nil, err
	}
	return []string{fmt.Sprintf("%s names only the local registry (the node's own file is %s; k3s reads it at its next start)", node, node+Kept)}, nil
}

// Restore puts the node's own file kept by Install back: a kept file with
// content is renamed over node; an empty one (the node had none) removes
// both; with no kept file node is left as it is.
func Restore(node string) ([]string, error) {
	kept := node + Kept
	fi, err := os.Lstat(kept)
	if errors.Is(err, fs.ErrNotExist) {
		return []string{"nothing kept at " + kept + ": " + node + " left as it is"}, nil
	}
	if err != nil {
		return nil, err
	}
	if fi.Size() > 0 {
		if err := os.Rename(kept, node); err != nil {
			return nil, err
		}
		return []string{"put back the node's own " + node}, nil
	}
	if err := os.Remove(node); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := os.Remove(kept); err != nil {
		return nil, err
	}
	return []string{"removed " + node + ": the node had none"}, nil
}

// Own fails while node+Kept exists: the node runs its own file only once
// no copy of it is kept.
func Own(node string) ([]string, error) {
	kept := node + Kept
	_, err := os.Lstat(kept)
	if errors.Is(err, fs.ErrNotExist) {
		return []string{node + " is the node's own file: nothing is kept"}, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%s is kept: %s is not the node's own file yet", kept, node)
}

// Compare fails unless from and node hold the same bytes.
func Compare(from, node string) ([]string, error) {
	a, err := os.ReadFile(filepath.Clean(from))
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Clean(node))
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(a, b) {
		return nil, fmt.Errorf("%s is not %s", node, from)
	}
	return []string{node + " is " + from}, nil
}

// placeSelf places the running binary at to, read-only and executable.
func placeSelf(to string) ([]string, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	sum, _, err := fileplace.Sum(exe)
	if err != nil {
		return nil, err
	}
	return fileplace.Place(exe, to, sum, fileplace.ModeSelf)
}

// write puts body at to with mode through a hidden temporary file in the
// same directory, renamed over to once its bytes are on disk.
func write(to string, body []byte, mode fs.FileMode) error {
	dir, base := filepath.Split(to)
	if dir == "" {
		dir = "."
	}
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

// apiServer reads objects through the Kubernetes API with a bearer token.
type apiServer struct {
	base, token string
	client      *http.Client
}

func inCluster() (*apiServer, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	token, terr := os.ReadFile(serviceAccount + "/token")
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")
	pool := x509.NewCertPool()
	if host == "" || port == "" || terr != nil || cerr != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("node-registries runs in a Pod: no Kubernetes service address or service account")
	}
	return &apiServer{base: "https://" + net.JoinHostPort(host, port), token: strings.TrimSpace(string(token)),
		client: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}, Timeout: 30 * time.Second}}, nil
}

// configMapData returns the data of ConfigMap namespace/name. A missing
// ConfigMap is an error: a region without its variables document has no
// node registry file to render. A refused token (401, 403) is transient,
// like an unreachable server: the Role or the token may not be there yet,
// and a refused read says nothing about the document.
func (a *apiServer) configMapData(ctx context.Context, namespace, name string) (map[string]string, error) {
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/configmaps/" + url.PathEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, ops.Transient(err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch c := resp.StatusCode; {
	case c == http.StatusNotFound:
		return nil, fmt.Errorf("GET %s: the ConfigMap does not exist", path)
	case c == http.StatusUnauthorized || c == http.StatusForbidden || c == http.StatusTooManyRequests || c >= 500:
		return nil, ops.Transient(fmt.Errorf("GET %s: HTTP %d", path, c))
	case c != http.StatusOK:
		return nil, fmt.Errorf("GET %s: HTTP %d", path, c)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cm); err != nil {
		return nil, ops.Transient(fmt.Errorf("GET %s: %w", path, err))
	}
	return cm.Data, nil
}
