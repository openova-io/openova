package kinds

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// MaxLibrary is the most accounts a target of kind rdp holds, the same bound
// as its definition's (platform/guacamole/chart/crds/accesstarget.yaml).
const MaxLibrary = 16

// rdpCheckOut is the time a session's account is checked out for: the longest
// session of the kind, so the check-out never ends inside a session, and no
// longer than the login to OpenBao (role DatabaseRole, 55 minutes) whose
// revocation checks it in.
const rdpCheckOut = "55m"

var (
	// directoryAccount is a directory account name (sAMAccountName), as the definition allows it.
	directoryAccount = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,19}$`)
	// directoryDomain is a directory domain, a NetBIOS or a DNS name, as the definition allows it.
	directoryDomain = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9]*[A-Za-z0-9])?(\.[A-Za-z0-9]([-A-Za-z0-9]*[A-Za-z0-9])?)*$`)
	// dottedDigits is a host of digits and dots alone, which only an IPv4 address may be.
	dottedDigits = regexp.MustCompile(`^[0-9.]+$`)
)

// rdp is kind rdp: a Windows machine entered over RDP as a directory account
// the OpenBao LDAP engine checks out of the target's library for the session
// alone. The controller writes the target's library set (RDPLibrary), which
// names the accounts a session may be given; the session pod, in the target's
// own namespace, checks one free account out through its mount, and the
// account is checked in, its password changed, when the controller revokes
// the pod's login at the session's close. guacd signs in with network level
// authentication; the person never sees the password.
type rdp struct{}

func init() { Register(rdp{}) }

func (rdp) Name() string { return accessv1.KindRDP }

// Validate wants the rdp block: a host that is an IPv4 address or a DNS name,
// a port of 1 to 65535 or none (3389), a domain, one to MaxLibrary account
// names distinct regardless of case, and a longest window of at most RDPMaxDuration, since a
// session's account is checked out for that long.
func (rdp) Validate(t *accessv1.AccessTarget) field.ErrorList {
	at := field.NewPath("spec", "rdp")
	r := t.Spec.RDP
	if r == nil {
		return field.ErrorList{field.Required(at, "a target of kind rdp names its machine, domain and accounts")}
	}
	var errs field.ErrorList
	// A host of digits and dots alone is meant as an address: one that is no
	// IPv4 address (999.1.1.1) would else pass as a DNS name no lookup answers.
	if len(validation.IsDNS1123Subdomain(r.Host)) > 0 || (dottedDigits.MatchString(r.Host) && !ipv4(r.Host)) {
		errs = append(errs, field.Invalid(at.Child("host"), r.Host, "the host is an IPv4 address or a DNS name"))
	}
	if r.Port < 0 || r.Port > 65535 {
		errs = append(errs, field.Invalid(at.Child("port"), r.Port, "the port is 1 to 65535"))
	}
	if len(r.Domain) > 253 || !directoryDomain.MatchString(r.Domain) {
		errs = append(errs, field.Invalid(at.Child("domain"), r.Domain, "the domain is a NetBIOS or a DNS name"))
	}
	switch n := len(r.Library); {
	case n == 0:
		errs = append(errs, field.Required(at.Child("library"), "a target of kind rdp names at least one account"))
	case n > MaxLibrary:
		errs = append(errs, field.TooMany(at.Child("library"), n, MaxLibrary))
	}
	for i, a := range r.Library {
		switch {
		case !directoryAccount.MatchString(a):
			errs = append(errs, field.Invalid(at.Child("library").Index(i), a, "an account is a directory account name of at most 20 characters"))
		case slices.ContainsFunc(r.Library[:i], func(b string) bool { return strings.EqualFold(a, b) }):
			// A directory compares account names regardless of case: svc-a and SVC-A are one account.
			errs = append(errs, field.Duplicate(at.Child("library").Index(i), a))
		}
	}
	maxAt := field.NewPath("spec", "policy", "maxDuration")
	switch longest, err := t.MaxDuration(); {
	case err != nil:
		errs = append(errs, field.Invalid(maxAt, t.Spec.Policy.MaxDuration, err.Error()))
	case longest > accessv1.RDPMaxDuration:
		errs = append(errs, field.Invalid(maxAt, longest.String(), "a target of kind rdp allows a window of at most 55m"))
	}
	return errs
}

