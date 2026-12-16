package kinds

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// webEnv is env with the image of the browser, which only kind web needs.
var webEnv = func() Env {
	e := env
	e.Images = maps.Clone(env.Images)
	e.Images["browser"] = "r/access-browser@sha256:ee"
	return e
}()

func webTarget(w accessv1.WebTarget) *accessv1.AccessTarget {
	return &accessv1.AccessTarget{ObjectMeta: metav1.ObjectMeta{Name: "app1", Namespace: "acme"},
		Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindWeb, Web: &w}}
}

// browserArgs writes the command and the arguments of the container browser of
// the plan of an address and its allowed hosts, one per line: the workflow
// build-access-session-agent starts the image access-browser with them, so its
// smoke step runs the plan's arguments and holds no copy of them.
func browserArgs(w io.Writer, address string, hosts []string, f *accessv1.WebSignIn) error {
	p, err := (web{}).Plan(webTarget(accessv1.WebTarget{URL: address, AllowedHosts: hosts, SignIn: f}), sshSession(""), HostPod{}, webEnv)
	if err != nil {
		return err
	}
	c := p.Extra[0]
	for _, a := range slices.Concat(c.Command, c.Args) {
		if _, err := fmt.Fprintln(w, a); err != nil {
			return err
		}
	}
	return nil
}

// The values the image job's fill proof signs in with: the page of proofPage
// takes these two alone, and the agent's webfill package holds the same two
// (TestProof): keep the two in step.
const (
	proofName   = `fill-"user"`
	proofSecond = `p'w</b>`
)

// proofPage writes the two values of the fill proof to the folder dir, as the
// files username and password, and returns the argument list args with the
// target's address replaced by a page of one form: the fields #u and #p and
// the button #s, which removes the form only when the two fields hold the two
// values. The image job starts the browser with this list, so its fill lands
// only when the values arrived in the page as they are.
func proofPage(dir, address string, args []byte) ([]byte, error) {
	name, err := json.Marshal(proofName)
	if err != nil {
		return nil, err
	}
	second, err := json.Marshal(proofSecond)
	if err != nil {
		return nil, err
	}
	page := `<!doctype html><title>sign-in</title>` +
		`<form id="f"><input id="u"><input id="p" type="password"><button id="s" type="button">Sign in</button></form>` +
		`<script>document.getElementById("s").addEventListener("click", function () {` +
		` if (document.getElementById("u").value === ` + string(name) + ` && document.getElementById("p").value === ` + string(second) + `) {` +
		` document.getElementById("f").remove(); const ok = document.createElement("p"); ok.id = "ok"; ok.textContent = "signed in"; document.body.append(ok); } });</script>`
	lines := strings.Split(strings.TrimSuffix(string(args), "\n"), "\n")
	i := slices.Index(lines, address)
	if i < 0 {
		return nil, fmt.Errorf("the arguments do not hold the address %s", address)
	}
	lines[i] = "data:text/html;charset=utf-8," + url.PathEscape(page)
	for file, v := range map[string]string{"username": proofName, "password": proofSecond} {
		err := os.WriteFile(filepath.Join(dir, file), []byte(v+"\n"), 0o644) // #nosec G306 -- the proof's two test values, read by the test binary as the browser's user, another uid than the job's
		if err != nil {
			return nil, err
		}
	}
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}

