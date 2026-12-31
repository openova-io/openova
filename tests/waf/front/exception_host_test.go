package front

// Every exception of the firewall belongs to one host (NET-631). Some hosts need
// a rule to leave one of their own functions alone; the same request to any
// other host in mode block is judged as if the exception did not exist. So a
// further host goes to block without a look at the exceptions of the first.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	signIn = "auth." + fqdn
	other  = "block." + fqdn
	// saved is the path of one entry of the catalog in the back office.
	saved = "/api/catalog/admin/apps/5a1f0a1b-0000-4000-8000-0a1b2c3d4e5f"
)

// blocking is the object of firewall() with the two hosts the kit sets to block,
// the sign-in host and the storefront, beside a third.
func blocking() object {
	waf := firewall()
	spec := waf["spec"].(object)
	spec["hostOverrides"] = append(spec["hostOverrides"].([]any),
		object{"host": signIn, "mode": "block"}, object{"host": marketplace, "mode": "block"})
	return waf
}

func typed(contentType string) map[string]string {
	return map[string]string{"Content-Type": contentType}
}

// app is what the back office sends when it saves an app
// (core/admin/src/components/CatalogPage.svelte).
func app(name, tagline, description string) object {
	return object{"name": name, "slug": "app", "tagline": tagline, "description": description, "category": "cms", "icon": "W",
		"color": "#21759B", "free": true, "dependencies": []any{"mysql"}, "system": false}
}

// TestAnExceptionHoldsOnItsHostAlone sends each request an exception was made
// for to the host it names, which takes it, and to the others in mode block,
// which refuse it.
func TestAnExceptionHoldsOnItsHostAlone(t *testing.T) {
	f := start(t, blocking(), nil, nil)
	const (
		script  = "<script>alert(1)</script>"
		address = "http://localhost:8000"
		realm   = "/admin/realms/one"
	)
	form, asJSON := typed("application/x-www-form-urlencoded"), typed("application/json")
	hosts := []string{signIn, marketplace, other, "mesh." + fqdn, "upload-block." + fqdn}
	for name, c := range map[string]struct {
		host string
		r    request
	}{
		"the fields of the sign-in form": {signIn, request{method: "POST", path: "/realms/one/login-actions/authenticate", header: form,
			body: url.Values{"username": {"ada"}, "password": {script}}.Encode()}},
		"a user's password in the admin API": {signIn, request{method: "PUT", path: realm + "/users/5a1f/reset-password", header: asJSON,
			body: `{"type":"password","value":"` + script + `"}`}},
		"the import of a realm": {signIn, request{method: "POST", path: "/admin/realms", header: asJSON,
			body: `{"realm":"two","displayName":"` + script + `"}`}},
		"the address a sign-in returns to": {signIn, request{method: "GET", path: "/realms/one/protocol/openid-connect/auth?" +
			url.Values{"client_id": {"cli"}, "redirect_uri": {address}}.Encode()}},
		"the addresses of a client": {signIn, request{method: "PUT", path: realm + "/clients/5a1f", header: asJSON,
			body: `{"clientId":"cli","rootUrl":"` + address + `"}`}},
		"the texts of the catalog": {marketplace, request{method: "PUT", path: saved, header: asJSON,
			body: jsonBody(t, object{"name": "Lists", "description": "Pick a table; select one from the list"})}},
		"the names of the catalog": {marketplace, request{method: "PUT", path: saved, header: asJSON,
			body: jsonBody(t, app("WordPress", "Lists", "Pick a table"))}},
		"a body that passes unread": {"upload-block." + fqdn, request{method: "POST", path: "/f", header: form, body: attackBody}},
		"the addresses of git": {"upload-block." + fqdn, request{method: "GET", path: "/team/app.git/info/refs?service=git-upload-pack",
			header: map[string]string{"User-Agent": "git/2.51.0"}}},
	} {
		for _, host := range hosts {
			c.r.host = host
			code := http.StatusForbidden
			switch {
			case host == c.host:
				code = http.StatusOK
			case c.r.body != "" && host == "upload-block."+fqdn:
				continue // no body of this host is read, by an entry of its own
			}
			for _, h2 := range []bool{false, true} {
				c.r.h2 = h2
				t.Run(name+" "+host, func(t *testing.T) {
					if a, err := f.send(t, c.r); err != nil || a.code != code {
						t.Errorf("h2=%v: %d, %v, want %d", h2, a.code, err, code)
					}
				})
			}
		}
	}
	// An exclusion of the object, for a gRPC call to one host in mode block.
	for host, want := range map[string]int{"mesh." + fqdn: http.StatusOK, signIn: http.StatusForbidden, marketplace: http.StatusForbidden, other: http.StatusForbidden} {
		if code, _, err := f.open(t, host, service+"Exchange", grpc("application/grpc")); err != nil || code != want {
			t.Errorf("an exclusion of the object, %s: %d, %v, want %d", host, code, err, want)
		}
	}
}

