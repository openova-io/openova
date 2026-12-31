package removal

import (
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// Own is every name of the installation this program runs on.
type Own struct{ ids, names []string }

// OwnInstallation reads the names from the environment: the installation's full
// name, its alias "sovereign-<name>" and the id stamped on it. A first parent has
// no name of its own there; it goes by the host of its public address. ids are
// further ids the caller knows, such as that of the installation's own record.
func OwnInstallation(ids ...string) Own {
	var o Own
	for _, v := range []string{os.Getenv("SOVEREIGN_FQDN"), os.Getenv("CATALYST_OTECH_FQDN")} {
		o.name(v)
	}
	// On an installation with a name this address can be its parent's.
	if len(o.names) == 0 {
		if u, err := url.Parse(strings.TrimSpace(os.Getenv("CATALYST_API_PUBLIC_URL"))); err == nil {
			o.name(u.Hostname())
			if host, cut := strings.CutPrefix(plain(u.Hostname()), "console."); cut {
				o.name(host)
			}
		}
	}
	for _, id := range append(ids, os.Getenv("CATALYST_SELF_DEPLOYMENT_ID")) {
		if id = plain(id); id != "" {
			o.ids = append(o.ids, id)
		}
	}
	return o
}

func (o *Own) name(v string) {
	if v = plain(v); v != "" {
		o.names, o.ids = append(o.names, v), append(o.ids, v, "sovereign-"+v)
	}
}

// plain is a name or an id without what does not tell two of them apart: letter
// case, space around it and the dot at the end of a full domain name.
func plain(v string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(v)), ".")
}

// ID reports whether id is the installation or one of its regions ("<id>-<region>").
func (o Own) ID(id string) bool {
	id = plain(id)
	return slices.ContainsFunc(o.ids, func(own string) bool { return id == own || strings.HasPrefix(id, own+"-") })
}

// Request reports whether req created the installation, by its full name, however
// it is written: whole, or as a name in a pool domain.
func (o Own) Request(req provisioner.Request) bool {
	whole := []string{plain(req.SovereignFQDN)}
	if sub, pool := plain(req.SovereignSubdomain), plain(req.SovereignPoolDomain); sub != "" && pool != "" {
		whole = append(whole, sub+"."+pool)
	}
	return slices.ContainsFunc(whole, func(n string) bool { return n != "" && slices.Contains(o.names, n) })
}

// RefuseOwn answers 422, and reports whether it did, when id or req is that of the
// installation the caller is signed in to.
func (o Own) RefuseOwn(w http.ResponseWriter, id string, req provisioner.Request) bool {
	if !o.ID(id) && !o.Request(req) {
		return false
	}
	http.Error(w, "nothing was destroyed: this is the installation you are signed in to, or one of its regions. An installation does not remove itself.", http.StatusUnprocessableEntity)
	return true
}