// TestProofPage: the page takes the two values as data of its script, and the
// address of the target is gone from the list.
func TestProofPage(t *testing.T) {
	dir := t.TempDir()
	args := []byte("/usr/bin/xinit\nhttps://app.acme.example/start\n--\n")
	got, err := proofPage(dir, "https://app.acme.example/start", args)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(lines) != 3 || lines[0] != "/usr/bin/xinit" || lines[2] != "--" || !strings.HasPrefix(lines[1], "data:text/html;charset=utf-8,") {
		t.Fatalf("the list = %q", lines)
	}
	page, err := url.PathUnescape(strings.TrimPrefix(lines[1], "data:text/html;charset=utf-8,"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`=== "fill-\"user\""`, `=== "p'w\u003c/b\u003e"`, `id="u"`, `id="p"`, `id="s"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not hold %s:\n%s", want, page)
		}
	}
	if strings.Contains(lines[1], "#") || strings.Contains(page, proofSecond) {
		t.Errorf("the page splices a value into its markup or holds a fragment: %s", lines[1])
	}
	for file, want := range map[string]string{"username": proofName, "password": proofSecond} {
		if b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, file))); err != nil || string(b) != want+"\n" {
			t.Errorf("the file %s = %q, %v", file, b, err)
		}
	}
	if _, err := proofPage(dir, "https://other.example/", args); err == nil {
		t.Error("a list without the address passed")
	}
}

// TestBrowserArgs holds the printed list equal to the plan's command and
// arguments. With ACCESS_WEB_ARGS set it prints the list of the address
// ACCESS_WEB_URL and the comma-separated hosts ACCESS_WEB_HOSTS to that file,
// which the workflow's smoke step passes to the browser; with ACCESS_WEB_SIGNIN
// set too, the list of a target with the sign-in signIn, which the fill proof
// runs, and with ACCESS_WEB_PROOF the folder of proofPage, whose page replaces
// the address.
func TestBrowserArgs(t *testing.T) {
	address, hosts, out := "https://app.acme.example/start", []string{"app.acme.example", "cdn.acme.example"}, os.Getenv("ACCESS_WEB_ARGS")
	f := signIn()
	if out != "" {
		address, hosts = os.Getenv("ACCESS_WEB_URL"), strings.Split(os.Getenv("ACCESS_WEB_HOSTS"), ",")
		if os.Getenv("ACCESS_WEB_SIGNIN") == "" {
			f = nil
		}
	}
	var b bytes.Buffer
	if err := browserArgs(&b, address, hosts, f); err != nil {
		t.Fatal(err)
	}
	p, err := (web{}).Plan(webTarget(accessv1.WebTarget{URL: address, AllowedHosts: hosts, SignIn: f}), sshSession(""), HostPod{}, webEnv)
	if err != nil || len(p.Extra) != 1 {
		t.Fatalf("the plan: %v, %d extra containers", err, len(p.Extra))
	}
	want := slices.Concat(p.Extra[0].Command, p.Extra[0].Args)
	if got := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n"); !slices.Equal(got, want) || got[0] != "/usr/bin/xinit" {
		t.Fatalf("printed\n%q\nthe plan's\n%q", got, want)
	}
	if out != "" {
		data := b.Bytes()
		if dir := os.Getenv("ACCESS_WEB_PROOF"); dir != "" {
			if data, err = proofPage(dir, address, data); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(out, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// webHosts is n distinct hosts, the first of them app.acme.example.
func webHosts(n int) []string {
	out := []string{"app.acme.example"}
	for i := 1; i < n; i++ {
		out = append(out, fmt.Sprintf("h%02d.acme.example", i))
	}
	return out
}

// TestWebValidate: each rule of the web block alone, and their combinations,
// name exactly the fields they break.
func TestWebValidate(t *testing.T) {
	ok := accessv1.WebTarget{URL: "https://app.acme.example/login", AllowedHosts: []string{"app.acme.example", "sso.acme.example"}}
	cases := []struct {
		name string
		edit func(*accessv1.WebTarget)
		want []string // the fields in error, in order
	}{
		{"a page on the first of two hosts", func(*accessv1.WebTarget) {}, nil},
		{"a page on the second host, a host with digits", func(w *accessv1.WebTarget) {
			w.URL, w.AllowedHosts[1] = "https://sso2.acme.example", "sso2.acme.example"
		}, nil},
		{"a query and a fragment", func(w *accessv1.WebTarget) { w.URL = "https://app.acme.example/?next=/a&b=1#top" }, nil},
		{"a fragment straight after the host", func(w *accessv1.WebTarget) { w.URL = "https://app.acme.example#top" }, nil},
		{"a query straight after the host", func(w *accessv1.WebTarget) { w.URL = "https://app.acme.example?a=b" }, nil},
		{"escapes in either case", func(w *accessv1.WebTarget) { w.URL = "https://app.acme.example/a%2Fb%2f?q=%41#%7e" }, nil},
		{"sixteen hosts", func(w *accessv1.WebTarget) { w.AllowedHosts = webHosts(16) }, nil},
		{"an address of 2048 characters", func(w *accessv1.WebTarget) {
			w.URL = "https://app.acme.example/" + strings.Repeat("a", 2048-len("https://app.acme.example/"))
		}, nil},
		{"no address", func(w *accessv1.WebTarget) { w.URL = "" }, []string{"spec.web.url"}},
		{"an http address", func(w *accessv1.WebTarget) { w.URL = "http://app.acme.example/" }, []string{"spec.web.url"}},
		{"an address with a port", func(w *accessv1.WebTarget) { w.URL = "https://app.acme.example:8443/" }, []string{"spec.web.url"}},
		{"an address with a user", func(w *accessv1.WebTarget) { w.URL = "https://jane@app.acme.example/" }, []string{"spec.web.url"}},
		{"an address on an IP address", func(w *accessv1.WebTarget) { w.URL = "https://192.0.2.1/" }, []string{"spec.web.url"}},
		{"an address with an upper-case host", func(w *accessv1.WebTarget) { w.URL = "https://App.acme.example/" }, []string{"spec.web.url"}},
		{"an address with a backslash", func(w *accessv1.WebTarget) { w.URL = `https://app.acme.example\@evil.example/` }, []string{"spec.web.url"}},
		{"an address with a space", func(w *accessv1.WebTarget) { w.URL = "https://app.acme.example/a b" }, []string{"spec.web.url"}},
		{"an address with a broken escape", func(w *accessv1.WebTarget) { w.URL = "https://app.acme.example/%zz" }, []string{"spec.web.url"}},
		{"a broken escape in the query", func(w *accessv1.WebTarget) { w.URL = "https://app.acme.example/?a=%zz" }, []string{"spec.web.url"}},
		{"a broken escape in the fragment", func(w *accessv1.WebTarget) { w.URL = "https://app.acme.example/a#%zz" }, []string{"spec.web.url"}},
		{"an escape of one hex digit", func(w *accessv1.WebTarget) { w.URL = "https://app.acme.example/a%2" }, []string{"spec.web.url"}},
		{"a fragment after a host off the allowed", func(w *accessv1.WebTarget) { w.URL = "https://evil.example#x" }, []string{"spec.web.url"}},
		{"a query after a host off the allowed", func(w *accessv1.WebTarget) { w.URL = "https://evil.example?x" }, []string{"spec.web.url"}},
		{"an address of 2049 characters", func(w *accessv1.WebTarget) {
			w.URL = "https://app.acme.example/" + strings.Repeat("a", 2049-len("https://app.acme.example/"))
		}, []string{"spec.web.url"}},
		{"an address off the allowed hosts", func(w *accessv1.WebTarget) { w.URL = "https://evil.example/" }, []string{"spec.web.url"}},
		{"an address on a sub-domain of an allowed host", func(w *accessv1.WebTarget) { w.URL = "https://x.app.acme.example/" }, []string{"spec.web.url"}},
		{"no host", func(w *accessv1.WebTarget) { w.AllowedHosts = nil }, []string{"spec.web.allowedHosts", "spec.web.url"}},
		{"seventeen hosts", func(w *accessv1.WebTarget) { w.AllowedHosts = webHosts(17) }, []string{"spec.web.allowedHosts"}},
		{"an upper-case host", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "SSO.acme.example" }, []string{"spec.web.allowedHosts[1]"}},
		{"a host with a port", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "sso.acme.example:443" }, []string{"spec.web.allowedHosts[1]"}},
		{"a wildcard host", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "*.acme.example" }, []string{"spec.web.allowedHosts[1]"}},
		{"a host of one label", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "localhost" }, []string{"spec.web.allowedHosts[1]"}},
		{"an IP address as a host", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "10.0.0.1" }, []string{"spec.web.allowedHosts[1]"}},
		{"a host of 253 characters", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = strings.Repeat("a.", 125) + "abc" }, nil},
		{"a host of 254 characters", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = strings.Repeat("a.", 126) + "ab" }, []string{"spec.web.allowedHosts[1]"}},
		{"a host twice", func(w *accessv1.WebTarget) {
			w.AllowedHosts = []string{"app.acme.example", "sso.acme.example", "app.acme.example"}
		}, []string{"spec.web.allowedHosts[2]"}},
		// A host of the cluster is a Service of the target's own namespace, by
		// the object's namespace (acme), and nothing else of the cluster.
		{"a page on a Service of the target's namespace", func(w *accessv1.WebTarget) {
			w.URL, w.AllowedHosts[1] = "https://site.acme.svc/", "site.acme.svc"
		}, nil},
		{"a Service of the target's namespace by its full name", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "site.acme.svc.cluster.local" }, nil},
		{"a Service of another namespace", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "openbao.openbao.svc" }, []string{"spec.web.allowedHosts[1]"}},
		{"a Service of another namespace by its full name", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "api.default.svc.cluster.local" }, []string{"spec.web.allowedHosts[1]"}},
		{"a page on a Service of another namespace", func(w *accessv1.WebTarget) {
			w.URL, w.AllowedHosts[1] = "https://site.other.svc/", "site.other.svc"
		}, []string{"spec.web.allowedHosts[1]"}},
		{"a pod's name", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "10-0-0-1.acme.pod.cluster.local" }, []string{"spec.web.allowedHosts[1]"}},
		{"a pod's name without the cluster's domain", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "10-0-0-1.acme.pod" }, []string{"spec.web.allowedHosts[1]"}},
		{"a name under localhost", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "app.localhost" }, []string{"spec.web.allowedHosts[1]"}},
		{"a namespace and svc alone", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "acme.svc" }, []string{"spec.web.allowedHosts[1]"}},
		{"the cluster's domain", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "svc.cluster.local" }, []string{"spec.web.allowedHosts[1]"}},
		{"a label of 64 characters", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = strings.Repeat("a", 64) + ".example" }, []string{"spec.web.allowedHosts[1]"}},
		{"an address in hex", func(w *accessv1.WebTarget) { w.AllowedHosts[1] = "0x7f.0x1" }, []string{"spec.web.allowedHosts[1]"}},
		{"everything wrong at once", func(w *accessv1.WebTarget) {
			w.URL, w.AllowedHosts = "ftp://app.acme.example/", []string{"ok.example", "bad host", "ok.example"}
		}, []string{"spec.web.allowedHosts[1]", "spec.web.allowedHosts[2]", "spec.web.url"}},
	}
	for _, c := range cases {
		w := ok
		w.AllowedHosts = slices.Clone(ok.AllowedHosts)
		c.edit(&w)
		var got []string
		for _, e := range (web{}).Validate(webTarget(w)) {
			got = append(got, e.Field)
			if e.Detail == "" && e.Type != "FieldValueTooMany" && e.Type != "FieldValueDuplicate" {
				t.Errorf("%s: the error on %s says nothing", c.name, e.Field)
			}
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: the fields in error are %v, want %v", c.name, got, c.want)
		}
	}
	off := ok
	off.URL = "https://evil.example/"
	if errs := (web{}).Validate(webTarget(off)); len(errs) != 1 || errs[0].Detail != "the address's host is one of the allowed hosts" {
		t.Fatalf("an address off the allowed hosts: %v", errs)
	}
	if errs := (web{}).Validate(&accessv1.AccessTarget{Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindWeb}}); len(errs) != 1 || errs[0].Field != "spec.web" {
		t.Fatalf("a target of kind web without its block: %v", errs)
	}
	// The namespace is the object's: the same Service is let by in its own
	// namespace and refused, with the rule's words, in another.
	other := ok
	other.AllowedHosts = []string{"app.acme.example", "site.other.svc"}
	if errs := (web{}).Validate(webTarget(other)); len(errs) != 1 || errs[0].Detail != "a host of the cluster's domain is a Service of the target's own namespace acme" {
		t.Fatalf("a Service of namespace other in a target of namespace acme: %v", errs)
	}
	own := webTarget(other)
	own.Namespace = "other"
	if errs := (web{}).Validate(own); len(errs) != 0 {
		t.Fatalf("a Service of namespace other in a target of namespace other: %v", errs)
	}
}

