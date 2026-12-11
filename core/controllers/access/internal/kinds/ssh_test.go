package kinds

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

const knownHostLine = "192.0.2.10 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

func sshTarget(m accessv1.SSHTarget) *accessv1.AccessTarget {
	return &accessv1.AccessTarget{ObjectMeta: metav1.ObjectMeta{Name: "db1", Namespace: "acme"},
		Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindSSH, SSH: &m}}
}

func sshSession(account string) *accessv1.AccessSession {
	s := session.DeepCopy()
	s.Spec.Account = account
	return s
}

// TestSSHValidate: each rule of the ssh block alone, and their combinations,
// name exactly the fields they break.
func TestSSHValidate(t *testing.T) {
	ok := accessv1.SSHTarget{Host: "192.0.2.10", Port: 2222, Principals: []string{"ops", "deploy"}, HostKey: knownHostLine}
	seventeen := make([]string, MaxPrincipals+1)
	for i := range seventeen {
		seventeen[i] = "u" + strings.Repeat("x", i)
	}
	cases := []struct {
		name string
		edit func(*accessv1.SSHTarget)
		want []string // the fields in error, in order
	}{
		{"an IPv4 address, a port, two accounts, a host key", func(*accessv1.SSHTarget) {}, nil},
		{"a DNS name, the default port, no host key", func(m *accessv1.SSHTarget) { m.Host, m.Port, m.HostKey = "db1.acme.example", 0, "" }, nil},
		{"sixteen accounts", func(m *accessv1.SSHTarget) { m.Principals = seventeen[:MaxPrincipals] }, nil},
		{"an account of 32 characters", func(m *accessv1.SSHTarget) { m.Principals = []string{"_" + strings.Repeat("a", 31)} }, nil},
		{"a host key of 8192 characters", func(m *accessv1.SSHTarget) { m.HostKey = strings.Repeat("a", maxHostKey) }, nil},
		{"no host", func(m *accessv1.SSHTarget) { m.Host = "" }, []string{"spec.ssh.host"}},
		{"an IPv6 address", func(m *accessv1.SSHTarget) { m.Host = "2001:db8::1" }, []string{"spec.ssh.host"}},
		{"an IPv4 address mapped in IPv6", func(m *accessv1.SSHTarget) { m.Host = "::ffff:192.0.2.10" }, []string{"spec.ssh.host"}},
		{"a host with a space", func(m *accessv1.SSHTarget) { m.Host = "db1 acme" }, []string{"spec.ssh.host"}},
		{"a port of 65536", func(m *accessv1.SSHTarget) { m.Port = 65536 }, []string{"spec.ssh.port"}},
		{"a negative port", func(m *accessv1.SSHTarget) { m.Port = -1 }, []string{"spec.ssh.port"}},
		{"no account", func(m *accessv1.SSHTarget) { m.Principals = nil }, []string{"spec.ssh.principals"}},
		{"seventeen accounts", func(m *accessv1.SSHTarget) { m.Principals = seventeen }, []string{"spec.ssh.principals"}},
		{"an upper-case account", func(m *accessv1.SSHTarget) { m.Principals = []string{"ops", "Root"} }, []string{"spec.ssh.principals[1]"}},
		{"an account of 33 characters", func(m *accessv1.SSHTarget) { m.Principals = []string{"a" + strings.Repeat("b", 32)} }, []string{"spec.ssh.principals[0]"}},
		{"an account opening on a digit", func(m *accessv1.SSHTarget) { m.Principals = []string{"ops", "1ops"} }, []string{"spec.ssh.principals[1]"}},
		{"an account with a comma", func(m *accessv1.SSHTarget) { m.Principals = []string{"ops,root"} }, []string{"spec.ssh.principals[0]"}},
		{"an account twice", func(m *accessv1.SSHTarget) { m.Principals = []string{"ops", "deploy", "ops"} }, []string{"spec.ssh.principals[2]"}},
		{"a host key of two lines", func(m *accessv1.SSHTarget) { m.HostKey = knownHostLine + "\n" + knownHostLine }, []string{"spec.ssh.hostKey"}},
		{"a host key with a carriage return", func(m *accessv1.SSHTarget) { m.HostKey = knownHostLine + "\r" }, []string{"spec.ssh.hostKey"}},
		{"a host key of 8193 characters", func(m *accessv1.SSHTarget) { m.HostKey = strings.Repeat("a", maxHostKey+1) }, []string{"spec.ssh.hostKey"}},
		{"everything wrong at once", func(m *accessv1.SSHTarget) {
			m.Host, m.Port, m.Principals, m.HostKey = "", 70000, []string{"x y"}, "a\nb"
		},
			[]string{"spec.ssh.host", "spec.ssh.port", "spec.ssh.principals[0]", "spec.ssh.hostKey"}},
	}
	for _, c := range cases {
		m := ok
		m.Principals = append([]string(nil), ok.Principals...)
		c.edit(&m)
		var got []string
		for _, e := range (ssh{}).Validate(sshTarget(m)) {
			got = append(got, e.Field)
			if e.Detail == "" && e.Type != "FieldValueTooMany" && e.Type != "FieldValueDuplicate" {
				t.Errorf("%s: the error on %s says nothing", c.name, e.Field)
			}
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: the fields in error are %v, want %v", c.name, got, c.want)
		}
	}
	if errs := (ssh{}).Validate(&accessv1.AccessTarget{Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindSSH}}); len(errs) != 1 || errs[0].Field != "spec.ssh" {
		t.Fatalf("a target of kind ssh without its block: %v", errs)
	}
}

