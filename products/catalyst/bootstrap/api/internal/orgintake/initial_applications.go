package orgintake

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// initialApplications is the one list of the Applications a new Organization
// gets, by the catalog plan its file names in spec.planSlug. Both doors read
// it: the internal route of the storefront (RouteApplicationsOf) and the
// console pipeline (handler.InstallInitialApplications). Each name is an Application
// of the Organization, rendered from the Blueprint "bp-<name>" with the values
// of the overlay template of that name (handler.funnelApplicationFiles).
//
// Every plan gets the same five today: the console door gave these five to
// every Organization on every plan before the list existed. A plan that is
// not a key here is refused; it is never replaced by another plan.
var initialApplications = map[string][]string{
	"s":  {"agenity", "newapi", "openclaw", "stalwart-tenant", "wordpress-tenant"},
	"m":  {"agenity", "newapi", "openclaw", "stalwart-tenant", "wordpress-tenant"},
	"l":  {"agenity", "newapi", "openclaw", "stalwart-tenant", "wordpress-tenant"},
	"xl": {"agenity", "newapi", "openclaw", "stalwart-tenant", "wordpress-tenant"},
}

// InitialApplicationsOf returns the initial Applications of plan, sorted, as a
// copy. A plan that is not in the list is an error that names the plans.
func InitialApplicationsOf(plan string) ([]string, error) {
	names, ok := initialApplications[plan]
	if !ok {
		return nil, fmt.Errorf("plan %q is not a plan of this Sovereign's catalog (%s)", plan, strings.Join(Plans(), ", "))
	}
	out := append([]string(nil), names...)
	sort.Strings(out)
	return out, nil
}

// cartProducts is the one table from the catalogue id of every product the
// provisioning service can install from a cart (its per-Org writer,
// core/services/provisioning/gitops) to the initial Application that is the
// same product, "" for none. One product gets one install in an Organization:
// the provisioning service's when this order's cart names it (another Helm
// release and other values than the Application's, two routes for one host
// if both ran), the route's otherwise. The console door commits all five.
var cartProducts = map[string]string{
	"agenity": "agenity", "newapi": "newapi", "openclaw": "openclaw",
	"stalwart-mail": "stalwart-tenant", "wordpress": "wordpress-tenant",
	"bookstack": "", "cal-com": "", "chatwoot": "", "formbricks": "", "ghost": "", "gitea": "",
	"invoiceshelf": "", "listmonk": "", "mysql": "", "nextcloud": "", "nocodb": "", "postgres": "",
	"redis": "", "rocket-chat": "", "umami": "", "uptime-kuma": "", "vaultwarden": "",
}

// ErrUnknownProduct is an id of installedByProvisioning that is not in cartProducts.
var ErrUnknownProduct = errors.New("is not a product the provisioning service installs")

// RouteApplicationsOf returns the initial Applications of plan the storefront
// route commits: InitialApplicationsOf without the products of installed, the
// catalogue ids the provisioning service installs itself from this order's
// cart (none when installed is empty).
func RouteApplicationsOf(plan string, installed []string) ([]string, error) {
	names, err := InitialApplicationsOf(plan)
	if err != nil {
		return nil, err
	}
	own := map[string]bool{}
	for _, id := range installed {
		app, ok := cartProducts[id]
		if !ok {
			return nil, fmt.Errorf("%q %w (%s)", id, ErrUnknownProduct, strings.Join(Products(), ", "))
		}
		own[app] = true
	}
	out := []string{}
	for _, n := range names {
		if !own[n] {
			out = append(out, n)
		}
	}
	return out, nil
}

// Products are the catalogue ids of cartProducts, sorted.
func Products() []string {
	out := make([]string, 0, len(cartProducts))
	for id := range cartProducts {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Plans are the plans of the list, sorted.
func Plans() []string {
	out := make([]string, 0, len(initialApplications))
	for p := range initialApplications {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Applications is what one pass over the initial Applications of an
// Organization did. A name is in exactly one of the three lists.
type Applications struct {
	// Committed are the Applications this pass committed.
	Committed []string `json:"committed"`
	// Present are the Applications whose file was there already.
	Present []string `json:"present"`
	// Waiting are the Applications not committed yet, each with the reason;
	// the same call commits them once their references resolve.
	Waiting []Waiting `json:"waiting"`
}

// Waiting is one Application that is not committed yet.
type Waiting struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Complete reports whether every initial Application has its file.
func (a Applications) Complete() bool { return len(a.Waiting) == 0 }
