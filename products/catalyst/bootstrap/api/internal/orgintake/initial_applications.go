package orgintake

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// initialApplications is the one list of the Applications a new Organization
// gets, by the catalog plan its file names in spec.planSlug. Both doors read
// it: the internal route of the storefront (HandleCreate) and the
// console pipeline (handler.InstallInitialApplications). Each name is an Application
// of the Organization, rendered from the Blueprint "bp-<name>" with the values
// of the overlay template of that name (handler.funnelApplicationFiles).
//
// Every plan gets the same three today. An Organization runs no gateway or
// proxy shell of its own (AIP-181), so neither is an initial Application. A
// plan that is not a key here is refused; it is never replaced by another
// plan.
var initialApplications = map[string][]string{
	"s":  {"agenity", "stalwart-tenant", "wordpress-tenant"},
	"m":  {"agenity", "stalwart-tenant", "wordpress-tenant"},
	"l":  {"agenity", "stalwart-tenant", "wordpress-tenant"},
	"xl": {"agenity", "stalwart-tenant", "wordpress-tenant"},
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

// cartProducts is the one table from the catalogue id of every product of the
// storefront to the Application that is the same product, "" for a product
// with no Application on this Sovereign. A day-2 install or uninstall of the
// provisioning service names the catalogue id (HandleApplications); the
// Organization's initial Applications are the same Applications, so a product
// the Organization already runs is never installed a second time.
var cartProducts = map[string]string{
	"agenity": "agenity", "stalwart-mail": "stalwart-tenant", "wordpress": "wordpress-tenant",
	"newapi": "newapi", "openclaw": "openclaw", "bookstack": "", "cal-com": "", "chatwoot": "", "formbricks": "", "ghost": "", "gitea": "",
	"invoiceshelf": "", "listmonk": "", "mysql": "", "nextcloud": "", "nocodb": "", "postgres": "",
	"redis": "", "rocket-chat": "", "umami": "", "uptime-kuma": "", "vaultwarden": "",
}

// ErrUnknownProduct is a catalogue id with no Application on this Sovereign.
var ErrUnknownProduct = errors.New("has no Application on this Sovereign")

// ErrRetired is a product whose Application is retiring (intent.IsRetiring):
// an Organization that still runs it may uninstall it, nobody installs it.
var ErrRetired = errors.New(intent.RetiredSentence)

// ApplicationOf returns the Application of the catalogue id product. A product
// with none, or not in the catalogue, is ErrUnknownProduct with a sentence
// that names the products that install. A retiring product returns its
// Application AND ErrRetired, so an uninstall still finds what to remove and
// an install is refused with the sentence.
func ApplicationOf(product string) (string, error) {
	app := cartProducts[product]
	if app != "" && intent.IsRetiring(app) {
		return app, fmt.Errorf("%q: %w", product, ErrRetired)
	}
	if app != "" {
		return app, nil
	}
	return "", fmt.Errorf("%q %w; the products that install are %s", product, ErrUnknownProduct, strings.Join(Products(), ", "))
}

// Products are the catalogue ids that have an Application and install, sorted:
// a retiring product is not one of them.
func Products() []string {
	out := []string{}
	for id, app := range cartProducts {
		if app != "" && !intent.IsRetiring(app) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// Catalogue are all the catalogue ids of cartProducts, sorted.
func Catalogue() []string {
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
// Organization did. A name is in exactly one of the four lists.
type Applications struct {
	// Committed are the Applications this pass committed.
	Committed []string `json:"committed"`
	// Present are the Applications whose file was there already.
	Present []string `json:"present"`
	// Waiting are the Applications not committed yet, each with the reason;
	// the same call commits them once their references resolve.
	Waiting []Waiting `json:"waiting"`
	// Refused are the Applications refused for good, each with the reason: the
	// same call never commits them, so nothing waits for them.
	Refused []Waiting `json:"refused"`
}

// Waiting is one Application that is not committed yet.
type Waiting struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Complete reports whether nothing is waiting: every initial Application has
// its file or is refused for good.
func (a Applications) Complete() bool { return len(a.Waiting) == 0 }
