package bootstrapkit

// Who holds the address of the message bus (SEC-664).
//
// The server serves accounts alone. A new workload that is given its address and
// no account is refused, and many a program only logs that. So a client is found
// by the address, in three places: what a container of a render holds, itself or
// in a ConfigMap or Secret that it reads; an object that no container of its
// release reads; and a key of a chart's values, whose reader may be a workload
// that no installation runs yet.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

var (
	// busHost is the name of the bus's Service where a host can stand, with or without its namespace and port.
	busHost = regexp.MustCompile(`(?:^|//|[\s@"'=,\[])nats-jetstream(?:-headless)?(?:/?$|[\s.:"',\]])`)
	// busURL is its whole address, which is no mere name of an object.
	busURL = regexp.MustCompile(`nats-jetstream(?:-headless)?(?:\.nats-|:4222)`)
	// busLogin is a template that gives its Pod an account.
	busLogin = regexp.MustCompile(`openova\.bus\.(?:env|volume)\b`)
	busInURL = regexp.MustCompile(`nats://([a-z0-9-]+):\$\{?NATS_PASSWORD\}?@`)
	busPod   = regexp.MustCompile(`(?m)^\s*-?\s*(?:initC|c)ontainers:`)
)

// busValuesApart are the values that hold the address and give it to no Pod with an account, each "chart: key".
var busValuesApart = map[string]string{
	"bp-nats-jetstream: nack.jetstream.nats.url":        "the JetStream controller of the subchart; its login stands in the Account object, and the render is judged",
	"bp-netbird: netbird.audit.nats.url":                "no template reads it: the relay of the audit trail that it describes is not built",
	"bp-catalyst-platform: services.projector.nats.url": "no installation runs the projector",
}

// busClient is a container that holds the address of the bus or names an account.
type busClient struct {
	doc, pod       map[string]any
	where, account string
}

// busLeaves is every text below v.
func busLeaves(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		var out []string
		for _, e := range x {
			out = append(out, busLeaves(e)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, e := range x {
			out = append(out, busLeaves(e)...)
		}
		return out
	}
	return nil
}

func busHolds(what *regexp.Regexp, texts []string) bool {
	for _, t := range texts {
		if what.MatchString(t) {
			return true
		}
	}
	return false
}

// busPods is every Pod below v, whatever kind carries it: a Deployment, a CronJob, an object of an operator.
func busPods(v any) []map[string]any {
	var out []map[string]any
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			out = append(out, busPods(e)...)
		}
	case map[string]any:
		if len(busContainers(x)) > 0 {
			return []map[string]any{x}
		}
		for _, e := range x {
			out = append(out, busPods(e)...)
		}
	}
	return out
}

func busContainers(pod map[string]any) []map[string]any {
	var out []map[string]any
	for _, key := range []string{"initContainers", "containers"} {
		list, _ := pod[key].([]any)
		for _, c := range list {
			if m, ok := c.(map[string]any); ok && m["name"] != nil {
				out = append(out, m)
			}
		}
	}
	return out
}

