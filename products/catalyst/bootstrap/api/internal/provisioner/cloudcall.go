package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The settings of a cloud call (CLD-162). The cloud's API address has one
// source, the installation document, read through the effective profile: the
// engine resolves it, the adapter receives it. An adapter's own calls (the
// check of credentials, the pre-flight, the wipe, the list of servers, the
// sweeps) take them in the credentials map of the call, under the keys below.
// CloudCall is the one function that turns an effective profile into them,
// and every call site stamps its map with StampCloudCall. The keys are
// server-only (ServerOnlyCredentialKeys): a request body that names one is
// refused, and ReadOperatorCredentials refuses a file of one.
const (
	// CloudAPIDomainKey carries spec.api.domain of the effective profile.
	CloudAPIDomainKey = "cloud_api_domain"
	// CloudAPIInsecureTLSKey carries spec.api.insecureTLS, "true" or "false".
	CloudAPIInsecureTLSKey = "cloud_api_insecure_tls"
	// InstallationSetting is the setting of the server's configuration that
	// names, beside the operator's region, the installation of the operator's
	// own account: the file cloud-credential.<provider>.installation. Not a
	// secret; a request body never sets it.
	InstallationSetting = "installation"
)

// CloudCallKeys are the keys StampCloudCall sets from the effective profile
// and from nowhere else.
var CloudCallKeys = []string{CloudAPIDomainKey, CloudAPIInsecureTLSKey}

// ListInstallations returns every installation document kept on the parent.
// cmd/api wires it, with ReadInstallation, to the reader of the providers
// routes (providersapi.FromCluster). Nil: no document can be listed here.
var ListInstallations func(ctx context.Context) ([][]byte, error)

// WireInstallations makes list the installation documents of the parent for
// the engine: ListInstallations, and ReadInstallation by name over it
// (InstallationByName). cmd/api and cmd/tfvars-regenerate call it once, with
// the reader of the providers routes (providersapi.FromCluster).
func WireInstallations(list func(ctx context.Context) ([][]byte, error)) {
	ListInstallations = list
	ReadInstallation = InstallationByName(list)
}

// InstallationByName returns the reader of the installation document named
// name among the documents that list returns. No document of that name, or
// two, is an error that says how many were found.
func InstallationByName(list func(ctx context.Context) ([][]byte, error)) cloudprofile.InstallationReader {
	return func(ctx context.Context, name string) ([]byte, error) {
		docs, err := list(ctx)
		if err != nil {
			return nil, err
		}
		var found [][]byte
		for _, data := range docs {
			doc, err := cloudprofile.Parse(data)
			if err != nil {
				return nil, err
			}
			if doc.Metadata.Name == name {
				found = append(found, data)
			}
		}
		if len(found) != 1 {
			return nil, fmt.Errorf("%d installation documents named %q on the parent; exactly one is needed", len(found), name)
		}
		return found[0], nil
	}
}

// CloudCall returns the settings of a cloud call of the effective profile p:
// CloudAPIDomainKey (spec.api.domain), CloudAPIInsecureTLSKey
// (spec.api.insecureTLS) and, when p names exactly one region, "region" (its
// code). A profile whose pack requires an installation document and that has
// no API domain is refused on field "installation", with a sentence.
func CloudCall(p *cloudprofile.Profile) (map[string]string, error) {
	if p == nil {
		return nil, &providers.FieldError{Field: "provider", Message: "no cloud profile"}
	}
	var domain string
	insecure := false
	if p.Spec.API != nil {
		domain = strings.TrimSpace(p.Spec.API.Domain)
		insecure = p.Spec.API.InsecureTLS
	}
	if domain == "" && p.Spec.RequiresInstallation {
		pack := cloudprofile.PackName(p)
		if p.Spec.Extends == "" {
			return nil, &providers.FieldError{Field: "installation", Message: fmt.Sprintf("the pack %q gives no cloud API domain and no installation is named; name the installation document of the cloud", pack)}
		}
		return nil, &providers.FieldError{Field: "installation", Message: fmt.Sprintf("the installation document %q gives no cloud API domain (spec.api.domain)", p.Metadata.Name)}
	}
	out := map[string]string{CloudAPIDomainKey: domain, CloudAPIInsecureTLSKey: strconv.FormatBool(insecure)}
	if len(p.Spec.Regions) == 1 {
		out["region"] = p.Spec.Regions[0].Code
	}
	return out, nil
}

// StampCloudCall sets the settings of p (CloudCall) into creds: the keys of
// CloudCallKeys always, replacing any value, and the region only when creds
// names none (the operator's configuration names the region of its account).
func StampCloudCall(creds map[string]string, p *cloudprofile.Profile) error {
	settings, err := CloudCall(p)
	if err != nil {
		return err
	}
	for _, key := range CloudCallKeys {
		creds[key] = settings[key]
	}
	if region := settings["region"]; region != "" && strings.TrimSpace(creds["region"]) == "" {
		creds["region"] = region
	}
	return nil
}

