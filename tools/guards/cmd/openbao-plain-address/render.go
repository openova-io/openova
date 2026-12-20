package main

// The render check, -render <dir> (SEC-330, the architect's decision of 15
// December: a render test over the whole kit fails on an insecure or
// skip-verify setting of any store client).
//
// Input: a render of the kit, written by
//
//	KIT_RENDER_DIR=<dir> bash scripts/check-freshprov-image-registry.sh --list-images
//
// one file <n>.<chart>.<namespace>.jsonl a release, one JSON object a line,
// rendered with the values the kit gives each release: the stage of the walk
// to TLS is the kit's default, the one a fresh install renders. A test hook
// (helm.sh/hook test) is not read: it probes the listeners themselves.
//
// A client may dial what the server serves at that stage (rulesOf): the
// plain address at both-clients-plain alone, https at every stage. It fails
// (exit 1) on
//
//	store   a SecretStore or ClusterSecretStore of provider vault, or a
//	        VaultDynamicSecret, whose server is not https or that names no CA
//	        (caBundle or caProvider), unless the stage serves its plain address;
//	issuer  an Issuer or ClusterIssuer of cert-manager with spec.vault whose
//	        server is not https or that names no CA (caBundle or
//	        caBundleSecretRef), with the same exception;
//	plain   a string that holds a plain address of OpenBao at a stage that
//	        does not serve it;
//	skip    a skip-verify setting of a client of OpenBao: an environment
//	        variable VAULT_SKIP_VERIFY or BAO_SKIP_VERIFY set on, a line that
//	        sets one, passes -tls-skip-verify, sets tls_skip_verify on, a
//	        listener with tls_disable on that is not bound to the loopback
//	        address at stage tls (the both stages bind the plain listener to
//	        the network), a curl with -k or --insecure on a line that names
//	        OpenBao, or a key insecure, insecureSkipVerify or its kin set true
//	        in an object that names OpenBao, at every stage.
//
// It stops (exit 2) when the render cannot be read or holds no store client
// (a SecretStore of provider vault, a VaultDynamicSecret or an issuer of
// provider vault): a render that judged nothing is not a pass.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	skipEnv = regexp.MustCompile(`^(VAULT|BAO)_SKIP_VERIFY$`)
	on      = `["']?(?i:1|t|true|yes)\b`
	// skipLines are read on every line of every string of an object.
	skipLines = []*regexp.Regexp{
		regexp.MustCompile(`\b(VAULT|BAO)_SKIP_VERIFY\s*[=:]\s*` + on),
		regexp.MustCompile(`(^|[\s"'])--?tls-skip-verify(["'\s]|$|=` + on + `)`),
		regexp.MustCompile(`(?i)tls_skip_verify["']?\s*[=:]\s*` + on),
	}
	tlsDisable   = regexp.MustCompile(`(?i)\btls_disable["']?\s*[=:]\s*` + on)
	listenerAt   = regexp.MustCompile(`\blistener\s+"?tcp"?`)
	addressIs    = regexp.MustCompile(`\baddress["']?\s*[=:]\s*["']?([^"'\s]+)`)
	loopback     = regexp.MustCompile(`^(127\.0\.0\.1|localhost|\[::1\]):[0-9]+$`)
	curlInsecure = regexp.MustCompile(`\bcurl\b.*\s(--insecure|-[a-zA-Z]*k[a-zA-Z]*)(["'\s]|$)`)
	// storeName: a string that names OpenBao or its address.
	storeName   = regexp.MustCompile(`(?i)openbao|\bbao\b|\bVAULT_ADDR\b|\bBAO_ADDR\b|:8202\b`)
	insecureKey = regexp.MustCompile(`(?i)^(insecure|insecure_?skip_?verify|skip_?verify|tls_?skip_?verify|skip_?tls_?verify)$`)
)

type renderObject struct {
	file, kind, namespace, name string
	raw                         map[string]any
}

func (o renderObject) String() string {
	return fmt.Sprintf("%s %s %s/%s", o.file, o.kind, o.namespace, o.name)
}

