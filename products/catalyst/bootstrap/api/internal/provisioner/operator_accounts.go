package provisioner

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The parent may hold several accounts of one cloud (CLD-603). The one of
// always has no name: its files are cloud-credential.<provider>.<key>. Every
// further one has a name, which stands between the two:
// cloud-credential.<provider>.<account>.<key>. A request names an account
// (Request.CloudAccounts) and never brings a key of it; the name stays in the
// record, and whatever acts for the installation later reads that account's
// files and no other's.

// credentialFile is the name of one operator credential file. No part of it
// can hold a dot, so the two forms never read as each other.
var credentialFile = regexp.MustCompile(`^cloud-credential\.([a-z0-9-]+)\.(?:([a-z][a-z0-9-]*)\.)?([a-z0-9_]+)$`)

// accountName is the form of the name of an account.
var accountName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// ErrAccountNotMounted says that the parent holds no file of a named account.
var ErrAccountNotMounted = errors.New("this account is not mounted at the parent")

// CredentialFileName is the name of the file that holds key of the parent's
// account of provider; account "" is the one without a name.
func CredentialFileName(provider, account, key string) string {
	if account == "" {
		return "cloud-credential." + provider + "." + key
	}
	return "cloud-credential." + provider + "." + account + "." + key
}

// readOperatorFiles reads every operator credential file of dir, by provider,
// account ("" for the one without a name) and key. See ReadOperatorCredentials.
func readOperatorFiles(dir string) (map[string]map[string]map[string]string, error) {
	out := map[string]map[string]map[string]string{}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("operator credentials: %w", err)
	}
	var errs []error
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "cloud-credential.") {
			continue
		}
		name := credentialFile.FindStringSubmatch(e.Name())
		if name == nil {
			errs = append(errs, fmt.Errorf("operator credentials: file %s is not named cloud-credential.<provider>.<key> or cloud-credential.<provider>.<account>.<key>", e.Name()))
			continue
		}
		provider, account, key := name[1], name[2], name[3]
		if slices.Contains(CloudCallKeys, key) {
			errs = append(errs, fmt.Errorf("operator credentials: file %s is refused: %s is set from the installation document, never from a file", e.Name(), key))
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // a file of the operator's own credential directory
		if err != nil {
			errs = append(errs, fmt.Errorf("operator credentials: %w", err))
			continue
		}
		if value := strings.TrimSpace(string(data)); value != "" {
			if out[provider] == nil {
				out[provider] = map[string]map[string]string{}
			}
			if out[provider][account] == nil {
				out[provider][account] = map[string]string{}
			}
			out[provider][account][key] = value
		}
	}
	return out, errors.Join(errs...)
}

// OperatorAccounts returns every account of provider that the parent holds, by
// name and key; "" is the one without a name.
func OperatorAccounts(provider string) (map[string]map[string]string, error) {
	all, err := readOperatorFiles(CloudCredentialsDir())
	return all[strings.ToLower(strings.TrimSpace(provider))], err
}

// OperatorAccess returns the parent's credentials of one account of provider,
// by key. account "" is OperatorCredentials. A named account without a file is
// ErrAccountNotMounted: never the one without a name instead of it.
func OperatorAccess(provider, account string) (map[string]string, error) {
	accounts, err := OperatorAccounts(provider)
	if access := accounts[account]; access != nil || account == "" || err != nil {
		return access, err
	}
	return nil, notMounted{&providers.FieldError{Field: "cloudAccounts." + providerName(provider), Message: "the parent holds no account " + strconv.Quote(account) +
		" of this cloud: no file " + CredentialFileName(providerName(provider), account, "<key>") + " is mounted"}}
}

// notMounted is the refusal of a named account without a file: a FieldError
// that is ErrAccountNotMounted too.
type notMounted struct{ fe *providers.FieldError }

func (e notMounted) Error() string   { return e.fe.Error() }
func (e notMounted) Unwrap() []error { return []error{e.fe, ErrAccountNotMounted} }

// CloudAccount is the name of the parent's account that r was created in at
// provider, "" for the one without a name.
func (r *Request) CloudAccount(provider string) string {
	for name, account := range r.CloudAccounts {
		if providerName(name) == providerName(provider) {
			return account
		}
	}
	return ""
}