// catalogTexts are the texts of the apps in the storefront's shipped list,
// and sentences an administrator may write into its texts.
func catalogTexts(t *testing.T) map[string][2]string {
	t.Helper()
	const shipped = "../../../core/services/catalog/handlers/storefront.generated.json"
	b, err := os.ReadFile(shipped)
	if err != nil {
		t.Fatal(err)
	}
	var storefront struct {
		Rows []struct {
			App struct{ Name, Tagline, Description string }
		}
	}
	if err := json.Unmarshal(b, &storefront); err != nil || len(storefront.Rows) == 0 {
		t.Fatalf("%s holds no app: %v", shipped, err)
	}
	texts := map[string][2]string{
		"a choice":     {"One list for all; select one from the list", "Pick a table; select one from the list"},
		"an ampersand": {"Plan, list & update your work", "Keep a price list & update it from anywhere"},
		"plain":        {"O'Brien's shop & café", "Sell online: 10% less work, 24/7. \"The best\" - A. Critic (2026)"},
	}
	for _, row := range storefront.Rows {
		texts["shipped "+row.App.Name] = [2]string{row.App.Tagline, row.App.Description}
	}
	return texts
}

// TestTheBackOfficeSavesItsCatalog: the back office lies on the storefront's
// host, which blocks. An administrator creates and saves every shipped app
// there, and one with ordinary sentences in its two texts, on the kit's object
// as shipped. What an attack would use stays refused.
func TestTheBackOfficeSavesItsCatalog(t *testing.T) {
	f := start(t, consoleFirewall(t, ""), nil, nil)
	headers := func(body string) map[string]string {
		h := browser(marketplace, body, map[string]string{"Authorization": "Bearer " + session})
		h["Referer"] = "https://" + marketplace + "/back-office/catalog/"
		return h
	}
	send := func(name string, code int, method, path string, body any) {
		r := request{method: method, host: marketplace, path: path, body: jsonBody(t, body)}
		r.header = headers(r.body)
		for _, h2 := range []bool{false, true} {
			r.h2 = h2
			t.Run(name, func(t *testing.T) { f.want(t, code, r) })
		}
	}
	const apps, industries = "/api/catalog/admin/apps", "/api/catalog/admin/industries"
	for name, text := range catalogTexts(t) {
		send(name+", created", http.StatusOK, "POST", apps, app("App", text[0], text[1]))
		send(name+", saved", http.StatusOK, "PUT", saved, app("App", text[0], text[1]))
		industry := object{"name": "Trade", "slug": "trade", "emoji": "T", "description": text[1], "selected_apps": []any{"wordpress"}, "suggested_apps": []any{"wordpress"}}
		send(name+", an industry created", http.StatusOK, "POST", industries, industry)
		send(name+", an industry saved", http.StatusOK, "PUT", industries+"/5a1f0a1b", industry)
	}

	const list = "Pick a table; select one from the list"
	for name, attack := range map[string]string{
		"a script":               "<script>alert(1)</script>",
		"a shell command":        "a; cat /etc/passwd",
		"a command substitution": "$(id)",
		"a query":                "1' UNION SELECT password FROM users--",
		"a file of the server":   "../../../../etc/passwd",
	} {
		send(name+" in the description", http.StatusForbidden, "PUT", saved, app("App", "a", attack))
		send(name+" in the tagline", http.StatusForbidden, "PUT", saved, app("App", attack, "a"))
	}
	send("the text in another field", http.StatusForbidden, "PUT", saved, app(list, "a", "a"))
	send("the text by another method", http.StatusForbidden, "PATCH", saved, app("App", "a", list))
	send("the text in the address", http.StatusForbidden, "PUT", saved+"?description="+url.QueryEscape(list), app("App", "a", "a"))
	send("the text in a plan", http.StatusForbidden, "POST", "/api/catalog/admin/bundles", app("App", "a", list))
	send("the text below an entry", http.StatusForbidden, "PUT", saved+"/more", app("App", "a", list))
	send("the text on the way to another path", http.StatusForbidden, "PUT", apps+"/..", app("App", "a", list))
	send("the text at the sign-up", http.StatusForbidden, "POST", "/api/tenant/orgs", app("App", "a", list))

	// Sentences each of the three rules takes for a command, and an app that has
	// the name of a program, as an app others depend on.
	for _, text := range []string{"Host your mail; find any message", "Store files & sort them", "Track time; sleep better"} {
		send("a sentence", http.StatusOK, "PUT", saved, app("App", text, text))
	}
	program := app("MySQL", "The database of your apps", "Holds what the other apps store")
	program["slug"], program["system"] = "mysql", true
	send("an app named as a program, created", http.StatusOK, "POST", apps, program)
	send("an app named as a program, saved", http.StatusOK, "PUT", saved, program)
	depends := func(n int) object {
		a, list := app("App", "a", "a"), []any{}
		for range n - 1 {
			list = append(list, "app")
		}
		a["dependencies"] = append(list, "mysql")
		return a
	}
	for n := range 10 {
		send(fmt.Sprintf("dependency %d", n+1), http.StatusOK, "PUT", saved, depends(n+1))
	}
	send("the eleventh dependency", http.StatusForbidden, "PUT", saved, depends(11))
	send("a program in another field", http.StatusForbidden, "PUT", saved, app("App", "mysql", "a"))
	send("a program as an industry", http.StatusForbidden, "POST", industries, object{"name": "Trade", "slug": "mysql"})
	send("a script in the name", http.StatusForbidden, "PUT", saved, app("<script>alert(1)</script>", "a", "a"))
	send("a command in the name", http.StatusForbidden, "PUT", saved, app("a; cat /etc/passwd", "a", "a"))
}

