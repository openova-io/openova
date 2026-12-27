// Package nodehosts keeps a node's hosts file pointing the registry's name at
// the gateway of the node's own region (ADR-0048).
//
// A container runtime resolves with the node's resolvers, never with the
// cluster's DNS, and the public name of the registry may answer another
// region. One line of /etc/hosts per node closes that: the first load balancer
// address of the region's gateway Service, never its ClusterIP (which answers
// on a gateway node only). The line is byte for byte the one the DaemonSet
// registry-pivot of the sovereignty cutover writes, so the two agree and
// neither fights the other.
//
// It watches the one Service; nothing is polled. The API server ends a watch
// after watchSeconds and the next one begins with the object as it is, which
// also restores a line another program took out. GET /readyz answers 200 only
// while the node's file gives the name the Service's present address, GET
// /livez while watches begin (health.go).
package nodehosts

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// marker ends the managed line. The text is step registry-pivot's pin_marker
// (platform/self-sovereign-cutover, templates/04-registry-pivot-daemonset.yaml),
// held equal by platform/harbor/chart/tests/registry-pins.sh.
const marker = "# managed by bp-self-sovereign-cutover registry-pivot (#5007) — DO NOT EDIT"

const watchSeconds = 300

// Overridden by the tests.
var (
	serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"
	retryAfter     = 10 * time.Second
)

var hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

type service struct {
	Status struct {
		LoadBalancer struct {
			Ingress []struct {
				IP string `json:"ip"`
			} `json:"ingress"`
		} `json:"loadBalancer"`
	} `json:"status"`
}

// address is the first load balancer address of the Service, "" when it has
// none. The ClusterIP is never read.
func (s service) address() string {
	for _, i := range s.Status.LoadBalancer.Ingress {
		if net.ParseIP(i.IP) != nil {
			return i.IP
		}
	}
	return ""
}

// Main runs until ctx ends: sovereign-ops node-registry-pin --host <name>
// --service <namespace>/<name> [--hosts-file <path>] [--health-address <address>].
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	fs := flag.NewFlagSet("node-registry-pin", flag.ContinueOnError)
	fs.SetOutput(stderr)
	host := fs.String("host", "", "the registry's host name")
	svc := fs.String("service", "", "the region's gateway Service, <namespace>/<name>")
	file := fs.String("hosts-file", "/host/etc/hosts", "the node's hosts file")
	health := fs.String("health-address", ":8080", "where /livez and /readyz answer")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	namespace, name, ok := strings.Cut(*svc, "/")
	if fs.NArg() > 0 || !hostName.MatchString(*host) || !ok || namespace == "" || name == "" {
		return nil, errors.New("usage: sovereign-ops node-registry-pin --host <name> --service <namespace>/<name> [--hosts-file <path>] [--health-address <address>]")
	}
	st := &state{host: *host, file: *file, began: time.Now()}
	stop, err := st.serve(ctx, *health)
	if err != nil {
		return nil, err
	}
	defer stop()
	for {
		st.begin()
		err := watch(ctx, namespace, name, func(s service) error {
			ip := s.address()
			st.see(ip)
			if ip == "" {
				_, _ = fmt.Fprintf(stderr, "%s has no load balancer address: %s stays as it is\n", *svc, *file)
				return nil
			}
			changed, err := pin(*file, *host, ip)
			if changed {
				_, _ = fmt.Fprintf(stderr, "%s: %s is %s\n", *file, *host, ip)
			}
			return err
		})
		if ctx.Err() != nil {
			return []string{"stopped; the node keeps its line"}, nil
		}
		if err == nil {
			continue
		}
		_, _ = fmt.Fprintf(stderr, "%v; next try in %s\n", err, retryAfter)
		select {
		case <-ctx.Done():
		case <-time.After(retryAfter):
		}
	}
}

