package migration

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/openova-io/openova/products/vm-migration/internal/landing"
)

const (
	// defaultApplyTimeout bounds how long a landing Workspace may take to
	// report its port before the machine fails with PortFailed.
	defaultApplyTimeout = 1800 * time.Second
	// defaultStaleAfterMinutes is the age past which a clean-up Job removes a
	// cycle snapshot left behind.
	defaultStaleAfterMinutes = 120
)

// Config is what the migration reconciler needs from the controller's
// configuration.
type Config struct {
	// Namespace is the controller's namespace; it reconciles only there.
	Namespace string
	// WorkerImage is the vmcopy image, by digest.
	WorkerImage string
	// WorkerPool is the node pool worker pods select.
	WorkerPool string
	// DeadlineSeconds bounds one worker Job (0: the jobs package default).
	DeadlineSeconds int64

	// ModuleSource is the landing module the Workspaces run.
	ModuleSource string
	// VarFiles are the pack's variable files, kept verbatim.
	VarFiles []json.RawMessage
	// VolumeMode is the mode of the target claims, Block or Filesystem.
	VolumeMode corev1.PersistentVolumeMode
	// MaxDisksPerWorker is the most target volumes one worker node holds; a
	// machine with more disks than this cannot be copied by one Job.
	MaxDisksPerWorker int
	// SecurityGroupIDs are the security groups of every landed port.
	SecurityGroupIDs []string
	// RehearsalSubnetID is the subnet a rehearsal's port is made in.
	RehearsalSubnetID string
	// ApplyTimeoutSeconds bounds the wait for a Workspace's port, and for its
	// server at the cutover (0: 1800).
	ApplyTimeoutSeconds int
	// StaleAfterMinutes is the age past which the clean-up Job removes a
	// cycle snapshot (0: 120).
	StaleAfterMinutes int
	// Image is the key of MachineImages every landed machine boots. It is
	// never empty while landing is on: an empty image stops every stage of the
	// landing module.
	Image string
	// LandingOff says landing is switched off. The reconciler then lands no
	// new machine (it prepares, copies and cuts over nothing, and says so in
	// the Ready condition) and still runs what the machines already landed
	// need: the rollback, the cancel and the acceptance. Those change the
	// landed Workspaces, which the landing rule admits only while ModuleSource
	// still names the module that landed them: with ModuleSource empty they
	// are held, and the Ready condition says so.
	LandingOff bool
	// MachineImages is the image catalogue passed to every Workspace.
	MachineImages map[string]landing.MachineImage
	// FixedAddress says the pack honours private_address (landing.fixedAddress):
	// a port or a server on another address fails the machine. False: the
	// pack gives the addresses itself; the port keeps the address the machine
	// asked for and the server's own address is recorded.
	FixedAddress bool
}

// validate refuses a configuration the reconciler cannot land machines with;
// with landing off, one it cannot roll back what landed with.
func (c Config) validate() error {
	var errs []error
	fields := []struct{ name, value string }{
		{"namespace", c.Namespace},
		{"worker image", c.WorkerImage},
	}
	if !c.LandingOff {
		fields = append(fields, struct{ name, value string }{"landing module source", c.ModuleSource},
			struct{ name, value string }{"landing image", c.Image})
	}
	for _, field := range fields {
		if strings.TrimSpace(field.value) == "" {
			errs = append(errs, fmt.Errorf("the %s is empty", field.name))
		}
	}
	if c.Image != "" {
		if _, ok := c.MachineImages[c.Image]; !ok {
			errs = append(errs, fmt.Errorf("the landing image %q is not in the image catalogue", c.Image))
		}
	}
	if c.VolumeMode != corev1.PersistentVolumeBlock && c.VolumeMode != corev1.PersistentVolumeFilesystem {
		errs = append(errs, fmt.Errorf("the volume mode %q is not Block or Filesystem", c.VolumeMode))
	}
	if c.MaxDisksPerWorker < 0 {
		errs = append(errs, fmt.Errorf("the most disks per worker is %d, below 0", c.MaxDisksPerWorker))
	}
	if _, err := VarFileConfigMaps(c.VarFiles); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (c Config) applyTimeout() time.Duration {
	if c.ApplyTimeoutSeconds <= 0 {
		return defaultApplyTimeout
	}
	return time.Duration(c.ApplyTimeoutSeconds) * time.Second
}

func (c Config) staleAfterMinutes() int {
	if c.StaleAfterMinutes <= 0 {
		return defaultStaleAfterMinutes
	}
	return c.StaleAfterMinutes
}
