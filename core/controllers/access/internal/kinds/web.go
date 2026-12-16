package kinds

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// MaxAllowedHosts is the most hosts a target of kind web allows, the same
// bound as its definition's (platform/guacamole/chart/crds/accesstarget.yaml).
const MaxAllowedHosts = 16

// The browser's screen, the display Xvnc draws and guacd records.
const (
	webWidth  = "1280"
	webHeight = "800"
)

// ClusterDomain is the cluster's DNS domain, under which a target of kind web
// names a Service of its own namespace and nothing else.
const ClusterDomain = "cluster.local"

var (
	// webURL is the address a session opens, as the definition allows it: https,
	// a DNS name of lower-case labels of at most 63 characters, no port, no
	// user, an optional path in which each % opens an escape of two hex digits.
	webURL = regexp.MustCompile(`^https://([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?([/?#]([!-$&-\[\]-~]|%[0-9A-Fa-f]{2})*)?$`)
	// webHost is one host a session may reach, as the definition allows it: two
	// labels or more, the last opening on a letter, which no address literal
	// does in any written form (a URL parser reads a host as IPv4 only when its
	// last label is a number).
	webHost = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
	// webService is the one form of the cluster's domain a host may take, a
	// Service written <service>.<namespace>.svc or with the cluster's domain
	// after it; the second group is the namespace.
	webService = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?\.([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)\.svc(\.cluster\.local)?$`)
	// webAccount is the OpenBao path of a sign-in's account, as the definition
	// allows it: the shared or the session role's own data of a namespace, the
	// first group, in segments none of which opens on a dot.
	webAccount = regexp.MustCompile(`^mounted/data/([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)/(shared|sa/access-session)/[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)
)

// MaxFillText is the most characters of a selector of a sign-in, the same
// bound as the definition's.
const MaxFillText = 512

// The browser launcher of the browser image (ACC-212) and the socket it offers
// the agent in the pod's /tmp.
const (
	webLauncher = "/usr/local/bin/access-browser-launcher"
	webSocket   = "fill/fill.sock"
)

// FillText says why a text an Organization writes for a page may not reach it,
// or returns "" when it may: at least one and at most limit characters, none of
// them a control character. The agent passes it to the page as data alone.
func FillText(s string, limit int) string {
	switch {
	case s == "":
		return "is empty"
	case utf8.RuneCountInString(s) > limit:
		return fmt.Sprintf("is longer than %d characters", limit)
	case strings.ContainsFunc(s, unicode.IsControl):
		return "holds a control character"
	}
	return ""
}

// HostRule says why a host may not be one a session of kind web reaches, or
// returns "" when it may: it is a public DNS name (no address literal, not
// localhost, nothing under it, nothing of the cluster's domain) or a Service
// of the target's own namespace, namespace. The definition's rules
// (platform/guacamole/chart/crds/accesstarget.yaml) refuse all of it but the
// namespace, which a definition cannot see; TestWebHostsAreOneList holds the
// two to one list.
func HostRule(h, namespace string) string {
	switch {
	case len(h) > 253 || !webHost.MatchString(h):
		return "a host is a DNS name of two or more lower-case labels of at most 63 characters, the last opening on a letter, so never an address literal"
	case strings.HasSuffix(h, ".localhost"):
		return "a host is never localhost or a name under it"
	case strings.HasSuffix(h, ".pod") || strings.Contains(h, ".pod."):
		return "a host is never the name of a pod"
	case !strings.HasSuffix(h, ".svc") && h != ClusterDomain && !strings.HasSuffix(h, "."+ClusterDomain):
		return ""
	}
	m := webService.FindStringSubmatch(h)
	switch {
	case m == nil:
		return "a host of the cluster's domain is a Service, written <service>.<namespace>.svc or <service>.<namespace>.svc." + ClusterDomain
	case m[2] != namespace:
		return "a host of the cluster's domain is a Service of the target's own namespace " + namespace
	}
	return ""
}

// web is kind web: one web application opened in a browser that runs in the
// session pod itself, a container with no credential and no profile that
// keeps, drawn on a display of its own (Xvnc on the pod's loopback), which
// guacd reads over VNC and records like any other session. The browser opens
// the target's address and reaches the target's allowed hosts on 443 and no
// other: the browser resolves no other name and sends every other request, and
// every request to another port, to a port nothing listens on, so the pod's
// own ports (the agent's, guacd's) and the cluster endpoints every session pod
// may reach (the controller's, the DNS service) are closed to a page. A page
// chosen by an Organization never reaches the platform: a host is a public
// name or a Service of the target's own namespace (HostRule).
type web struct{}

func init() { Register(web{}) }

func (web) Name() string { return accessv1.KindWeb }

// Validate wants the web block: an https address of at most 2048 characters
// with no port and no user, whose host is one of the allowed hosts, and one to
// MaxAllowedHosts distinct hosts that HostRule lets by in the target's own
// namespace, the object's and never text of its spec.
func (web) Validate(t *accessv1.AccessTarget) field.ErrorList {
	at := field.NewPath("spec", "web")
	w := t.Spec.Web
	if w == nil {
		return field.ErrorList{field.Required(at, "a target of kind web names its address and the hosts it may reach")}
	}
	var errs field.ErrorList
	switch n := len(w.AllowedHosts); {
	case n == 0:
		errs = append(errs, field.Required(at.Child("allowedHosts"), "a target of kind web allows at least one host"))
	case n > MaxAllowedHosts:
		errs = append(errs, field.TooMany(at.Child("allowedHosts"), n, MaxAllowedHosts))
	}
	for i, h := range w.AllowedHosts {
		why := HostRule(h, t.Namespace)
		switch {
		case why != "":
			errs = append(errs, field.Invalid(at.Child("allowedHosts").Index(i), h, why))
		case slices.Contains(w.AllowedHosts[:i], h):
			errs = append(errs, field.Duplicate(at.Child("allowedHosts").Index(i), h))
		}
	}
	// The pattern leaves no room for a user or a port in the authority, so the
	// host is what follows https:// up to the first /, ? or #, read as the
	// definition reads it.
	host := strings.TrimPrefix(w.URL, "https://")
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	switch {
	case len(w.URL) > 2048 || !webURL.MatchString(w.URL):
		errs = append(errs, field.Invalid(at.Child("url"), w.URL, "the address is an https address of a DNS name, with no port and no user"))
	case !slices.Contains(w.AllowedHosts, host):
		errs = append(errs, field.Invalid(at.Child("url"), w.URL, "the address's host is one of the allowed hosts"))
	}
	if f := w.SignIn; f != nil {
		in := at.Child("signIn")
		for _, s := range []struct {
			name, text string
			optional   bool
		}{{"usernameSelector", f.UsernameSelector, false}, {"passwordSelector", f.PasswordSelector, false},
			{"submitSelector", f.SubmitSelector, false}, {"successSelector", f.SuccessSelector, true}} {
			if why := FillText(s.text, MaxFillText); why != "" && (s.text != "" || !s.optional) {
				errs = append(errs, field.Invalid(in.Child(s.name), s.text, "a selector "+why))
			}
		}
		m := webAccount.FindStringSubmatch(f.CredentialPath)
		switch {
		case len(f.CredentialPath) > MaxFillText || m == nil:
			errs = append(errs, field.Invalid(in.Child("credentialPath"), f.CredentialPath,
				"the account is a path mounted/data/<namespace>/shared/... or mounted/data/<namespace>/sa/access-session/..., no segment opening on a dot"))
		case m[1] != t.Namespace:
			errs = append(errs, field.Invalid(in.Child("credentialPath"), f.CredentialPath, "the account is one of the target's own namespace "+t.Namespace))
		}
	}
	return errs
}

// Plan runs the session pod in the target's namespace, under the login role
// access-session, with one more container, browser: Chromium in kiosk mode on
// the display of Xvnc, which listens on the loopback alone (port 5900, no VNC
// password, which only the pod's own containers reach), started together by
// xinit. guacd connects to it over VNC; the agent records the session and sets
// the clipboard from the session's controls, as for every kind.
//
// The browser holds no credential and mounts nothing but the pod's memory
// /tmp, so nothing it keeps outlives the pod. Its reach is closed three times
// over: the browser resolves no other name (host resolver rules); every
// request to a host that is not allowed, or to an allowed host on a port other
// than 443, a loopback address included, goes to a proxy on the loopback port
// 9, where no container of the pod listens, so an address literal fails as
// well; and the pod's network policy allows, on TCP 443 alone, the public
// hosts by name (toFQDNs) and, when a host is a Service of the target's
// namespace, the pods of that namespace (toEndpoints, the port the Service
// sends to, since the policy judges a connection after the Service's address
// is translated; toFQDNs never matches a pod of the cluster). The policy
// cannot tell the browser from the agent and never sees the pod's own address
// or its loopback: what keeps a page from the agent's and the controller's
// ports is the browser's proxy rule and the host rules. Its managed policy
// (images/browser/session.json) turns off downloads, the developer tools,
// printing, the password manager and the file and internal pages; xinit starts
// the image's launcher, which writes that policy into the pod's /tmp, where the
// image links Chromium's managed policy folder, and starts Chromium. No
// argument opens a debugging port.
//
// The pod's mount holds the accessor of its own token, which the mount
// provider needs (a mount class names at least one object); the agent reports
// none, and the login ends with its ttl (10 minutes at most). A grant names no
// account. A target with a sign-in adds the two values of its account
// (web-username, web-password), which the agent alone mounts: the launcher
// then starts Chromium with its protocol pipe and the policy without the
// developer tools' key, and offers the pipe on one socket of /tmp, which the
// agent mounts read-only at FillMount. The agent fills the form over it, the
// launcher puts the key back and closes the pipe for good, and only then is
// the session ready, so guacd records none of the fill.
func (k web) Plan(t *accessv1.AccessTarget, s *accessv1.AccessSession, _ HostPod, env Env) (Plan, error) {
	if errs := k.Validate(t); len(errs) > 0 {
		return Plan{}, fmt.Errorf("target %s/%s: %w", t.Namespace, t.Name, errs.ToAggregate())
	}
	if s.Spec.Account != "" {
		return Plan{}, fmt.Errorf("target %s/%s: a session of kind web names no account, and %q is named", t.Namespace, t.Name, s.Spec.Account)
	}
	if env.Images["browser"] == "" {
		return Plan{}, errors.New("the image of the browser is not set (ACCESS_IMAGE_BROWSER)")
	}
	w := t.Spec.Web
	resolve := []string{"MAP * ~NOTFOUND"}
	bypass := []string{"<-loopback>"}
	fqdns := []map[string]string{}
	service := false
	for _, h := range w.AllowedHosts {
		resolve = append(resolve, "EXCLUDE "+h)
		// The address has no port, so every page of the target is on 443: the
		// proxy is passed by for that port alone, and a page that names another
		// port of an allowed host goes to the dead proxy.
		bypass = append(bypass, h+":443")
		if webService.MatchString(h) {
			service = true
		} else {
			fqdns = append(fqdns, map[string]string{"matchName": h})
		}
	}
	https := []map[string][]map[string]string{{"ports": {{"port": "443", "protocol": "TCP"}}}}
	var egress []EgressRule
	if len(fqdns) > 0 {
		egress = append(egress, EgressRule{ToFQDNs: fqdns, ToPorts: https})
	}
	if service {
		egress = append(egress, EgressRule{ToEndpoints: []map[string]map[string]string{{"matchLabels": {"io.kubernetes.pod.namespace": t.Namespace}}}, ToPorts: https})
	}
	// The launcher writes the managed policy and starts Chromium with the rest
	// of the list; with -fill it also holds Chromium's protocol pipe for the
	// one sign-in (launcher.Run).
	args := []string{webLauncher, "-socket=/tmp/" + webSocket, "-policy=/etc/access-browser/session.json", "-managed=/tmp/policies"}
	objects := []Object{{Name: "web-accessor", Path: "auth/token/lookup-self", Method: "GET", Key: "accessor"}}
	var fill *Fill
	if f := w.SignIn; f != nil {
		args = append(args, "-fill")
		objects = append(objects, Object{Name: "web-username", Path: f.CredentialPath, Method: "GET", Key: "username"},
			Object{Name: "web-password", Path: f.CredentialPath, Method: "GET", Key: "password"})
		fill = &Fill{UsernameSelector: f.UsernameSelector, PasswordSelector: f.PasswordSelector, SubmitSelector: f.SubmitSelector,
			SuccessSelector: f.SuccessSelector, UsernameFile: "web-username", PasswordFile: "web-password", Socket: FillMount + "/" + webSocket}
	}
	args = append(args, "/usr/lib/chromium/chromium",
		"--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--disable-quic", "--disable-background-networking",
		"--kiosk", "--no-first-run", "--no-default-browser-check",
		"--window-position=0,0", "--window-size="+webWidth+","+webHeight,
		"--user-data-dir=/tmp/browser", "--disk-cache-size=67108864",
		"--host-resolver-rules="+strings.Join(resolve, " , "),
		"--proxy-server=http://127.0.0.1:9", "--proxy-bypass-list="+strings.Join(bypass, ";"),
		w.URL,
		"--", "/usr/bin/Xvnc", ":0", "-rfbport", "5900", "-localhost", "-SecurityTypes", "None", "-nolisten", "tcp",
		"-geometry", webWidth+"x"+webHeight, "-depth", "24")
	browser := corev1.Container{Name: "browser", Image: env.Images["browser"], Command: []string{"/usr/bin/xinit"}, Args: args,
		Env: []corev1.EnvVar{{Name: "HOME", Value: "/tmp"}, {Name: "XDG_CACHE_HOME", Value: "/tmp/.cache"}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}},
		VolumeMounts: []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}}
	return Plan{
		PodNamespace: t.Namespace,
		RoleName:     "access-session",
		Objects:      objects,
		Protocol:     "vnc",
		Params:       map[string]string{"hostname": "127.0.0.1", "port": "5900"},
		ParamFiles:   map[string]string{},
		Extra:        []corev1.Container{browser},
		Egress:       egress,
		Fill:         fill,
	}, nil
}
