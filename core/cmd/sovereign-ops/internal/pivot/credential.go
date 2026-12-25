package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
)

// ownKeyPath is where the Sovereign's own cloud key is kept, below the KV
// engine secret: data credentials (an object of the pack's credential keys),
// and for a minted key identity, keyId, mode and storedAt.
func (p *pivot) ownKeyPath() string { return "catalyst/cloud/" + p.kit.provider + "/sovereign" }

// ownKey reads the own key. It returns nil and the reason when the path does
// not hold a whole key of the pack that differs from the bootstrap key, and
// present when the path holds a value all the same.
func (p *pivot) ownKey(ctx context.Context) (creds map[string]string, why string, present bool, err error) {
	path := kvMount + "/" + p.ownKeyPath()
	rec, err := p.kv.get(ctx, p.ownKeyPath())
	if err != nil {
		return nil, "", false, fmt.Errorf("read %s: %w", path, err)
	}
	if rec == nil {
		return nil, path + " holds no value", false, nil
	}
	raw, ok := rec["credentials"].(map[string]interface{})
	if !ok || len(raw) == 0 {
		return nil, path + " holds no field credentials, an object of the pack's credential keys", true, nil
	}
	creds = map[string]string{}
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Sprintf("the credential %s at %s is not a string", k, path), true, nil
		}
		creds[k] = strings.TrimSpace(s)
	}
	p.red.add(values(creds)...)
	var missing []string
	for _, k := range sortedKeys(p.boot) {
		if creds[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Sprintf("the key at %s lacks the credential %s of the bootstrap key", path, strings.Join(missing, ", ")), true, nil
	}
	if SharesKey(creds, p.boot) {
		return nil, "the key at " + path + " is the bootstrap key, which the parent holds", true, nil
	}
	return creds, "", true, nil
}

func (p *pivot) ownKeyHolds(ctx context.Context) (bool, string, error) {
	creds, why, _, err := p.ownKey(ctx)
	if err != nil || creds == nil {
		return false, why, err
	}
	p.own = creds
	return true, kvMount + "/" + p.ownKeyPath() + " holds the own key", nil
}

// installCredential puts the own key at its path; a key already there is
// kept. In mode supplied the owner writes it; until then, and as long as the
// cloud refuses the key the owner wrote, the run waits for the owner.
// In mode minted provider-identity makes a second key of the
// Sovereign's identity under one request id per deployment, so a repeat
// replaces the key that request made; a value at the path that is not a
// usable key is someone else's, and the step does not write over it.
func (p *pivot) installCredential(ctx context.Context) (string, map[string]string, error) {
	creds, why, present, err := p.ownKey(ctx)
	if err != nil {
		return "", nil, err
	}
	facts := map[string]string{}
	if creds != nil && p.kit.mode == "supplied" {
		probed, err := p.probeSupplied(ctx, creds)
		if err != nil {
			return "", nil, err
		}
		// The owner may replace the key until a plan has passed with it.
		facts[ownerwait.KeyRequest] = ""
		if p.status[subKey(stepPlan)] != "done" {
			facts[ownerwait.KeyRequest] = ownerwait.RequestValue(p.kit.provider, sortedKeys(p.boot))
		}
		facts[ownerwait.KeyWait], facts[ownerwait.KeyStep] = "", ""
		p.own = creds
		return "the own key is at " + kvMount + "/" + p.ownKeyPath() + " already; it is kept; " + probed, facts, nil
	}
	if creds != nil {
		p.own = creds
		return "the own key is at " + kvMount + "/" + p.ownKeyPath() + " already; it is kept", facts, nil
	}
	if p.kit.mode == "supplied" {
		return "", nil, p.waitForOwner(ownerwait.OwnKeyRequired, fmt.Errorf("CredentialRequired: CLOUD_CREDENTIAL_MODE is supplied and %s; the owner supplies a key of the owner's own cloud account in the console, with the fields %s, and the step runs again",
			why, strings.Join(sortedKeys(p.boot), ", ")))
	}
	if present {
		return "", nil, fmt.Errorf("CLOUD_CREDENTIAL_MODE is minted and %s; the step does not write a minted key over a value it did not write: remove the value, or write a whole key there", why)
	}
	in, err := json.Marshal(map[string]interface{}{"credentials": p.boot, "deploymentId": p.kit.deploymentID,
		"sovereignFqdn": p.kit.fqdn, "requestId": "ownership-pivot-" + p.kit.deploymentID})
	if err != nil {
		return "", nil, err
	}
	out, errOut, code, err := p.d.identity.run(ctx, p.work, p.env(), in, "rotate", "--provider", p.kit.provider)
	if err != nil {
		return "", nil, fmt.Errorf("provider-identity rotate: %w", err)
	}
	switch code {
	case 0:
	case 4:
		return "", nil, fmt.Errorf("the pack %s cannot mint an identity; set CLOUD_CREDENTIAL_MODE to supplied", p.kit.provider)
	default:
		return "", nil, fmt.Errorf("provider-identity rotate exited %d: %s", code, lastLines(errOut))
	}
	var minted struct {
		Identity    string            `json:"identity"`
		KeyID       string            `json:"keyId"`
		Credentials map[string]string `json:"credentials"`
	}
	if err := json.Unmarshal(out, &minted); err != nil {
		return "", nil, errors.New("provider-identity rotate answered no JSON object")
	}
	p.red.add(values(minted.Credentials)...)
	for k := range p.boot {
		if minted.Credentials[k] == "" {
			return "", nil, fmt.Errorf("provider-identity rotate answered a key without the credential %s", k)
		}
	}
	if SharesKey(minted.Credentials, p.boot) {
		return "", nil, errors.New("provider-identity rotate answered the bootstrap key")
	}
	if err := p.kv.put(ctx, p.ownKeyPath(), map[string]interface{}{"credentials": minted.Credentials, "identity": minted.Identity,
		"keyId": minted.KeyID, "mode": "minted", "storedAt": p.d.now().UTC().Format("2006-01-02T15:04:05Z")}); err != nil {
		return "", nil, fmt.Errorf("store the own key at %s/%s: %w", kvMount, p.ownKeyPath(), err)
	}
	p.own = minted.Credentials
	return fmt.Sprintf("minted key %s of identity %s, stored at %s/%s", minted.KeyID, minted.Identity, kvMount, p.ownKeyPath()), facts, nil
}

