package pivot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
)

// The variables of a bootstrap run may hold the cloud key the parent ran it
// with, or none: a parent that keeps no key in its work folder hands over a
// file without one. So a run never takes the key from that file by its value.
// It places the Sovereign's own key by the name of the variable, and takes the
// key a cloud was created with from the place where the Sovereign keeps it.

// The variables of the object storage's key pair, by the part of the pair.
var storageVariables = map[string]string{"access-key": "object_storage_access_key", "secret-key": "object_storage_secret_key"}

// keyVariables are the names under which a module of the provider may declare
// the credential field of its pack's profile.
func keyVariables(provider, field string) []string {
	return []string{provider + "_" + field, field}
}

// keyPlace is where placeKey puts a key: the module that reads the variables,
// and the pack of the module, whose profile names the credential fields.
type keyPlace struct {
	provider, pack, module string
	// bucket reads the key pair of the object storage from the Sovereign. It
	// is called only for a module that takes the pair as a variable when the
	// file holds none.
	bucket func(context.Context) (map[string]string, error)
}

// placeKey puts the own key into the variables raw of a bootstrap run: each
// variable that carries a credential of the pack, known by its name, gets the
// own key's value of it when the module declares the variable or the file holds
// it. What the file held there does not count, so a file that holds the
// bootstrap key and one that holds none give the same result. A value of the
// bootstrap key left anywhere else refuses the plan: it never runs with the
// bootstrap key.
func placeKey(ctx context.Context, at keyPlace, raw []byte, boot, own map[string]string) ([]byte, error) {
	doc, err := variablesOf(raw)
	if err != nil {
		return nil, err
	}
	declared, err := moduleVars(at.module)
	if err != nil {
		return nil, err
	}
	fields, err := profileFields(at.pack)
	if err != nil {
		return nil, err
	}
	for field := range boot {
		fields[field] = true // a key read from files may have a field the profile does not list
	}
	takes := func(name string) bool {
		_, in := declared[name]
		_, held := doc[name]
		return in || held
	}
	for field := range fields {
		for _, name := range keyVariables(at.provider, field) {
			if own[field] != "" && takes(name) {
				doc[name] = own[field]
			}
		}
	}
	if err := placeStorage(ctx, at, doc, declared, boot, own); err != nil {
		return nil, err
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return out, noBootKey(out, boot, own)
}

// placeStorage fills the object storage's key pair. A pack whose storage takes
// the cloud key itself gets the own key; so does a pair that was the bootstrap
// key's when the bootstrap ran. A module that takes a pair of its own keeps the
// one the file holds and, when it holds none, gets the one of the Sovereign.
func placeStorage(ctx context.Context, at keyPlace, doc map[string]interface{}, declared map[string]bool, boot, own map[string]string) error {
	from, err := packObjectStorageFields(at.pack, at.provider)
	if err != nil {
		return err
	}
	var pair map[string]string
	for _, part := range sortedKeys(storageVariables) {
		name := storageVariables[part]
		_, in := declared[name]
		was, held := doc[name].(string)
		field := from[part]
		for _, f := range sortedKeys(boot) {
			if field == "" && was != "" && was == boot[f] {
				field = f
			}
		}
		switch {
		case own[field] != "":
			if in || held {
				doc[name] = own[field]
			}
		case in && was == "":
			if pair == nil {
				if pair, err = at.bucket(ctx); err != nil {
					return fmt.Errorf("the variables hold no %s: %w", name, err)
				}
			}
			if pair[part] == "" {
				return fmt.Errorf("the variables hold no %s and the Sovereign's object storage names no %s", name, part)
			}
			doc[name] = pair[part]
		}
	}
	return nil
}

// variablesOf reads the variables of a bootstrap run, each number as written.
func variablesOf(raw []byte) (map[string]interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]interface{}
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("the tofu.auto.tfvars.json of the custody bundle is not a JSON object: %w", err)
	}
	if doc == nil {
		return nil, errors.New("the tofu.auto.tfvars.json of the custody bundle is not a JSON object")
	}
	return doc, nil
}

