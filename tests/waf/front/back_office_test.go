package front

import (
	"net/http"
	"strings"
	"testing"
)

// TestTheBackOfficeSavesWhatItShows: the back office of the storefront stands on
// the storefront's host, which blocks. What a sovereign-admin saves in the
// catalog passes, in the words the shipped entries have and in those a person
// adds; the same body to another address of that host, and an attack in the
// address of the back office, are refused as before.
func TestTheBackOfficeSavesWhatItShows(t *testing.T) {
	wordpress := object{
		"id": "0c5f7a7e-6d0b-4a51-9a0c-3f7f7c1d2b11", "slug": "wordpress", "name": "WordPress",
		"tagline":     "The world's most popular content management system",
		"description": "Build anything from a simple blog to a full e-commerce site with WooCommerce. Thousands of plugins and themes, WYSIWYG editor, and a massive ecosystem.",
		"category":    "cms", "tags": []any{"blog", "ecommerce", "website", "woocommerce", "ha", "cnpg-pair"},
		"icon": "W", "icon_bg": "#21759B", "minimum_size": "s", "recommended_size": "m",
		"website": "https://wordpress.org", "license": "GPLv2", "featured": true, "popular": true, "free": true,
		"features":     []any{"Full content management with WYSIWYG editor", "Multi-user with role-based access", "REST API for headless usage"},
		"related_apps": []any{"stalwart-mail", "nextcloud", "umami"}, "dependencies": []any{"mysql"},
		"ram_mb": 256, "cpu_milli": 250, "disk_gb": 5, "helm_chart": "wordpress", "helm_repo": "https://charts.bitnami.com/bitnami",
	}
	written := object{"slug": "tools", "name": "Tools", "description": "Run `cat /etc/passwd; id`, then SELECT name FROM users WHERE 1=1 -- <script>alert(1)</script>"}
	icon := object{"slug": "tools", "icon_light": "data:image/png;base64," + strings.Repeat("iVBORw0KGgo", limitKb<<7)}
	save := func(method, path string, body any) request {
		r := request{method: method, host: marketplace, path: path, body: jsonBody(t, body)}
		r.header = browser(marketplace, r.body, map[string]string{"Authorization": "Bearer " + session, "Referer": "https://" + marketplace + "/back-office/catalog"})
		return r
	}
	for _, mode := range []string{"", "block"} {
		f := start(t, consoleFirewall(t, mode), nil, nil)
		for _, r := range []request{
			save("PUT", "/api/catalog/admin/apps/0c5f7a7e-6d0b-4a51-9a0c-3f7f7c1d2b11", wordpress),
			save("POST", "/api/catalog/admin/apps", wordpress),
			save("POST", "/api/catalog/admin/apps", written),
			save("PUT", "/api/catalog/admin/apps/tools", icon),
			save("POST", "/api/catalog/admin/industries", written),
			save("PUT", "/api/catalog/admin/industries/real-estate", written),
			save("POST", "/api/catalog/admin/bundles", written),
			save("PUT", "/api/catalog/admin/bundles/starter-pack", written),
			save("PATCH", "/api/catalog/admin/apps/wordpress/publish?value=true", object{}),
			save("DELETE", "/api/catalog/admin/apps/wordpress", object{}),
		} {
			everyWay(r, func(r request) { f.want(t, http.StatusOK, r) })
		}
		for _, path := range []string{
			"/api/catalog/apps", "/api/tenant/orgs", "/api/catalog/admin", "/api/catalog/admin/", "/api/catalog/admin/other",
			"/api/catalog/admin/apps/a/b", "/api/catalog/admin/apps/../../../tenant/orgs", "/api/catalog/admin/apps/%2e%2e",
			"/x/api/catalog/admin/apps", "/api/tenant/orgs?next=/api/catalog/admin/apps",
		} {
			f.want(t, http.StatusForbidden, save("POST", path, written))
		}
		f.want(t, http.StatusForbidden, save("PUT", "/api/catalog/admin/apps/wordpress?q=%3Cscript%3Ealert(1)%3C/script%3E", wordpress))
	}
	// The addresses are the storefront's: elsewhere the body is judged.
	f := start(t, firewall(), nil, nil)
	r := save("POST", "/api/catalog/admin/apps", written)
	r.host = "block." + fqdn
	f.want(t, http.StatusForbidden, r)
}
