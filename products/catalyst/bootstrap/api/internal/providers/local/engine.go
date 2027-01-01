// engine.go: the client of the machine driver, the container engine of the
// host that runs the machines. It speaks the engine's HTTP API, unversioned
// paths, over the address of the credential field runner_socket: a Unix
// socket (unix:///path) or a TCP address without TLS (tcp://host:port).

package local

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound"
)

// Kinds of the objects the module creates for a deployment, in the order
// the sweep removes them: a network or a volume in use by a machine cannot
// be removed before the machine.
const (
	kindMachines = "machines"
	kindNetworks = "networks"
	kindVolumes  = "volumes"
)

var kindSingular = map[string]string{kindMachines: "machine", kindNetworks: "network", kindVolumes: "volume"}

// requestTimeout bounds one request to the machine driver.
const requestTimeout = 60 * time.Second

// dialTimeout bounds one connection to a machine driver behind a TCP address.
const dialTimeout = 30 * time.Second

// checkSocket refuses a TCP address of the machine driver that the module must
// not get. The module's own provider dials it, not this package, so the check
// is made on the value: an IP address, because a name could mean another one by
// the time it is dialled. A Unix socket is no address in a network.
func checkSocket(ctx context.Context, addr string) error {
	u, err := url.Parse(addr)
	if err != nil || (u.Scheme != "unix" && u.Scheme != "tcp") {
		return &providers.FieldError{Field: "credentials." + credRunnerSocket, Message: "is neither unix:///path nor tcp://address:port"}
	}
	if u.Scheme == "unix" {
		return nil
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return &providers.FieldError{Field: "credentials." + credRunnerSocket, Message: "names no IP address after tcp://"}
	}
	if err := outbound.Check(ctx, ip); errors.Is(err, outbound.ErrRefused) {
		return &providers.FieldError{Field: "credentials." + credRunnerSocket, Message: "is not the address of another machine"}
	} else if err != nil {
		return err
	}
	return nil
}

// engine is one machine driver.
type engine struct {
	client *http.Client
	base   string // scheme and host of every request
}

// newEngine returns the client of the machine driver at addr.
func newEngine(addr string) (*engine, error) {
	u, err := url.Parse(addr)
	if err != nil {
		return nil, fmt.Errorf("local: runner_socket %q: %w", addr, err)
	}
	switch u.Scheme {
	case "unix":
		if u.Path == "" {
			return nil, fmt.Errorf("local: runner_socket %q names no socket path", addr)
		}
		path := u.Path
		// No keep-alive: the engine lives for one call, so an idle connection would never be reused and stay open.
		tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}}
		return &engine{client: &http.Client{Transport: tr, Timeout: requestTimeout}, base: "http://machine-driver"}, nil
	case "tcp":
		if u.Host == "" {
			return nil, fmt.Errorf("local: runner_socket %q names no host", addr)
		}
		// outbound checks the address that each connection goes to. No proxy:
		// it would be the one that is dialled and checked.
		tr := &http.Transport{DisableKeepAlives: true, DialContext: outbound.Dialer(net.Dialer{Timeout: dialTimeout}).DialContext}
		return &engine{client: &http.Client{Transport: tr, Timeout: requestTimeout}, base: "http://" + u.Host}, nil
	default:
		return nil, fmt.Errorf("local: runner_socket %q: the scheme must be unix or tcp", addr)
	}
}

// do sends one request and returns the body of a 2xx answer. An answer
// outside 2xx is an *apiError.
func (e *engine) do(ctx context.Context, method, path string, query url.Values) ([]byte, error) {
	return e.send(ctx, method, path, query, nil)
}

// send is do with a JSON body; a nil body sends none.
func (e *engine) send(ctx context.Context, method, path string, query url.Values, payload []byte) ([]byte, error) {
	target := e.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &apiError{status: resp.StatusCode, method: method, path: path, body: strings.TrimSpace(string(body))}
	}
	return body, nil
}

// apiError is an answer of the machine driver outside 2xx.
type apiError struct {
	status       int
	method, path string
	body         string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s %s: status %d: %s", e.method, e.path, e.status, e.body)
}

// ping succeeds when the machine driver answers GET /_ping with OK.
func (e *engine) ping(ctx context.Context) error {
	body, err := e.do(ctx, http.MethodGet, "/_ping", nil)
	if err != nil {
		return err
	}
	if s := strings.TrimSpace(string(body)); s != "OK" {
		return fmt.Errorf("GET /_ping answered %q, not OK", s)
	}
	return nil
}

// nameFilter is the query of a listing whose name filter is name. The
// engine matches it anywhere in a name; the callers keep only the names that
// start with it.
func nameFilter(name string, more url.Values) url.Values {
	f, _ := json.Marshal(map[string][]string{"name": {name}})
	q := url.Values{"filters": {string(f)}}
	for k, v := range more {
		q[k] = v
	}
	return q
}