// pin makes "<ip> <host> <marker>" the one line of file that names host. Every
// other line stays, and a file that is right already is not written.
func pin(file, host, ip string) (bool, error) {
	old, err := os.ReadFile(file) // #nosec G304 -- the hosts file the chart mounts
	if err != nil {
		return false, err
	}
	if pinned(string(old), host, ip) {
		return false, nil
	}
	var kept []string
	for _, line := range strings.Split(strings.TrimSuffix(string(old), "\n"), "\n") {
		if !names(line, host) {
			kept = append(kept, line)
		}
	}
	body := strings.TrimPrefix(strings.Join(append(kept, ip+" "+host+" "+marker), "\n")+"\n", "\n")
	f, err := os.OpenFile(file, os.O_WRONLY, 0) // #nosec G304 -- as above
	if err != nil {
		return false, err
	}
	err = overwrite(f, body)
	return err == nil, errors.Join(err, f.Close())
}

// overwrite makes body the whole text of f, in place: the hosts file is a bind
// mount of a single file, and a rename would leave the node's own copy
// untouched. The text goes over the old one in one write and only then is a
// longer old end cut off, so at no moment is the file empty.
func overwrite(f *os.File, body string) error {
	if _, err := f.WriteString(body); err != nil {
		return err
	}
	if err := f.Truncate(int64(len(body))); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != int64(len(body)) {
		return fmt.Errorf("%s holds %d bytes after a write of %d", f.Name(), info.Size(), len(body))
	}
	return nil
}

// pinned says whether text names host on one line only, the managed one with
// address ip.
func pinned(text, host, ip string) bool {
	var found []string
	for _, line := range strings.Split(text, "\n") {
		if names(line, host) {
			found = append(found, line)
		}
	}
	return len(found) == 1 && found[0] == ip+" "+host+" "+marker
}

// names says whether a line of a hosts file gives host an address.
func names(line, host string) bool {
	entry, _, _ := strings.Cut(line, "#")
	fields := strings.Fields(entry)
	for i := 1; i < len(fields); i++ {
		if strings.EqualFold(fields[i], host) {
			return true
		}
	}
	return false
}

// watch calls each with the Service as it is and after every change of it,
// until the API server ends the watch (nil) or something fails.
func watch(ctx context.Context, namespace, name string, each func(service) error) error {
	client, base, token, err := inCluster()
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, (watchSeconds+30)*time.Second)
	defer cancel()
	query := url.Values{"watch": {"1"}, "timeoutSeconds": {fmt.Sprint(watchSeconds)}, "fieldSelector": {"metadata.name=" + name}}
	target := base + "/api/v1/namespaces/" + url.PathEscape(namespace) + "/services?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("watch of Service %s/%s: HTTP %d", namespace, name, resp.StatusCode)
	}
	for events := json.NewDecoder(resp.Body); ; {
		var event struct {
			Type   string          `json:"type"`
			Object json.RawMessage `json:"object"`
		}
		if err := events.Decode(&event); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("watch of Service %s/%s: %w", namespace, name, err)
		}
		switch event.Type {
		case "ADDED", "MODIFIED":
			var s service
			if err := json.Unmarshal(event.Object, &s); err != nil {
				return err
			}
			if err := each(s); err != nil {
				return err
			}
		case "DELETED":
			if err := each(service{}); err != nil {
				return err
			}
		case "ERROR":
			return fmt.Errorf("watch of Service %s/%s ended: %s", namespace, name, event.Object)
		}
	}
}

// inCluster returns a client of the cluster's API server with the Pod's
// service account. The token is read anew for each watch: it rotates.
func inCluster() (*http.Client, string, string, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	token, terr := os.ReadFile(serviceAccount + "/token") // #nosec G304 -- the Pod's own token
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")   // #nosec G304 -- the cluster's CA
	pool := x509.NewCertPool()
	if host == "" || port == "" || terr != nil || cerr != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, "", "", errors.New("node-registry-pin runs in a Pod: no Kubernetes service address or service account")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return &http.Client{Transport: transport}, "https://" + net.JoinHostPort(host, port), strings.TrimSpace(string(token)), nil
}
