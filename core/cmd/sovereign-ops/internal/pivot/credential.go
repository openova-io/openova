package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
)

// The keys of the status ConfigMap that say which cloud key the Sovereign runs
// on. The replacement of the key goes on from them.
const (
	// KeyCloudKeyState is where the Sovereign's cloud key stands.
	KeyCloudKeyState = "cloudKey.state"
	// CloudKeyFirst is its value while the key is the one the Sovereign was
	// created with.
	CloudKeyFirst = "first"
	// CloudKeyReplacing is its value while a second key is the Sovereign's own
	// and the first one is still in use beside it.
	CloudKeyReplacing = "replacing"
	// KeyCloudKeyShared is "false" when the key serves this Sovereign alone and
	// "true" in every other case.
	KeyCloudKeyShared = "cloudKey.shared"
	// KeyCloudKeyFingerprints is a JSON object: the fingerprints of the key in
	// use (current) and of the one before it (old).
	KeyCloudKeyFingerprints = "cloudKey.fingerprints"
	// KeyCloudKeyNotice is a JSON object (notice) about a key the Sovereign set
	// aside. Nothing waits for an answer to it.
	KeyCloudKeyNotice = "cloudKey.notice"
	// CloudKeyRefused is the reason of the notice when the cloud refuses the
	// key the owner wrote.
	CloudKeyRefused = "new-key-refused"
)

// The fields of the own key's record beside the key. shared and
// fingerprint are one mark: it speaks of the key of that fingerprint only.
const (
	fieldOrigin      = "origin"
	fieldShared      = "shared"
	fieldFingerprint = "fingerprint"
	originCreation   = "creation"
	originOwner      = "owner"
)

const storedLayout = "2006-01-02T15:04:05Z"

// OwnKeyPath is where the Sovereign's own cloud key is kept, below the KV
// engine secret: data credentials (an object of the pack's credential keys),
// mode, storedAt, origin (creation: the key the Sovereign was created with),
// shared with fingerprint, and for a minted key identity and keyId.
func OwnKeyPath(provider string) string { return "catalyst/cloud/" + provider + "/sovereign" }

func (p *pivot) ownKeyPath() string { return OwnKeyPath(p.kit.provider) }

// setAsidePath keeps the last value a run took from the own key's path because
// it cannot be used, so that nothing an owner wrote is lost. It is not
// nextPath: a rotation would take the key from there, and a key entered there
// since would be lost.
func setAsidePath(provider string) string { return OwnKeyPath(provider) + "-set-aside" }

// Shared tells whether the key creds of the record rec counts as one that
// something else may use too: always, unless the record says shared: false of
// this very key. An older record says nothing, a record whose key was replaced
// by a writer that knows no mark speaks of another key, and a key another
// installation uses must never be ended.
func Shared(rec map[string]interface{}, provider string, creds map[string]string) bool {
	mark := ""
	if v, ok := rec[fieldShared].(bool); ok {
		mark = strconv.FormatBool(v)
	}
	fp, _ := rec[fieldFingerprint].(string)
	return !cloudkey.Alone(mark, fp, provider, creds)
}

// MarkShared puts the mark into the record rec of the key creds.
func MarkShared(rec map[string]interface{}, provider string, creds map[string]string, shared bool) {
	rec[fieldShared], rec[fieldFingerprint] = shared, cloudkey.Fingerprint(provider, creds)
}

// SharedListPath is where the fingerprints of the keys that something else uses
// are kept. The record of a key goes when the Sovereign moves to another key;
// this list stays, so a key that was once found shared never comes back as one
// the Sovereign may end. It is only ever added to.
func SharedListPath(provider string) string { return OwnKeyPath(provider) + "-shared" }

// listedPrints is the content of the record rec of the list.
func listedPrints(rec map[string]interface{}) ([]string, error) {
	raw, held := rec["fingerprints"]
	if !held {
		return nil, nil
	}
	list, ok := raw.([]interface{})
	if !ok {
		return nil, errors.New("the list of the shared keys has another form")
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("the list of the shared keys has another form")
		}
		out = append(out, s)
	}
	return out, nil
}

// Listed tells whether the record rec of the list holds the key creds. A list
// that cannot be read holds every key.
func Listed(rec map[string]interface{}, provider string, creds map[string]string) bool {
	prints, err := listedPrints(rec)
	return err != nil || slices.Contains(prints, cloudkey.Fingerprint(provider, creds))
}

