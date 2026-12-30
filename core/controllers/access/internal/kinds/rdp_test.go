package kinds

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

func rdpTarget(m accessv1.RDPTarget, maxDuration string) *accessv1.AccessTarget {
	return &accessv1.AccessTarget{ObjectMeta: metav1.ObjectMeta{Name: "win1", Namespace: "acme"},
		Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindRDP, RDP: &m, Policy: accessv1.TargetPolicy{MaxDuration: maxDuration}}}
}

func accounts(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("svc-acc-%02d", i+1)
	}
	return out
}

// TestRDPValidate: each rule of the rdp block alone, and their combinations,
// name exactly the fields they break; the window of a target of kind rdp is
// at most 55 minutes, and the default of one hour is too long.
func TestRDPValidate(t *testing.T) {
	ok := accessv1.RDPTarget{Host: "192.0.2.20", Port: 3390, Domain: "CORP", Library: []string{"svc-acc-01", "svc-acc-02"}}
	cases := []struct {
		name        string
		edit        func(*accessv1.RDPTarget)
		maxDuration string
		want        []string // the fields in error, in order
	}{
		{"an address, a port, a NetBIOS domain, two accounts, 55m", func(*accessv1.RDPTarget) {}, "55m", nil},
		{"a DNS host and domain, no port, 5m", func(m *accessv1.RDPTarget) { m.Host, m.Port, m.Domain = "win1.corp.example", 0, "corp.example" }, "5m", nil},
		{"a window written in seconds", func(*accessv1.RDPTarget) {}, "3300s", nil},
		{"sixteen accounts, one of 20 characters", func(m *accessv1.RDPTarget) {
			m.Library = accounts(16)
			m.Library[15] = "A" + strings.Repeat("b", 19)
		}, "55m", nil},
		{"no host", func(m *accessv1.RDPTarget) { m.Host = "" }, "55m", []string{"spec.rdp.host"}},
		{"an upper-case host", func(m *accessv1.RDPTarget) { m.Host = "WIN1.corp.example" }, "55m", []string{"spec.rdp.host"}},
		{"a host with a port", func(m *accessv1.RDPTarget) { m.Host = "192.0.2.20:3389" }, "55m", []string{"spec.rdp.host"}},
		{"port 65536", func(m *accessv1.RDPTarget) { m.Port = 65536 }, "55m", []string{"spec.rdp.port"}},
		{"a negative port", func(m *accessv1.RDPTarget) { m.Port = -1 }, "55m", []string{"spec.rdp.port"}},
		{"no domain", func(m *accessv1.RDPTarget) { m.Domain = "" }, "55m", []string{"spec.rdp.domain"}},
		{"a domain with a backslash", func(m *accessv1.RDPTarget) { m.Domain = `CORP\ops` }, "55m", []string{"spec.rdp.domain"}},
		{"a domain opening on a hyphen", func(m *accessv1.RDPTarget) { m.Domain = "-corp" }, "55m", []string{"spec.rdp.domain"}},
		{"a domain of 254 characters", func(m *accessv1.RDPTarget) { m.Domain = strings.Repeat("a.", 126) + "ab" }, "55m", []string{"spec.rdp.domain"}},
		{"no account", func(m *accessv1.RDPTarget) { m.Library = nil }, "55m", []string{"spec.rdp.library"}},
		{"seventeen accounts", func(m *accessv1.RDPTarget) { m.Library = accounts(17) }, "55m", []string{"spec.rdp.library"}},
		{"an account of 21 characters", func(m *accessv1.RDPTarget) { m.Library[1] = "a" + strings.Repeat("b", 20) }, "55m", []string{"spec.rdp.library[1]"}},
		{"an account with its domain", func(m *accessv1.RDPTarget) { m.Library[0] = `CORP\svc` }, "55m", []string{"spec.rdp.library[0]"}},
		{"an account opening on a dot", func(m *accessv1.RDPTarget) { m.Library[0] = ".svc" }, "55m", []string{"spec.rdp.library[0]"}},
		{"an account twice", func(m *accessv1.RDPTarget) { m.Library[1] = m.Library[0] }, "55m", []string{"spec.rdp.library[1]"}},
		{"one account in two cases", func(m *accessv1.RDPTarget) { m.Library = []string{"svc-a", "svc-b", "SVC-A"} }, "55m", []string{"spec.rdp.library[2]"}},
		{"a host of digits and dots that is no IPv4 address", func(m *accessv1.RDPTarget) { m.Host = "999.1.1.1" }, "55m", []string{"spec.rdp.host"}},
		{"a host of four numbers but one", func(m *accessv1.RDPTarget) { m.Host = "192.0.2" }, "55m", []string{"spec.rdp.host"}},
		{"a DNS host with a digit label", func(m *accessv1.RDPTarget) { m.Host = "win1.10.corp.example" }, "55m", nil},
		{"the default window, one hour", func(*accessv1.RDPTarget) {}, "", []string{"spec.policy.maxDuration"}},
		{"a window of 56 minutes", func(*accessv1.RDPTarget) {}, "56m", []string{"spec.policy.maxDuration"}},
		{"a window of 55 minutes and a second", func(*accessv1.RDPTarget) {}, "55m1s", []string{"spec.policy.maxDuration"}},
		{"a window that is no duration", func(*accessv1.RDPTarget) {}, "soon", []string{"spec.policy.maxDuration"}},
		{"everything wrong at once", func(m *accessv1.RDPTarget) {
			m.Host, m.Port, m.Domain, m.Library = "", 70000, "", []string{"ok1", "bad name", "ok1"}
		}, "2h", []string{"spec.rdp.host", "spec.rdp.port", "spec.rdp.domain", "spec.rdp.library[1]", "spec.rdp.library[2]", "spec.policy.maxDuration"}},
	}
	for _, c := range cases {
		m := ok
		m.Library = slices.Clone(ok.Library)
		c.edit(&m)
		var got []string
		for _, e := range (rdp{}).Validate(rdpTarget(m, c.maxDuration)) {
			got = append(got, e.Field)
			if e.Detail == "" && e.Type != "FieldValueTooMany" && e.Type != "FieldValueDuplicate" {
				t.Errorf("%s: the error on %s says nothing", c.name, e.Field)
			}
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: the fields in error are %v, want %v", c.name, got, c.want)
		}
	}
	errs := (rdp{}).Validate(rdpTarget(ok, "1h"))
	if len(errs) != 1 || errs[0].Detail != "a target of kind rdp allows a window of at most 55m" || errs[0].BadValue != "1h0m0s" {
		t.Fatalf("a window of one hour: %v", errs)
	}
	if errs := (rdp{}).Validate(&accessv1.AccessTarget{Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindRDP}}); len(errs) != 1 || errs[0].Field != "spec.rdp" {
		t.Fatalf("a target of kind rdp without its block: %v", errs)
	}
}

