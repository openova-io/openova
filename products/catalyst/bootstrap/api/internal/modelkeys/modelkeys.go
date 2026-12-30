// Package modelkeys serves the virtual keys of Organization Applications
// (AIP-270, docs/contracts/model-contract.md sections 1.1 and 3): the
// credential at the model gateway of an Application that cannot obtain an
// agent token. The first consumer is bp-cortex, key name cortex.
//
//	POST   /api/v1/organizations/{id}/model-keys         body {"name": "<name>"}
//	DELETE /api/v1/organizations/{id}/model-keys/{name}
//
// Both are for a sovereign-admin (lifecycle.SovereignAdmin) and both are
// intent routes, write class git (contract C9).
//
// A key is ovk_ followed by 40 characters of base32 (NewKey). Its plaintext
// is written once, with check-and-set 0, to OpenBao at
// mounted/data/<organization namespace>/shared/model-key-<name>/e1 (key
// "key"), where the Secrets Store CSI driver mounts it into the
// Application. No route returns it, no Secret object, file or log line holds
// it. catalyst-api writes there as OpenBao producer catalyst-api (create and
// update below mounted/data/, read and delete of the metadata, never a read of
// a value; platform/openbao/chart/values.yaml, producers).
//
// The registry the gateway reads is one ConfigMap per Organization,
// model-keys-<organization> in namespace model-gateway, labelled
// agentgateway.dev/apikey: "true", one data entry per key name:
// {"keyHash":"sha256:<hex>","metadata":{"organization":"<slug>","name":"<name>","id":"<ulid>"}}.
// The gateway takes the Organization and the principal of a request from that
// metadata (platform/model-gateway/chart/templates/policies.yaml). The
// registry is committed through package intent with scope fleet-intent to
// clusters/<fqdn>/intent/model-keys/<organization>.yaml of the fleet
// repository, which the Flux Kustomization sovereign-intent applies; it is
// never written to the cluster by this package.
//
// A child Sovereign this Sovereign provisions gets a key of its own (AIP-321):
// Issue, which New registers as the provisioner's issuer, registers it under
// the Organization ChildOrganization(<child FQDN>), a name no tenant
// Organization can have, with the key name ChildKeyName(<deployment id>), in a
// registry labelled ChildLabel and annotated with the child's FQDN, committed
// as the controller, and returns the plaintext to the provisioner, which hands
// it down with the child's other credentials. That plaintext is not written to
// this Sovereign's OpenBao; the child stores it in its own, where its model
// meter reads it. Revoke ends the key when the child's deployment is wiped;
// Check validates a key kept from an earlier run. The routes refuse a child's
// Organization: its keys are the provisioner's alone.
package modelkeys

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const (
	// KeyPrefix starts every virtual key. The gateway does not read it: it asks
	// for a key only when no agent token verified (jwt == null in model-auth).
	KeyPrefix = "ovk_"
	// SecretField is the key of the OpenBao document that holds the plaintext.
	SecretField = "key"
	// RegistryNamespace is the namespace of the gateway and of every registry ConfigMap.
	RegistryNamespace = "model-gateway"
	// RegistryLabel is the label the gateway's key policy selects registry ConfigMaps by.
	RegistryLabel = "agentgateway.dev/apikey"
	// ChildLabel marks the registry of a child Sovereign's keys; the policy of
	// the gateway's published listener (model-auth-children) selects by it.
	ChildLabel = "openova.io/model-key-child"
	// OwnerAnnotation names the child Sovereign (its FQDN) whose keys a registry holds.
	OwnerAnnotation = "openova.io/child-sovereign"
	keyBytes        = 25 // 200 bits, exactly 40 characters of base32 without padding
)

