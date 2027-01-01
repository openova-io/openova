package pivot

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
)

// A cloud key has several parts, and which ones differs by provider. The
// pack's profile.yaml is the one list of them: a key is whole only when it has
// every field the profile requires. An error names a missing part by the name
// and the label of the profile, never a value.

// keyField is one credential field of a pack's profile.
type keyField struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Required bool   `json:"required"`
}

// profileCredentials are the credential fields of the pack's profile.yaml, in
// its order.
func profileCredentials(dir string) ([]keyField, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "profile.yaml")) // #nosec G304 -- a file of the fetched tree
	if err != nil {
		return nil, fmt.Errorf("read the pack's profile.yaml: %w", err)
	}
	var prof struct {
		Spec struct {
			Credentials struct {
				Fields []keyField `json:"fields"`
			} `json:"credentials"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &prof); err != nil {
		return nil, fmt.Errorf("read the pack's profile.yaml: %w", err)
	}
	return prof.Spec.Credentials.Fields, nil
}

// profileFields are the names of profileCredentials.
func profileFields(dir string) (map[string]bool, error) {
	list, err := profileCredentials(dir)
	if err != nil {
		return nil, err
	}
	fields := map[string]bool{}
	for _, f := range list {
		fields[f.Key] = true
	}
	return fields, nil
}

// storagePart tells whether the field is a part of the object storage's key
// pair, which a Sovereign keeps in a Secret of its own.
func storagePart(field string) bool {
	return slices.Contains(slices.Collect(maps.Values(storageVariables)), field)
}

// missingParts names the parts that creds lacks of a whole key: each field the
// profile requires that is absent, empty or only spaces. The key pair of the
// object storage may be absent as a pair, for placeStorage asks the Sovereign's
// own Secret for it; one half of the pair makes the other one missing.
func missingParts(fields []keyField, creds map[string]string) []string {
	blank := func(name string) bool { return strings.TrimSpace(creds[name]) == "" }
	pair := slices.ContainsFunc(fields, func(f keyField) bool { return storagePart(f.Key) && !blank(f.Key) })
	var out []string
	for _, f := range fields {
		if !f.Required || !blank(f.Key) || (storagePart(f.Key) && !pair) {
			continue
		}
		name := f.Key
		if f.Label != "" {
			name += " (" + f.Label + ")"
		}
		out = append(out, name)
	}
	return out
}

// keyLacks is what creds lacks of a whole key of the provider, and empty when
// it is one. A pack that requires no field has a key only when it has a secret.
func keyLacks(provider string, fields []keyField, creds map[string]string) string {
	if lacks := missingParts(fields, creds); len(lacks) > 0 {
		return strings.Join(lacks, ", ")
	}
	if cloudkey.Fingerprint(provider, creds) == "" {
		return "a secret part"
	}
	return ""
}

// heldParts are the parts of a cloud key that the variables doc of a bootstrap
// run hold, by the field of the profile. It is an error when they hold one part
// and not each other one. A field that says only where a key works (placeField)
// is no part of that kind: variables that hold nothing else hold no key.
func heldParts(provider string, fields []keyField, doc map[string]interface{}) (map[string]string, error) {
	held, some := map[string]string{}, false
	for _, f := range fields {
		for _, name := range keyVariables(provider, f.Key) {
			if v, _ := doc[name].(string); strings.TrimSpace(v) != "" {
				held[f.Key] = strings.TrimSpace(v)
				some = some || (f.Required && !placeField(f.Key))
				break
			}
		}
	}
	if lacks := missingParts(fields, held); some && len(lacks) > 0 {
		return held, fmt.Errorf("the variables hold one part of a cloud key of the %s pack and not %s: a cloud key is taken only when each of its parts is there", provider, strings.Join(lacks, ", "))
	}
	return held, nil
}

// archiveKeys refuses a custody bundle that holds one part of a cloud key and
// not the other, in the variables of any bootstrap run of any cloud. It runs
// before the first sub-step, so such a bundle stops the cutover before a key is
// stored, a cloud is asked or a state is moved.
func (p *pivot) archiveKeys(ctx context.Context) error {
	// The first cloud's variables are always there, and with them the bundle is read.
	if _, err := p.custodyFile(ctx, varsName); err != nil {
		return err
	}
	dir, err := p.fetchTree(ctx)
	if err != nil {
		return err
	}
	groups, err := p.groups()
	if err != nil {
		return err
	}
	providers := map[string]string{"": p.kit.provider}
	for _, g := range groups {
		providers[g.Folder(p.kit.deploymentID)] = g.Provider
	}
	for _, name := range sortedNames(p.custody) {
		if filepath.Base(name) != varsName {
			continue
		}
		folder := ""
		if first, _, sub := strings.Cut(name, "/"); sub && strings.HasPrefix(first, p.kit.deploymentID+"~") {
			folder = first + "/"
		}
		provider, known := providers[folder]
		if !known {
			continue // state-push refuses the folder of a cloud the kit does not name
		}
		fields, err := profileCredentials(filepath.Join(filepath.Dir(dir), provider))
		if err != nil {
			return err
		}
		doc, err := variablesOf(p.custody[name])
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if _, err := heldParts(provider, fields, doc); err != nil {
			return fmt.Errorf("%s of the custody bundle: %w", name, err)
		}
	}
	return nil
}

// movedPlaces says, one note per variable, that the bootstrap unit u gets the
// installation's own project or region in place of another one its variables
// held (was). now are the variables placeKey made of them. It names no value.
func movedPlaces(at keyPlace, u string, was, now []byte) ([]string, error) {
	fields, err := profileCredentials(at.pack)
	if err != nil {
		return nil, err
	}
	before, err := variablesOf(was)
	if err != nil {
		return nil, err
	}
	after, err := variablesOf(now)
	if err != nil {
		return nil, err
	}
	var notes []string
	for _, f := range fields {
		if !placeField(f.Key) {
			continue
		}
		for _, name := range keyVariables(at.provider, f.Key) {
			old, _ := before[name].(string)
			if old = strings.TrimSpace(old); old != "" && old != after[name] {
				notes = append(notes, fmt.Sprintf("the bootstrap unit %s gets the installation's own %s in place of another one its variables held", u, name))
			}
		}
	}
	return notes, nil
}