// TestSSHPlan: the plan of a session is the target's namespace and role, one
// key pair and its certificate for the session's account alone, the machine
// as guacd's connection, and an egress rule to the machine's SSH port only.
func TestSSHPlan(t *testing.T) {
	args := func(account string) map[string]string {
		return map[string]string{"valid_principals": account, "cert_type": "user", "key_type": "ed25519", "key_id": string(session.UID), "ttl": "5m"}
	}
	objects := func(account string) []Object {
		return []Object{{Name: "ssh-key", Path: "ssh/issue/acc.acme.db1", Method: "PUT", Key: "private_key", Args: args(account)},
			{Name: "ssh-cert", Path: "ssh/issue/acc.acme.db1", Method: "PUT", Key: "signed_key", Args: args(account)}}
	}
	files := map[string]string{"private-key": "ssh-key", "public-key": "ssh-cert"}
	ports := func(p string) []map[string][]map[string]string {
		return []map[string][]map[string]string{{"ports": {{"port": p, "protocol": "TCP"}}}}
	}
	cases := []struct {
		name    string
		m       accessv1.SSHTarget
		account string
		want    Plan
		err     string
	}{
		{"an IPv4 address, port 2222, a host key", accessv1.SSHTarget{Host: "192.0.2.10", Port: 2222, Principals: []string{"ops", "deploy"}, HostKey: knownHostLine}, "ops",
			Plan{PodNamespace: "acme", RoleName: "access-session", Protocol: "ssh", Objects: objects("ops"), Terminal: true, ParamFiles: files,
				Params: map[string]string{"hostname": "192.0.2.10", "port": "2222", "username": "ops", "host-key": knownHostLine},
				Egress: []EgressRule{{ToCIDR: []string{"192.0.2.10/32"}, ToPorts: ports("2222")}}}, ""},
		{"a DNS name, the default port, the second account", accessv1.SSHTarget{Host: "db1.acme.example", Principals: []string{"ops", "deploy"}}, "deploy",
			Plan{PodNamespace: "acme", RoleName: "access-session", Protocol: "ssh", Objects: objects("deploy"), Terminal: true, ParamFiles: files,
				Params: map[string]string{"hostname": "db1.acme.example", "port": "22", "username": "deploy"},
				Egress: []EgressRule{{ToFQDNs: []map[string]string{{"matchName": "db1.acme.example"}}, ToPorts: ports("22")}}}, ""},
		{"an account the target does not list", accessv1.SSHTarget{Host: "192.0.2.10", Principals: []string{"ops"}}, "root", Plan{}, `account "root" is not one of its principals ops`},
		{"no account", accessv1.SSHTarget{Host: "192.0.2.10", Principals: []string{"ops"}}, "", Plan{}, `account "" is not one of its principals ops`},
		{"a target that breaks its rules", accessv1.SSHTarget{Host: "192.0.2.10", Principals: []string{"Ops"}}, "Ops", Plan{}, "spec.ssh.principals[0]"},
	}
	k, ok := Get(accessv1.KindSSH)
	if !ok {
		t.Fatal("kind ssh is not registered")
	}
	for _, c := range cases {
		got, err := k.Plan(sshTarget(c.m), sshSession(c.account), HostPod{}, env)
		switch {
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err) || !strings.Contains(err.Error(), "target acme/db1")):
			t.Errorf("%s: the error is %v, want one naming the target and %q", c.name, err, c.err)
		case c.err == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case !reflect.DeepEqual(got, c.want):
			t.Errorf("%s: the plan is\n%+v\nwant\n%+v", c.name, got, c.want)
		}
	}
}