// runRender judges the render in dir at a stage of the walk: what the server
// of the tree serves at that stage is what a client may dial (rules).
func runRender(dir, stage string, out, errw io.Writer) int {
	objs, err := readKitRender(dir)
	if err != nil {
		say(errw, "openbao-plain-address: cannot read the render: %v\n", err)
		return 2
	}
	r, err := rulesOf(stage)
	if err != nil {
		say(errw, "openbao-plain-address: %v\n", err)
		return 2
	}
	var findings []string
	judged := 0
	for _, o := range objs {
		f, n := judgeObject(o, r)
		findings = append(findings, f...)
		judged += n
	}
	if judged == 0 {
		say(errw, "openbao-plain-address: the render %s holds no store client of OpenBao (a SecretStore of provider vault, a VaultDynamicSecret, an issuer of provider vault): nothing to judge\n", dir)
		return 2
	}
	sort.Strings(findings)
	for _, f := range findings {
		say(out, "FAIL %s\n", f)
	}
	if len(findings) > 0 {
		say(out, "openbao-plain-address: %d findings in the render of the kit (%d objects, %d store clients). At stage %q a client of OpenBao dials only what the server serves, and verifies an https listener by its CA (SEC-330).\n", len(findings), len(objs), judged, stage)
		return 1
	}
	say(out, "openbao-plain-address: OK, the render of the kit (%d objects, %d store clients) at stage %q dials only what that stage serves and holds no insecure or skip-verify setting of a client\n", len(objs), judged, stage)
	return 0
}

func readKitRender(dir string) ([]renderObject, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s holds no release render (*.jsonl)", dir)
	}
	sort.Strings(files)
	var objs []renderObject
	for _, f := range files {
		parts := strings.Split(strings.TrimSuffix(filepath.Base(f), ".jsonl"), ".")
		if len(parts) < 3 {
			return nil, fmt.Errorf("%s: the name is not <n>.<chart>.<namespace>.jsonl", f)
		}
		got, err := readKitFile(f, parts[len(parts)-1])
		if err != nil {
			return nil, err
		}
		objs = append(objs, got...)
	}
	return objs, nil
}

func readKitFile(f, releaseNS string) ([]renderObject, error) {
	fh, err := os.Open(filepath.Clean(f))
	if err != nil {
		return nil, err
	}
	defer func() { _ = fh.Close() }()
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	var objs []renderObject
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "null" {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			return nil, fmt.Errorf("%s:%d: not a JSON object: %v", f, n, err)
		}
		meta := asMap(raw["metadata"])
		if strings.Contains(asString(asMap(meta["annotations"])["helm.sh/hook"]), "test") {
			continue
		}
		ns := asString(meta["namespace"])
		if ns == "" {
			ns = releaseNS
		}
		objs = append(objs, renderObject{file: filepath.Base(f), kind: asString(raw["kind"]), namespace: ns, name: asString(meta["name"]), raw: raw})
	}
	return objs, sc.Err()
}

// rules says what the server serves at a stage of the walk to TLS: a client
// may dial what is served, and the skip rules hold at every stage.
type rules struct {
	stage       string
	plainServed bool // a client may dial the plain listener (both-clients-plain)
	plainBound  bool // the server binds a plain listener to the network (both stages)
}

func rulesOf(stage string) (rules, error) {
	switch stage {
	case stagePlain:
		return rules{stage, true, true}, nil
	case stageBoth:
		return rules{stage, false, true}, nil
	case stageTLS:
		return rules{stage, false, false}, nil
	}
	return rules{}, fmt.Errorf("%q is not a stage (%s, %s, %s)", stage, stagePlain, stageBoth, stageTLS)
}

// kitStage reads the kit's default stage from slot 08 under root.
func kitStage(root string) (string, error) {
	b, err := fs.ReadFile(os.DirFS(root), slot08)
	if err != nil {
		return "", err
	}
	m := stageDefault.FindSubmatch(b)
	if m == nil {
		return "", fmt.Errorf("%s names no default stage ${OPENBAO_LISTENER_STAGE:=<stage>}", slot08)
	}
	return string(m[1]), nil
}

