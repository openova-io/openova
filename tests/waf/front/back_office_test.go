package front

import (
	"net/http"
	"os"
	"regexp"
	"testing"
)

// TestTheBackOfficeSavesWhatItShows: the back office of the storefront stands on
// the storefront's host, which blocks. The shipped entries pass as its forms
// send them (saveApp and saveIndustry in core/admin/src/components/CatalogPage.svelte)
// and an entry is published and deleted; an attack in the same body, in the
// address, or sent to another path is refused.
func TestTheBackOfficeSavesWhatItShows(t *testing.T) {
	wordpress := object{
		"slug": "wordpress", "name": "WordPress",
		"tagline":     "The world's most popular content management system",
		"description": "Build anything from a simple blog to a full e-commerce site with WooCommerce. Thousands of plugins and themes, WYSIWYG editor, and a massive ecosystem.",
		"category":    "cms", "icon": "W", "color": "#21759B", "free": true, "dependencies": []any{"mysql"}, "system": false,
	}
	attack := object{"slug": "tools", "name": "Tools", "description": "Run `cat /etc/passwd; id`, then SELECT name FROM users WHERE 1=1 -- <script>alert(1)</script>"}
	save := func(method, path string, body any) request {
		r := request{method: method, host: marketplace, path: path, body: jsonBody(t, body)}
		r.header = browser(marketplace, r.body, map[string]string{"Authorization": "Bearer " + session, "Referer": "https://" + marketplace + "/back-office/catalog"})
		return r
	}
	passes := []request{
		save("PUT", "/api/catalog/admin/apps/0c5f7a7e-6d0b-4a51-9a0c-3f7f7c1d2b11", wordpress),
		save("POST", "/api/catalog/admin/apps", wordpress),
		save("PATCH", "/api/catalog/admin/apps/wordpress/publish?value=true", object{}),
		save("DELETE", "/api/catalog/admin/apps/wordpress", object{}),
	}
	for _, industry := range shippedIndustries(t) {
		passes = append(passes, save("POST", "/api/catalog/admin/industries", industry), save("PUT", "/api/catalog/admin/industries/5a1f0a1b", industry))
	}
	for _, mode := range []string{"", "block"} {
		f := start(t, consoleFirewall(t, mode), nil, nil)
		for _, r := range passes {
			everyWay(r, func(r request) { f.want(t, http.StatusOK, r) })
		}
		for _, path := range []string{
			"/api/catalog/admin/apps", "/api/catalog/admin/apps/tools", "/api/catalog/admin/industries", "/api/catalog/admin/bundles",
			"/api/catalog/apps", "/api/tenant/orgs", "/api/catalog/admin", "/api/catalog/admin/", "/api/catalog/admin/other",
			"/api/catalog/admin/apps/a/b", "/api/catalog/admin/apps/../../../tenant/orgs", "/api/catalog/admin/apps/%2e%2e",
			"/x/api/catalog/admin/apps", "/api/tenant/orgs?next=/api/catalog/admin/apps",
		} {
			f.want(t, http.StatusForbidden, save("POST", path, attack))
		}
		f.want(t, http.StatusForbidden, save("PUT", "/api/catalog/admin/apps/wordpress?q=%3Cscript%3Ealert(1)%3C/script%3E", wordpress))
	}
	// The exception is the storefront's: elsewhere the names of the entry are judged.
	f := start(t, firewall(), nil, nil)
	r := save("POST", "/api/catalog/admin/apps", wordpress)
	r.host = "block." + fqdn
	f.want(t, http.StatusForbidden, r)
}

// shippedIndustries are the industries of the catalog's own list, with the apps
// each suggests, as the form of the back office sends them.
func shippedIndustries(t *testing.T) []object {
	t.Helper()
	const list = "../../../core/services/catalog/handlers/seed.go"
	b, err := os.ReadFile(list)
	if err != nil {
		t.Fatal(err)
	}
	var out []object
	for _, m := range regexp.MustCompile(`\{Slug: "([^"]+)", Name: "([^"]+)", Emoji: .*, Description: "([^"]+)", .*SuggestedApps: \[\]string\{([^}]*)\}`).FindAllStringSubmatch(string(b), -1) {
		var apps []any
		for _, app := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[4], -1) {
			apps = append(apps, app[1])
		}
		out = append(out, object{"slug": m[1], "name": m[2], "emoji": "T", "description": m[3], "selected_apps": apps, "suggested_apps": apps})
	}
	if len(out) < 8 {
		t.Fatalf("%s: %d industries read", list, len(out))
	}
	return out
}