// refuseNamedAccounts refuses, on the body of a create, a name that is none,
// one for a provider that no region uses or that is named twice, and one beside
// credentials for the same provider: the request names an account or brings its
// own, never both (a region is no credential). It says nothing about which
// accounts there are.
func refuseNamedAccounts(r *Request) *providers.FieldError {
	used, seen := map[string]bool{}, map[string]bool{}
	for _, g := range ProviderGroups(r) {
		used[g.Provider] = true
	}
	for _, name := range slices.Sorted(maps.Keys(r.CloudAccounts)) {
		p := providerName(name)
		field := "cloudAccounts." + p
		switch {
		case !accountName.MatchString(r.CloudAccounts[name]):
			return &providers.FieldError{Field: field, Message: "is not the name of an account: lower-case letters, digits and -, a letter first, 63 at most"}
		case seen[p]:
			return &providers.FieldError{Field: field, Message: "names the provider twice"}
		case p == "" || !used[p]:
			return &providers.FieldError{Field: field, Message: "no region uses provider " + strconv.Quote(p)}
		}
		seen[p] = true
		var brought []map[string]string
		if entry, ok := r.credentialsByProviderEntry(p); ok {
			brought = append(brought, entry)
		}
		if p == homeProvider(r) {
			brought = append(brought, r.Credentials)
		}
		fields := map[string]string{} // the fields from before the map win over it, for every provider
		for _, l := range r.legacyCredentialFields() {
			fields[l.key] = *l.field
		}
		brought = append(brought, fields)
		for _, creds := range brought {
			for _, key := range slices.Sorted(maps.Keys(creds)) {
				if strings.TrimSpace(creds[key]) != "" && key != "region" && key != "object_storage_region" {
					return &providers.FieldError{Field: field, Message: "the request also brings the credential " + strconv.Quote(key) + " for this provider: name an account of the parent or send your own credentials, not both"}
				}
			}
		}
	}
	return nil
}

// CheckNamedAccounts refuses a request that names an account which the parent
// does not hold, and returns another error when the files cannot be read. It
// makes and fills nothing.
func CheckNamedAccounts(r *Request) error {
	for _, name := range slices.Sorted(maps.Keys(r.CloudAccounts)) {
		if _, err := OperatorAccess(name, r.CloudAccounts[name]); err != nil {
			return err
		}
	}
	return nil
}

// FillOperatorAccess fills every credential that r leaves empty from the
// parent's files: those of a named account for each provider that r names one
// for, else, for the first provider only, those of the account without a name.
// It reports whether it filled one for the first provider.
func FillOperatorAccess(r *Request) (bool, error) {
	return fillOperatorAccess(r, OperatorCredentials)
}

// fillOperatorAccess is FillOperatorAccess with the reader of the account
// without a name. The maps of r are replaced, never written to: the caller may
// share them.
func fillOperatorAccess(r *Request, nameless func(provider string) (map[string]string, error)) (bool, error) {
	filled := false
	for i, g := range ProviderGroups(r) {
		account := r.CloudAccount(g.Provider)
		if account == "" {
			if i > 0 {
				continue
			}
			access, err := nameless(r.Provider)
			if err != nil {
				return false, err
			}
			r.Credentials, filled = filledFrom(r.Credentials, access)
			continue
		}
		access, err := OperatorAccess(g.Provider, account)
		if err != nil {
			return false, err
		}
		if i == 0 {
			r.Credentials, filled = filledFrom(r.Credentials, access)
			continue
		}
		byProvider := map[string]map[string]string{}
		for name, entry := range r.CredentialsByProvider {
			if providerName(name) != g.Provider {
				byProvider[name] = entry
			}
		}
		entry, _ := r.credentialsByProviderEntry(g.Provider)
		byProvider[g.Provider], _ = filledFrom(entry, access)
		r.CredentialsByProvider = byProvider
	}
	return filled, nil
}

// filledFrom is a copy of creds with each empty key that access has, and
// whether there was one. The marker of a stored record counts as empty.
func filledFrom(creds, access map[string]string) (map[string]string, bool) {
	out, filled := maps.Clone(creds), false
	for key, value := range access {
		if v := strings.TrimSpace(out[key]); v != "" && v != RedactedMarker {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[key], filled = value, true
	}
	return out, filled
}