// TestRDPPlan: the plan of a session is the target's namespace, the login
// role of 55 minutes, one check-out of the target's library read as the user
// name and the password, the login's token accessor, guacd's rdp protocol with
// network level authentication and the sound off (drives and printers are off
// unless set; the clipboard is the agent's to set, from the session's
// controls), and the machine's address on its port. A grant that names an
// account, a target that breaks its rules and a window over 55 minutes plan
// nothing.
func TestRDPPlan(t *testing.T) {
	block := accessv1.RDPTarget{Host: "192.0.2.20", Port: 3390, Domain: "CORP", Library: []string{"svc-acc-01", "svc-acc-02"}}
	checkOut := "ldap/library/acc.acme.win1/check-out"
	want := Plan{PodNamespace: "acme", RoleName: "access-session-db",
		Objects: []Object{
			{Name: "rdp-username", Path: checkOut, Method: "PUT", Key: "service_account_name", Args: map[string]string{"ttl": "55m"}},
			{Name: "rdp-password", Path: checkOut, Method: "PUT", Key: "password", Args: map[string]string{"ttl": "55m"}},
			{Name: "rdp-accessor", Path: "auth/token/lookup-self", Method: "GET", Key: "accessor"},
		},
		Protocol: "rdp",
		Params: map[string]string{"hostname": "192.0.2.20", "port": "3390", "domain": "CORP", "security": "nla", "ignore-cert": "true",
			"disable-audio": "true"},
		ParamFiles: map[string]string{"username": "rdp-username", "password": "rdp-password"},
		Egress:     []EgressRule{{ToCIDR: []string{"192.0.2.20/32"}, ToPorts: []map[string][]map[string]string{{"ports": {{"port": "3390", "protocol": "TCP"}}}}}},
	}
	broken := block
	broken.Domain = ""
	cases := []struct {
		name        string
		m           accessv1.RDPTarget
		maxDuration string
		account     string
		err         string // "" when the plan is want
	}{
		{"a free account of the library", block, "55m", "", ""},
		{"a grant that names an account", block, "55m", "svc-acc-01", `target acme/win1: a session of kind rdp names no account, and "svc-acc-01" is named`},
		{"a target that breaks its rules", broken, "55m", "", "target acme/win1: spec.rdp.domain: Invalid value"},
		{"a window of one hour", block, "1h", "", "target acme/win1: spec.policy.maxDuration: Invalid value"},
	}
	for _, c := range cases {
		p, err := (rdp{}).Plan(rdpTarget(c.m, c.maxDuration), sshSession(c.account), HostPod{}, env)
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

// TestRDPPolicyAndMountClass: the policy lets the session's pod send to the
// controller and to the machine on its port alone, an address as one CIDR and
// a DNS name as one toFQDNs matchName on 3389 by default; the mount class logs
// in as the 55-minute role and asks for the three objects as the OpenBao CSI
// provider reads them; the pod and the agent's configuration carry kind rdp.
func TestRDPPolicyAndMountClass(t *testing.T) {
	s := sshSession("")
	p, err := (rdp{}).Plan(rdpTarget(accessv1.RDPTarget{Host: "192.0.2.20", Port: 3390, Domain: "CORP", Library: []string{"svc-acc-01"}}, "55m"), s, HostPod{}, env)
	if err != nil {
		t.Fatal(err)
	}
	controller := `{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"access-controller","io.kubernetes.pod.namespace":"guacamole"}}],"toPorts":[{"ports":[{"port":"8081","protocol":"TCP"}]}]}`
	pol := Policy(accessv1.KindRDP, p, s, env)
	b, _ := json.Marshal(pol.Object["spec"])
	want := `{"egress":[` + controller + `,{"toCIDR":["192.0.2.20/32"],"toPorts":[{"ports":[{"port":"3390","protocol":"TCP"}]}]}],` +
		`"endpointSelector":{"matchLabels":{"access.openova.io/session-uid":"5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"}}}`
	if pol.GetNamespace() != "acme" || pol.GetLabels()[LabelKind] != "rdp" || string(b) != want {
		t.Fatalf("the policy is %s/%s %v %s", pol.GetNamespace(), pol.GetName(), pol.GetLabels(), b)
	}
	pf, err := (rdp{}).Plan(rdpTarget(accessv1.RDPTarget{Host: "win1.corp.example", Domain: "corp.example", Library: []string{"svc-acc-01"}}, "55m"), s, HostPod{}, env)
	if err != nil {
		t.Fatal(err)
	}
	bf, _ := json.Marshal(Policy(accessv1.KindRDP, pf, s, env).Object["spec"].(map[string]any)["egress"])
	wantFQDN := `[` + controller + `,{"toFQDNs":[{"matchName":"win1.corp.example"}],"toPorts":[{"ports":[{"port":"3389","protocol":"TCP"}]}]}]`
	if string(bf) != wantFQDN {
		t.Fatalf("the egress of a DNS-name target is\n%s\nwant\n%s", bf, wantFQDN)
	}
	mc := MountClass(accessv1.KindRDP, p, s)
	params, _ := mc.Object["spec"].(map[string]any)["parameters"].(map[string]any)
	wantObjects := `[{"method":"PUT","objectName":"rdp-username","secretArgs":{"ttl":"55m"},"secretKey":"service_account_name","secretPath":"ldap/library/acc.acme.win1/check-out"},` +
		`{"method":"PUT","objectName":"rdp-password","secretArgs":{"ttl":"55m"},"secretKey":"password","secretPath":"ldap/library/acc.acme.win1/check-out"},` +
		`{"method":"GET","objectName":"rdp-accessor","secretArgs":null,"secretKey":"accessor","secretPath":"auth/token/lookup-self"}]`
	if mc.GetNamespace() != "acme" || params["roleName"] != "access-session-db" || params["objects"] != wantObjects {
		t.Fatalf("the mount class is %s %v", mc.GetNamespace(), params)
	}
	pod, err := Pod(accessv1.KindRDP, p, s, env, t0)
	if err != nil || pod.Namespace != "acme" || pod.Spec.ServiceAccountName != "access-session" || pod.Labels[LabelKind] != "rdp" {
		t.Fatalf("the session pod is %v %v", pod, err)
	}
	var cfg Config
	_ = json.Unmarshal([]byte(pod.Annotations[AnnotationConfig]), &cfg)
	if cfg.Kind != "rdp" || cfg.Protocol != "rdp" || cfg.Params["domain"] != "CORP" || cfg.ParamFiles["username"] != "rdp-username" || cfg.ParamFiles["password"] != "rdp-password" {
		t.Fatalf("the agent configuration is %+v", cfg)
	}
}

// csiObject is one object of a SecretProviderClass's objects parameter, with
// the fields the OpenBao CSI provider v2.0.3 reads (internal/config/config.go,
// type Secret).
type csiObject struct {
	ObjectName string         `json:"objectName"`
	SecretPath string         `json:"secretPath"`
	SecretKey  string         `json:"secretKey"`
	Method     string         `json:"method"`
	SecretArgs map[string]any `json:"secretArgs"`
}

// mountRead reads objects the way the OpenBao CSI provider v2.0.3 reads them
// in one mount (internal/provider/provider.go lines 51-54 and 108-129,
// internal/client/client.go generateSecretRequest): one request for each
// secret path and method, GET when no method is named, the arguments as the
// JSON body, the response cached under path and method alone; each object's
// file is its key of that one response's data.
func mountRead(base string, objects []csiObject) (map[string]string, error) {
	cache := map[[2]string]map[string]any{}
	files := map[string]string{}
	for _, o := range objects {
		key := [2]string{o.SecretPath, o.Method}
		data, cached := cache[key]
		if !cached {
			method := o.Method
			if method == "" {
				method = http.MethodGet
			}
			var body io.Reader = http.NoBody
			if o.SecretArgs != nil {
				b, err := json.Marshal(o.SecretArgs)
				if err != nil {
					return nil, err
				}
				body = bytes.NewReader(b)
			}
			req, err := http.NewRequest(method, base+"/v1/"+o.SecretPath, body)
			if err != nil {
				return nil, err
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return nil, err
			}
			var r struct {
				Data map[string]any `json:"data"`
			}
			err = json.NewDecoder(resp.Body).Decode(&r)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || err != nil || r.Data == nil {
				return nil, fmt.Errorf("couldn't read secret %q: %s %v", o.ObjectName, resp.Status, err)
			}
			data = r.Data
			cache[key] = data
		}
		v, ok := data[o.SecretKey].(string)
		if !ok {
			return nil, fmt.Errorf("key %q does not exist at the secret path", o.SecretKey)
		}
		files[o.ObjectName] = v
	}
	return files, nil
}

// TestRDPSameAccount: one session receives the user name and the password of
// the SAME account. A stand-in for OpenBao gives every check-out request the
// next account of the library, svc-N with the password pw-N, as the LDAP
// engine gives each check-out a free account; it accepts PUT and POST alike,
// as OpenBao does, and only the arguments the session's policy allows (ttl
// 55m). The objects of the session's mount class, as the class renders them,
// are read as the provider reads them (mountRead), in the listed order and in
// the reverse one. The two files must name one account, after one check-out.
// The check can fail: two objects of one path that differ in method are read
// as two check-outs and two accounts.
func TestRDPSameAccount(t *testing.T) {
	var checkOuts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args map[string]any
		_ = json.NewDecoder(r.Body).Decode(&args)
		put := r.Method == http.MethodPut || r.Method == http.MethodPost
		switch {
		case r.URL.Path == "/v1/ldap/library/acc.acme.win1/check-out" && put && reflect.DeepEqual(args, map[string]any{"ttl": "55m"}):
			n := checkOuts.Add(1)
			_, _ = fmt.Fprintf(w, `{"lease_id":"ldap/library/acc.acme.win1/check-out/l%d","data":{"service_account_name":"svc-%d","password":"pw-%d"}}`, n, n, n)
		case r.URL.Path == "/v1/auth/token/lookup-self" && r.Method == http.MethodGet && args == nil:
			_, _ = fmt.Fprint(w, `{"data":{"accessor":"hmac-accessor-1"}}`)
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"errors":["1 error occurred:\n\t* permission denied\n\n"]}`)
		}
	}))
	defer srv.Close()

	s := sshSession("")
	p, err := (rdp{}).Plan(rdpTarget(accessv1.RDPTarget{Host: "192.0.2.20", Domain: "CORP", Library: []string{"svc-acc-01", "svc-acc-02"}}, "55m"), s, HostPod{}, env)
	if err != nil {
		t.Fatal(err)
	}
	var listed []csiObject
	if err := json.Unmarshal([]byte(MountClass(accessv1.KindRDP, p, s).Object["spec"].(map[string]any)["parameters"].(map[string]any)["objects"].(string)), &listed); err != nil {
		t.Fatal(err)
	}
	for _, order := range []string{"listed", "reversed"} {
		objects := slices.Clone(listed)
		if order == "reversed" {
			slices.Reverse(objects)
		}
		checkOuts.Store(0)
		files, err := mountRead(srv.URL, objects)
		if err != nil {
			t.Fatalf("read in the %s order: %v", order, err)
		}
		user, pass := files[p.ParamFiles["username"]], files[p.ParamFiles["password"]]
		if !strings.HasPrefix(user, "svc-") || pass != "pw-"+strings.TrimPrefix(user, "svc-") || checkOuts.Load() != 1 || files["rdp-accessor"] != "hmac-accessor-1" {
			t.Fatalf("read in the %s order, the session is given the user name %q, the password %q and the accessor %q after %d check-outs; want one account of one check-out",
				order, user, pass, files["rdp-accessor"], checkOuts.Load())
		}
	}
	split := slices.Clone(listed)
	split[1].Method = http.MethodPost
	checkOuts.Store(0)
	files, err := mountRead(srv.URL, split)
	if err != nil || files["rdp-username"] != "svc-1" || files["rdp-password"] != "pw-2" || checkOuts.Load() != 2 {
		t.Fatalf("two objects that differ in method read %v after %d check-outs (%v); the check cannot tell two accounts from one", files, checkOuts.Load(), err)
	}
}

// TestRDPLibrary: the library set's name and its body, field for field: the
// target's accounts, a check-out of 55 minutes at most and check-in
// enforcement on; the body holds a copy of the accounts, not the target's own.
func TestRDPLibrary(t *testing.T) {
	tg := rdpTarget(accessv1.RDPTarget{Host: "192.0.2.20", Domain: "CORP", Library: []string{"svc-acc-01", "svc-acc-02"}}, "55m")
	payload := RDPLibraryPayload(tg)
	b, _ := json.Marshal(payload)
	want := `{"disable_check_in_enforcement":false,"max_ttl":"55m","service_account_names":["svc-acc-01","svc-acc-02"],"ttl":"55m"}`
	if RDPLibrary(tg) != "acc.acme.win1" || string(b) != want {
		t.Fatalf("the library set is %s %s", RDPLibrary(tg), b)
	}
	payload["service_account_names"].([]string)[0] = "x"
	if tg.Spec.RDP.Library[0] != "svc-acc-01" {
		t.Fatal("the library set's body shares the target's accounts")
	}
}
