package kinds

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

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
		{"a Machine instead of a host", func(m *accessv1.SSHTarget) { m.Host, m.MachineRef = "", &accessv1.LocalRef{Name: "vm-1"} }, nil},
		{"a host and a Machine", func(m *accessv1.SSHTarget) { m.MachineRef = &accessv1.LocalRef{Name: "vm-1"} }, []string{"spec.ssh.machineRef"}},
		{"a Machine without a name", func(m *accessv1.SSHTarget) { m.Host, m.MachineRef = "", &accessv1.LocalRef{} }, []string{"spec.ssh.machineRef.name"}},
		{"a Machine named in upper case", func(m *accessv1.SSHTarget) { m.Host, m.MachineRef = "", &accessv1.LocalRef{Name: "VM-1"} }, []string{"spec.ssh.machineRef.name"}},
		{"a Machine and a bad port", func(m *accessv1.SSHTarget) {
			m.Host, m.MachineRef, m.Port = "", &accessv1.LocalRef{Name: "vm-1"}, 0x10000
		},
			[]string{"spec.ssh.port"}},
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
		{"an account opening on a hyphen", func(m *accessv1.SSHTarget) { m.Principals = []string{"ops", "-ops"} }, []string{"spec.ssh.principals[1]"}},
		{"an account of the scoped form", func(m *accessv1.SSHTarget) { m.Principals = []string{"acc.acme.ops"} }, []string{"spec.ssh.principals[0]"}},
		{"a Machine and an image's account", func(m *accessv1.SSHTarget) {
			m.Host, m.MachineRef, m.Principals = "", &accessv1.LocalRef{Name: "vm-1"}, []string{"ops", "ubuntu"}
		},
			[]string{"spec.ssh.principals[1]"}},
		{"a Machine and a system account", func(m *accessv1.SSHTarget) {
			m.Host, m.MachineRef, m.Principals = "", &accessv1.LocalRef{Name: "vm-1"}, []string{"sshd"}
		},
			[]string{"spec.ssh.principals[0]"}},
		{"a host and an image's account", func(m *accessv1.SSHTarget) { m.Principals = []string{"ops", "ubuntu"} }, nil},
		{"a node named by its IPv4 address", func(m *accessv1.SSHTarget) { m.Node = true }, nil},
		{"a node named by a DNS name", func(m *accessv1.SSHTarget) { m.Node, m.Host = true, "node-1.acme.example" }, []string{"spec.ssh.node"}},
		{"a node named by a Machine", func(m *accessv1.SSHTarget) {
			m.Node, m.Host, m.MachineRef = true, "", &accessv1.LocalRef{Name: "vm-1"}
		},
			[]string{"spec.ssh.node"}},
		{"a node with no host", func(m *accessv1.SSHTarget) { m.Node, m.Host = true, "" }, []string{"spec.ssh.host"}},
		{"a node and an image's account", func(m *accessv1.SSHTarget) { m.Node, m.Principals = true, []string{"ops", "ubuntu"} }, []string{"spec.ssh.principals[1]"}},
		{"a node by a DNS name and a system account", func(m *accessv1.SSHTarget) {
			m.Node, m.Host, m.Principals = true, "node-1.acme.example", []string{"sshd"}
		},
			[]string{"spec.ssh.node", "spec.ssh.principals[0]"}},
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
	none := ok
	none.Host = ""
	if errs := (ssh{}).Validate(sshTarget(none)); len(errs) != 1 || errs[0].Type != field.ErrorTypeRequired {
		t.Errorf("a target with neither host nor machineRef: %v, want the host required", errs)
	}
	both := ok
	both.MachineRef = &accessv1.LocalRef{Name: "vm-1"}
	if errs := (ssh{}).Validate(sshTarget(both)); len(errs) != 1 || errs[0].Type != field.ErrorTypeForbidden {
		t.Errorf("a target with a host and a machineRef: %v, want the machineRef forbidden", errs)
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

// TestSSHPlanFromMachine: a target that names a Machine connects to the address
// status.machine holds for that same Machine, and to nothing else: no address
// read yet, an address read for the Machine the target named before, and an
// address that is not an IPv4 address or a DNS name each refuse the session.
func TestSSHPlanFromMachine(t *testing.T) {
	ports := []map[string][]map[string]string{{"ports": {{"port": "22", "protocol": "TCP"}}}}
	cases := []struct {
		name     string
		resolved *accessv1.ResolvedMachine
		hostname string
		egress   []EgressRule
	}{
		{"an IPv4 address read", &accessv1.ResolvedMachine{Name: "vm-1", Address: "198.51.100.7"}, "198.51.100.7",
			[]EgressRule{{ToCIDR: []string{"198.51.100.7/32"}, ToPorts: ports}}},
		{"a DNS name read", &accessv1.ResolvedMachine{Name: "vm-1", Address: "vm-1.acme.example"}, "vm-1.acme.example",
			[]EgressRule{{ToFQDNs: []map[string]string{{"matchName": "vm-1.acme.example"}}, ToPorts: ports}}},
		{"no address read yet", nil, "", nil},
		{"the address of the Machine named before", &accessv1.ResolvedMachine{Name: "vm-0", Address: "198.51.100.6"}, "", nil},
		{"an IPv6 address read", &accessv1.ResolvedMachine{Name: "vm-1", Address: "2001:db8::7"}, "", nil},
		{"an empty address read", &accessv1.ResolvedMachine{Name: "vm-1"}, "", nil},
	}
	k, _ := Get(accessv1.KindSSH)
	for _, c := range cases {
		tgt := sshTarget(accessv1.SSHTarget{MachineRef: &accessv1.LocalRef{Name: "vm-1"}, Principals: []string{"ops"}})
		tgt.Status.Machine = c.resolved
		got, err := k.Plan(tgt, sshSession("ops"), HostPod{}, env)
		if c.hostname == "" {
			if err == nil || err.Error() != "target acme/db1: the address of Machine vm-1 is not read yet" {
				t.Errorf("%s: the error is %v, want the address of Machine vm-1 not read yet", c.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got.Params["hostname"] != c.hostname || got.Params["port"] != "22" || !reflect.DeepEqual(got.Egress, c.egress) {
			t.Errorf("%s: the connection is %v and the egress %+v, want %s:22 and %+v", c.name, got.Params, got.Egress, c.hostname, c.egress)
		}
		// The session signs in as the account; its certificate names the
		// account scoped to the target's own namespace.
		for _, o := range got.Objects {
			if o.Args["valid_principals"] != "acc.acme.ops" || got.Params["username"] != "ops" {
				t.Errorf("%s: %s names %q for the user %q, want acc.acme.ops for ops", c.name, o.Name, o.Args["valid_principals"], got.Params["username"])
			}
		}
	}
}

// TestSSHPlanNode: a target of a cluster node lives in the access namespace,
// where its pod runs; the certificate names the account scoped to that
// namespace, the session signs in as the account, and the pod reaches the node
// as a cluster entity on the SSH port alone. The same target in any other
// namespace has no plan.
func TestSSHPlanNode(t *testing.T) {
	k, _ := Get(accessv1.KindSSH)
	node := accessv1.SSHTarget{Host: "10.0.1.4", Node: true, Principals: []string{"catalyst"}}
	tg := sshTarget(node)
	tg.Name, tg.Namespace = "node-cp-1", env.AccessNamespace
	got, err := k.Plan(tg, sshSession("catalyst"), HostPod{}, env)
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]string{"valid_principals": "acc.guacamole.catalyst", "cert_type": "user", "key_type": "ed25519", "key_id": string(session.UID), "ttl": "5m"}
	want := Plan{PodNamespace: "guacamole", RoleName: "access-session", Protocol: "ssh", Terminal: true,
		Objects: []Object{{Name: "ssh-key", Path: "ssh/issue/acc.guacamole.node-cp-1", Method: "PUT", Key: "private_key", Args: args},
			{Name: "ssh-cert", Path: "ssh/issue/acc.guacamole.node-cp-1", Method: "PUT", Key: "signed_key", Args: args}},
		ParamFiles: map[string]string{"private-key": "ssh-key", "public-key": "ssh-cert"},
		Params:     map[string]string{"hostname": "10.0.1.4", "port": "22", "username": "catalyst"},
		Egress:     []EgressRule{{ToEntities: []string{"host", "remote-node"}, ToPorts: []map[string][]map[string]string{{"ports": {{"port": "22", "protocol": "TCP"}}}}}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the plan of a node is\n%+v\nwant\n%+v", got, want)
	}
	pol := Policy(accessv1.KindSSH, got, sshSession("catalyst"), env)
	b, _ := json.Marshal(pol.Object["spec"].(map[string]any)["egress"].([]any)[1])
	if w := `{"toEntities":["host","remote-node"],"toPorts":[{"ports":[{"port":"22","protocol":"TCP"}]}]}`; string(b) != w || pol.GetNamespace() != "guacamole" {
		t.Fatalf("the egress to a node is %s in %s, want %s in guacamole", b, pol.GetNamespace(), w)
	}
	if p := SSHRolePayload(tg); p["allowed_users"] != "acc.guacamole.catalyst" || p["default_user"] != "acc.guacamole.catalyst" {
		t.Fatalf("the role of a node signs for %v (default %v), want acc.guacamole.catalyst", p["allowed_users"], p["default_user"])
	}
	for _, ns := range []string{"acme", "kube-system"} {
		other := sshTarget(node)
		other.Namespace = ns
		if _, err := k.Plan(other, sshSession("catalyst"), HostPod{}, env); err == nil || err.Error() != "target "+ns+"/db1: a target of a cluster node is in namespace guacamole alone" {
			t.Errorf("a node target in %s: %v, want it refused", ns, err)
		}
	}
	// Without the marker the same address in the access namespace is a host
	// like any other: the bare account and a toCIDR rule.
	plain := sshTarget(accessv1.SSHTarget{Host: "10.0.1.4", Principals: []string{"catalyst"}})
	plain.Namespace = env.AccessNamespace
	p, err := k.Plan(plain, sshSession("catalyst"), HostPod{}, env)
	if err != nil || p.Objects[0].Args["valid_principals"] != "catalyst" || !reflect.DeepEqual(p.Egress[0].ToCIDR, []string{"10.0.1.4/32"}) || p.Egress[0].ToEntities != nil {
		t.Fatalf("a host target in the access namespace: %+v %v", p, err)
	}
}

// The files of the repository these tests compare with, from this package.
const (
	huaweiModule      = "../../../../../infra/providers/huawei/day2/virtualmachine/"
	localModule       = "../../../../../infra/providers/local/day2/virtualmachine/"
	huaweiAccessTF    = huaweiModule + "access.tf"
	localAccessTF     = localModule + "access.tf"
	huaweiVariablesTF = huaweiModule + "variables.tf"
	localVariablesTF  = localModule + "variables.tf"
	accessTargetCRD   = "../../../../../platform/guacamole/chart/crds/accesstarget.yaml"
)

// readFixed reads one of the fixed files above. Each read names its path as a
// constant, so no file is read through a variable.
func readFixed(t *testing.T, name string) []byte {
	t.Helper()
	var raw []byte
	var err error
	switch name {
	case huaweiAccessTF:
		raw, err = os.ReadFile(huaweiAccessTF)
	case localAccessTF:
		raw, err = os.ReadFile(localAccessTF)
	case huaweiVariablesTF:
		raw, err = os.ReadFile(huaweiVariablesTF)
	case localVariablesTF:
		raw, err = os.ReadFile(localVariablesTF)
	case accessTargetCRD:
		raw, err = os.ReadFile(accessTargetCRD)
	default:
		t.Fatalf("%s is not a fixed file of these tests", name)
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// accessFiles are the virtual machine modules of both packs, which write the
// principals file of each access login.
var accessFiles = []string{huaweiAccessTF, localAccessTF}

// principalsFile renders, from the module in file, the principals file of
// login on a machine of namespace ns.
func principalsFile(t *testing.T, file, ns, login string) string {
	t.Helper()
	raw := readFixed(t, file)
	m := regexp.MustCompile(`\[for l in var\.access_logins : \{ path = "/etc/ssh/auth_principals/\$\{l\}", permissions = "0644", content = "([^"]*)" \}\]`).FindSubmatch(raw)
	if m == nil {
		t.Fatalf("%s writes no principals file for each access login", file)
	}
	out := strings.NewReplacer("${var.machine_namespace}", ns, "${l}", login, `\n`, "\n").Replace(string(m[1]))
	if strings.Contains(out, "${") {
		t.Fatalf("%s: the principals file %q reads more than the namespace and the login", file, m[1])
	}
	return out
}

// TestSSHPrincipalBothSides renders both sides of a sign-in on a machine of
// namespace acme with the login ops: the module's principals file holds, as
// its one line, exactly the principal the controller asks for a target of
// acme that names the machine by reference; a target of namespace other that
// names the same machine by its address asks for the bare account, which the
// file does not hold, so the machine refuses it.
func TestSSHPrincipalBothSides(t *testing.T) {
	mine := sshTarget(accessv1.SSHTarget{MachineRef: &accessv1.LocalRef{Name: "vm-1"}, Principals: []string{"ops"}})
	mine.Status.Machine = &accessv1.ResolvedMachine{Name: "vm-1", Address: "198.51.100.7"}
	theirs := sshTarget(accessv1.SSHTarget{Host: "198.51.100.7", Principals: []string{"ops"}})
	theirs.Namespace = "other"
	asked := func(tg *accessv1.AccessTarget) string {
		p, err := (ssh{}).Plan(tg, sshSession("ops"), HostPod{}, env)
		if err != nil {
			t.Fatal(err)
		}
		return p.Objects[1].Args["valid_principals"]
	}
	for _, f := range accessFiles {
		file := principalsFile(t, f, "acme", "ops")
		if file != asked(mine)+"\n" {
			t.Errorf("%s: the principals file of ops is %q; the target of acme by reference asks for %q", f, file, asked(mine))
		}
		if strings.Contains("\n"+file, "\n"+asked(theirs)+"\n") {
			t.Errorf("%s: the principals file of ops %q holds %q, which the target of other by address asks for", f, file, asked(theirs))
		}
	}
}

// TestSSHScopedPrincipalHasOneReading: no target lists a principal holding a
// dot (the principal pattern ^[a-z_][a-z0-9_-]{0,31}$, the same in the
// definition's items pattern and the modules' access_logins validation) and a
// namespace is a DNS label (no dot), so acc.<namespace>.<account> reads one way
// and no target, of any namespace, names it as its own account.
func TestSSHScopedPrincipalHasOneReading(t *testing.T) {
	for _, m := range []accessv1.SSHTarget{
		{Host: "198.51.100.7", Principals: []string{"acc.acme.ops"}},
		{Host: "198.51.100.7", Principals: []string{"acme.ops"}},
		{MachineRef: &accessv1.LocalRef{Name: "vm-1"}, Principals: []string{"acc.acme.ops"}},
	} {
		if errs := (ssh{}).Validate(sshTarget(m)); len(errs) != 1 || errs[0].Field != "spec.ssh.principals[0]" || errs[0].Type != field.ErrorTypeInvalid {
			t.Errorf("a target listing %v: %v, want the principal invalid", m.Principals, errs)
		}
	}
	if len(validation.IsDNS1123Label("acme.other")) == 0 {
		t.Error("a namespace may hold a dot")
	}
}

// TestSSHReservedLoginsAreOneList: the virtual machine modules of both packs
// and the definition refuse the very logins ReservedLogins names, in order;
// each is refused for a target that names a Machine and allowed for one that
// names a host (whose own admin set up its trust).
func TestSSHReservedLoginsAreOneList(t *testing.T) {
	quoted := regexp.MustCompile(`["']([^"']*)["']`)
	for file, marker := range map[string]string{
		huaweiVariablesTF: "setintersection(var.access_logins, [",
		localVariablesTF:  "setintersection(var.access_logins, [",
		accessTargetCRD:   "self.principals.all(p, !(p in [",
	} {
		raw := readFixed(t, file)
		_, rest, found := strings.Cut(string(raw), marker)
		list, _, closed := strings.Cut(rest, "]")
		if !found || !closed {
			t.Errorf("%s holds no list after %q", file, marker)
			continue
		}
		var got []string
		for _, m := range quoted.FindAllStringSubmatch(list, -1) {
			got = append(got, m[1])
		}
		if !slices.Equal(got, ReservedLogins) {
			t.Errorf("%s refuses %v, want %v", file, got, ReservedLogins)
		}
	}
	for _, l := range ReservedLogins {
		named := sshTarget(accessv1.SSHTarget{MachineRef: &accessv1.LocalRef{Name: "vm-1"}, Principals: []string{"ops", l}})
		if errs := (ssh{}).Validate(named); len(errs) != 1 || errs[0].Field != "spec.ssh.principals[1]" || errs[0].Type != field.ErrorTypeForbidden {
			t.Errorf("a target naming a Machine with the login %s: %v, want it forbidden", l, errs)
		}
		node := sshTarget(accessv1.SSHTarget{Host: "10.0.1.4", Node: true, Principals: []string{"ops", l}})
		if errs := (ssh{}).Validate(node); len(errs) != 1 || errs[0].Field != "spec.ssh.principals[1]" || errs[0].Type != field.ErrorTypeForbidden {
			t.Errorf("a target of a cluster node with the login %s: %v, want it forbidden", l, errs)
		}
		if errs := (ssh{}).Validate(sshTarget(accessv1.SSHTarget{Host: "198.51.100.7", Principals: []string{l}})); len(errs) != 0 {
			t.Errorf("a target naming a host with the account %s: %v, want none", l, errs)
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
	// A target that names its Machine: the role signs for the accounts scoped
	// to the target's own namespace, and for nothing else.
	tg = sshTarget(accessv1.SSHTarget{MachineRef: &accessv1.LocalRef{Name: "vm-1"}, Principals: []string{"ops", "deploy"}})
	p := SSHRolePayload(tg)
	if p["allowed_users"] != "acc.acme.ops,acc.acme.deploy" || p["default_user"] != "acc.acme.ops" {
		t.Fatalf("the role of a target naming its Machine signs for %v (default %v), want acc.acme.ops,acc.acme.deploy (default acc.acme.ops)", p["allowed_users"], p["default_user"])
	}
}
