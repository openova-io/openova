package upstream

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// The two values of SOVEREIGN_CONSUME.
const (
	ConsumeOrigin = "origin"
	ConsumeLocal  = "local"
)

// The keys of the variables document that decide the image registry.
const (
	keyConsume        = "SOVEREIGN_CONSUME"
	keyLocalRegistry  = "LOCAL_REGISTRY_HOST"
	keyOriginRegistry = "ORIGIN_REGISTRY_HOST"
	keyOriginProxies  = "ORIGIN_PROXY_ENDPOINTS_JSON"
	keyProxyProjects  = "REGISTRY_PROXY_PROJECTS_JSON"
)

// imageRegistryKeys are the keys ImageRegistryOf reads.
var imageRegistryKeys = []string{keyConsume, keyLocalRegistry, keyOriginRegistry, keyOriginProxies, keyProxyProjects}

// registryHost is a host name with an optional port: the value is written into
// manifests as it is.
var registryHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)

// portRe is the port at the end of a registry host.
var portRe = regexp.MustCompile(`:[0-9]{1,5}$`)

// ImageRegistry is the registry the releases of an Organization name.
type ImageRegistry struct {
	// Host is the registry host written into a manifest.
	Host string
	// Local is true once the Sovereign consumes its own registry.
	Local bool

	// origins are the hosts Rewrite replaces, without a port. Empty before
	// the switch.
	origins map[string]bool
}

// Consume is what the document says of the switch: ConsumeOrigin, ConsumeLocal,
// a value the contract does not know, or "" when it is missing or says
// nothing. ImageRegistryOf reads "" as ConsumeOrigin; a writer that may have
// seen the switch asks package switched first.
func Consume(data map[string]string) string { return strings.TrimSpace(data[keyConsume]) }

// ImageRegistryOf answers which registry the releases of an Organization name,
// from the data of flux-system/sovereign-variables:
//
//   - no document, or SOVEREIGN_CONSUME origin (the contract's default): the
//     configured host, unchanged, and no host when none is configured. The
//     Sovereign's own registry holds nothing yet.
//   - SOVEREIGN_CONSUME local, which the cutover step upstream-flip writes in
//     every region: LOCAL_REGISTRY_HOST, whatever is configured. The
//     configured host is the origin's from the first install on.
//
// A document that says local and names no usable host, or a value the contract
// does not know, is an error: a caller writes nothing then. The document is not
// checked against the whole contract, so a fault in an unrelated key does not
// hold every Organization.
func ImageRegistryOf(data map[string]string, configured string) (ImageRegistry, error) {
	configured = strings.TrimSpace(configured)
	switch consume := Consume(data); consume {
	case "", ConsumeOrigin:
		return ImageRegistry{Host: configured}, nil
	case ConsumeLocal:
	default:
		return ImageRegistry{}, fmt.Errorf("%s is %q, neither %s nor %s", keyConsume, consume, ConsumeOrigin, ConsumeLocal)
	}

	local := strings.ToLower(strings.TrimSpace(data[keyLocalRegistry]))
	if !registryHost.MatchString(local) {
		return ImageRegistry{}, fmt.Errorf("%s is %s and %s is %q, not a registry host", keyConsume, ConsumeLocal, keyLocalRegistry, local)
	}
	endpoints, err := jsonObject(data, keyOriginProxies)
	if err != nil {
		return ImageRegistry{}, err
	}
	projects, err := jsonObject(data, keyProxyProjects)
	if err != nil {
		return ImageRegistry{}, err
	}
	// A name with a project path is a public registry the Sovereign's own
	// serves below that path, not at the same one. The nodes redirect that name
	// themselves, and only they know the exceptions of the hosted project, so
	// a reference that names it is right as it stands.
	proxied := map[string]bool{}
	for name, path := range projects {
		if path != "" {
			proxied[hostOf(name)] = true
		}
	}
	reg := ImageRegistry{Host: local, Local: true, origins: map[string]bool{}}
	add := func(h string) {
		if h != "" && h != hostOf(local) {
			reg.origins[h] = true
		}
	}
	add(hostOf(configured))
	for _, h := range append(slices.Collect(maps.Values(endpoints)), data[keyOriginRegistry]) {
		if h = hostOf(h); !proxied[h] {
			add(h)
		}
	}
	return reg, nil
}

// jsonObject decodes the JSON object of strings under key. An absent or empty
// value is no entry.
func jsonObject(data map[string]string, key string) (map[string]string, error) {
	raw := strings.TrimSpace(data[key])
	if raw == "" {
		return nil, nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("%s is not a JSON object of strings: %w", key, err)
	}
	return m, nil
}

// SameImageRegistry reports whether two states of the document give the same
// ImageRegistryOf answer for any configured host.
func SameImageRegistry(a, b map[string]string) bool {
	for _, k := range imageRegistryKeys {
		if a[k] != b[k] {
			return false
		}
	}
	return true
}

// Rewrite replaces an origin registry's host at the head of value,
// "<origin>" or "<origin>/<path>", each with or without a port, by the
// Sovereign's own. The path stays: the Sovereign's registry serves the origin's
// projects under the same names. Any other value is returned unchanged: every
// value before the switch, a public registry the Sovereign serves through a
// proxy project, and a head that holds more than a host.
func (r ImageRegistry) Rewrite(value string) string {
	if !r.Local || strings.Contains(value, "://") {
		return value
	}
	head, path, hasPath := strings.Cut(value, "/")
	if !r.origins[portRe.ReplaceAllString(strings.ToLower(head), "")] {
		return value
	}
	if hasPath {
		return r.Host + "/" + path
	}
	return r.Host
}

// RewriteValues is Rewrite over every string of a Helm values tree. The input
// is never changed: the tree is copied once the switch has happened and
// returned as it is before.
func (r ImageRegistry) RewriteValues(values map[string]interface{}) map[string]interface{} {
	if !r.Local || values == nil {
		return values
	}
	return r.rewriteAny(values).(map[string]interface{})
}

func (r ImageRegistry) rewriteAny(v interface{}) interface{} {
	switch t := v.(type) {
	case string:
		return r.Rewrite(t)
	case map[string]interface{}:
		out := make(map[string]interface{}, len(t))
		for k, e := range t {
			out[k] = r.rewriteAny(e)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, e := range t {
			out[i] = r.rewriteAny(e)
		}
		return out
	default:
		return v
	}
}