// RDPLibrary is the name of the OpenBao LDAP library set of a target of kind
// rdp: acc.<namespace>.<name>. A session pod's policy allows the check-out of
// its own namespace's sets alone, ldap/library/acc.<namespace>.* with a ttl of
// 55m and no other parameter; a namespace name holds no dot, so no other
// namespace's set shares that prefix.
func RDPLibrary(t *accessv1.AccessTarget) string { return "acc." + t.Namespace + "." + t.Name }

// RDPLibraryPayload is the body of ldap/library/<RDPLibrary>: the target's
// accounts, a check-out of 55 minutes at most, and check-in enforcement on, so
// only the token that checked an account out (or a revocation of it) checks
// it in.
func RDPLibraryPayload(t *accessv1.AccessTarget) map[string]any {
	return map[string]any{
		"service_account_names":        slices.Clone(t.Spec.RDP.Library),
		"ttl":                          rdpCheckOut,
		"max_ttl":                      rdpCheckOut,
		"disable_check_in_enforcement": false,
	}
}

// Plan runs the session pod in the target's namespace, as the target's
// service account access-session, logged in to OpenBao as DatabaseRole, and
// mounts the account it checks out of ldap/library/<RDPLibrary>/check-out.
//
// The user name and the password are two objects of ONE request. The OpenBao
// CSI provider keys its responses by secret path and method alone and asks
// OpenBao once for each key in a mount (openbao-csi-provider v2.0.3,
// internal/provider/provider.go, lines 51-54 and 108-129), so two objects
// that share path and method read one check-out, one account; a different
// path or method would check out two accounts and hand the session the name
// of one and the password of another. Their arguments are the same, so the
// one request is the same whichever object the provider reads first. The
// third object is the login's token accessor, which the agent reports so the
// controller revokes the login, and with it the check-out, at the session's
// close.
//
// A grant names no account; the session is given whichever account of the
// library is free, and refused when none is. The pod may send to the machine
// on its RDP port. guacd turns the sound off and maps no drive and no printer
// (their parameters are off unless set); the agent sets the clipboard from the
// session's controls, as for every kind. guacd accepts the certificate the
// machine presents (the definition names no certificate authority); the pod
// reaches that one address and no other.
func (k rdp) Plan(t *accessv1.AccessTarget, s *accessv1.AccessSession, _ HostPod, _ Env) (Plan, error) {
	if errs := k.Validate(t); len(errs) > 0 {
		return Plan{}, fmt.Errorf("target %s/%s: %w", t.Namespace, t.Name, errs.ToAggregate())
	}
	if s.Spec.Account != "" {
		return Plan{}, fmt.Errorf("target %s/%s: a session of kind rdp names no account, and %q is named", t.Namespace, t.Name, s.Spec.Account)
	}
	m := t.Spec.RDP
	port := strconv.Itoa(int(m.RDPPort()))
	checkOut := "ldap/library/" + RDPLibrary(t) + "/check-out"
	objects := []Object{
		{Name: "rdp-username", Path: checkOut, Method: "PUT", Key: "service_account_name", Args: map[string]string{"ttl": rdpCheckOut}},
		{Name: "rdp-password", Path: checkOut, Method: "PUT", Key: "password", Args: map[string]string{"ttl": rdpCheckOut}},
		{Name: "rdp-accessor", Path: "auth/token/lookup-self", Method: "GET", Key: "accessor"},
	}
	rule := EgressRule{ToPorts: []map[string][]map[string]string{{"ports": {{"port": port, "protocol": "TCP"}}}}}
	if ipv4(m.Host) {
		rule.ToCIDR = []string{m.Host + "/32"}
	} else {
		rule.ToFQDNs = []map[string]string{{"matchName": m.Host}}
	}
	return Plan{
		PodNamespace: t.Namespace,
		RoleName:     DatabaseRole,
		Objects:      objects,
		Protocol:     "rdp",
		Params:       map[string]string{"hostname": m.Host, "port": port, "domain": m.Domain, "security": "nla", "ignore-cert": "true", "disable-audio": "true"},
		ParamFiles:   map[string]string{"username": "rdp-username", "password": "rdp-password"},
		Egress:       []EgressRule{rule},
	}, nil
}