// TestWebPlanOfAService: a Service of the target's namespace is reached by the
// pods of that namespace on 443 (toEndpoints), as the policy judges a
// connection after the Service's address is translated, and a public host by
// name (toFQDNs); the browser resolves and passes by the proxy for both alike,
// each bypass entry bound to the address's port, 443, and no entry without it.
func TestWebPlanOfAService(t *testing.T) {
	https := []map[string][]map[string]string{{"ports": {{"port": "443", "protocol": "TCP"}}}}
	pods := EgressRule{ToEndpoints: []map[string]map[string]string{{"matchLabels": {"io.kubernetes.pod.namespace": "acme"}}}, ToPorts: https}
	cases := []struct {
		name   string
		hosts  []string
		bypass string
		egress []EgressRule
	}{
		{"a Service alone", []string{"site.acme.svc"}, "<-loopback>;site.acme.svc:443", []EgressRule{pods}},
		{"a Service by its full name and a public host", []string{"site.acme.svc.cluster.local", "cdn.acme.example"},
			"<-loopback>;site.acme.svc.cluster.local:443;cdn.acme.example:443",
			[]EgressRule{{ToFQDNs: []map[string]string{{"matchName": "cdn.acme.example"}}, ToPorts: https}, pods}},
		{"public hosts alone", webHosts(16), "", []EgressRule{{ToFQDNs: func() []map[string]string {
			var out []map[string]string
			for _, h := range webHosts(16) {
				out = append(out, map[string]string{"matchName": h})
			}
			return out
		}(), ToPorts: https}}},
	}
	for _, c := range cases {
		p, err := (web{}).Plan(webTarget(accessv1.WebTarget{URL: "https://" + c.hosts[0] + "/", AllowedHosts: c.hosts}), sshSession(""), HostPod{}, webEnv)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !reflect.DeepEqual(p.Egress, c.egress) {
			t.Errorf("%s: the egress is %+v, want %+v", c.name, p.Egress, c.egress)
		}
		var bypass string
		for _, a := range p.Extra[0].Args {
			if v, found := strings.CutPrefix(a, "--proxy-bypass-list="); found {
				bypass = v
			}
		}
		if c.bypass != "" && bypass != c.bypass {
			t.Errorf("%s: the bypass list is %q, want %q", c.name, bypass, c.bypass)
		}
		entries := strings.Split(bypass, ";")
		if len(entries) != len(c.hosts)+1 || entries[0] != "<-loopback>" {
			t.Errorf("%s: the bypass list is %q, want <-loopback> and one entry a host", c.name, bypass)
		}
		for i, e := range entries[1:] {
			if e != c.hosts[i]+":443" {
				t.Errorf("%s: the bypass entry %q is not the host %s on the address's port 443", c.name, e, c.hosts[i])
			}
		}
	}
}