// judgeObject returns the findings of one object and the number of store
// clients it is (0 or 1).
func judgeObject(o renderObject, r rules) ([]string, int) {
	var findings []string
	add := func(rule, path, text string) {
		findings = append(findings, fmt.Sprintf("%s %s %s: %s", rule, o, path, text))
	}
	judged := 0
	spec := asMap(o.raw["spec"])
	checkServer := func(rule, path string, p map[string]any, caKeys ...string) {
		judged = 1
		server := asString(p["server"])
		if r.plainServed && plain.MatchString(server) {
			return // the plain listener the stage serves; no CA to verify
		}
		if !strings.HasPrefix(server, "https://") {
			add(rule, path+".server", fmt.Sprintf("%q is not an https address", server))
		}
		for _, k := range caKeys {
			if p[k] != nil {
				return
			}
		}
		add(rule, path, "names no CA ("+strings.Join(caKeys, " or ")+"): the listener is not verified by its CA")
	}
	switch o.kind {
	case "SecretStore", "ClusterSecretStore":
		if v := asMap(asMap(spec["provider"])["vault"]); v != nil {
			checkServer("store", "spec.provider.vault", v, "caBundle", "caProvider")
		}
	case "VaultDynamicSecret":
		checkServer("store", "spec.provider", asMap(spec["provider"]), "caBundle", "caProvider")
	case "Issuer", "ClusterIssuer":
		if v := asMap(spec["vault"]); v != nil {
			checkServer("issuer", "spec.vault", v, "caBundle", "caBundleSecretRef")
		}
	}
	text, _ := json.Marshal(o.raw)
	namesStore := storeName.Match(text)
	walk(o.raw, "", func(path string, key string, v any, parent map[string]any) {
		if s, ok := v.(string); ok {
			for _, l := range plainListeners(s) {
				if !r.plainBound {
					add("skip", path, l)
				}
			}
			for _, line := range strings.Split(s, "\n") {
				switch {
				case plain.MatchString(line):
					if !r.plainServed {
						add("plain", path, strings.TrimSpace(line))
					}
				case matchesAny(skipLines, line), curlInsecure.MatchString(line) && storeName.MatchString(line):
					add("skip", path, strings.TrimSpace(line))
				}
			}
		}
		if key == "value" && skipEnv.MatchString(asString(parent["name"])) && truthy(v) {
			add("skip", path, fmt.Sprintf("%s=%v", asString(parent["name"]), v))
		}
		if namesStore && insecureKey.MatchString(key) && truthy(v) {
			add("skip", path, fmt.Sprintf("%s: %v", key, v))
		}
	})
	return findings, judged
}

// walk calls fn on every value under v with its path, its key and the map
// that holds it.
func walk(v any, path string, fn func(path, key string, v any, parent map[string]any)) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			fn(p, k, t[k], t)
			walk(t[k], p, fn)
		}
	case []any:
		for i, e := range t {
			p := fmt.Sprintf("%s[%d]", path, i)
			fn(p, "", e, nil)
			walk(e, p, fn)
		}
	}
}

// plainListeners returns the tls_disable lines of the listeners in s that
// clients reach: a listener bound to the loopback address serves its own pod
// only (the scratch server of the restore drill), every other one serves the
// network.
func plainListeners(s string) []string {
	var found []string
	starts := listenerAt.FindAllStringIndex(s, -1)
	for i, at := range starts {
		end := len(s)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		block := s[at[0]:end]
		line := tlsDisable.FindString(block)
		if line == "" {
			continue
		}
		if m := addressIs.FindStringSubmatch(block); m != nil && loopback.MatchString(m[1]) {
			continue
		}
		found = append(found, strings.TrimSpace(line))
	}
	return found
}

func matchesAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "1", "t", "true", "yes":
			return true
		}
	case float64:
		return t != 0
	}
	return false
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