// AddToList is the record rec of the list with the key creds added and every
// other field as it is: the list has more than one writer. It is nil
// when nothing is to be written: the list holds the key, or the key has no
// fingerprint, and then no reader ever takes it for the Sovereign's alone.
func AddToList(rec map[string]interface{}, provider string, creds map[string]string) (map[string]interface{}, error) {
	prints, err := listedPrints(rec)
	if err != nil {
		return nil, err
	}
	print := cloudkey.Fingerprint(provider, creds)
	if print == "" || slices.Contains(prints, print) {
		return nil, nil
	}
	out := map[string]interface{}{}
	maps.Copy(out, rec)
	out["fingerprints"] = append(prints, print)
	return out, nil
}

// listed is Listed on the Sovereign's list.
func (p *pivot) listed(ctx context.Context, creds map[string]string) (bool, error) {
	path := SharedListPath(p.kit.provider)
	rec, err := p.kv.get(ctx, path)
	if err != nil {
		return false, fmt.Errorf("read %s/%s: %w", kvMount, path, err)
	}
	return Listed(rec, p.kit.provider, creds), nil
}

// ownKey reads the own key. It returns nil and the reason when the path does
// not hold a whole key of the pack, and present when the path holds a value
// all the same. In mode supplied the key the Sovereign was created with is an
// own key like any other; in mode minted, whose hand-over ends that key, it is
// none.
func (p *pivot) ownKey(ctx context.Context) (creds map[string]string, why string, present bool, err error) {
	creds, _, why, present, err = p.keyAt(ctx, p.ownKeyPath())
	return creds, why, present, err
}

// keyAt is ownKey for one of the paths a key is kept at, with its record.
func (p *pivot) keyAt(ctx context.Context, at string) (creds map[string]string, rec map[string]interface{}, why string, present bool, err error) {
	path := kvMount + "/" + at
	rec, err = p.kv.get(ctx, at)
	if err != nil {
		return nil, nil, "", false, fmt.Errorf("read %s: %w", path, err)
	}
	if rec == nil {
		return nil, nil, path + " holds no value", false, nil
	}
	raw, ok := rec["credentials"].(map[string]interface{})
	if !ok || len(raw) == 0 {
		return nil, nil, path + " holds no field credentials, an object of the pack's credential keys", true, nil
	}
	creds = map[string]string{}
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, nil, fmt.Sprintf("the credential %s at %s is not a string", k, path), true, nil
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
		return nil, nil, fmt.Sprintf("the key at %s lacks the credential %s of the bootstrap key", path, strings.Join(missing, ", ")), true, nil
	}
	if p.kit.mode == "minted" && SharesKey(creds, p.boot) {
		return nil, nil, "the key at " + path + " is the bootstrap key, which the parent holds", true, nil
	}
	return creds, rec, "", true, nil
}

// ownKeyHolds tells whether the own key an earlier run installed still stands.
// In mode supplied the cloud is asked again until a plan has passed with it,
// and whenever a later step found the key refused: a key it refuses by now
// makes the step run again, which takes one that works. So does a key the owner
// wrote since, for the status speaks of the one before.
func (p *pivot) ownKeyHolds(ctx context.Context) (bool, string, error) {
	creds, why, _, err := p.ownKey(ctx)
	if err != nil || creds == nil {
		return false, why, err
	}
	var prints struct{ Current string }
	if said := p.status[KeyCloudKeyFingerprints]; p.kit.mode == "supplied" && said != "" &&
		(json.Unmarshal([]byte(said), &prints) != nil || prints.Current != cloudkey.Fingerprint(p.kit.provider, creds)) {
		return false, kvMount + "/" + p.ownKeyPath() + " holds another key by now", nil
	}
	if p.kit.mode == "supplied" && len(p.boot) > 0 && (p.status["pivot.plan-gate"] != "done" || p.status[ownerwait.KeyRequest] != "") {
		if _, err := p.probe(ctx, creds, "the key at "+kvMount+"/"+p.ownKeyPath()); err != nil {
			if words := refusal(err); words != "" {
				return false, words, nil
			}
			return false, "", err
		}
	}
	p.own = creds
	return true, kvMount + "/" + p.ownKeyPath() + " holds the own key", nil
}