// TestWebPlan: the plan of a session is the target's namespace, the login
// role access-session, the login's token accessor alone, guacd's vnc protocol
// to the pod's loopback port 5900, no credential file, egress to the allowed
// hosts on 443 alone, and one more container: the browser by the image of the
// environment, xinit starting Chromium on the target's page and Xvnc on the
// loopback, the browser resolving the allowed hosts alone and sending every
// other request to a dead proxy, mounting the pod's memory /tmp alone. A
// grant that names an account, a target that breaks its rules and an
// environment without the image of the browser plan nothing.
func TestWebPlan(t *testing.T) {
	block := accessv1.WebTarget{URL: "https://app.acme.example/login", AllowedHosts: []string{"app.acme.example", "sso.acme.example"}}
	browser := corev1.Container{Name: "browser", Image: "r/access-browser@sha256:ee", Command: []string{"/usr/bin/xinit"},
		Args: []string{"/usr/local/bin/access-browser-launcher", "-socket=/tmp/fill/fill.sock", "-policy=/etc/access-browser/session.json", "-managed=/tmp/policies",
			"/usr/lib/chromium/chromium",
			"--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--disable-quic", "--disable-background-networking",
			"--kiosk", "--no-first-run", "--no-default-browser-check", "--window-position=0,0", "--window-size=1280,800",
			"--user-data-dir=/tmp/browser", "--disk-cache-size=67108864",
			"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE app.acme.example , EXCLUDE sso.acme.example",
			"--proxy-server=http://127.0.0.1:9", "--proxy-bypass-list=<-loopback>;app.acme.example:443;sso.acme.example:443",
			"https://app.acme.example/login",
			"--", "/usr/bin/Xvnc", ":0", "-rfbport", "5900", "-localhost", "-SecurityTypes", "None", "-nolisten", "tcp", "-geometry", "1280x800", "-depth", "24"},
		Env: []corev1.EnvVar{{Name: "HOME", Value: "/tmp"}, {Name: "XDG_CACHE_HOME", Value: "/tmp/.cache"}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}},
		VolumeMounts: []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}}
	want := Plan{PodNamespace: "acme", RoleName: "access-session",
		Objects:    []Object{{Name: "web-accessor", Path: "auth/token/lookup-self", Method: "GET", Key: "accessor"}},
		Protocol:   "vnc",
		Params:     map[string]string{"hostname": "127.0.0.1", "port": "5900"},
		ParamFiles: map[string]string{},
		Extra:      []corev1.Container{browser},
		Egress: []EgressRule{{ToFQDNs: []map[string]string{{"matchName": "app.acme.example"}, {"matchName": "sso.acme.example"}},
			ToPorts: []map[string][]map[string]string{{"ports": {{"port": "443", "protocol": "TCP"}}}}}},
	}
	broken := block
	broken.URL = "https://evil.example/"
	cases := []struct {
		name    string
		w       accessv1.WebTarget
		account string
		e       Env
		err     string // "" when the plan is want
	}{
		{"a session of the target", block, "", webEnv, ""},
		{"a grant that names an account", block, "jane", webEnv, `target acme/app1: a session of kind web names no account, and "jane" is named`},
		{"a target that breaks its rules", broken, "", webEnv, "target acme/app1: spec.web.url: Invalid value"},
		{"no image of the browser", block, "", env, "the image of the browser is not set (ACCESS_IMAGE_BROWSER)"},
	}
	// The kind is the one the registry holds, so the plan is that of kind web
	// as the controller finds it.
	k, found := Get(accessv1.KindWeb)
	if !found {
		t.Fatal("kind web is not registered")
	}
	for _, c := range cases {
		p, err := k.Plan(webTarget(c.w), sshSession(c.account), HostPod{}, c.e)
		switch {
		case c.err == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.err == "" && !reflect.DeepEqual(p, want):
			t.Errorf("%s: the plan is\n%+v\nwant\n%+v", c.name, p, want)
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s: the error is %v, want one containing %q", c.name, err, c.err)
		}
	}
}