// machine is one container of the machine driver.
type machine struct {
	ID       string
	Name     string            // without the leading slash
	State    string            // the engine's state: running, exited, ...
	Networks map[string]string // network name -> address
}

// containers lists every container, running or not, whose name starts with
// prefix.
func (e *engine) containers(ctx context.Context, prefix string) ([]machine, error) {
	body, err := e.do(ctx, http.MethodGet, "/containers/json", nameFilter(prefix, url.Values{"all": {"true"}}))
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID              string   `json:"Id"`
		Names           []string `json:"Names"`
		State           string   `json:"State"`
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("GET /containers/json: %w", err)
	}
	var out []machine
	for _, c := range raw {
		name := ""
		for _, n := range c.Names {
			if n = strings.TrimPrefix(n, "/"); strings.HasPrefix(n, prefix) {
				name = n
				break
			}
		}
		if name == "" {
			continue
		}
		m := machine{ID: c.ID, Name: name, State: c.State, Networks: map[string]string{}}
		for network, s := range c.NetworkSettings.Networks {
			m.Networks[network] = s.IPAddress
		}
		out = append(out, m)
	}
	return out, nil
}

// object is one object of a kind: the id the engine removes it by, and its
// name.
type object struct{ id, name string }

// leftovers holds the objects of each kind that carry a deployment's prefix.
type leftovers map[string][]object

// kinds returns the kinds in the order the sweep removes them.
func (l leftovers) kinds() []string { return []string{kindMachines, kindNetworks, kindVolumes} }

// count is the number of objects over all kinds.
func (l leftovers) count() int {
	n := 0
	for _, objs := range l {
		n += len(objs)
	}
	return n
}

// names returns the names of each kind that holds an object.
func (l leftovers) names() map[string][]string {
	out := map[string][]string{}
	for kind, objs := range l {
		for _, o := range objs {
			out[kind] = append(out[kind], o.name)
		}
	}
	return out
}

// leftovers lists the objects of a deployment: the machines (names that
// start with prefix and a dash), the machine network (named prefix) and the
// machine volumes (names that start with prefix and a dash). Each kind is
// sorted by name. Any listing that fails fails the whole call.
func (e *engine) leftovers(ctx context.Context, prefix string) (leftovers, error) {
	out := leftovers{}
	machines, err := e.containers(ctx, prefix+"-")
	if err != nil {
		return nil, err
	}
	for _, m := range machines {
		out[kindMachines] = append(out[kindMachines], object{id: m.ID, name: m.Name})
	}

	body, err := e.do(ctx, http.MethodGet, "/networks", nameFilter(prefix, nil))
	if err != nil {
		return nil, err
	}
	var nets []struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	if err := json.Unmarshal(body, &nets); err != nil {
		return nil, fmt.Errorf("GET /networks: %w", err)
	}
	for _, n := range nets {
		if n.Name == prefix {
			out[kindNetworks] = append(out[kindNetworks], object{id: n.ID, name: n.Name})
		}
	}

	body, err = e.do(ctx, http.MethodGet, "/volumes", nameFilter(prefix+"-", nil))
	if err != nil {
		return nil, err
	}
	var vols struct {
		Volumes []struct {
			Name string `json:"Name"`
		} `json:"Volumes"`
	}
	if err := json.Unmarshal(body, &vols); err != nil {
		return nil, fmt.Errorf("GET /volumes: %w", err)
	}
	for _, v := range vols.Volumes {
		if strings.HasPrefix(v.Name, prefix+"-") {
			out[kindVolumes] = append(out[kindVolumes], object{id: v.Name, name: v.Name})
		}
	}
	for _, objs := range out {
		sort.Slice(objs, func(i, j int) bool { return objs[i].name < objs[j].name })
	}
	return out, nil
}

// remove removes one object. An object that is already gone (404) counts as
// removed.
func (e *engine) remove(ctx context.Context, kind, id string) error {
	var path string
	var q url.Values
	switch kind {
	case kindMachines:
		path, q = "/containers/"+url.PathEscape(id), url.Values{"force": {"true"}, "v": {"true"}}
	case kindNetworks:
		path = "/networks/" + url.PathEscape(id)
	case kindVolumes:
		path, q = "/volumes/"+url.PathEscape(id), url.Values{"force": {"true"}}
	default:
		return fmt.Errorf("unknown kind %q", kind)
	}
	_, err := e.do(ctx, http.MethodDelete, path, q)
	var ae *apiError
	if errors.As(err, &ae) && ae.status == http.StatusNotFound {
		return nil
	}
	return err
}
