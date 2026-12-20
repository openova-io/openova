package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/vm-migration/internal/controller/migration"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/provider"
	landingmodule "github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/validate"
)

// config is what the Deployment tells the controller through its environment.
type config struct {
	// Namespace is the controller's own namespace (POD_NAMESPACE).
	Namespace string
	// WriterRegion is the region code of the cluster the controller runs in.
	WriterRegion string
	// RegistryHost is the Sovereign's own registry.
	RegistryHost string
	// WorkerImage is the vmcopy image, by digest.
	WorkerImage string
	// WorkerPool is the node pool worker pods select.
	WorkerPool string
	// OpenBaoAddress is the OpenBao service worker logins are mounted from.
	OpenBaoAddress string
	// Landing is the chart's landing values.
	Landing landing
	// Database matches the names of machines that look like databases
	// (DATABASE_NAME_PATTERN, validate.DefaultDatabasePattern when empty).
	Database string
	// DeadlineSeconds bounds one worker Job (WORKER_DEADLINE_SECONDS, the
	// migration reconciler's default when empty).
	DeadlineSeconds int64
	// StaleAfterMinutes is the age past which a cycle snapshot is removed
	// (SNAPSHOTS_STALE_AFTER_MINUTES, the migration reconciler's default when
	// empty).
	StaleAfterMinutes int
}

// landing is the chart value landing, passed whole as LANDING_JSON.
type landing struct {
	Enabled      bool   `json:"enabled"`
	ModuleSource string `json:"moduleSource"`
	// VarFiles are kept verbatim: they are the pack Composition's own.
	VarFiles            []json.RawMessage `json:"varFiles"`
	VolumeMode          string            `json:"volumeMode"`
	MaxDisksPerWorker   int               `json:"maxDisksPerWorker"`
	Firmware            []string          `json:"firmware"`
	FixedAddress        bool              `json:"fixedAddress"`
	SecurityGroupIDs    []string          `json:"securityGroupIds"`
	RehearsalSubnetID   string            `json:"rehearsalSubnetId"`
	RehearsalCIDR       string            `json:"rehearsalCidr"`
	ApplyTimeoutSeconds int               `json:"applyTimeoutSeconds"`
	// Image is the key of MachineImages the landing module boots: the module
	// does nothing at any stage with an empty image. validate refuses Enabled
	// without it, so landing switched on never starts a controller that
	// cannot land. With landing off the migration reconciler lands nothing
	// new and needs no image to roll back what landed.
	Image         string                                `json:"image"`
	MachineImages map[string]landingmodule.MachineImage `json:"machineImages"`
}

var byDigest = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

// required lists the variables the Deployment must set, in the order an
// error names them.
var required = []string{"POD_NAMESPACE", "WRITER_REGION", "REGISTRY_HOST", "WORKER_IMAGE", "WORKER_POOL", "LANDING_JSON"}

// loadConfig reads the configuration from getenv and refuses one the
// controller cannot run with.
func loadConfig(getenv func(string) string) (config, error) {
	values := map[string]string{}
	var missing []string
	for _, name := range required {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			missing = append(missing, name)
		}
		values[name] = v
	}
	if len(missing) > 0 {
		return config{}, fmt.Errorf("the environment does not set %s", strings.Join(missing, ", "))
	}
	cfg := config{
		Namespace:      values["POD_NAMESPACE"],
		WriterRegion:   values["WRITER_REGION"],
		RegistryHost:   values["REGISTRY_HOST"],
		WorkerImage:    values["WORKER_IMAGE"],
		WorkerPool:     values["WORKER_POOL"],
		OpenBaoAddress: strings.TrimSpace(getenv("OPENBAO_ADDRESS")),
		Database:       strings.TrimSpace(getenv("DATABASE_NAME_PATTERN")),
	}
	if cfg.OpenBaoAddress == "" {
		cfg.OpenBaoAddress = provider.DefaultOpenBaoAddress
	}
	if cfg.Database == "" {
		cfg.Database = validate.DefaultDatabasePattern
	}
	if _, err := regexp.Compile(cfg.Database); err != nil {
		return config{}, fmt.Errorf("DATABASE_NAME_PATTERN %q is not a regular expression: %w", cfg.Database, err)
	}
	if !byDigest.MatchString(cfg.WorkerImage) {
		return config{}, fmt.Errorf("WORKER_IMAGE %q does not name its image by digest (@sha256:<64 hex>)", cfg.WorkerImage)
	}
	deadline, err := positive(getenv, "WORKER_DEADLINE_SECONDS")
	if err != nil {
		return config{}, err
	}
	stale, err := positive(getenv, "SNAPSHOTS_STALE_AFTER_MINUTES")
	if err != nil {
		return config{}, err
	}
	cfg.DeadlineSeconds, cfg.StaleAfterMinutes = deadline, int(stale)
	if err := json.Unmarshal([]byte(values["LANDING_JSON"]), &cfg.Landing); err != nil {
		return config{}, fmt.Errorf("LANDING_JSON is not the landing values: %w", err)
	}
	if err := cfg.Landing.validate(); err != nil {
		return config{}, err
	}
	return cfg, nil
}

// positive reads the variable name as a whole number above 0; unset or empty
// is 0, which leaves the reconciler's default.
func positive(getenv func(string) string, name string) (int64, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s %q is not a whole number above 0", name, v)
	}
	return n, nil
}

// validate holds the rules chart/values.yaml states for the landing values.
func (l landing) validate() error {
	var errs []error
	if l.VolumeMode != "Block" && l.VolumeMode != "Filesystem" {
		errs = append(errs, fmt.Errorf("landing.volumeMode is %q, not Block or Filesystem", l.VolumeMode))
	}
	for _, f := range l.Firmware {
		if f != "bios" && f != "efi" {
			errs = append(errs, fmt.Errorf("landing.firmware names %q, not bios or efi", f))
		}
	}
	if l.MaxDisksPerWorker < 0 {
		errs = append(errs, fmt.Errorf("landing.maxDisksPerWorker is %d, below 0", l.MaxDisksPerWorker))
	}
	if l.Enabled && l.MaxDisksPerWorker == 0 {
		errs = append(errs, errors.New("landing.maxDisksPerWorker is 0 while landing.enabled is true: a worker node must hold at least one target volume"))
	}
	if l.Enabled && strings.TrimSpace(l.ModuleSource) == "" {
		errs = append(errs, errors.New("landing.moduleSource is empty while landing.enabled is true: the landing rule admits no Workspace without it"))
	}
	if l.Enabled && strings.TrimSpace(l.Image) == "" {
		errs = append(errs, errors.New("landing.image is empty while landing.enabled is true: without the image a landed machine boots, no Migration would ever move; set landing.image to a key of landing.machineImages, or landing.enabled to false"))
	}
	if l.RehearsalSubnetID != "" && l.RehearsalCIDR == "" {
		errs = append(errs, errors.New("landing.rehearsalSubnetId is set without landing.rehearsalCidr"))
	}
	if _, ok := l.MachineImages[l.Image]; l.Image != "" && !ok {
		errs = append(errs, fmt.Errorf("landing.image %q is not a key of landing.machineImages", l.Image))
	}
	// The controller copies the ConfigMaps the variable files read next to
	// its Workspaces and never a Secret: it holds no credential.
	if _, err := migration.VarFileConfigMaps(l.VarFiles); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