// signIn is a sign-in on the account of namespace acme.
func signIn() *accessv1.WebSignIn {
	return &accessv1.WebSignIn{UsernameSelector: "#user", PasswordSelector: "#pass", SubmitSelector: "form button",
		CredentialPath: "mounted/data/acme/shared/app1"}
}

// TestWebSignInValidate: the selectors are one to 512 characters with no
// control character, the success selector may be unset, and the account is a
// path of the target's own namespace; a selector of quotes and script is text
// like any other, since the agent hands it to the page as data.
func TestWebSignInValidate(t *testing.T) {
	cases := []struct {
		name string
		edit func(*accessv1.WebSignIn)
		want string // the field in error, "" when none
	}{
		{"a sign-in", func(*accessv1.WebSignIn) {}, ""},
		{"a success selector", func(f *accessv1.WebSignIn) { f.SuccessSelector = "#welcome" }, ""},
		{"quotes and script in a selector", func(f *accessv1.WebSignIn) { f.UsernameSelector = `input[name="u'"]');alert(1)//` }, ""},
		{"a selector of 512 characters", func(f *accessv1.WebSignIn) { f.SubmitSelector = strings.Repeat("é", 512) }, ""},
		{"the session role's own data", func(f *accessv1.WebSignIn) { f.CredentialPath = "mounted/data/acme/sa/access-session/app1/admin" }, ""},
		{"no user selector", func(f *accessv1.WebSignIn) { f.UsernameSelector = "" }, "spec.web.signIn.usernameSelector"},
		{"no password selector", func(f *accessv1.WebSignIn) { f.PasswordSelector = "" }, "spec.web.signIn.passwordSelector"},
		{"a selector of 513 characters", func(f *accessv1.WebSignIn) { f.SubmitSelector = strings.Repeat("a", 513) }, "spec.web.signIn.submitSelector"},
		{"a new line in a selector", func(f *accessv1.WebSignIn) { f.PasswordSelector = "#pass\n" }, "spec.web.signIn.passwordSelector"},
		{"a C1 control in the success selector", func(f *accessv1.WebSignIn) { f.SuccessSelector = "#ok\u0085" }, "spec.web.signIn.successSelector"},
		{"no account", func(f *accessv1.WebSignIn) { f.CredentialPath = "" }, "spec.web.signIn.credentialPath"},
		{"an account of another namespace", func(f *accessv1.WebSignIn) { f.CredentialPath = "mounted/data/other/shared/app1" }, "spec.web.signIn.credentialPath"},
		{"an account of another role", func(f *accessv1.WebSignIn) { f.CredentialPath = "mounted/data/acme/sa/admin/app1" }, "spec.web.signIn.credentialPath"},
		{"an account up a folder", func(f *accessv1.WebSignIn) { f.CredentialPath = "mounted/data/acme/shared/../x" }, "spec.web.signIn.credentialPath"},
		{"an account off the mount", func(f *accessv1.WebSignIn) { f.CredentialPath = "sys/policy/acme" }, "spec.web.signIn.credentialPath"},
	}
	for _, c := range cases {
		f := signIn()
		c.edit(f)
		errs := (web{}).Validate(webTarget(accessv1.WebTarget{URL: "https://app.acme.example/", AllowedHosts: []string{"app.acme.example"}, SignIn: f}))
		var got string
		for _, e := range errs {
			got += e.Field
		}
		if got != c.want {
			t.Errorf("%s: the fields in error are %q, want %q (%v)", c.name, got, c.want, errs)
		}
	}
}

