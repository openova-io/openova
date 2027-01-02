package pivot

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// The base inputs are what the first machine of a region that the owner adds
// later is rendered from, and a node that joins a pool takes them too. After
// the switch they therefore name the Sovereign's own registry alone, with the
// login the Sovereign made for it, and nothing of the parent.
const (
	// pullUserKey is the user of the registry login in the variables document
	// (contract C5). It stands there only while the password beside it, in the
	// secret inputs, is the own registry's: a region is added only then.
	pullUserKey      = "REGISTRY_PULL_USER"
	localRegistryKey = "LOCAL_REGISTRY_HOST"
	originHostKey    = "ORIGIN_REGISTRY_HOST"
	endpointsKey     = "ORIGIN_PROXY_ENDPOINTS_JSON"
	notifyKey        = "ORIGIN_PARENT_NOTIFY_URL"
	parentNameKey    = "ORIGIN_PARENT_FQDN"
)

// ownVariables are the values of the variables document that say "the own
// registry, no parent". The engine API writes the same ones into the document
// of a region it adds (internal/lifecycle, localConsume).
var ownVariables = map[string]string{
	consumeKey: "local", "REGISTRY_SCHEME": "https", originHostKey: "", "ORIGIN_REGISTRY_SCHEME": "https",
	"ORIGIN_REGISTRY_CA_B64": "", endpointsKey: "{}", parentNameKey: "", "ORIGIN_PARENT_API_URL": "",
	"ORIGIN_PARENT_MODEL_URL": "", "ORIGIN_PARENT_MODEL_UPSTREAM": "false", notifyKey: "",
}

// parentInputs are the inputs of the bootstrap run that are the parent's alone:
// its logins, the address a first boot reports to and the bearer it reports
// with, and the address of its catalog in Git, which no template reads. Each
// has an empty value in every pack.
var parentInputs = []string{"harbor_robot_token", "ghcr_pull_token", "model_upstream_key", "kubeconfig_bearer_token",
	"catalyst_api_url", "gitops_repo_url", "dynadot_key", "dynadot_secret", "dynadot_managed_domains"}

// pullInputs are the inputs that hold the password of the registry login.
var pullInputs = []string{"harbor_robot_token", "ghcr_pull_token"}

// consumeLocal takes the parent out of the bootstrap run's variables and sets
// its variables document to the own registry. The bootstrap ran before the
// switch, so its document says origin; this step runs after upstream-flip. It
// changes values that exist and adds none. A run without SOVEREIGN_CONSUME
// keeps its document. Inputs that an earlier release committed are corrected
// after an upgrade (correctInputs).
func consumeLocal(doc map[string]json.RawMessage) error {
	var vars map[string]json.RawMessage
	if json.Unmarshal(doc["variables"], &vars) != nil || vars[consumeKey] == nil {
		return nil
	}
	hosts := parentHosts(vars)
	// The owner may have chosen to go on sending mail through the parent
	// (MAIL_MODE); the two values that choice needs stay with it.
	mode := text(vars["MAIL_MODE"])
	keepsMail := mode == "parent" || mode == "local" && text(vars[notifyKey]) != ""
	for k, v := range ownVariables {
		if vars[k] != nil && (!keepsMail || k != notifyKey && k != parentNameKey) {
			vars[k] = quote(v)
		}
	}
	if own := text(vars[localRegistryKey]); own != "" && vars["REGISTRY_HOST"] != nil {
		vars["REGISTRY_HOST"] = quote(own)
	}
	for _, k := range []string{"CATALOG_URL", "HARBOR_PROXY_MIRROR_ENDPOINT"} {
		if names(text(vars[k]), hosts) {
			vars[k] = quote("")
		}
	}
	if names(text(doc["registry_mirror_endpoint"]), hosts) {
		doc["registry_mirror_endpoint"] = quote("")
	}
	b, err := json.Marshal(vars)
	if err != nil {
		return err
	}
	doc["variables"] = b
	dropParent(doc)
	return nil
}

// makeOwn makes doc, the variables of the base run, the Sovereign's own:
// consumeLocal, and the login of the own registry, which it returns; nil for a
// run without SOVEREIGN_CONSUME.
func (p *pivot) makeOwn(doc map[string]json.RawMessage) (*pullLogin, error) {
	host := ownRegistry(doc)
	if err := consumeLocal(doc); err != nil || host == "" {
		return nil, err
	}
	l, err := p.ownLogin(host)
	if err != nil {
		return nil, ops.Transient(err)
	}
	_ = l.intoSecrets(doc)
	return &l, setPullUser(doc, l.user)
}

