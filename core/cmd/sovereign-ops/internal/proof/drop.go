package proof

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// DroppedAnnotation is the time at which the pull Secret was left without a
// login of the origin registry. The Sovereign's report of its parent's access
// reads it with the Secret's metadata alone (parentaccess.DroppedAnnotation of
// catalyst-api).
const DroppedAnnotation = "catalyst.openova.io/origin-login-dropped-at"

// Drop removes the login of ORIGIN_REGISTRY_HOST from the pull Secret
// (REGISTRY_PULL_SECRET) of each region, so nothing the Sovereign keeps can
// sign in to its origin. An entry named after the origin that holds the login of
// LOCAL_REGISTRY_HOST stays: it is how a Pod whose image keeps its public name
// signs in to the Sovereign's own registry (bp-harbor's pull robot). A region
// without the Secret is left as it is; a Secret that has no origin login keeps
// its data. Every Secret looked at carries DroppedAnnotation afterwards.
// ORIGIN_REGISTRY_HOST is a required key: empty only when SOVEREIGN_CONSUME is
// local, a Sovereign that names no origin and so keeps no login of it.
func Drop(ctx context.Context, k Kubectl, varsNS, varsName, secretNS string, regions []Region) ([]string, error) {
	p := &Prober{Kubectl: k, Cfg: Config{VarsNamespace: varsNS, VarsName: varsName}}
	vars, err := p.variables(ctx, "")
	if err != nil {
		return nil, err
	}
	raw, named := vars["ORIGIN_REGISTRY_HOST"]
	origin := registryHost(raw)
	switch {
	case !named:
		return nil, fmt.Errorf("%s/%s has no key ORIGIN_REGISTRY_HOST: nothing names the origin login", varsNS, varsName)
	case origin == "" && vars["SOVEREIGN_CONSUME"] == "local":
		return []string{"no origin registry named (SOVEREIGN_CONSUME local): no origin login to drop"}, nil
	case origin == "":
		return nil, fmt.Errorf("ORIGIN_REGISTRY_HOST is empty in %s/%s while SOVEREIGN_CONSUME is %q, not local: nothing names the origin login", varsNS, varsName, vars["SOVEREIGN_CONSUME"])
	}
	name := vars["REGISTRY_PULL_SECRET"]
	if name == "" {
		name = "ghcr-pull"
	}
	var evidence []string
	var errs []error
	for _, r := range regions {
		line, err := dropOne(ctx, k, r, secretNS, name, origin, vars["LOCAL_REGISTRY_HOST"])
		if err != nil {
			errs = append(errs, fmt.Errorf("region %s: %w", r.Name, err))
			continue
		}
		evidence = append(evidence, r.Name+": "+line)
	}
	return evidence, errors.Join(errs...)
}

func dropOne(ctx context.Context, k Kubectl, r Region, ns, name, origin, local string) (string, error) {
	out, err := k(ctx, r.Kubeconfig, nil, "-n", ns, "get", "secret", name, "--ignore-not-found", "-o", "json")
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return fmt.Sprintf("no pull Secret %s/%s", ns, name), nil
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		return "", errors.New("the pull Secret is not JSON")
	}
	data, _ := obj["data"].(map[string]any)
	enc, _ := data[".dockerconfigjson"].(string)
	if enc == "" {
		return fmt.Sprintf("%s/%s holds no .dockerconfigjson", ns, name), markDropped(ctx, k, r, obj)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", errors.New("the .dockerconfigjson of the pull Secret is not base64")
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", errors.New("the .dockerconfigjson of the pull Secret is not JSON")
	}
	auths, _ := cfg["auths"].(map[string]any)
	var removed []string
	for key, login := range auths {
		if registryHost(key) == origin && (key == local || auths[local] == nil || !reflect.DeepEqual(login, auths[local])) {
			delete(auths, key)
			removed = append(removed, key)
		}
	}
	if len(removed) == 0 {
		return fmt.Sprintf("%s/%s holds no login of %s", ns, name, origin), markDropped(ctx, k, r, obj)
	}
	raw, _ = json.Marshal(cfg)
	data[".dockerconfigjson"] = base64.StdEncoding.EncodeToString(raw)
	return fmt.Sprintf("removed the login of %s from %s/%s", origin, ns, name), markDropped(ctx, k, r, obj)
}

// markDropped writes the Secret back with the time of now on it: the removal
// and its record are one write.
func markDropped(ctx context.Context, k Kubectl, r Region, obj map[string]any) error {
	meta, ok := obj["metadata"].(map[string]any)
	if !ok {
		return errors.New("the pull Secret has no metadata")
	}
	notes, ok := meta["annotations"].(map[string]any)
	if !ok {
		notes = map[string]any{}
		meta["annotations"] = notes
	}
	notes[DroppedAnnotation] = time.Now().UTC().Format(time.RFC3339)
	body, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	_, err = k(ctx, r.Kubeconfig, body, "replace", "-f", "-")
	return err
}

// registryHost is the host of a registry address or auths key: scheme and
// path dropped, lower case.
func registryHost(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	return s
}