// TestWebSignInPlan: a sign-in adds the two values of its account, which the
// agent alone mounts, the launcher's -fill, the fill the agent's configuration
// carries and the agent's read-only mount of /tmp at FillMount; the browser
// still mounts /tmp alone and no argument of any plan opens a debugging port or
// lets an origin reach one.
func TestWebSignInPlan(t *testing.T) {
	w := accessv1.WebTarget{URL: "https://app.acme.example/", AllowedHosts: []string{"app.acme.example"}, SignIn: signIn()}
	w.SignIn.SuccessSelector = `a[href="/out"]`
	s := sshSession("")
	p, err := (web{}).Plan(webTarget(w), s, HostPod{}, webEnv)
	if err != nil {
		t.Fatal(err)
	}
	wantObjects := []Object{{Name: "web-accessor", Path: "auth/token/lookup-self", Method: "GET", Key: "accessor"},
		{Name: "web-username", Path: "mounted/data/acme/shared/app1", Method: "GET", Key: "username"},
		{Name: "web-password", Path: "mounted/data/acme/shared/app1", Method: "GET", Key: "password"}}
	wantFill := &Fill{UsernameSelector: "#user", PasswordSelector: "#pass", SubmitSelector: "form button", SuccessSelector: `a[href="/out"]`,
		UsernameFile: "web-username", PasswordFile: "web-password", Socket: "/run/browser/fill/fill.sock"}
	args := p.Extra[0].Args
	if !reflect.DeepEqual(p.Objects, wantObjects) || !reflect.DeepEqual(p.Fill, wantFill) ||
		!slices.Equal(args[:6], []string{"/usr/local/bin/access-browser-launcher", "-socket=/tmp/fill/fill.sock",
			"-policy=/etc/access-browser/session.json", "-managed=/tmp/policies", "-fill", "/usr/lib/chromium/chromium"}) {
		t.Fatalf("the plan's objects %+v, fill %+v, arguments %q", p.Objects, p.Fill, args)
	}
	plain, _ := (web{}).Plan(webTarget(accessv1.WebTarget{URL: w.URL, AllowedHosts: w.AllowedHosts}), s, HostPod{}, webEnv)
	for _, a := range slices.Concat(args, plain.Extra[0].Args) {
		if strings.HasPrefix(a, "--remote-debugging") || strings.HasPrefix(a, "--remote-allow-origins") {
			t.Errorf("an argument %q opens the browser's protocol", a)
		}
	}
	if plain.Fill != nil || slices.Contains(plain.Extra[0].Args, "-fill") {
		t.Errorf("a target without a sign-in plans a fill: %+v", plain.Fill)
	}
	pod, err := Pod(accessv1.KindWeb, p, s, webEnv, t0)
	if err != nil {
		t.Fatal(err)
	}
	mounts := map[string][]corev1.VolumeMount{}
	for _, c := range pod.Spec.Containers {
		mounts[c.Name] = c.VolumeMounts
	}
	if !reflect.DeepEqual(mounts["browser"], []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}) ||
		!slices.Contains(mounts["agent"], corev1.VolumeMount{Name: "tmp", MountPath: FillMount, ReadOnly: true}) {
		t.Fatalf("the mounts are %+v", mounts)
	}
	var cfg Config
	if err := json.Unmarshal([]byte(pod.Annotations[AnnotationConfig]), &cfg); err != nil || !reflect.DeepEqual(cfg.Fill, wantFill) {
		t.Fatalf("the agent's configuration carries the fill %+v (%v)", cfg.Fill, err)
	}
	plainPod, _ := Pod(accessv1.KindWeb, plain, s, webEnv, t0)
	if !strings.Contains(plainPod.Annotations[AnnotationConfig], `"kind":"web"`) || strings.Contains(plainPod.Annotations[AnnotationConfig], `"fill"`) {
		t.Fatalf("a configuration without a sign-in is %s", plainPod.Annotations[AnnotationConfig])
	}
	for _, c := range plainPod.Spec.Containers {
		if c.Name == "agent" && slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "tmp" }) {
			t.Fatalf("the agent of a session without a sign-in mounts /tmp: %+v", c.VolumeMounts)
		}
	}
}