// makeUnitOwn makes doc, the variables of a bootstrap unit, agree with the base
// inputs: a unit reads its secrets from the base's, so it gets the login in
// the inputs it has, whether or not it carries a variables document.
func (l *pullLogin) makeUnitOwn(doc map[string]json.RawMessage) error {
	if l == nil {
		return nil
	}
	if err := consumeLocal(doc); err != nil {
		return err
	}
	dropParent(doc)
	for _, k := range pullInputs {
		if doc[k] != nil {
			doc[k] = quote(l.password)
		}
	}
	if ownRegistry(doc) == "" {
		return nil
	}
	return setPullUser(doc, l.user)
}

// dropParent empties the parent's inputs in doc.
func dropParent(doc map[string]json.RawMessage) {
	for _, k := range parentInputs {
		if doc[k] != nil {
			doc[k] = quote("")
		}
	}
}

// parentHosts are the registries of the parent the variables document names.
func parentHosts(vars map[string]json.RawMessage) []string {
	var out []string
	if h := text(vars[originHostKey]); h != "" {
		out = append(out, h)
	}
	var ends map[string]string
	if json.Unmarshal([]byte(text(vars[endpointsKey])), &ends) == nil {
		for _, e := range ends {
			if u, err := url.Parse(e); err == nil && u.Host != "" {
				out = append(out, u.Host)
			}
		}
	}
	return out
}

// names tells whether the address s names one of hosts.
func names(s string, hosts []string) bool {
	for _, h := range hosts {
		if strings.Contains(s, h) {
			return true
		}
	}
	return false
}

func text(v json.RawMessage) string {
	var s string
	if json.Unmarshal(v, &s) != nil {
		return ""
	}
	return s
}

// quote is s as JSON.
func quote(s string) json.RawMessage {
	b, _ := json.Marshal(s) // a string always encodes
	return b
}

// ownRegistry is the own registry's host in the variables document of doc, ""
// for a document that does not consume it.
func ownRegistry(doc map[string]json.RawMessage) string {
	var vars map[string]json.RawMessage
	if json.Unmarshal(doc["variables"], &vars) != nil || vars[consumeKey] == nil {
		return ""
	}
	return text(vars[localRegistryKey])
}

// setPullUser writes the user of the registry login into the variables document
// of doc; "" takes it out.
func setPullUser(doc map[string]json.RawMessage, user string) error {
	var vars map[string]json.RawMessage
	if json.Unmarshal(doc["variables"], &vars) != nil || vars == nil {
		return errors.New("the inputs have no variables document")
	}
	delete(vars, pullUserKey)
	if user != "" {
		vars[pullUserKey] = quote(user)
	}
	b, err := json.Marshal(vars)
	doc["variables"] = b
	return err
}

// pullUser is the user of the registry login in the variables document of doc.
func pullUser(doc map[string]json.RawMessage) string {
	var vars map[string]json.RawMessage
	_ = json.Unmarshal(doc["variables"], &vars)
	return text(vars[pullUserKey])
}

// pullLogin is a login of the Sovereign's own registry.
type pullLogin struct{ user, password string }

// ownLogin reads the login of the own registry host that the Sovereign made
// for itself (the chart of the registry makes the account and keeps it in the
// Secret ghcr-pull, which every run has mounted). Its password is cut out of
// everything the run says. A Sovereign without one could not start a new
// region or a node, so that is an error, which names no value.
func (p *pivot) ownLogin(host string) (pullLogin, error) {
	const again = "the registry's own job writes it there, and the next run reads it"
	raw, err := os.ReadFile(p.cfg.registryLogin) // #nosec G304 -- a path of the run's flags
	if errors.Is(err, os.ErrNotExist) {
		return pullLogin{}, fmt.Errorf("there is no login file %s (--registry-login): %s", p.cfg.registryLogin, again)
	}
	if err != nil {
		return pullLogin{}, fmt.Errorf("read the login of the own registry: %w", err)
	}
	var cfg struct {
		Auths map[string]struct {
			Username, Password, Auth string
		}
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return pullLogin{}, fmt.Errorf("the login file %s is not a docker configuration", p.cfg.registryLogin)
	}
	e := cfg.Auths[host]
	l := pullLogin{e.Username, e.Password}
	if l.user == "" || l.password == "" {
		b, _ := base64.StdEncoding.DecodeString(e.Auth)
		l.user, l.password, _ = strings.Cut(string(b), ":")
	}
	p.red.add(l.password, e.Auth)
	if l.user == "" || l.password == "" {
		return pullLogin{}, fmt.Errorf("the login file %s has no login for the own registry %s: %s", p.cfg.registryLogin, host, again)
	}
	return l, nil
}

// object decodes the JSON object s, each value as its bytes stand: a number of
// any length and a text outlive a change of another value.
func object(s string) (map[string]json.RawMessage, error) {
	var doc map[string]json.RawMessage
	if json.Unmarshal([]byte(s), &doc) != nil || doc == nil {
		return nil, errors.New("not a JSON object")
	}
	return doc, nil
}