// busClients finds the clients of a render, and the objects with the address that none of its containers reads.
func busClients(docs []map[string]any) (clients []busClient, loose []string) {
	// What a container can read by name: kind/name -> key -> text.
	given := map[string]map[string]string{}
	for _, d := range docs {
		kind, name := kiString(d, "kind"), kiString(d, "metadata", "name")
		data := map[string]string{}
		add := func(from any, coded bool) {
			m, _ := from.(map[string]any)
			for k, v := range m {
				text, _ := v.(string)
				if b, err := base64.StdEncoding.DecodeString(text); coded && err == nil {
					text = string(b)
				}
				data[k] = text
			}
		}
		switch kind {
		case "ConfigMap":
			add(d["data"], false)
		case "Secret":
			add(d["data"], true)
			add(d["stringData"], false)
		case "ExternalSecret":
			kind = "Secret"
			if target := kiString(d, "spec", "target", "name"); target != "" {
				name = target
			}
			add(kiAt(d, "spec.target.template.data"), false)
		default:
			continue
		}
		given[kind+"/"+name] = data
	}
	read := map[string]bool{}
	take := func(ref any, kind, key string) []string {
		name := kiString(ref, "name")
		if name == "" {
			name = kiString(ref, "secretName")
		}
		id := kind + "/" + name
		read[id] = true
		if key != "" {
			return []string{given[id][key]}
		}
		var out []string
		for _, text := range given[id] {
			out = append(out, text)
		}
		return out
	}
	for _, d := range docs {
		for _, pod := range busPods(d) {
			volumes := map[string][]string{}
			list, _ := pod["volumes"].([]any)
			for _, v := range list {
				sources := []any{v}
				projected, _ := kiAt(v, "projected.sources").([]any)
				for _, s := range append(sources, projected...) {
					name := kiString(v, "name")
					if ref := kiAt(s, "configMap"); ref != nil {
						volumes[name] = append(volumes[name], take(ref, "ConfigMap", "")...)
					}
					if ref := kiAt(s, "secret"); ref != nil {
						volumes[name] = append(volumes[name], take(ref, "Secret", "")...)
					}
				}
			}
			for _, c := range busContainers(pod) {
				var holds []string
				account := ""
				for key, v := range c {
					if key != "name" && key != "image" {
						holds = append(holds, busLeaves(v)...)
					}
				}
				env, _ := c["env"].([]any)
				for _, e := range env {
					if kiString(e, "name") == "NATS_USER" {
						account = kiString(e, "value")
					}
					for field, kind := range map[string]string{"configMapKeyRef": "ConfigMap", "secretKeyRef": "Secret"} {
						if ref := kiAt(e, "valueFrom."+field); ref != nil {
							holds = append(holds, take(ref, kind, kiString(ref, "key"))...)
						}
					}
				}
				from, _ := c["envFrom"].([]any)
				for _, e := range from {
					for field, kind := range map[string]string{"configMapRef": "ConfigMap", "secretRef": "Secret"} {
						if ref := kiAt(e, field); ref != nil {
							holds = append(holds, take(ref, kind, "")...)
						}
					}
				}
				mounts, _ := c["volumeMounts"].([]any)
				for _, m := range mounts {
					holds = append(holds, volumes[kiString(m, "name")]...)
				}
				// falcosidekick takes its account in the address, every other program by its name.
				for _, text := range append(fbStrings(c["args"]), fbStrings(c["command"])...) {
					if m := busInURL.FindStringSubmatch(text); m != nil && account == "" {
						account = m[1]
					}
				}
				if account != "" || busHolds(busHost, holds) {
					clients = append(clients, busClient{d, pod, fmt.Sprintf("%s/%s, container %s", kiString(d, "kind"), kiString(d, "metadata", "name"), kiString(c, "name")), account})
				}
			}
		}
	}
	for _, d := range docs {
		kind, name := kiString(d, "kind"), kiString(d, "metadata", "name")
		id := kind + "/" + name
		if kind == "ExternalSecret" && kiString(d, "spec", "target", "name") != "" {
			id = "Secret/" + kiString(d, "spec", "target", "name")
		}
		if len(busPods(d)) > 0 || read[id] || strings.HasSuffix(kind, "NetworkPolicy") {
			continue
		}
		// The JetStream controller's own login, which the controller reads from the cluster.
		if kind == "Account" && kiString(d, "spec", "user", "secret", "name") != "" {
			continue
		}
		if busHolds(busURL, busLeaves(d)) {
			loose = append(loose, kind+"/"+name)
		}
	}
	return clients, loose
}

// busKeys is every key of the values that holds the address, written with dots.
func busKeys(v any, at string) []string {
	var out []string
	switch x := v.(type) {
	case string:
		if busHost.MatchString(x) && busURL.MatchString(x) {
			out = append(out, at)
		}
	case []any:
		for _, e := range x {
			out = append(out, busKeys(e, at)...)
		}
	case map[string]any:
		for k, e := range x {
			out = append(out, busKeys(e, strings.TrimPrefix(at+"."+k, "."))...)
		}
	}
	return out
}

