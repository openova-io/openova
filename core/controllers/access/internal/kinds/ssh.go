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

// principal is an account name on a machine, as the definition allows it.
var principal = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// ssh is kind ssh: a machine entered over SSH with a certificate the OpenBao
// SSH engine signs for the session alone. The machine trusts the engine's
// certificate authority for user certificates (TrustedUserCAKeys); the
// controller writes the target's role, which names the accounts a
// certificate may carry (SSHRole), and the session pod, in the target's own
// namespace, asks for a key pair and its certificate through the mount.
type ssh struct{}

func init() { Register(ssh{}) }

func (ssh) Name() string { return accessv1.KindSSH }

// Validate wants the ssh block: a host that is an IPv4 address or a DNS name,
// a port of 1 to 65535 or none (22), one to MaxPrincipals distinct account
// names, and a host key of one line when one is set.
func (ssh) Validate(t *accessv1.AccessTarget) field.ErrorList {
	at := field.NewPath("spec", "ssh")
	s := t.Spec.SSH
	if s == nil {
		return field.ErrorList{field.Required(at, "a target of kind ssh names its machine and accounts")}
	}
	var errs field.ErrorList
	// A dotted IPv4 address is a DNS subdomain as well; an IPv6 one is not.
	if len(validation.IsDNS1123Subdomain(s.Host)) > 0 {
		errs = append(errs, field.Invalid(at.Child("host"), s.Host, "the host is an IPv4 address or a DNS name"))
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
		}
	}
	if len(s.HostKey) > maxHostKey || strings.ContainsAny(s.HostKey, "\r\n") {
		errs = append(errs, field.Invalid(at.Child("hostKey"), "", "the host key is one known_hosts line"))
	}
	return errs
}

// ipv4 holds when host, a valid target's (no colon), is an IPv4 address.
func ipv4(host string) bool { return net.ParseIP(host) != nil }

// SSHRole is the name of the OpenBao SSH role of a target of kind ssh:
// acc.<namespace>.<name>. A session pod's policy allows the roles of its own
// namespace alone, ssh/issue/acc.<namespace>.*; a namespace name holds no dot,
// so no other namespace's role shares that prefix.
func SSHRole(t *accessv1.AccessTarget) string { return "acc." + t.Namespace + "." + t.Name }

// SSHRolePayload is the body of ssh/roles/<SSHRole>: user certificates only,
// for the target's accounts alone and the first one by default, for five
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
	return map[string]any{
		"key_type":                 "ca",
		"allow_user_certificates":  true,
		"allow_host_certificates":  false,
		"allowed_users":            strings.Join(t.Spec.SSH.Principals, ","),
		"allowed_users_template":   false,
		"default_user":             t.Spec.SSH.Principals[0],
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
// objects share path, method and arguments, valid for the session's account
// alone, five minutes, its key id the session's UID. guacd takes the
// certificate line as its public key and checks the machine's host key when
// the target names one. The pod may send to the machine on its SSH port.
func (k ssh) Plan(t *accessv1.AccessTarget, s *accessv1.AccessSession, _ HostPod, _ Env) (Plan, error) {
	if errs := k.Validate(t); len(errs) > 0 {
		return Plan{}, fmt.Errorf("target %s/%s: %w", t.Namespace, t.Name, errs.ToAggregate())
	}
	m := t.Spec.SSH
	if !m.Allows(s.Spec.Account) {
		return Plan{}, fmt.Errorf("target %s/%s: account %q is not one of its principals %s", t.Namespace, t.Name, s.Spec.Account, strings.Join(m.Principals, ", "))
	}
	port := strconv.Itoa(int(m.SSHPort()))
	args := map[string]string{"valid_principals": s.Spec.Account, "cert_type": "user", "key_type": "ed25519", "key_id": string(s.UID), "ttl": "5m"}
	objects := []Object{}
	for _, f := range [][2]string{{"ssh-key", "private_key"}, {"ssh-cert", "signed_key"}} {
		objects = append(objects, Object{Name: f[0], Path: "ssh/issue/" + SSHRole(t), Method: "PUT", Key: f[1], Args: args})
	}
	params := map[string]string{"hostname": m.Host, "port": port, "username": s.Spec.Account}
	if m.HostKey != "" {
		params["host-key"] = m.HostKey
	}
	rule := EgressRule{ToPorts: []map[string][]map[string]string{{"ports": {{"port": port, "protocol": "TCP"}}}}}
	if ipv4(m.Host) {
		rule.ToCIDR = []string{m.Host + "/32"}
	} else {
		rule.ToFQDNs = []map[string]string{{"matchName": m.Host}}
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