// waitForOwner is a run that ends because the owner has a key to supply.
func (p *pivot) waitForOwner(reason string, err error) error {
	return &ownerwait.Error{Reason: reason, Provider: p.kit.provider, Fields: sortedKeys(p.boot), Err: ops.Transient(err)}
}

// probeSupplied asks the cloud whether it accepts the key the owner supplied,
// so that a mistyped key is said to the owner here and not by a failed plan. A
// pack that cannot probe leaves the judgement to the plan gate.
func (p *pivot) probeSupplied(ctx context.Context, creds map[string]string) (string, error) {
	in, err := json.Marshal(map[string]interface{}{"credentials": creds})
	if err != nil {
		return "", err
	}
	out, errOut, code, err := p.d.identity.run(ctx, p.work, p.env(), in, "probe", "--provider", p.kit.provider)
	if err != nil {
		return "", fmt.Errorf("provider-identity probe: %w", err)
	}
	accepted := false
	switch code {
	case 0:
		var v struct {
			Accepted *bool `json:"accepted"`
		}
		if json.Unmarshal(out, &v) != nil || v.Accepted == nil {
			return "", ops.Transient(errors.New("provider-identity probe answered without a verdict on the own key"))
		}
		accepted = *v.Accepted
	case 3:
	case 4:
		return "the pack " + p.kit.provider + " cannot probe a key, the plan gate judges it", nil
	default:
		return "", ops.Transient(fmt.Errorf("provider-identity probe exited %d, whether the cloud accepts the own key is not known: %s", code, lastLines(errOut)))
	}
	if !accepted {
		return "", p.waitForOwner(ownerwait.OwnKeyRefused, fmt.Errorf("CredentialRefused: the cloud %s refuses the key at %s/%s; the owner supplies another key in the console, and the step runs again",
			p.kit.provider, kvMount, p.ownKeyPath()))
	}
	return "the cloud accepts it", nil
}

// placeField tells whether a field of a key says only where the key works.
// Two keys of one project share it. Every other field identifies the key, also
// one this code does not know. The console's route for the key (catalyst-api,
// package ownerkey) has the same rule.
func placeField(name string) bool {
	return strings.HasSuffix(name, "project") || strings.HasSuffix(name, "project_id") || strings.HasSuffix(name, "region")
}

// SharesKey tells whether own is, in whole or in part, the bootstrap key boot:
// one equal identifying field is enough, for the end of the bootstrap key would
// end that part of own too. A boot without an identifying field cannot be told
// apart, so the answer is yes; an empty boot, the one of a pack without a cloud
// key, is no key at all.
func SharesKey(own, boot map[string]string) bool {
	compared := false
	for k, v := range boot {
		if v == "" || placeField(k) {
			continue
		}
		if own[k] == v {
			return true
		}
		compared = true
	}
	return !compared && len(boot) > 0
}

// sameKey tells whether a holds every field of the key b, for the records of a
// rotation; an empty b is no key at all.
func sameKey(a, b map[string]string) bool {
	if len(b) == 0 {
		return false
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