// busValueReaders judges the keys of a chart's values that hold the address by
// the templates that read them: one with a Pod gives that Pod an account. It
// returns the keys that no template reads. A reader writes the key's last name
// behind a dot, and the name before it somewhere: in the same path or in a with.
func busValueReaders(keys []string, templates map[string]string) (wrong map[string][]string, unread []string) {
	wrong = map[string][]string{}
	for _, key := range keys {
		names := strings.Split(key, ".")
		last := regexp.QuoteMeta(names[len(names)-1])
		reads := regexp.MustCompile(`\.` + last + `\b|"` + last + `"`)
		before := regexp.MustCompile(`\b` + regexp.QuoteMeta(names[max(0, len(names)-2)]) + `\b`)
		read := false
		for file, text := range templates {
			if !reads.MatchString(text) || !before.MatchString(text) {
				continue
			}
			read = true
			if busPod.MatchString(text) && !busLogin.MatchString(text) {
				wrong[key] = append(wrong[key], file+" reads the address of the bus from it and gives its Pod no account")
			}
		}
		if !read {
			unread = append(unread, key)
		}
	}
	return wrong, unread
}

// busRenders gives judge every render in which the address can stand: each
// release of the kit, and each chart outside it with its defaults and with the
// values that its own checks use. The address cannot come from a chart that says
// nowhere "nats", so only such a chart is left out.
func busRenders(t *testing.T, bin, root string, kit []map[string]any, judge func(chart, own string, docs []map[string]any)) []string {
	t.Helper()
	dirs := ftbChartDirs(t, root)
	texts := map[string]map[string]string{} // chart -> file -> text
	for name, dir := range dirs {
		err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(dir, p)
			if d.IsDir() {
				if rel == "charts" || rel == "tests" {
					return filepath.SkipDir
				}
				return nil
			}
			b, err := os.ReadFile(p) //nolint:gosec // a file of this repository
			if err == nil && strings.Contains(strings.ToLower(string(b)), "nats") {
				if texts[name] == nil {
					texts[name] = map[string]string{}
				}
				texts[name][rel] = string(b)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var sets map[string]struct {
		Set []string `json:"set"`
	}
	raw, err := os.ReadFile(filepath.Join(root, "scripts/netpol-render-inputs.json")) //nolint:gosec // a file of this repository
	if err == nil {
		err = json.Unmarshal(raw, &sets)
	}
	if err != nil {
		t.Fatal(err)
	}

	stale := map[string]bool{}
	for k := range busValuesApart {
		stale[k] = true
	}
	values := func(chart, where string, v any) {
		keys := busKeys(v, "")
		if len(keys) == 0 {
			return
		}
		wrong, unread := busValueReaders(keys, busTemplates(t, dirs[chart]))
		for _, key := range unread {
			wrong[key] = append(wrong[key], "no template reads the address of the bus from it")
		}
		for key, why := range wrong {
			if id := chart + ": " + key; busValuesApart[id] != "" {
				delete(stale, id)
				continue
			}
			sort.Strings(why)
			t.Errorf("%s (%s): the value %s: %s", chart, where, key, strings.Join(why, "; "))
		}
	}

	var rendered []string
	inKit := map[string]bool{}
	for _, release := range kit {
		if kiString(release, "kind") != "HelmRelease" {
			continue
		}
		name, chart := kiString(release, "metadata", "name"), kiString(release, "spec", "chart", "spec", "chart")
		inKit[chart] = true
		given := kiAt(release, "spec.values")
		text, err := sigsyaml.Marshal(given)
		if err != nil {
			t.Fatal(err)
		}
		if dirs[chart] == "" {
			if busURL.Match(text) {
				t.Errorf("%s: its values hold the address of the bus and its chart %s is not in this tree", name, chart)
			}
			continue
		}
		if texts[chart] == nil && !strings.Contains(strings.ToLower(string(text)), "nats") {
			continue
		}
		if values, _ := given.(map[string]any); values["onlyWhenUsed"] == true {
			values["onlyWhenUsed"] = false // the mail service runs only where a mail way is set
		}
		ftbChartDeps(t, bin, dirs[chart])
		docs, own := kitRender(t, bin, release, dirs[chart], kit)
		judge(name, own, docs)
		values(chart, "its values in the kit", given)
		rendered = append(rendered, name)
	}
	charts := make([]string, 0, len(texts))
	for chart := range texts {
		charts = append(charts, chart)
	}
	sort.Strings(charts)
	for _, chart := range charts {
		dir := dirs[chart]
		if text := texts[chart]["values.yaml"]; text != "" {
			var v map[string]any
			if err := sigsyaml.Unmarshal([]byte(text), &v); err != nil {
				t.Fatalf("%s: values.yaml: %v", chart, err)
			}
			values(chart, "values.yaml", v)
		}
		// A library renders nothing of its own; the charts that take it are judged.
		if inKit[chart] || fbStr(readYAMLDocs(t, filepath.Join(dir, "Chart.yaml"))[0], "type") == "library" {
			continue
		}
		ftbChartDeps(t, bin, dir)
		rel, _ := filepath.Rel(root, dir)
		ways := [][]string{{}}
		if in := sets[filepath.ToSlash(rel)].Set; len(in) > 0 {
			var args []string
			for _, s := range in {
				args = append(args, "--set", s)
			}
			ways = append(ways, args)
		}
		own, _ := filepath.Glob(filepath.Join(dir, "ci", "*values.yaml"))
		for _, f := range own {
			ways = append(ways, []string{"-f", f})
		}
		done, last := 0, error(nil)
		for _, way := range ways {
			docs, _, err := drHelm(t, rel, way...)
			if err != nil {
				last = err // a chart may refuse its bare defaults
				continue
			}
			done++
			judge(chart, "default", docs)
		}
		if done == 0 {
			t.Errorf("%s speaks of the bus and renders with no values this test has: %v", chart, last)
		}
		rendered = append(rendered, fmt.Sprintf("%s (%d of %d ways)", chart, done, len(ways)))
	}
	for id := range stale {
		t.Errorf("busValuesApart names %s, which needs no entry: take it out", id)
	}
	return rendered
}

// busTemplates is the templates of a chart by file, without the lines and blocks of comment.
func busTemplates(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	note := regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	err := filepath.WalkDir(filepath.Join(dir, "templates"), func(p string, d os.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // a file of this repository
		var kept []string
		for _, l := range strings.Split(note.ReplaceAllString(string(b), ""), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(l), "#") {
				kept = append(kept, l)
			}
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = strings.Join(kept, "\n")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A new workload that holds the address and names no account is found, by any way the address reaches it.
func TestAWorkloadWithTheAddressOfTheBusAndNoAccountIsFound(t *testing.T) {
	const address = "nats://nats-jetstream.nats-system.svc.cluster.local:4222"
	workload := func(container string, more string) string {
		return "kind: Deployment\nmetadata: {name: fresh}\nspec: {template: {spec: {" + more + "containers: [{name: main, image: x" + container + "}]}}}\n"
	}
	config := "---\nkind: ConfigMap\nmetadata: {name: settings}\ndata: {NATS_URL: \"" + address + "\", OTHER: \"1\"}\n"
	for _, c := range []struct{ name, docs, want string }{
		{"in a variable", workload(", env: [{name: NATS_URL, value: \""+address+"\"}]", ""), "Deployment/fresh, container main"},
		{"in an argument", workload(", args: [\"--bus="+address+"\"]", ""), "Deployment/fresh, container main"},
		{"in a command", workload(", command: [sh, -c, \"run "+address+"\"]", ""), "Deployment/fresh, container main"},
		{"by the Service's name alone", workload(", env: [{name: BUS_HOST, value: nats-jetstream}]", ""), "Deployment/fresh, container main"},
		{"by the name and port inside its namespace", workload(", args: [\"nats-jetstream:4222\"]", ""), "Deployment/fresh, container main"},
		{"by the headless name", workload(", env: [{name: B, value: \"nats-jetstream-headless.nats-system:4222\"}]", ""), "Deployment/fresh, container main"},
		{"in an init container", workload("", "initContainers: [{name: first, env: [{name: U, value: \""+address+"\"}]}], "), "Deployment/fresh, container first"},
		{"in a configuration it mounts", workload(", volumeMounts: [{name: c, mountPath: /c}]", "volumes: [{name: c, configMap: {name: settings}}], ") + config, "Deployment/fresh, container main"},
		{"in a projected configuration", workload(", volumeMounts: [{name: c, mountPath: /c}]", "volumes: [{name: c, projected: {sources: [{configMap: {name: settings}}]}}], ") + config, "Deployment/fresh, container main"},
		{"in the variables of a configuration", workload(", envFrom: [{configMapRef: {name: settings}}]", "") + config, "Deployment/fresh, container main"},
		{"in one key of a configuration", workload(", env: [{name: U, valueFrom: {configMapKeyRef: {name: settings, key: NATS_URL}}}]", "") + config, "Deployment/fresh, container main"},
		{"in a Secret", workload(", envFrom: [{secretRef: {name: s}}]", "") + "---\nkind: Secret\nmetadata: {name: s}\ndata: {U: " + base64.StdEncoding.EncodeToString([]byte(address)) + "}\n", "Deployment/fresh, container main"},
		{"in a Secret that the store makes", workload(", envFrom: [{secretRef: {name: s}}]", "") + "---\nkind: ExternalSecret\nmetadata: {name: e}\nspec: {target: {name: s, template: {data: {U: \"" + address + "\"}}}}\n", "Deployment/fresh, container main"},
		{"in a CronJob", "kind: CronJob\nmetadata: {name: fresh}\nspec: {jobTemplate: {spec: {template: {spec: {containers: [{name: main, args: [\"" + address + "\"]}]}}}}}\n", "CronJob/fresh, container main"},
		{"beside a container with an account", workload(", env: [{name: NATS_USER, value: billing}, {name: U, value: \""+address+"\"}]", "initContainers: [{name: first, args: [\""+address+"\"]}], "), "Deployment/fresh, container first"},
		{"in a configuration that nobody of the release reads", config, "ConfigMap/settings"},
		{"in an object of an operator", "kind: HelmRelease\nmetadata: {name: inner}\nspec: {values: {url: \"" + address + "\"}}\n", "HelmRelease/inner"},
		{"not at all: another key of the configuration", workload(", env: [{name: O, valueFrom: {configMapKeyRef: {name: settings, key: OTHER}}}]", "") + config, ""},
		{"not at all: another server", workload(", env: [{name: U, value: \"nats://grid-nats.acme.svc:4222\"}]", ""), ""},
	} {
		file := filepath.Join(t.TempDir(), "docs.yaml")
		if err := os.WriteFile(file, []byte(c.docs), 0o600); err != nil {
			t.Fatal(err)
		}
		clients, found := busClients(readYAMLDocs(t, file))
		for _, cl := range clients {
			if cl.account == "" {
				found = append(found, cl.where)
			}
		}
		if strings.Join(found, "; ") != c.want {
			t.Errorf("%s: found %q, want %q", c.name, found, c.want)
		}
	}
}

// A value with the address is judged by the templates that read it, also where no installation runs the workload.
func TestAValueWithTheAddressOfTheBusIsJudgedByItsReaders(t *testing.T) {
	values := map[string]any{"fresh": map[string]any{"enabled": false, "events": "nats://nats-jetstream.nats-system.svc:4222"}}
	keys := busKeys(values, "")
	if strings.Join(keys, " ") != "fresh.events" {
		t.Fatalf("keys %q", keys)
	}
	pod := "{{- if .Values.fresh.enabled }}\n      containers:\n        - args: [{{ .Values.fresh.events | quote }}]\n"
	for _, c := range []struct {
		name, text    string
		wrong, unread int
	}{
		{"a Pod without an account", pod, 1, 0},
		{"a Pod with one", pod + "{{ include \"openova.bus.env\" . }}\n", 0, 0},
		{"a configuration, which the render judges", "data:\n  U: {{ .Values.fresh.events }}\n", 0, 0},
		{"another value with the same last name", "      containers:\n        - args: [{{ .Values.webhook.events }}]\n", 0, 1},
		{"a Pod without an account, by a with", "{{- with .Values.fresh }}\n      containers:\n        - args: [{{ .events }}]\n", 1, 0},
		{"nobody", "      containers:\n        - args: [x]\n", 0, 1},
	} {
		wrong, unread := busValueReaders(keys, map[string]string{"new.yaml": c.text})
		if len(wrong) != c.wrong || len(unread) != c.unread {
			t.Errorf("%s: wrong %q, unread %q", c.name, wrong, unread)
		}
	}
}