// TestSSHPolicyAndMountClass: the session's policy and mount class live in the
// target's namespace; the policy lets the pod send to the controller and to
// the machine's address and port alone; the mount class asks the target's
// role, as the target namespace's access-session, for two keys of one issue.
func TestSSHPolicyAndMountClass(t *testing.T) {
	tg := sshTarget(accessv1.SSHTarget{Host: "192.0.2.10", Port: 2222, Principals: []string{"ops"}})
	s := sshSession("ops")
	p, err := (ssh{}).Plan(tg, s, HostPod{}, env)
	if err != nil {
		t.Fatal(err)
	}
	pol := Policy(accessv1.KindSSH, p, s, env)
	b, _ := json.Marshal(pol.Object["spec"])
	want := `{"egress":[{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"access-controller","io.kubernetes.pod.namespace":"guacamole"}}],"toPorts":[{"ports":[{"port":"8081","protocol":"TCP"}]}]},` +
		`{"toCIDR":["192.0.2.10/32"],"toPorts":[{"ports":[{"port":"2222","protocol":"TCP"}]}]}],"endpointSelector":{"matchLabels":{"access.openova.io/session-uid":"5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"}}}`
	if pol.GetNamespace() != "acme" || pol.GetLabels()[LabelKind] != "ssh" || string(b) != want {
		t.Fatalf("the policy is %s/%s %v %s", pol.GetNamespace(), pol.GetName(), pol.GetLabels(), b)
	}
	// A DNS name: one toFQDNs matchName, the host itself, and the target's port alone, as Cilium reads it.
	pf, err := (ssh{}).Plan(sshTarget(accessv1.SSHTarget{Host: "db1.acme.example", Principals: []string{"ops"}}), s, HostPod{}, env)
	if err != nil {
		t.Fatal(err)
	}
	bf, _ := json.Marshal(Policy(accessv1.KindSSH, pf, s, env).Object["spec"].(map[string]any)["egress"])
	wantFQDN := `[{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"access-controller","io.kubernetes.pod.namespace":"guacamole"}}],"toPorts":[{"ports":[{"port":"8081","protocol":"TCP"}]}]},` +
		`{"toFQDNs":[{"matchName":"db1.acme.example"}],"toPorts":[{"ports":[{"port":"22","protocol":"TCP"}]}]}]`
	if string(bf) != wantFQDN {
		t.Fatalf("the egress of a DNS-name target is\n%s\nwant\n%s", bf, wantFQDN)
	}
	mc := MountClass(accessv1.KindSSH, p, s)
	params, _ := mc.Object["spec"].(map[string]any)["parameters"].(map[string]any)
	wantObjects := `[{"method":"PUT","objectName":"ssh-key","secretArgs":{"cert_type":"user","key_id":"5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11","key_type":"ed25519","ttl":"5m","valid_principals":"ops"},"secretKey":"private_key","secretPath":"ssh/issue/acc.acme.db1"},` +
		`{"method":"PUT","objectName":"ssh-cert","secretArgs":{"cert_type":"user","key_id":"5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11","key_type":"ed25519","ttl":"5m","valid_principals":"ops"},"secretKey":"signed_key","secretPath":"ssh/issue/acc.acme.db1"}]`
	if mc.GetNamespace() != "acme" || params["roleName"] != "access-session" || params["objects"] != wantObjects {
		t.Fatalf("the mount class is %s %v", mc.GetNamespace(), params)
	}
	pod, err := Pod(accessv1.KindSSH, p, s, env, t0)
	if err != nil || pod.Namespace != "acme" || pod.Spec.ServiceAccountName != "access-session" || pod.Labels[LabelKind] != "ssh" {
		t.Fatalf("the session pod is %v %v", pod, err)
	}
	var cfg Config
	_ = json.Unmarshal([]byte(pod.Annotations[AnnotationConfig]), &cfg)
	if cfg.Kind != "ssh" || cfg.Protocol != "ssh" || cfg.Params["username"] != "ops" || cfg.ParamFiles["public-key"] != "ssh-cert" {
		t.Fatalf("the agent configuration is %+v", cfg)
	}
}

// TestSSHRole: the role's name and its payload, field for field: user
// certificates for the listed accounts, five minutes, the pseudo-terminal
// extension alone; allowed_critical_options "" is OpenBao's "any" (it has no
// value for none), and the mount's arguments ask for none (TestSSHPlan).
func TestSSHRole(t *testing.T) {
	tg := sshTarget(accessv1.SSHTarget{Host: "192.0.2.10", Principals: []string{"ops", "deploy"}})
	if got := SSHRole(tg); got != "acc.acme.db1" {
		t.Fatalf("the role is %s", got)
	}
	b, _ := json.Marshal(SSHRolePayload(tg))
	want := `{"allow_host_certificates":false,"allow_user_certificates":true,"allow_user_key_ids":true,"allowed_critical_options":"","allowed_extensions":"permit-pty",` +
		`"allowed_users":"ops,deploy","allowed_users_template":false,"default_extensions":{"permit-pty":""},"default_user":"ops","key_type":"ca","max_ttl":"5m","ttl":"5m"}`
	if string(b) != want {
		t.Fatalf("the role payload is %s", b)
	}
}
