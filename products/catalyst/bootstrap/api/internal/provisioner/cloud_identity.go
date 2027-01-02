package provisioner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The cloud identity of the child (SOV-405): in mode minted Provision mints a scoped identity of the one
// Sovereign with the command provider-identity (CLD-107), whose key takes the account key's place in the
// variables; a secret travels only on the command's standard input and output. The values of
// cloudCredentialMode (CLOUD_CREDENTIAL_MODE of contract C5), empty is supplied:
const (
	CredentialModeSupplied = "supplied"
	CredentialModeMinted   = "minted"
)

// identityCommand is the command of CLD-107 where the image installs it.
var identityCommand = "/usr/local/bin/provider-identity"

// identityCarriedKeys are the credential keys a child keeps in mode minted beside the minted key; no secret.
var identityCarriedKeys = []string{"project_id", "region", "object_storage_region", InstallationSetting, CloudAPIDomainKey, CloudAPIInsecureTLSKey}

// CloudIdentity names the identity minted for one deployment, never its key; Revoked after a failed create.
type CloudIdentity struct {
	Identity string `json:"identity,omitempty"`
	KeyID    string `json:"keyId,omitempty"`
	Revoked  bool   `json:"revoked,omitempty"`
}

// KeepIdentity puts the identity of e on r, the kept request; no identity, no write (a retry reads r unlocked).
func (e Event) KeepIdentity(r *Request) Event {
	if e.CloudIdentity != (CloudIdentity{}) {
		r.CloudIdentity = e.CloudIdentity
	}
	return e
}

// Leftover is the sentence on the key of id when it was minted and never revoked.
func (id CloudIdentity) Leftover() string {
	if id.KeyID == "" || id.Revoked {
		return ""
	}
	return " The key " + id.KeyID + " of the cloud identity " + id.Identity + " minted for it was not revoked; the wipe of this deployment retires it."
}

// runIdentityCommand runs provider-identity <verb> --provider <provider> on stdin; the standard output of exit 0.
func runIdentityCommand(ctx context.Context, verb, provider string, stdin []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, identityCommand, verb, "--provider", provider)
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdin), &stdout, &stderr
	err := cmd.Run()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		// The command cuts every credential out of its standard error.
		line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		if exit.ExitCode() == 4 {
			return nil, fmt.Errorf("provider-identity %s: %w: %s", verb, providers.ErrNotSupported, line)
		}
		return nil, fmt.Errorf("provider-identity %s exited %d: %s", verb, exit.ExitCode(), line)
	}
	return stdout.Bytes(), err
}

// RefuseCredentialMode refuses a mode that is not known, and minted for a pack
// whose adapter is no providers.IdentityManager.
func RefuseCredentialMode(r *Request) *providers.FieldError {
	mode, name := r.CloudCredentialMode, ResolveProvider(r)
	_, can, err := providers.As[providers.IdentityManager](name)
	switch {
	case mode != "" && mode != CredentialModeSupplied && mode != CredentialModeMinted:
		return &providers.FieldError{Field: "cloudCredentialMode", Message: "one of supplied or minted; empty is supplied"}
	case mode == CredentialModeMinted && err == nil && !can:
		return &providers.FieldError{Field: "cloudCredentialMode", Message: "the pack " + name + " cannot mint an identity for one Sovereign, so mode minted is refused; the create is never continued with the account key"}
	}
	return nil
}

// mintedIdentity is the answer of the mint, the account credential, the runner.
type mintedIdentity struct {
	CloudIdentity
	Creds   map[string]string `json:"credentials"` // the minted key
	account map[string]string
	run     func(ctx context.Context, verb, provider string, stdin []byte) ([]byte, error)
}

// mintIdentity mints the identity of req's Sovereign in mode minted (nil in mode supplied); every failure refuses
// the create. A retry replaces the key (one request id a deployment), kept before any resource exists.
func (p *Provisioner) mintIdentity(ctx context.Context, req Request, events chan<- Event) (*mintedIdentity, error) {
	if req.CloudCredentialMode != CredentialModeMinted {
		return nil, nil
	}
	refused := "cloud identity: the create is refused, never continued with the account key: "
	if req.DeploymentID == "" {
		return nil, errors.New(refused + "mode minted needs the deployment id")
	}
	m := &mintedIdentity{account: map[string]string{}, run: p.IdentityRun}
	if m.run == nil {
		m.run = runIdentityCommand
	}
	maps.Copy(m.account, req.Credentials)
	maps.DeleteFunc(m.account, func(_, value string) bool { return value == "" })
	in, _ := json.Marshal(map[string]any{"credentials": m.account, "deploymentId": req.DeploymentID, "sovereignFqdn": req.SovereignFQDN, "requestId": req.DeploymentID + ".mint"})
	out, err := m.run(ctx, "mint", req.Provider, in)
	if err == nil {
		err = json.Unmarshal(out, m)
	}
	switch {
	case errors.Is(err, providers.ErrNotSupported):
		return nil, errors.New(refused + "the pack " + req.Provider + " cannot mint an identity (not supported)")
	case err != nil:
		return nil, errors.New(refused + "the mint failed: " + m.scrub(err.Error()))
	case m.KeyID == "":
		return nil, errors.New(refused + "the mint answered no key id")
	}
	sendIdentity(ctx, events, CloudIdentity{Identity: m.Identity, KeyID: m.KeyID}, "Minted the key "+m.KeyID+" of the cloud identity "+m.Identity+"; the child holds it in the account key's place")
	if len(m.Creds) == 0 {
		return m, errors.New(refused + "the mint answered no credentials")
	}
	return m, nil
}