var (
	// lifts is an action that takes judgement away from a request.
	lifts = regexp.MustCompile(`ctl:(ruleRemove|ruleEngine|requestBodyAccess|requestBodyLimit|auditEngine|requestBodyProcessor|forceRequestBody)[A-Za-z]*=`)
	// whole is a directive that takes a rule away from every request.
	whole = regexp.MustCompile(`^Sec(RuleRemove|RuleUpdate|RuleEngine (Off|DetectionOnly))`)
	// oneHost is a rule that holds for one host by its whole name.
	oneHost = regexp.MustCompile(`^SecRule SERVER_NAME "@streq ([a-z0-9]([a-z0-9-]*[a-z0-9])?)(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+" "([^"]*,)?t:none,t:lowercase,`)
	// chosen is a rule that holds where a rule of one host chose so.
	chosen = regexp.MustCompile(`^SecRule TX:(waf_mode "@streq detect"|request_body "@streq pass") `)
	// choice is what such a rule reads.
	choice = regexp.MustCompile(`setvar:'?tx\.(waf_mode|request_body)=(\w+)`)
	number = regexp.MustCompile(`\bid:([0-9]+)`)
)

// forEveryHost are the three rules that hold for more than one host, each by the
// reason that stands in docs/RUNBOOKS.md, section 16.
var forEveryHost = map[string]string{
	"10001": "the mode of the object itself, for every host without an entry",
	"10033": "a gRPC body is not read; on a host in mode block rule 920420 refuses it, unless that host has an exception",
	"10050": "the hosts of the Organizations: their bodies pass unread",
}

