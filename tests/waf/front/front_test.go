// Package front runs the front listener of the Composition waf-coraza with the
// released Coraza filter in a real Envoy, the version of the platform's
// cilium-envoy, and sends it what clients send: uploads far over the body
// limit, attacks, the hosts of every zone, HTTP/1.1 and HTTP/2 (ADR-0038).
//
// The listeners are made from the Composition file and from the rendered
// ConfigMap sovereign-tls-vars, by the Crossplane function the kit installs, so
// what runs here is what an installation gets.
// Three things are the test's own: the ports, the route table (an installation
// takes it from the Gateway), and the server the certificates come from.
//
// front-files.sh, run by TestMain, fetches the released files, builds the
// function and renders the rest. Without them the test fails, never skips: a skipped proof would
// read as a passing one.
package front

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"math/big"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	fqdn    = "sov.example.test"
	poolOne = "pool-one.test"
	poolTwo = "pool-two.test"
	limitKb = 128
	attack  = "/search?q=%3Cscript%3Ealert(1)%3C/script%3E"
	// attackBody is the same attack as a form.
	attackBody = "q=%3Cscript%3Ealert(1)%3C/script%3E"
	service    = "/mesh.Signal/"
)

// files is the folder front-files.sh wrote.
var files string

func input(name string) string { return filepath.Join(files, name) }

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "waf-front-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	files = dir
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "bash", "front-files.sh", dir).CombinedOutput(); err != nil { //nolint:gosec // G204: the script beside this file
		fmt.Fprintf(os.Stderr, "front-files.sh: %v\n%s", err, out)
		return 1
	}
	return m.Run()
}

// firewall is the object of these tests: detect for every host, but the hosts
// named block, and the hosts named upload pass their request bodies.
func firewall() object {
	n := func(i int) json.Number { return json.Number(fmt.Sprint(i)) }
	return object{
		"apiVersion": "compose.openova.io/v1alpha1", "kind": "WebApplicationFirewall",
		"metadata": object{"name": "front", "namespace": "kube-system"},
		"spec": object{
			"gatewayRef": object{"name": "cilium-gateway"}, "mode": "detect", "level": n(1),
			"ruleSet": object{"version": "4.14.0"}, "failureMode": "closed", "requestBodyLimitKb": n(limitKb),
			"hostOverrides": []any{
				object{"host": "block." + fqdn, "mode": "block"},
				object{"host": "upload-block." + fqdn, "mode": "block", "requestBody": "pass"},
				object{"host": "upload-detect." + fqdn, "requestBody": "pass"},
				object{"host": "inspect-block." + fqdn, "mode": "block", "requestBody": "inspect"},
				object{"host": "mesh." + fqdn, "mode": "block"},
			},
			// The path of a gRPC service on a host in mode block.
			"exclusions": []any{object{"id": "mesh", "host": "mesh." + fqdn, "pathPrefix": service, "ruleIds": []any{n(920420)}}},
		},
	}
}

// secrets answers Envoy's REST secret discovery with the certificates it has.
type secrets struct {
	mu    sync.Mutex
	certs map[string][2]string
}