var (
	// nameRE is a key name: lower-case letters, digits and inner dashes, 1 to 40 characters.
	nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,38}[a-z0-9])?$`)
	// orgRE is an Organization slug, a DNS label; it is also the Organization's namespace.
	orgRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	// errRegistry is a registry file that is not the registry ConfigMap of its Organization.
	errRegistry = errors.New("not the registry ConfigMap")
)

// ValidName reports whether name is a key name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// ValidOrganization reports whether org is an Organization slug.
func ValidOrganization(org string) bool { return orgRE.MatchString(org) }

// NewKey returns ovk_ and 40 characters of base32 (A to Z, 2 to 7) of 25 bytes read from r.
func NewKey(r io.Reader) (string, error) {
	b := make([]byte, keyBytes)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", fmt.Errorf("modelkeys: no random source: %w", err)
	}
	return KeyPrefix + base32.StdEncoding.EncodeToString(b), nil
}

// RandomKey is NewKey from the system's random source.
func RandomKey() (string, error) { return NewKey(rand.Reader) }

// Hash is the keyHash of key in the gateway's registry: sha256: and the hex of the SHA-256 of its bytes.
func Hash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SecretPath is the OpenBao path of a key below the mount mounted/ (data/ or metadata/ follows the mount).
func SecretPath(org, name string) string { return org + "/shared/model-key-" + name + "/e1" }

// RegistryName is the name of the registry ConfigMap of org.
func RegistryName(org string) string { return "model-keys-" + org }

// RegistryPath is the file of the registry of org in the fleet repository.
func RegistryPath(fqdn, org string) string {
	return "clusters/" + fqdn + "/intent/model-keys/" + org + ".yaml"
}

// Metadata is what the gateway exposes of a key as apiKey.* to its expressions.
type Metadata struct {
	Organization string `json:"organization"`
	Name         string `json:"name"`
	ID           string `json:"id"`
}

// Entry is one data value of the registry ConfigMap.
type Entry struct {
	KeyHash  string   `json:"keyHash"`
	Metadata Metadata `json:"metadata"`
}

// EntryValue is the data value of a key: compact JSON, keyHash then metadata.
func EntryValue(e Entry) string {
	b, _ := json.Marshal(e) // two strings and a struct of strings: Marshal cannot fail
	return string(b)
}

// Registry is the registry ConfigMap of org with data entries, name to value.
// The registry of a child's Organization carries ChildLabel; owner, when not
// empty, is the OwnerAnnotation. Package intent adds the label
// app.kubernetes.io/managed-by and the change-id annotation when it commits
// the object.
func Registry(org, owner string, entries map[string]string) *unstructured.Unstructured {
	data := map[string]any{}
	for k, v := range entries {
		data[k] = v
	}
	labels := map[string]any{RegistryLabel: "true"}
	if IsChildOrganization(org) {
		labels[ChildLabel] = "true"
	}
	metadata := map[string]any{"name": RegistryName(org), "namespace": RegistryNamespace, "labels": labels}
	if owner != "" {
		metadata["annotations"] = map[string]any{OwnerAnnotation: owner}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   metadata,
		"data":       data,
	}}
}

// RegistryOwner is the OwnerAnnotation of the registry file content, empty when it has none.
func RegistryOwner(content []byte) string {
	var doc map[string]any
	if yaml.Unmarshal(content, &doc) != nil {
		return ""
	}
	return (&unstructured.Unstructured{Object: doc}).GetAnnotations()[OwnerAnnotation]
}

// ParseRegistry returns the data entries of the registry file content of org.
// A file that is not YAML, not a ConfigMap of that name in RegistryNamespace,
// has no data map, or holds a data value that is not a string returns an
// error: a registry file that exists holds its Organization's keys (it is
// deleted with its last entry), so a file whose entries cannot be read is
// never taken for an empty registry, which a Create would then rewrite with
// the new entry alone.
func ParseRegistry(org string, content []byte) (map[string]string, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("%w of %s: %v", errRegistry, org, err)
	}
	u := unstructured.Unstructured{Object: doc}
	if u.GetAPIVersion() != "v1" || u.GetKind() != "ConfigMap" || u.GetName() != RegistryName(org) || u.GetNamespace() != RegistryNamespace {
		return nil, fmt.Errorf("%w %s/%s", errRegistry, RegistryNamespace, RegistryName(org))
	}
	raw, ok := doc["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w %s: it has no data map", errRegistry, RegistryName(org))
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%w %s: data %q is not a string", errRegistry, RegistryName(org), k)
		}
		out[k] = s
	}
	return out, nil
}
