package kinds

import (
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// The bounds of a target of kind ssh, the same as its definition's
// (platform/guacamole/chart/crds/accesstarget.yaml).
const (
	MaxPrincipals = 16
	maxHostKey    = 8192
)

// principal is an account name on a machine, as the definition allows it. It
// holds no dot, and neither does a namespace (a DNS label): so the scoped
// principal acc.<namespace>.<account> (SSHPrincipal) has one reading, and no
// target can list a principal of that form.
var principal = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// ReservedLogins are the accounts a machine the platform builds already has:
// root, the machine runner's catalyst-ops, the well-known accounts of the
// images and the system accounts the images ship. A target that names its
// Machine by reference, or a node of the cluster, names none of them as a
// principal; the virtual machine
// modules' variable access_logins and the definition's rule refuse the same
// list (infra/providers/{huawei,local}/day2/virtualmachine/variables.tf,
// platform/guacamole/chart/crds/accesstarget.yaml).
var ReservedLogins = []string{
	"root", "catalyst-ops",
	"ubuntu", "debian", "admin", "ec2-user", "centos", "rocky", "almalinux", "fedora", "cloud-user", "opc", "core", "default",
	"daemon", "bin", "sys", "sync", "games", "man", "lp", "mail", "news", "uucp", "proxy", "www-data", "backup", "list", "irc", "nobody",
	"systemd-network", "systemd-resolve", "messagebus", "sshd", "syslog", "_apt", "tss", "uuidd", "tcpdump", "landscape", "pollinate", "lxd", "usbmux",
}

// ssh is kind ssh: a machine entered over SSH with a certificate the OpenBao
// SSH engine signs for the session alone. The machine trusts the engine's
// certificate authority for user certificates (TrustedUserCAKeys); the
// controller writes the target's role, which names the accounts a
// certificate may carry (SSHRole), and the session pod, in the target's own
// namespace, asks for a key pair and its certificate through the mount.
type ssh struct{}

func init() { Register(ssh{}) }

func (ssh) Name() string { return accessv1.KindSSH }

// ValidHost holds when host is an IPv4 address or a DNS name. A dotted IPv4
// address is a DNS subdomain as well; an IPv6 one is not.
func ValidHost(host string) bool { return len(validation.IsDNS1123Subdomain(host)) == 0 }

// Validate wants the ssh block: exactly one of a host that is an IPv4 address
// or a DNS name and a machineRef that names a Machine, a port of 1 to 65535 or
// none (22), one to MaxPrincipals distinct account names, and a host key of
// one line when one is set. A node of the cluster (ssh.node) is named by its
// host, an IPv4 address. A target that names a Machine or a node names none of
// the ReservedLogins.
func (ssh) Validate(t *accessv1.AccessTarget) field.ErrorList {
	at := field.NewPath("spec", "ssh")
	s := t.Spec.SSH
	if s == nil {
		return field.ErrorList{field.Required(at, "a target of kind ssh names its machine and accounts")}
	}
	var errs field.ErrorList
	switch {
	case s.MachineRef != nil && s.Host != "":
		errs = append(errs, field.Forbidden(at.Child("machineRef"), "a target names its machine by host or by machineRef, not both"))
	case s.MachineRef != nil:
		if len(validation.IsDNS1123Subdomain(s.MachineRef.Name)) > 0 {
			errs = append(errs, field.Invalid(at.Child("machineRef", "name"), s.MachineRef.Name, "a Machine's name is a DNS subdomain"))
		}
	case s.Host == "":
		errs = append(errs, field.Required(at.Child("host"), "a target names its machine by host or by machineRef"))
	case !ValidHost(s.Host):
		errs = append(errs, field.Invalid(at.Child("host"), s.Host, "the host is an IPv4 address or a DNS name"))
	}
	if s.Node && (s.MachineRef != nil || (ValidHost(s.Host) && !ipv4(s.Host))) {
		errs = append(errs, field.Invalid(at.Child("node"), s.Node, "a node of the cluster is named by its host, an IPv4 address"))
	}
	if s.Port < 0 || s.Port > 65535 {
		errs = append(errs, field.Invalid(at.Child("port"), s.Port, "the port is 1 to 65535"))
	}
	switch n := len(s.Principals); {
	case n == 0:
		errs = append(errs, field.Required(at.Child("principals"), "a target of kind ssh names at least one account"))
	case n > MaxPrincipals:
		errs = append(errs, field.TooMany(at.Child("principals"), n, MaxPrincipals))
	}
	for i, p := range s.Principals {
		switch {
		case !principal.MatchString(p):
			errs = append(errs, field.Invalid(at.Child("principals").Index(i), p, "an account is a lower-case name of at most 32 characters"))
		case slices.Contains(s.Principals[:i], p):
			errs = append(errs, field.Duplicate(at.Child("principals").Index(i), p))
		case (s.MachineRef != nil || s.Node) && slices.Contains(ReservedLogins, p):
			errs = append(errs, field.Forbidden(at.Child("principals").Index(i), "a platform machine's image or system already has the account "+p+"; an access login is another"))
		}
	}
	if len(s.HostKey) > maxHostKey || strings.ContainsAny(s.HostKey, "\r\n") {
		errs = append(errs, field.Invalid(at.Child("hostKey"), "", "the host key is one known_hosts line"))
	}
	return errs
}

// ipv4 holds when host, a valid target's (no colon), is an IPv4 address.
func ipv4(host string) bool { return net.ParseIP(host) != nil }

// address is the machine a session of a valid target connects to: its host,
// or the address the target reconciler read from the Machine its machineRef
// names. That address counts only while status.machine names the same Machine
// and holds an IPv4 address or a DNS name: a target whose machineRef changed
// and is not reconciled yet has no address, and a session on it is refused.
func address(t *accessv1.AccessTarget) (string, error) {
	m := t.Spec.SSH
	if m.MachineRef == nil {
		return m.Host, nil
	}
	r := t.Status.Machine
	if r == nil || r.Name != m.MachineRef.Name || !ValidHost(r.Address) {
		return "", fmt.Errorf("target %s/%s: the address of Machine %s is not read yet", t.Namespace, t.Name, m.MachineRef.Name)
	}
	return r.Address, nil
}

// SSHRole is the name of the OpenBao SSH role of a target of kind ssh:
// acc.<namespace>.<name>. A session pod's policy allows the roles of its own
// namespace alone, ssh/issue/acc.<namespace>.*; a namespace name holds no dot,
// so no other namespace's role shares that prefix.
func SSHRole(t *accessv1.AccessTarget) string { return "acc." + t.Namespace + "." + t.Name }

// SSHPrincipal is the principal a certificate of target t names for account.
// For a target that names its Machine by reference it is
// acc.<the target's own namespace>.<account>, built here and never read from
// the spec: the machine's principals file of login <l> holds exactly
// acc.<the machine's namespace>.<l> (infra/providers/*/day2/virtualmachine/
// access.tf), so only a target of the machine's own namespace obtains a
// principal the machine accepts. A target that names a host keeps the bare
// account, as that host's own admin set its trust up; no principals file of a
// platform machine holds a bare name. A node of the cluster (ssh.node) is a
// platform machine too: its principals file holds acc.<the access namespace>.
// <login> (sovereign-ops node-ssh-trust, run on each node by the Plan of
// platform/system-upgrade-controller), and a node target lives in that
// namespace alone, so the node accepts the certificates of its own targets and
// of no other namespace's.
func SSHPrincipal(t *accessv1.AccessTarget, account string) string {
	if t.Spec.SSH.MachineRef == nil && !t.Spec.SSH.Node {
		return account
	}
	return "acc." + t.Namespace + "." + account
}

// SSHPrincipals is the SSHPrincipal of each of the target's accounts, in order.
func SSHPrincipals(t *accessv1.AccessTarget) []string {
	out := make([]string, len(t.Spec.SSH.Principals))
	for i, p := range t.Spec.SSH.Principals {
		out[i] = SSHPrincipal(t, p)
	}
	return out
}

// SSHRolePayload is the body of ssh/roles/<SSHRole>: user certificates only,
// for the target's principals alone (SSHPrincipal of each account) and the
// first one by default, for five
// minutes at most, with the session's UID as the key id, a pseudo-terminal
// and no forwarding of any kind.
//
// allow_user_key_ids lets the caller set the key id. The caller is the session
// pod's mount: the CSI provider sends the arguments this controller wrote into
// the mount class (key_id = the session's UID), with a token the kubelet
// obtains for the pod; the access-session-token admission policy refuses that
// account's token to anyone but a node, bound to a pod, and the session's
// containers mount no token. key_id_format cannot hold the UID: its template
// knows token_display_name, role_name and public_key_hash alone (OpenBao 2.7.2,
// docs/api/secret/ssh.mdx, lines 293-298).
//
// allowed_critical_options "" means ANY critical option: OpenBao 2.7.2 has no
// value for none ("To allow any critical options, set this to an empty
// string", ssh.mdx lines 244-247). Harmless here: the only caller is the
// session's mount, whose arguments name no critical option, so the
// certificate carries none; and an OpenSSH critical option (force-command,
// source-address, verify-required) only narrows a certificate.
func SSHRolePayload(t *accessv1.AccessTarget) map[string]any {
	users := SSHPrincipals(t)
	return map[string]any{
		"key_type":                 "ca",
		"allow_user_certificates":  true,
		"allow_host_certificates":  false,
		"allowed_users":            strings.Join(users, ","),
		"allowed_users_template":   false,
		"default_user":             users[0],
		"ttl":                      "5m",
		"max_ttl":                  "5m",
		"allow_user_key_ids":       true,
		"default_extensions":       map[string]string{"permit-pty": ""},
		"allowed_extensions":       "permit-pty",
		"allowed_critical_options": "",
	}
}

// Plan runs the session pod in the target's namespace, as the target's
// service account access-session, and mounts a fresh ed25519 key pair with
// its certificate from ssh/issue/<SSHRole>: one request, since the two
// objects share path, method and arguments, valid for the principal of the
// session's account alone (SSHPrincipal), five minutes, its key id the
// session's UID; the session signs in as the account. guacd takes the
// certificate line as its public key and checks the machine's host key when
// the target names one. The pod may send to the machine on its SSH port. The
// machine is the target's host, or the address read from its Machine. A node
// of the cluster (ssh.node) is planned only in the access namespace, and its
// pod reaches it as a cluster entity, host or remote-node: Cilium matches a
// node's address by entity, never by a toCIDR rule.
func (k ssh) Plan(t *accessv1.AccessTarget, s *accessv1.AccessSession, _ HostPod, env Env) (Plan, error) {
	if errs := k.Validate(t); len(errs) > 0 {
		return Plan{}, fmt.Errorf("target %s/%s: %w", t.Namespace, t.Name, errs.ToAggregate())
	}
	m := t.Spec.SSH
	if m.Node && t.Namespace != env.AccessNamespace {
		return Plan{}, fmt.Errorf("target %s/%s: a target of a cluster node is in namespace %s alone", t.Namespace, t.Name, env.AccessNamespace)
	}
	if !m.Allows(s.Spec.Account) {
		return Plan{}, fmt.Errorf("target %s/%s: account %q is not one of its principals %s", t.Namespace, t.Name, s.Spec.Account, strings.Join(m.Principals, ", "))
	}
	host, err := address(t)
	if err != nil {
		return Plan{}, err
	}
	port := strconv.Itoa(int(m.SSHPort()))
	args := map[string]string{"valid_principals": SSHPrincipal(t, s.Spec.Account), "cert_type": "user", "key_type": "ed25519", "key_id": string(s.UID), "ttl": "5m"}
	objects := []Object{}
	for _, f := range [][2]string{{"ssh-key", "private_key"}, {"ssh-cert", "signed_key"}} {
		objects = append(objects, Object{Name: f[0], Path: "ssh/issue/" + SSHRole(t), Method: "PUT", Key: f[1], Args: args})
	}
	params := map[string]string{"hostname": host, "port": port, "username": s.Spec.Account}
	if m.HostKey != "" {
		params["host-key"] = m.HostKey
	}
	rule := EgressRule{ToPorts: []map[string][]map[string]string{{"ports": {{"port": port, "protocol": "TCP"}}}}}
	switch {
	case m.Node:
		rule.ToEntities = []string{"host", "remote-node"}
	case ipv4(host):
		rule.ToCIDR = []string{host + "/32"}
	default:
		rule.ToFQDNs = []map[string]string{{"matchName": host}}
	}
	return Plan{
		PodNamespace: t.Namespace,
		RoleName:     "access-session",
		Objects:      objects,
		Protocol:     "ssh",
		Params:       params,
		ParamFiles:   map[string]string{"private-key": "ssh-key", "public-key": "ssh-cert"},
		Terminal:     true,
		Egress:       []EgressRule{rule},
	}, nil
}