func (s *secrets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ResourceNames []string `json:"resource_names"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.mu.Lock()
	defer s.mu.Unlock()
	res := []any{}
	for _, n := range req.ResourceNames {
		if c, ok := s.certs[n]; ok {
			res = append(res, object{"@type": "type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.Secret", "name": n,
				"tls_certificate": object{"certificate_chain": object{"inline_string": c[0]}, "private_key": object{"inline_string": c[1]}}})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(object{"version_info": fmt.Sprint(len(res)), "resources": res,
		"type_url": "type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.Secret"})
}

// certificate is a self-signed one for *.<zone> and <zone>, as the platform's
// wildcard certificates.
func certificate(t *testing.T, zone string) [2]string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: zone},
		DNSNames: []string{"*." + zone, zone}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	k, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return [2]string{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k}))}
}

// freePort is a port nobody listens on, below those the system gives to
// outgoing connections: one of these could take it before Envoy does.
func freePort(t *testing.T) int {
	t.Helper()
	for range 100 {
		port := 20000 + mathrand.IntN(9000) //nolint:gosec // G404: a port number, no secret
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			_ = l.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

// logs is Envoy's own output, safe to read while Envoy writes it.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logs) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

type front struct {
	https, http int
	log         *logs
}

func cluster(name, addr string) object {
	host, port, _ := net.SplitHostPort(addr)
	return object{"name": name, "type": "STATIC", "load_assignment": object{"cluster_name": name, "endpoints": []any{object{"lb_endpoints": []any{object{
		"endpoint": object{"address": object{"socket_address": object{"address": host, "port_value": json.Number(port)}}}}}}}}}
}

// start runs Envoy with the two composed listeners. missing names certificates
// the installation does not have yet. change edits the directive list first.
func start(t *testing.T, waf object, missing map[string]bool, change func([]any)) *front {
	t.Helper()
	return startWith(t, waf, missing, func(l object) {
		if change == nil {
			return
		}
		editRules(t, l, change)
	})
}

// editRules changes the directive list of the listener l.
func editRules(t *testing.T, l object, change func([]any)) {
	t.Helper()
	at := "filterChains[0].filters[0].typedConfig.httpFilters[1].typedConfig.config.configuration.value"
	value, _ := get(l, at)
	coraza := decode(t, value.(string)).(object)
	directives, _ := get(coraza, "directives_map.default")
	change(directives.([]any))
	b, _ := json.Marshal(coraza)
	set(t, l, at, string(b))
}

// startWith is start with an edit of each listener as the function made it.
func startWith(t *testing.T, waf object, missing map[string]bool, edit func(object)) *front {
	t.Helper()
	f, cfg := prepare(t, waf, missing, edit)
	if err := launch(t, f, cfg, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	return f
}

// prepare makes the configuration of one Envoy with the two composed listeners,
// their certificates and the server behind them.
func prepare(t *testing.T, waf object, missing map[string]bool, edit func(object)) (*front, object) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, service) {
			echo(w, r)
			return
		}
		if longLived(w, r) {
			return
		}
		n, _ := io.Copy(io.Discard, r.Body)
		w.Header().Set("X-Backend-Host", r.Host)
		_, _ = fmt.Fprintf(w, "read %d", n)
	}))
	t.Cleanup(backend.Close)
	sds := &secrets{certs: map[string][2]string{}}
	for zone, secret := range map[string]string{fqdn: "sov-example-test", poolOne: "pool-one-test", poolTwo: "pool-two-test"} {
		if !missing[zone] {
			sds.certs["cilium-secrets/kube-system-sovereign-wildcard-tls-"+secret] = certificate(t, zone)
		}
	}
	if !missing[organization] {
		sds.certs[organizationCert] = certificate(t, organization)
	}
	sdsServer := httptest.NewServer(sds)
	t.Cleanup(sdsServer.Close)

	f := &front{https: freePort(t), http: freePort(t), log: &logs{}}
	listeners := composeAll(t, waf)
	clusters := []any{cluster("backend", backend.Listener.Addr().String()), cluster("certificates", sdsServer.Listener.Addr().String())}
	var static []any
	for name, port := range map[string]int{"front-https": f.https, "front-http": f.http} {
		l := listeners[name][0].(object)
		for _, raw := range listeners[name][1:] {
			extra := raw.(object)
			delete(extra, "@type")
			clusters = append(clusters, extra)
		}
		edit(l)
		set(t, l, "address.socketAddress", object{"address": "127.0.0.1", "portValue": port})
		for _, raw := range list(l, "filterChains") {
			chain := raw.(object)
			cfg, _ := get(chain, "filters[0].typedConfig")
			hcm := cfg.(object)
			if _, routed := hcm["rds"]; !routed {
				continue // the chain that hands the bytes on
			}
			delete(hcm, "rds")
			hcm["routeConfig"] = object{"name": name, "virtualHosts": []any{object{"name": "all", "domains": []any{"*"},
				"routes": []any{object{"match": object{"prefix": "/"}, "route": object{"cluster": "backend", "timeout": "60s"}}}}}}
			set(t, hcm, "httpFilters[1].typedConfig.config.vmConfig.code.local.filename", input("filter.wasm"))
			certs, ok := get(chain, "transportSocket.typedConfig.commonTlsContext.tlsCertificateSdsSecretConfigs")
			if !ok {
				continue
			}
			for _, c := range certs.([]any) {
				c.(object)["sdsConfig"] = object{"resourceApiVersion": "V3", "initialFetchTimeout": "3s", "apiConfigSource": object{"apiType": "REST",
					"transportApiVersion": "V3", "clusterNames": []any{"certificates"}, "refreshDelay": "1s", "requestTimeout": "1s"}}
			}
		}
		delete(l, "@type")
		static = append(static, l)
	}
	return f, object{
		"node":             object{"id": "front-test", "cluster": "front-test"},
		"static_resources": object{"listeners": static, "clusters": clusters},
	}
}

// launch starts Envoy with cfg and waits until the front answers on its plain
// port; it is an error when it does not.
func launch(t *testing.T, f *front, cfg object, within time.Duration) error {
	t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "envoy.json")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, input("envoy"), "-c", file, "--use-dynamic-base-id", "--concurrency", "2", "--log-level", "warning") //nolint:gosec // G204: the program front-files.sh fetched and checked
	cmd.Stdout, cmd.Stderr = f.log, f.log
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { cancel(); <-exited })
	for end := time.Now().Add(within); time.Now().Before(end); {
		select {
		case <-exited:
			return fmt.Errorf("Envoy ended at its start: %s", tail(f.log.String()))
		case <-time.After(200 * time.Millisecond):
		}
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", f.http)); err == nil {
			_ = c.Close()
			return nil
		}
	}
	return fmt.Errorf("Envoy did not start: %s", tail(f.log.String()))
}

func tail(s string) string {
	if len(s) > 6000 {
		return s[len(s)-6000:]
	}
	return s
}

type request struct {
	method, scheme, host, path string
	header                     map[string]string
	body                       string
	unsized, h2                bool
}

type answer struct {
	code  int
	proto string
	names []string
	body  string
}

// send makes one request through the front. An unsized body has no
// Content-Length, as a chunked upload.
func (f *front) send(t *testing.T, r request) (answer, error) {
	t.Helper()
	port, scheme := f.https, r.scheme
	if scheme == "" {
		scheme = "https"
	}
	if scheme == "http" {
		port = f.http
	}
	alpn := []string{"http/1.1"}
	if r.h2 {
		alpn = []string{"h2", "http/1.1"}
	}
	tr := &http.Transport{ForceAttemptHTTP2: r.h2, DisableKeepAlives: !r.h2, DisableCompression: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: alpn}} //nolint:gosec // G402: the test reads the certificate the front picks
	defer tr.CloseIdleConnections()
	var body io.Reader
	if r.body != "" {
		body = strings.NewReader(r.body)
		if r.unsized {
			body = io.MultiReader(body)
		}
	}
	req, err := http.NewRequestWithContext(context.Background(), r.method, scheme+"://"+r.host+r.path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "front-test/1.0")
	req.Header.Set("Accept", "*/*")
	for k, v := range r.header {
		req.Header.Set(k, v)
	}
	res, err := (&http.Client{Transport: tr, Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return answer{}, err
	}
	a := answer{code: res.StatusCode, proto: res.Proto, body: string(b)}
	if res.TLS != nil {
		a.names = res.TLS.PeerCertificates[0].DNSNames
	}
	return a, nil
}

// want fails the test unless the front answers code, and the backend read all
// of the body where the request got through.
func (f *front) want(t *testing.T, code int, r request) {
	t.Helper()
	a, err := f.send(t, r)
	what := fmt.Sprintf("%s %s%s type=%q unsized=%v h2=%v", r.method, r.host, r.path, r.header["Content-Type"], r.unsized, r.h2)
	if err != nil {
		t.Errorf("%s: %v", what, err)
		return
	}
	if a.code != code {
		t.Errorf("%s: %d, want %d; the rules that spoke: %v", what, a.code, code, f.rules())
		return
	}
	if code == http.StatusOK && r.method != http.MethodHead && a.body != fmt.Sprintf("read %d", len(r.body)) {
		t.Errorf("%s: the backend answered %q, it was sent %d", what, a.body, len(r.body))
	}
}

var ruleID = regexp.MustCompile(`\[id "([0-9]+)"\]`)

// rules are the identities of the rules in Envoy's output, each once.
func (f *front) rules() []string {
	var out []string
	for _, m := range ruleID.FindAllStringSubmatch(f.log.String(), -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// uploads are what a container client, git, git's large file extension and an
// object store client send; the bodies marked big are 64 times the limit.
func uploads() []request {
	big := strings.Repeat("a", 64*limitKb<<10)
	digest := "sha256:" + strings.Repeat("0a", 32)
	oci := map[string]string{"User-Agent": "containerd/2.1.0", "Authorization": "Bearer abc"}
	git := map[string]string{"User-Agent": "git/2.51.0", "Authorization": "Basic YTpi", "Git-Protocol": "version=2"}
	object := map[string]string{"User-Agent": "aws-cli/2.30.0", "X-Amz-Date": "20260101T000000Z", "X-Amz-Content-Sha256": "STREAMING-AWS4-HMAC-SHA256-PAYLOAD",
		"Authorization": "AWS4-HMAC-SHA256 Credential=a/20260101/r/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + strings.Repeat("0a", 32)}
	with := func(base map[string]string, kv ...string) map[string]string {
		out := maps.Clone(base)
		for i := 0; i < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}
	return []request{
		{method: "POST", path: "/v2/team/app/blobs/uploads/", header: oci},
		{method: "PATCH", path: "/v2/team/app/blobs/uploads/5a1f", header: with(oci, "Content-Type", "application/octet-stream"), body: big},
		{method: "PUT", path: "/v2/team/app/blobs/uploads/5a1f?digest=" + url.QueryEscape(digest), header: with(oci, "Content-Type", "application/octet-stream")},
		{method: "PUT", path: "/v2/team/app/manifests/1.0.0", header: with(oci, "Content-Type", "application/vnd.oci.image.manifest.v1+json"), body: `{"schemaVersion":2}`},
		{method: "HEAD", path: "/v2/team/app/blobs/" + digest, header: oci},
		{method: "DELETE", path: "/v2/team/app/manifests/" + digest, header: oci},
		{method: "GET", path: "/team/app.git/info/refs?service=git-receive-pack", header: git},
		{method: "POST", path: "/team/app.git/git-upload-pack", header: with(git, "Content-Type", "application/x-git-upload-pack-request"), body: "0014command=ls-refs\n0000"},
		{method: "POST", path: "/team/app.git/git-receive-pack", header: with(git, "Content-Type", "application/x-git-receive-pack-request"), body: big},
		{method: "POST", path: "/team/app.git/info/lfs/objects/batch", header: with(git, "Content-Type", "application/vnd.git-lfs+json", "Accept", "application/vnd.git-lfs+json"), body: `{"operation":"upload"}`},
		{method: "PUT", path: "/team/app.git/info/lfs/objects/" + strings.Repeat("0a", 32) + "/8388608", header: with(git, "Content-Type", "application/octet-stream"), body: big},
		{method: "PUT", path: "/bucket/backup/base.tar", header: with(object, "Content-Type", "binary/octet-stream"), body: big},
		{method: "POST", path: "/bucket/backup/base.tar?uploads=", header: object},
		{method: "PUT", path: "/bucket/backup/base.tar?partNumber=1&uploadId=2~abc", header: object, body: big},
		{method: "POST", path: "/bucket/backup/base.tar?uploadId=2~abc", header: with(object, "Content-Type", "application/xml"), body: "<CompleteMultipartUpload/>"},
		{method: "DELETE", path: "/bucket/backup/base.tar", header: object},
		{method: "POST", path: "/form", header: map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, body: big},
		{method: "POST", path: "/api", header: map[string]string{"Content-Type": "application/json"}, body: big},
	}
}

// everyWay calls do for r over HTTP/1.1 and HTTP/2, with and without a length.
func everyWay(r request, do func(request)) {
	for _, h2 := range []bool{false, true} {
		for _, unsized := range []bool{false, true} {
			if r.h2, r.unsized = h2, unsized; !unsized || r.body != "" {
				do(r)
			}
		}
	}
}

// TestUploadsPassWhereBodiesPass: requestBody pass lets each upload through
// whole, in mode detect and in mode block.
func TestUploadsPassWhereBodiesPass(t *testing.T) {
	f := start(t, firewall(), nil, nil)
	for _, host := range []string{"upload-detect.", "upload-block."} {
		for _, r := range uploads() {
			r.host = host + fqdn
			everyWay(r, func(r request) { f.want(t, http.StatusOK, r) })
		}
		f.want(t, http.StatusOK, request{method: "POST", scheme: "http", host: host + fqdn, path: "/plain", body: strings.Repeat("a", 64*limitKb<<10)})
	}
}

// TestABodyOverTheLimitIsRefusedWhereBodiesAreRead: in both modes, also in
// detect, the answer to a body over requestBodyLimitKb is 413.
func TestABodyOverTheLimitIsRefusedWhereBodiesAreRead(t *testing.T) {
	f := start(t, firewall(), nil, nil)
	for _, host := range []string{"any.", "block.", "inspect-block."} {
		r := request{method: "POST", host: host + fqdn, path: "/api", header: map[string]string{"Content-Type": "application/json"}}
		r.body = strings.Repeat("a", 64*limitKb<<10)
		everyWay(r, func(r request) { f.want(t, http.StatusRequestEntityTooLarge, r) })
		r.header, r.body = map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, strings.Repeat("a", (limitKb-1)<<10)
		everyWay(r, func(r request) { f.want(t, http.StatusOK, r) })
	}
}

// TestAttacksOnAnUploadHost: a host whose bodies pass keeps every rule on the
// address and the headers; only what is in the body is not read.
func TestAttacksOnAnUploadHost(t *testing.T) {
	f := start(t, firewall(), nil, nil)
	block, detect := "upload-block."+fqdn, "upload-detect."+fqdn
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	for _, path := range []string{attack, "/.env", "/.git/config", "/team/app.git/config", "/a?f=../../../../etc/passwd"} {
		f.want(t, http.StatusForbidden, request{method: "GET", host: block, path: path, h2: true})
		f.want(t, http.StatusOK, request{method: "GET", host: detect, path: path, h2: true})
	}
	f.want(t, http.StatusForbidden, request{method: "GET", scheme: "http", host: block, path: attack})
	f.want(t, http.StatusForbidden, request{method: "POST", host: strings.ToUpper(block), path: attack, body: "a", header: form})
	f.want(t, http.StatusOK, request{method: "POST", host: block, path: "/f", body: attackBody, header: form})
	f.want(t, http.StatusForbidden, request{method: "POST", host: "block." + fqdn, path: "/f", body: attackBody, header: form})
	f.want(t, http.StatusForbidden, request{method: "POST", host: "inspect-block." + fqdn, path: "/f", body: attackBody, header: form})
	f.want(t, http.StatusOK, request{method: "POST", host: "any." + fqdn, path: "/f", body: attackBody, header: form})
	if !slices.Contains(f.rules(), "941100") {
		t.Errorf("mode detect left no line of rule 941100 in the log: %v", f.rules())
	}
}

// TestTheDirectiveIsNotTheWay is why the definition has a field per host and
// no SecRequestBodyLimitAction ProcessPartial: with it an attack behind
// padding over the limit gets through on every host in mode block, where the
// composed rules refuse the request.
func TestTheDirectiveIsNotTheWay(t *testing.T) {
	r := request{method: "POST", host: "block." + fqdn, path: "/f", h2: true, header: map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
		body: "p=" + strings.Repeat("a", 2*limitKb<<10) + "&" + attackBody}
	start(t, firewall(), nil, nil).want(t, http.StatusRequestEntityTooLarge, r)
	partial := func(d []any) {
		for i, line := range d {
			if line == "SecResponseBodyAccess Off" {
				d[i] = "SecResponseBodyAccess Off\nSecRequestBodyLimitAction ProcessPartial"
				return
			}
		}
		t.Fatal("no place for the directive")
	}
	start(t, firewall(), nil, partial).want(t, http.StatusOK, r)
}

// TestEveryZoneIsServed: the front answers for the Sovereign's zone and for
// each Organization zone with that zone's certificate, in HTTP/2 and in
// HTTP/1.1, and a zone whose certificate is not issued yet stops no other.
func TestEveryZoneIsServed(t *testing.T) {
	for _, missing := range []map[string]bool{nil, {poolTwo: true}} {
		f := start(t, firewall(), missing, nil)
		for zone, hosts := range map[string][]string{fqdn: {"console." + fqdn, fqdn}, poolOne: {"shop." + poolOne}, poolTwo: {"shop." + poolTwo}} {
			if missing[zone] {
				continue
			}
			for _, host := range hosts {
				for _, h2 := range []bool{false, true} {
					a, err := f.send(t, request{method: "GET", host: host, path: "/", h2: h2})
					proto := map[bool]string{false: "HTTP/1.1", true: "HTTP/2.0"}[h2]
					if err != nil || a.code != http.StatusOK || a.proto != proto || !slices.Contains(a.names, zone) {
						t.Errorf("missing %v, %s h2=%v: %d %s certificate %v, %v", missing, host, h2, a.code, a.proto, a.names, err)
					}
				}
			}
		}
		if a, err := f.send(t, request{method: "GET", host: "shop.elsewhere.test", path: "/"}); err == nil {
			t.Errorf("a host of no zone got %d with certificate %v", a.code, a.names)
		}
	}
}