// RefuseCloudCallKeys returns a *providers.FieldError on "credentials.<key>"
// when a credentials map of a request body names a key of CloudCallKeys: the
// check of credentials and the wipe take every other key from the body.
func RefuseCloudCallKeys(creds map[string]string) *providers.FieldError {
	for _, key := range CloudCallKeys {
		if _, named := creds[key]; named {
			return &providers.FieldError{Field: "credentials." + key, Message: "server-only: set from the installation document, never from a request"}
		}
	}
	return nil
}

// RequestCloudCall refuses a request body whose credentials map body names a
// key of CloudCallKeys (RefuseCloudCallKeys), then stamps creds, the
// credentials taken from that body, with the settings of the effective profile
// p (StampCloudCall): the check of credentials.
func RequestCloudCall(body, creds map[string]string, p *cloudprofile.Profile) *providers.FieldError {
	if fe := RefuseCloudCallKeys(body); fe != nil {
		return fe
	}
	return installationError(StampCloudCall(creds, p))
}

// RecordInstallation is DeploymentInstallation for a provider whose pack
// profile can be read; for any other provider it returns stored, which the
// engine refuses on its own (the retry).
func RecordInstallation(ctx context.Context, provider, stored string) (string, error) {
	if _, err := EffectiveProfile(provider, ""); err != nil {
		return stored, nil
	}
	name, _, err := DeploymentInstallation(ctx, provider, stored)
	return name, err
}

// StampRecordCloudCall is DeploymentCloudCall on creds, the credentials of an
// existing deployment of provider whose record stores the installation stored
// ("" for a record from before and for the operator's account). The
// credentials of a provider without a readable pack profile are not stamped:
// its adapter refuses what they lack. Any error is on "installation" and the
// map is then not stamped (the wipe, the janitor, the operator's sweep).
func StampRecordCloudCall(ctx context.Context, provider, stored string, creds map[string]string) *providers.FieldError {
	if _, err := EffectiveProfile(provider, ""); err != nil {
		return nil
	}
	_, err := DeploymentCloudCall(ctx, provider, stored, creds)
	return installationError(err)
}

// RecordCloudCall returns the values of keys that the record req holds,
// trimmed, stamped by StampRecordCloudCall for provider (the gateway ELB
// calls); the installation also gives the region when the keys hold none.
func RecordCloudCall(ctx context.Context, provider string, req Request, keys ...string) (map[string]string, *providers.FieldError) {
	creds := map[string]string{}
	for _, k := range keys {
		if v := strings.TrimSpace(req.Credential(k)); v != "" {
			creds[k] = v
		}
	}
	return creds, StampRecordCloudCall(ctx, provider, req.Installation, creds)
}

// installationError is err as a *providers.FieldError: itself when it is one,
// else on "installation"; nil for nil.
func installationError(err error) *providers.FieldError {
	if err == nil {
		return nil
	}
	var fe *providers.FieldError
	if errors.As(err, &fe) {
		return fe
	}
	return &providers.FieldError{Field: "installation", Message: err.Error()}
}

// WorkdirCredentials returns the credentials that the adapter of cp wrote
// into the variables file tofu.auto.tfvars.json of workdir. The adapter's
// TfVars, run on credentials whose every key holds a marker, names the
// variable that carries each key; a key no variable carries, or a file that
// is missing or unreadable, yields nothing.
func WorkdirCredentials(cp providers.CloudProvider, keys []string, workdir string) map[string]string {
	data, err := os.ReadFile(filepath.Join(workdir, "tofu.auto.tfvars.json")) //nolint:gosec // the deployment's own workdir under the tofu root, as before
	if err != nil {
		return nil
	}
	var file map[string]any
	if json.Unmarshal(data, &file) != nil {
		return nil
	}
	const marker = "\x00credential:"
	marked := make(map[string]string, len(keys))
	for _, k := range keys {
		marked[k] = marker + k
	}
	vars, err := cp.TfVars(providers.ProvisionSpec{Creds: providers.ProviderCreds{Raw: marked}}, nil)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for v, val := range vars {
		s, _ := val.(string)
		if k, ok := strings.CutPrefix(s, marker); ok {
			if fv, _ := file[v].(string); strings.TrimSpace(fv) != "" {
				out[k] = strings.TrimSpace(fv)
			}
		}
	}
	return out
}