// sendIdentity sends an event the record is written from, waiting until ctx ends.
func sendIdentity(ctx context.Context, events chan<- Event, id CloudIdentity, msg string) {
	select {
	case events <- Event{Time: time.Now().UTC().Format(time.RFC3339), Phase: "cloud-identity", Level: "info", Message: msg, CloudIdentity: id}:
	case <-ctx.Done():
	}
}

// child is the request the variables are written from: req in mode supplied; in mode minted the minted key plus
// identityCarriedKeys, and an Object Storage key equal to an account value becomes the minted value of that key.
func (m *mintedIdentity) child(req Request) Request {
	if m == nil {
		return req
	}
	creds := maps.Clone(m.Creds)
	for _, key := range identityCarriedKeys {
		if _, ok := creds[key]; !ok && req.Credentials[key] != "" {
			creds[key] = req.Credentials[key]
		}
	}
	swap := func(value string) string {
		for _, key := range slices.Sorted(maps.Keys(m.account)) {
			if m.account[key] == value && m.Creds[key] != "" {
				return m.Creds[key]
			}
		}
		return value
	}
	req.Credentials, req.CloudCredentialMode = creds, CredentialModeMinted
	req.ObjectStorageAccessKey, req.ObjectStorageSecretKey = swap(req.ObjectStorageAccessKey), swap(req.ObjectStorageSecretKey)
	return req
}

// secrets: the account values the child must not get (not identityCarriedKeys nor what the mint repeats) and
// every secret, the minted key among them, longest first.
func (m *mintedIdentity) secrets() (account map[string]string, all []string) {
	kept := map[string]bool{"": true, m.KeyID: true, m.Identity: true}
	for _, key := range identityCarriedKeys {
		kept[m.account[key]], kept[m.Creds[key]] = true, true
	}
	all = slices.DeleteFunc(slices.Collect(maps.Values(m.Creds)), func(value string) bool { return kept[value] })
	account = map[string]string{}
	for _, key := range slices.Sorted(maps.Keys(m.account)) { // one name per value
		if value := m.account[key]; !kept[value] && !slices.Contains(all, value) {
			account[key] = value
			all = append(all, value)
		}
	}
	slices.SortFunc(all, func(a, b string) int { return len(b) - len(a) })
	return account, all
}

// guard refuses an account value, raw, JSON escaped or base64, in the variables,
// in the keys the run is given or in the environment tofu inherits; the error
// names the key, never the value.
func (m *mintedIdentity) guard(deployDir string, given map[string]string) error {
	if m == nil {
		return nil
	}
	vars, err := os.ReadFile(filepath.Clean(filepath.Join(deployDir, "tofu.auto.tfvars.json")))
	account, _ := m.secrets()
	inherited := strings.Join(slices.Concat(os.Environ(), slices.Collect(maps.Values(given))), "\n")
	for _, key := range slices.Sorted(maps.Keys(account)) {
		escaped, _ := json.Marshal(account[key])
		for _, form := range []string{account[key], string(escaped[1 : len(escaped)-1]), base64.StdEncoding.EncodeToString([]byte(account[key]))} {
			if bytes.Contains(vars, []byte(form)) || strings.Contains(inherited, form) {
				return fmt.Errorf("cloud identity: the variables of the workdir or the environment of tofu hold the account credential %s in mode minted; the create is refused", key)
			}
		}
	}
	return err
}

// scrub cuts every secret of the account and of the minted key out of text.
func (m *mintedIdentity) scrub(text string) string {
	_, all := m.secrets()
	for _, value := range all {
		text = strings.ReplaceAll(text, value, "[redacted]")
	}
	return text
}

// scrubbedError is an error whose text scrub cut; errors.As finds the wrapped.
type scrubbedError struct {
	text string
	err  error
}

func (e *scrubbedError) Error() string { return e.text }
func (e *scrubbedError) Unwrap() error { return e.err }

// release, deferred after a mint, revokes the key on a failed create (on a context its end does not cancel), scrubs the error.
func (m *mintedIdentity) release(ctx context.Context, provider string, events chan<- Event, emit func(string, string, string), err error) error {
	if err == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	creds := maps.Clone(m.account)
	maps.Copy(creds, m.Creds)
	in, _ := json.Marshal(map[string]any{"credentials": creds, "keyId": m.KeyID}) // strings only: it cannot fail
	_, rerr := m.run(ctx, "revoke", provider, in)
	if rerr != nil {
		emit("cloud-identity", "error", "The key "+m.KeyID+" of the cloud identity "+m.Identity+" could not be revoked ("+m.scrub(rerr.Error())+"); the wipe of this deployment retires it")
	} else {
		sendIdentity(ctx, events, CloudIdentity{Identity: m.Identity, KeyID: m.KeyID, Revoked: true}, "Revoked the key "+m.KeyID+" of the cloud identity "+m.Identity+": the create failed after the mint")
	}
	return &scrubbedError{text: m.scrub(err.Error()), err: err}
}
