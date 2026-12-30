package pivot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

var (
	// cliComment is a comment to the end of the line of a CLI configuration.
	cliComment = regexp.MustCompile(`(?m)(#|//).*$`)
	// ociMirror is the block that installs providers from an OCI registry, and
	// mirrorHost the registry of each of its repository templates.
	ociMirror  = regexp.MustCompile(`\boci_mirror\s*\{`)
	mirrorHost = regexp.MustCompile(`\brepository_template\s*=\s*"([^"/]*)/`)
	// otherSource is a block that lets OpenTofu take a provider elsewhere.
	otherSource = regexp.MustCompile(`\b(direct|network_mirror|filesystem_mirror|dev_overrides)\s*\{`)
)

// ownMirror is the registry a plan takes its providers from once the Sovereign
// consumes its own registry (SOVEREIGN_CONSUME is local, which upstream-flip
// sets), and "" before that. It refuses a run whose CLI configuration is
// missing, or names another source than that registry: without one OpenTofu
// asks the public provider registry, and nobody sees that tether while the
// internet is open.
func (p *pivot) ownMirror(ctx context.Context) (string, error) {
	vars, err := p.d.cluster.configMap(ctx, "flux-system", "sovereign-variables")
	if err != nil {
		return "", fmt.Errorf("read ConfigMap flux-system/sovereign-variables: %w", err)
	}
	if vars["SOVEREIGN_CONSUME"] != "local" {
		return "", nil
	}
	host := vars["REGISTRY_HOST"]
	if host == "" {
		return "", errors.New("ConfigMap flux-system/sovereign-variables has no value REGISTRY_HOST, the registry that holds the Sovereign's provider mirror")
	}
	const never = "; the plan does not run, because OpenTofu would ask the public provider registry"
	if p.cfg.cliConfig == "" {
		return "", errors.New("the Sovereign consumes its own registry and the run has no --tofu-cli-config" + never)
	}
	raw, err := os.ReadFile(p.cfg.cliConfig)
	if err != nil {
		return "", fmt.Errorf("the OpenTofu CLI configuration cannot be read: %w%s", err, never)
	}
	text := cliComment.ReplaceAllString(string(raw), "")
	if m := otherSource.FindStringSubmatch(text); m != nil {
		return "", fmt.Errorf("the OpenTofu CLI configuration %s has a %s block, a source of providers besides the Sovereign's mirror; the plan does not run", p.cfg.cliConfig, m[1])
	}
	hosts := mirrorHost.FindAllStringSubmatch(text, -1)
	if !ociMirror.MatchString(text) || len(hosts) == 0 {
		return "", fmt.Errorf("the OpenTofu CLI configuration %s names no oci_mirror%s", p.cfg.cliConfig, never)
	}
	for _, h := range hosts {
		if h[1] != host {
			return "", fmt.Errorf("the OpenTofu CLI configuration %s takes providers from %s, not from the Sovereign's own registry %s; the plan does not run", p.cfg.cliConfig, h[1], host)
		}
	}
	return host, nil
}

// initPack writes the variables vars for the pack's module in dir and inits
// it, with the back end of the base state. The variables hold credentials, so
// the file is in the run's in-memory folder and dir, which may be on a disk,
// holds a link to it.
func (p *pivot) initPack(ctx context.Context, dir string, vars []byte) error {
	return p.initModule(ctx, dir, stateKey, "variables.json", vars)
}

// initModule is initPack with the back end of the state at key and the
// variables in the file name of the run's folder.
func (p *pivot) initModule(ctx context.Context, dir, key, name string, vars []byte) error {
	host, err := p.ownMirror(ctx)
	if err != nil {
		return err
	}
	file := filepath.Join(p.work, name)
	if err := writeSecretFile(file, vars); err != nil {
		return err
	}
	if err := os.Symlink(file, filepath.Join(dir, "ownership-pivot.auto.tfvars.json")); err != nil {
		return fmt.Errorf("link the variables: %w", err)
	}
	if err := p.configure(ctx, dir, key); err != nil {
		if host != "" {
			return fmt.Errorf("init the bootstrap module, whose providers come only from the Sovereign's mirror %s and never from the public registry (a provider the mirror lacks is one harbor-prewarm did not copy): %w", host, err)
		}
		return err
	}
	return nil
}

// planFile is the file of the plan, in the run's in-memory folder.
func (p *pivot) planFile() string { return filepath.Join(p.work, "plan.bin") }