// DeploymentInstallation returns the installation of the cloud calls of an
// existing deployment of provider, or of the operator's account (stored ""),
// and where it was found:
//
//  1. stored, the installation the deployment record keeps from its create;
//  2. none, when the pack of provider requires no installation document;
//  3. the server's configuration, the setting InstallationSetting beside the
//     operator's region;
//  4. the single installation document of provider on the parent.
//
// Zero documents or more than one is refused with a sentence that says how
// many were found. It is never a guess by region: two installations may name
// the same regions.
func DeploymentInstallation(ctx context.Context, provider, stored string) (string, string, error) {
	if name := strings.TrimSpace(stored); name != "" {
		return name, "the deployment record", nil
	}
	pack, err := EffectiveProfile(provider, "")
	if err != nil {
		return "", "", err
	}
	if !pack.Spec.RequiresInstallation {
		return "", "the pack profile", nil
	}
	operator, _ := OperatorCredentials(provider)
	if name := strings.TrimSpace(operator[InstallationSetting]); name != "" {
		return name, "the server's configuration", nil
	}
	refuse := func(detail string) error {
		return &providers.FieldError{Field: "installation", Message: fmt.Sprintf("the deployment record and the server's configuration (cloud-credential.%s.%s) name no installation, and %s", pack.Metadata.Name, InstallationSetting, detail)}
	}
	if ListInstallations == nil {
		return "", "", refuse("the installation documents of the parent cannot be listed here")
	}
	docs, err := ListInstallations(ctx)
	if err != nil {
		return "", "", refuse("the installation documents of the parent cannot be listed: " + err.Error())
	}
	var names []string
	for _, data := range docs {
		doc, err := cloudprofile.Parse(data)
		if err != nil {
			return "", "", refuse("an installation document of the parent cannot be read: " + err.Error())
		}
		if doc.Spec.Extends == pack.Metadata.Name {
			names = append(names, doc.Metadata.Name)
		}
	}
	if len(names) != 1 {
		return "", "", refuse(fmt.Sprintf("%d installation documents of pack %q were found on the parent; exactly one is needed", len(names), pack.Metadata.Name))
	}
	return names[0], "the single installation document of the pack on the parent", nil
}

// DeploymentCloudCall resolves the installation of a deployment of provider
// whose record stores stored (DeploymentInstallation), reads its effective
// profile and stamps creds with it (StampCloudCall), and with the name of the
// installation under InstallationSetting (removed for a pack that needs
// none), so that a tofu command on the deployment's workdir that an adapter
// runs uses the same one. It returns the installation.
func DeploymentCloudCall(ctx context.Context, provider, stored string, creds map[string]string) (string, error) {
	name, _, err := DeploymentInstallation(ctx, provider, stored)
	if err != nil {
		return "", err
	}
	profile, err := EffectiveProfile(provider, name)
	if err != nil {
		return "", &providers.FieldError{Field: "installation", Message: err.Error()}
	}
	if err := StampCloudCall(creds, profile); err != nil {
		return "", err
	}
	delete(creds, InstallationSetting)
	if name != "" {
		creds[InstallationSetting] = name
	}
	return name, nil
}

// RegenerateInstallationVariables brings a kept tofu.auto.tfvars.json that
// was written before the installation values became inputs of the module
// (CLD-162) to the variables the module requires now, before any tofu command
// on it: every variable the adapter writes for req (its TfVars over the
// effective profile of req.Installation, moduleSpec) and provider_api_cidrs,
// when the file does not hold it, and the zone of every regions entry whose
// availability_zone is empty. A value the file holds is kept. Nothing is
// defaulted: a request whose effective profile gives no settings is refused
// (CloudCall), and so is a variable the adapter refuses. A file that holds
// every one is not written.
func RegenerateInstallationVariables(path string, req Request) error {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return err
	}
	var vars map[string]any
	if err := json.Unmarshal(raw, &vars); err != nil {
		return fmt.Errorf("decode tfvars: %w", err)
	}
	adapter, profile, spec, err := moduleSpec(req)
	if err != nil {
		return err
	}
	if _, err := CloudCall(profile); err != nil {
		return err
	}
	own, err := adapter.TfVars(spec, profile)
	if err != nil {
		return err
	}
	own["provider_api_cidrs"] = append([]string{}, profile.Spec.Network.APICIDRs...)
	changed := false
	for key, value := range own {
		if _, held := vars[key]; !held {
			vars[key] = value
			changed = true
		}
	}
	zone := ""
	if len(spec.Regions) > 0 {
		zone = spec.Regions[0].Zone
	}
	regions, _ := vars["regions"].([]any)
	for _, entry := range regions {
		region, isObject := entry.(map[string]any)
		if !isObject {
			continue
		}
		if have, _ := region["availability_zone"].(string); strings.TrimSpace(have) == "" && zone != "" {
			region["availability_zone"] = zone
			changed = true
		}
	}
	if !changed {
		return nil
	}
	out, err := json.MarshalIndent(vars, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o600)
}