// installCredential puts the own key at its path; a key already there is
// kept. In mode supplied (adoptKey) that is the key the Sovereign was created
// with: no run waits for a person.
// In mode minted provider-identity makes a second key of the
// Sovereign's identity under one request id per deployment, so a repeat
// replaces the key that request made; a value at the path that is not a
// usable key is someone else's, and the step does not write over it.
func (p *pivot) installCredential(ctx context.Context) (string, map[string]string, error) {
	if p.kit.mode == "supplied" {
		return p.adoptKey(ctx)
	}
	creds, why, present, err := p.ownKey(ctx)
	if err != nil {
		return "", nil, err
	}
	facts := map[string]string{}
	if creds != nil {
		p.own = creds
		return "the own key is at " + kvMount + "/" + p.ownKeyPath() + " already; it is kept", facts, nil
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

// adoptKey gives the Sovereign the key it runs on without asking anyone. It
// takes the first of three that the cloud accepts: the key at the own path, a
// key entered at nextPath, and the key the Sovereign was created with. A value
// at the own path that is no whole key, or that the cloud refuses, is set aside
// and said in a notice. Only when the cloud refuses all of them does the step
// fail, and then it writes nothing but the request that opens the route for
// another key.
func (p *pivot) adoptKey(ctx context.Context) (string, map[string]string, error) {
	if len(p.boot) == 0 {
		p.own = map[string]string{}
		return "the pack declares no cloud key: there is none to take over", map[string]string{}, nil
	}
	path := kvMount + "/" + p.ownKeyPath()
	creds, rec, why, present, err := p.keyAt(ctx, p.ownKeyPath())
	if err != nil {
		return "", nil, err
	}
	if creds != nil {
		probed, err := p.probe(ctx, creds, "the key at "+path)
		if err == nil {
			listed, err := p.listed(ctx, creds)
			if err != nil {
				return "", nil, err
			}
			return "the own key is at " + path + " already; it is kept; " + probed, p.use(creds, listed || Shared(rec, p.kit.provider, creds)), nil
		}
		if why = refusal(err); why == "" {
			return "", nil, err
		}
	}
	said := []string{}
	if present {
		said = append(said, why)
	}
	next, nextRec, _, _, err := p.keyAt(ctx, p.nextPath())
	if err != nil {
		return "", nil, err
	}
	if next != nil {
		name := "the key entered at " + kvMount + "/" + p.nextPath()
		probed, err := p.probe(ctx, next, name)
		if err == nil {
			shared := Shared(nextRec, p.kit.provider, next)
			origin, _ := nextRec[fieldOrigin].(string)
			if origin == "" {
				origin = originOwner
			}
			return p.take(ctx, next, origin, shared, name, probed, said)
		}
		words := refusal(err)
		if words == "" {
			return "", nil, err
		}
		said = append(said, words)
	}
	probed, err := p.probe(ctx, p.boot, "the key the Sovereign was created with")
	if err != nil {
		refused := refusal(err) != ""
		if len(said) > 0 {
			err = fmt.Errorf("%s; and %w", strings.Join(said, "; "), err)
		}
		if refused {
			err = &ownerwait.KeyRefused{Provider: p.kit.provider, Fields: sortedKeys(p.boot), Err: err}
		}
		return "", nil, err
	}
	shared := !cloudkey.Alone(p.kit.sharedMark, p.kit.sharedFor, p.kit.provider, p.boot)
	return p.take(ctx, p.boot, originCreation, shared, "the key the Sovereign was created with", probed, said)
}

// take makes creds, which the texts call name, the Sovereign's own key. said
// is what was refused before it; a value it replaces is set aside first.
func (p *pivot) take(ctx context.Context, creds map[string]string, origin string, shared bool, name, probed string, said []string) (string, map[string]string, error) {
	path := kvMount + "/" + p.ownKeyPath()
	listed, err := p.listed(ctx, creds)
	if err != nil {
		return "", nil, err
	}
	shared = shared || listed
	if len(said) > 0 {
		if err := p.setAside(ctx, strings.Join(said, "; ")); err != nil {
			return "", nil, err
		}
	}
	rec := map[string]interface{}{"credentials": creds, "mode": "supplied", fieldOrigin: origin, "storedAt": p.d.now().UTC().Format(storedLayout)}
	MarkShared(rec, p.kit.provider, creds, shared)
	if err := p.kv.put(ctx, p.ownKeyPath(), rec); err != nil {
		return "", nil, fmt.Errorf("store the own key at %s: %w", path, err)
	}
	facts := p.use(creds, shared)
	if origin == originCreation {
		facts[KeyCloudKeyState] = CloudKeyFirst
	}
	return strings.Join(append(said, name+" is the Sovereign's own key, stored at "+path, probed), "; "), facts, nil
}

// use makes creds the key of the run and returns what the status says of it.
func (p *pivot) use(creds map[string]string, shared bool) map[string]string {
	p.own = creds
	prints := map[string]string{"current": cloudkey.Fingerprint(p.kit.provider, creds)}
	facts := map[string]string{KeyCloudKeyShared: strconv.FormatBool(shared || cloudkey.Fingerprint(p.kit.provider, creds) == "")}
	if SharesKey(creds, p.boot) {
		if p.status[KeyCloudKeyState] == "" {
			facts[KeyCloudKeyState] = CloudKeyFirst
		}
	} else if len(p.boot) > 0 {
		prints["old"] = cloudkey.Fingerprint(p.kit.provider, p.boot)
	}
	if b, err := json.Marshal(prints); err == nil {
		facts[KeyCloudKeyFingerprints] = string(b)
	}
	return facts
}

// refusal is the cloud's words when err is its refusal of a key, and empty for
// every other error: a cloud that did not answer has refused nothing.
func refusal(err error) string {
	var refused *refusedKey
	if errors.As(err, &refused) {
		return refused.Error()
	}
	return ""
}

// setAside is setAsideOf for the first cloud.
func (p *pivot) setAside(ctx context.Context, why string) error {
	return p.setAsideOf(ctx, p.kit.provider, sortedKeys(p.boot), why)
}

// setAsideOf keeps the value at the own key's path of the provider at
// setAsidePath, before the step writes over it, and writes the notice of it at
// once: a run that ends between the two would find only the key it wrote, and
// say nothing. fields are the credential fields of a key of the provider.
func (p *pivot) setAsideOf(ctx context.Context, provider string, fields []string, why string) error {
	from, to := OwnKeyPath(provider), setAsidePath(provider)
	rec, err := p.kv.get(ctx, from)
	if err != nil {
		return fmt.Errorf("read %s/%s: %w", kvMount, from, err)
	}
	now := p.d.now().UTC().Format(storedLayout)
	why = p.red.clean(why)
	if rec != nil {
		if err := p.kv.put(ctx, to, map[string]interface{}{"value": rec, "reason": why, "at": now}); err != nil {
			return fmt.Errorf("set the refused key aside at %s/%s: %w", kvMount, to, err)
		}
	}
	notice, err := json.Marshal(map[string]interface{}{"reason": CloudKeyRefused, "provider": provider, "fields": fields,
		"since": now, "checkedAt": now, "detail": why})
	if err != nil {
		return err
	}
	if err := p.d.cluster.patchConfigMap(ctx, p.cfg.statusNS, p.cfg.statusName, map[string]string{KeyCloudKeyNotice: string(notice)}); err != nil {
		return fmt.Errorf("write the notice of the refused key into the status ConfigMap %s/%s: %w", p.cfg.statusNS, p.cfg.statusName, err)
	}
	return nil
}

// refusedKey is the cloud's answer that it does not accept a key.
type refusedKey struct{ said string }

func (e *refusedKey) Error() string { return "CredentialRefused: " + e.said }

// probe is probeOf for the first cloud.
func (p *pivot) probe(ctx context.Context, creds map[string]string, name string) (string, error) {
	vars, err := p.custodyFile(ctx, varsName)
	if err != nil {
		return "", err
	}
	return p.probeOf(ctx, p.kit.provider, vars, creds, name)
}

// probeOf asks the cloud of the provider whether it accepts the key creds, which
// the texts call name, so that a dead key is said here in the cloud's words and
// not by a failed plan. vars are the variables of that cloud's bootstrap run.
// A pack that cannot probe leaves the judgement to the plan gate.
func (p *pivot) probeOf(ctx context.Context, provider string, vars []byte, creds map[string]string, name string) (string, error) {
	in, err := ProbeInput(vars, creds)
	if err != nil {
		return "", err
	}
	out, errOut, code, err := p.d.identity.run(ctx, p.work, p.env(), in, "probe", "--provider", provider)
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
			return "", ops.Transient(fmt.Errorf("provider-identity probe answered without a verdict on %s", name))
		}
		accepted = *v.Accepted
	case 3:
	case 4:
		return "the pack " + provider + " cannot probe a key, the plan gate judges it", nil
	default:
		return "", ops.Transient(fmt.Errorf("provider-identity probe exited %d, whether the cloud accepts %s is not known: %s", code, name, lastLines(errOut)))
	}
	if !accepted {
		said := fmt.Sprintf("the cloud %s refuses %s", provider, name)
		if words := strings.TrimSpace(lastLines(errOut)); words != "" {
			said += ": " + words
		}
		return "", &refusedKey{said: said}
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