// noBootKey is an error when the variables out hold a value of the bootstrap
// key that the own key does not have. It names the credential, never the value.
func noBootKey(out []byte, boot, own map[string]string) error {
	for _, k := range sortedKeys(boot) {
		b := boot[k]
		// A string of the file holds b exactly when the file holds b as JSON
		// writes it: JSON escapes one character at a time.
		esc, err := json.Marshal(b)
		if err != nil {
			return err
		}
		if b != "" && own[k] != b && (bytes.Contains(out, []byte(b)) || bytes.Contains(out, esc[1:len(esc)-1])) {
			return fmt.Errorf("the variables of the bootstrap run hold the bootstrap credential %s in another variable or inside a longer value; the plan never runs with the bootstrap key", k)
		}
	}
	return nil
}

// ownBucket is the key pair of the Sovereign's own object storage, which every
// run reads before it changes anything.
func (p *pivot) ownBucket(context.Context) (map[string]string, error) { return p.bucket, nil }

// firstPlace is the place of the first cloud's key in the module of its pack.
func (p *pivot) firstPlace(pack, module string) keyPlace {
	return keyPlace{provider: p.kit.provider, pack: pack, module: module, bucket: p.ownBucket}
}

// groupPlace is the place of the group's key in the module of its pack.
func (p *pivot) groupPlace(g CloudGroup, pack, module string) keyPlace {
	return keyPlace{provider: g.Provider, pack: pack, module: module, bucket: func(ctx context.Context) (map[string]string, error) {
		return p.groupSecret(ctx, g, bucketObject, bucketSecretKeys)
	}}
}

// groupSecret reads the keys of a Secret of the group's first region, which its
// first boot wrote there: the key of its cloud (bringUpSecret) or the key pair
// of its object storage (bucketObject). A key the Secret lacks is left out.
func (p *pivot) groupSecret(ctx context.Context, g CloudGroup, secret string, keys map[string]string) (map[string]string, error) {
	id := ""
	for _, r := range p.kit.regions {
		if p.kit.providers[r] == g.Provider {
			id = r
			break
		}
	}
	if id == "" {
		return nil, fmt.Errorf("SOVEREIGN_REGIONS_JSON names no region of %s", g)
	}
	apis, err := p.regionAPIs(ctx)
	if err != nil {
		return nil, err
	}
	api, ok := apis[id]
	if !ok {
		return nil, fmt.Errorf("the run reaches no API of region %s, whose Secret %s it needs", id, secret)
	}
	ns, name, _ := strings.Cut(secret, "/")
	vals, err := bringup.Values(ctx, api, ns, name, keys)
	if err != nil {
		return nil, fmt.Errorf("region %s: %w", id, err)
	}
	out := map[string]string{}
	for k, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			out[k] = v
		}
	}
	p.red.add(values(out)...)
	return out, nil
}

// createdWith is the key the group's cloud was created with: the one its
// variables raw hold under the names of the pack's credentials, and when that is
// no whole key the one the cloud's own first region keeps. A field neither
// place holds is left out.
func (p *pivot) createdWith(ctx context.Context, g CloudGroup, pack string, raw []byte) (map[string]string, error) {
	fields, err := profileFields(pack)
	if err != nil {
		return nil, err
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New("its variables are not a JSON object")
	}
	boot := map[string]string{}
	for field := range fields {
		for _, name := range keyVariables(g.Provider, field) {
			if v, _ := doc[name].(string); strings.TrimSpace(v) != "" {
				boot[field] = strings.TrimSpace(v)
				break
			}
		}
	}
	p.red.add(values(boot)...)
	if cloudkey.Fingerprint(g.Provider, boot) != "" {
		return boot, nil
	}
	keys, err := packSecretKeys(pack, g.Provider)
	if err != nil {
		return nil, fmt.Errorf("its variables hold no whole cloud key: %w", err)
	}
	kept, err := p.groupSecret(ctx, g, bringUpSecret, keys)
	if err != nil {
		return nil, fmt.Errorf("its variables hold no whole cloud key: %w", err)
	}
	for field, v := range kept {
		boot[field] = v
	}
	return boot, nil
}
