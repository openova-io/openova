package upstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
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
)

// imageRegistryKeys are the keys ImageRegistryOf reads.
var imageRegistryKeys = []string{keyConsume, keyLocalRegistry, keyOriginRegistry, keyOriginProxies}

// registryHost is a host name with an optional port: the value is written into
// manifests as it is.
var registryHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)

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

// ImageRegistryOf answers which registry the releases of an Organization name,
// from the data of flux-system/sovereign-variables:
//
//   - no document, or SOVEREIGN_CONSUME origin (the contract's default): the
//     configured host, unchanged. The Sovereign's own registry holds nothing
//     yet.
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
	switch consume := strings.TrimSpace(data[keyConsume]); consume {
	case "", ConsumeOrigin:
		if configured == "" {
			return ImageRegistry{}, errors.New("no image registry is configured")
		}
		return ImageRegistry{Host: configured}, nil
	case ConsumeLocal:
	default:
		return ImageRegistry{}, fmt.Errorf("%s is %q, neither %s nor %s", keyConsume, consume, ConsumeOrigin, ConsumeLocal)
	}

	local := strings.ToLower(strings.TrimSpace(data[keyLocalRegistry]))
	if !registryHost.MatchString(local) {
		return ImageRegistry{}, fmt.Errorf("%s is %s and %s is %q, not a registry host", keyConsume, ConsumeLocal, keyLocalRegistry, local)
	}
	hosts := []string{configured, data[keyOriginRegistry]}
	if raw := strings.TrimSpace(data[keyOriginProxies]); raw != "" {
		var endpoints map[string]string
		if err := json.Unmarshal([]byte(raw), &endpoints); err != nil {
			return ImageRegistry{}, fmt.Errorf("%s is not a JSON object of addresses: %w", keyOriginProxies, err)
		}
		for _, e := range endpoints {
			hosts = append(hosts, e)
		}
	}
	reg := ImageRegistry{Host: local, Local: true, origins: map[string]bool{}}
	for _, h := range hosts {
		if h = hostOf(h); h != "" && h != hostOf(local) {
			reg.origins[h] = true
		}
	}
	return reg, nil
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
// "<origin>" or "<origin>/<path>", by the Sovereign's own. The path stays: the
// Sovereign's registry serves the origin's projects under the same names. Any
// other value, and every value before the switch, is returned unchanged.
func (r ImageRegistry) Rewrite(value string) string {
	if !r.Local || strings.Contains(value, "://") {
		return value
	}
	head, path, hasPath := strings.Cut(value, "/")
	if !r.origins[hostOf(head)] {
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