// TestWebPolicyAndMountClass: the policy lets the session's pod send to the
// controller and to the allowed hosts on 443 alone, as toFQDNs matchNames;
// the mount class logs in as access-session and asks for the token accessor
// alone; the pod runs the browser, guacd and the agent in that order, the
// browser hardened and without the credential mount; the agent's
// configuration carries kind web, the vnc protocol and no credential file.
func TestWebPolicyAndMountClass(t *testing.T) {
	s := sshSession("")
	p, err := (web{}).Plan(webTarget(accessv1.WebTarget{URL: "https://app.acme.example/", AllowedHosts: []string{"app.acme.example", "cdn.acme.example"}}), s, HostPod{}, webEnv)
	if err != nil {
		t.Fatal(err)
	}
	controller := `{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"access-controller","io.kubernetes.pod.namespace":"guacamole"}}],"toPorts":[{"ports":[{"port":"8081","protocol":"TCP"}]}]}`
	pol := Policy(accessv1.KindWeb, p, s, webEnv)
	b, _ := json.Marshal(pol.Object["spec"])
	want := `{"egress":[` + controller + `,{"toFQDNs":[{"matchName":"app.acme.example"},{"matchName":"cdn.acme.example"}],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}],` +
		`"endpointSelector":{"matchLabels":{"access.openova.io/session-uid":"5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"}}}`
	if pol.GetNamespace() != "acme" || pol.GetLabels()[LabelKind] != "web" || string(b) != want {
		t.Fatalf("the policy is %s/%s %v\n%s\nwant\n%s", pol.GetNamespace(), pol.GetName(), pol.GetLabels(), b, want)
	}
	mc := MountClass(accessv1.KindWeb, p, s)
	params, _ := mc.Object["spec"].(map[string]any)["parameters"].(map[string]any)
	wantObjects := `[{"method":"GET","objectName":"web-accessor","secretArgs":null,"secretKey":"accessor","secretPath":"auth/token/lookup-self"}]`
	if mc.GetNamespace() != "acme" || params["roleName"] != "access-session" || params["objects"] != wantObjects {
		t.Fatalf("the mount class is %s %v", mc.GetNamespace(), params)
	}
	pod, err := Pod(accessv1.KindWeb, p, s, webEnv, t0)
	if err != nil || pod.Namespace != "acme" || pod.Spec.ServiceAccountName != "access-session" || pod.Labels[LabelKind] != "web" {
		t.Fatalf("the session pod is %v %v", pod, err)
	}
	var names []string
	for _, c := range pod.Spec.Containers {
		names = append(names, c.Name)
	}
	br := pod.Spec.Containers[0]
	x := br.SecurityContext
	if !slices.Equal(names, []string{"browser", "guacd", "agent"}) || br.Image != "r/access-browser@sha256:ee" ||
		x == nil || *x.AllowPrivilegeEscalation || !*x.ReadOnlyRootFilesystem || !slices.Equal(x.Capabilities.Drop, []corev1.Capability{"ALL"}) ||
		!reflect.DeepEqual(br.VolumeMounts, []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}) {
		t.Fatalf("the session pod's containers are %v, the browser %+v", names, br)
	}
	var cfg map[string]any
	_ = json.Unmarshal([]byte(pod.Annotations[AnnotationConfig]), &cfg)
	files, isMap := cfg["paramFiles"].(map[string]any)
	if cfg["kind"] != "web" || cfg["protocol"] != "vnc" || !reflect.DeepEqual(cfg["params"], map[string]any{"hostname": "127.0.0.1", "port": "5900"}) ||
		!isMap || len(files) != 0 {
		t.Fatalf("the agent configuration is %v", cfg)
	}
}