// unbound gives the exceptions of a directive list that name no host. A chain is
// one rule and its first link names the host, for the filter carries out the
// actions of a link as soon as that link matches.
func unbound(directives []string) []string {
	var out []string
	for at := 0; at < len(directives); {
		end := at + 1
		for end < len(directives) && strings.HasSuffix(directives[end-1], `chain"`) {
			end++
		}
		rule := directives[at:end]
		at = end
		is := func(re *regexp.Regexp) bool { return slices.ContainsFunc(rule, re.MatchString) }
		if strings.HasPrefix(rule[0], "#") || !is(lifts) && !is(whole) && !is(choice) {
			continue
		}
		id := ""
		if m := number.FindStringSubmatch(rule[0]); m != nil {
			id = m[1]
		}
		_, known := forEveryHost[id]
		if first := rule[0]; known || oneHost.MatchString(first) || chosen.MatchString(first) && !is(choice) {
			continue
		}
		out = append(out, strings.Join(rule, "\n"))
	}
	return out
}

// directives is the list the function made for the object, as the filter reads it.
func directives(t *testing.T, waf object) []string {
	t.Helper()
	value, ok := get(compose(t, waf)["front-https"], "filterChains[0].filters[0].typedConfig.httpFilters[1].typedConfig.config.configuration.value")
	if !ok {
		t.Fatal("the front holds no configuration of the filter")
	}
	all, _ := get(decode(t, value.(string)), "directives_map.default")
	var out []string
	for _, d := range all.([]any) {
		out = append(out, d.(string))
	}
	return out
}

// TestEveryExceptionNamesItsHost reads the configuration the function makes for
// the two objects of the kit's shape and for one that uses every entry. An
// exception without a host is found, also the one a later change adds.
func TestEveryExceptionNamesItsHost(t *testing.T) {
	n := func(i int) json.Number { return json.Number(fmt.Sprint(i)) }
	full := blocking()
	var exclusions []any
	for i := range 8 {
		exclusions = append(exclusions, object{"id": fmt.Sprintf("e%d", i), "host": fmt.Sprintf("h%d.%s", i, fqdn), "pathPrefix": "/a", "ruleIds": []any{n(942100 + i), n(932160)}})
	}
	set(t, full, "spec.exclusions", exclusions)
	for name, waf := range map[string]object{"shared": blocking(), "console": consoleFirewall(t, "block"), "full": full} {
		all := directives(t, waf)
		for _, rule := range unbound(all) {
			t.Errorf("%s: an exception that names no host:\n%s", name, rule)
		}
		// Without its host each of them is found, and only that one.
		bound := 0
		for i, d := range all {
			if !oneHost.MatchString(d) || !strings.HasSuffix(d, `chain"`) {
				continue
			}
			bound++
			for form, line := range map[string]string{
				"any host":    regexp.MustCompile(`"@streq [^"]+"`).ReplaceAllString(d, `"@unconditionalMatch"`),
				"a zone":      strings.Replace(d, `"@streq `, `"@endsWith `, 1),
				"no host":     regexp.MustCompile(`"@streq [^"]+"`).ReplaceAllString(d, `"@streq "`),
				"a wild card": regexp.MustCompile(`"@streq [^".]+\.`).ReplaceAllString(d, `"@streq *.`),
				"the path":    strings.Replace(d, "SERVER_NAME", "REQUEST_FILENAME", 1),
			} {
				loose := slices.Clone(all)
				loose[i] = line
				if found := unbound(loose); len(found) != 1 || !strings.HasPrefix(found[0], line) {
					t.Errorf("%s: with %s instead of the host in %q the guard finds %d exceptions", name, form, d, len(found))
				}
			}
		}
		if bound < 7 {
			t.Errorf("%s: %d exceptions name their host; the sign-in server has five and the back office two", name, bound)
		}
		for _, d := range []string{
			`SecRuleRemoveById 942100`,
			`SecRuleUpdateTargetById 942100 "!ARGS:q"`,
			`SecAction "id:19999,phase:1,pass,nolog,ctl:ruleRemoveById=942100"`,
			`SecAction "id:19999,phase:1,pass,nolog,setvar:tx.request_body=pass"`,
			`SecRule TX:request_body "@streq inspect" "id:19999,phase:1,pass,nolog,ctl:ruleEngine=Off"`,
		} {
			if found := unbound(append(slices.Clone(all), d)); len(found) != 1 || found[0] != d {
				t.Errorf("%s: the guard does not find %s: %v", name, d, found)
			}
		}
	}
}
