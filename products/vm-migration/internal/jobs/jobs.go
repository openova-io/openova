// Package jobs renders the Kubernetes Job of every vmcopy step the controller
// runs and reads the result a finished Job leaves in its termination message.
//
// The role of a Job fixes its service account, its mounts and the network
// policy that selects it:
//
//	role     runs                                   service account      credential  library  disks
//	copy     vmcopy sync, vmcopy fetch              vm-migration-worker  yes (not fetch)       yes
//	convert  vmcopy convert                         vm-migration-hook    no          no       yes
//	source   vmcopy ping, describe, describe-refs,  vm-migration-worker  yes         no       no
//	         list-machines, fence, unfence,
//	         remove-stale-snapshots
//	probe    vmcopy probe and every hook of a plan  vm-migration-hook    no          no       no
//
// Every Job pod runs with automountServiceAccountToken false: the secrets-store
// CSI driver asks for its own token to read the source login from OpenBao, and
// the container itself gets no token at all.
//
// Every container drops all capabilities, cannot raise its privileges, has a
// read-only root file system and the runtime's default seccomp profile. Only a
// role that writes target disks (copy and convert) runs as uid 0: a block
// volume reaches the container as a device node the container runtime creates
// owned by root, and fsGroup does not change the owner of a block device; the
// top folder of a file-system volume is owned by root as well. With every
// capability dropped, uid 0 has only the owner's permission bits. The roles
// source and probe touch no disk and run as uid 65532, the user of the worker
// image, and so does the init container that copies the disk library.
package jobs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// The four roles of a Job.
const (
	RoleCopy    = "copy"
	RoleConvert = "convert"
	RoleSource  = "source"
	RoleProbe   = "probe"
)

// The service accounts Job pods run as.
const (
	ServiceAccountWorker = "vm-migration-worker"
	ServiceAccountHook   = "vm-migration-hook"
)

// The labels a Job and its pod carry.
const (
	LabelMigration = "migration.openova.io/migration"
	LabelVM        = "migration.openova.io/vm"
	LabelHost      = "migration.openova.io/host"
	LabelRole      = "migration.openova.io/role"
	LabelProvider  = "migration.openova.io/provider"
)

// Container is the name of the container that runs vmcopy.
const Container = "vmcopy"

// TerminationMessagePath is where vmcopy writes its result.
const TerminationMessagePath = "/dev/termination-log"

// SourceLoginDir is the folder of the source login files; vmcopy reads
// username and password from it by default.
const SourceLoginDir = "/var/run/secrets/openova"

const (
	libraryPath       = "/opt/vmware-vix-disklib-distrib"
	librarySource     = "/vmware-vix-disklib-distrib/."
	libraryStage      = "/library/"
	libraryStageMount = "/library"
	workPath          = "/work"
	csiDriver         = "secrets-store.csi.k8s.io"
	poolLabel         = "catalyst.openova.io/pool"
	migrationTaint    = "openova.io/migration"
	ttlAfterFinished  = int32(3600)
	defaultDeadline   = int64(86400)
	fetchCommand      = "fetch"
	volLibrary        = "library"
	volWork           = "work"
	volCredentials    = "credentials"
	blockDeviceFolder = "/dev/target/"
	fileDeviceFolder  = "/target/"
	// nonRootUser is the user and group of a container that needs no root.
	nonRootUser = int64(65532)
)

// Inputs fill in the names of one Job.
type Inputs struct {
	// Namespace of the Job, vm-migration-system.
	Namespace string
	// HashKey names every object of one machine: "<migration>/<vm id>", or
	// "<provider>/<generation>" for a helper Job of a provider.
	HashKey string
	// Migration, VM and Host are the label values of the Job; an empty one is
	// left out.
	Migration string
	VM        string
	Host      string
	// Provider is the SourceProvider whose policy and login the pod uses.
	Provider string
	// Image is the worker image, by digest.
	Image string
	// Pool is the value of node label catalyst.openova.io/pool workers select.
	Pool string
	// DeadlineSeconds is the activeDeadlineSeconds of the Job; 0 means 86400.
	DeadlineSeconds int64
	// LibraryImage is the disk-library image. Set only when the provider reads
	// through the disk library; a copy Job then copies it in first.
	LibraryImage string
	// VolumeMode is how a target disk reaches the worker: Block (the default)
	// or Filesystem.
	VolumeMode corev1.PersistentVolumeMode
	// Disks are the disk keys of the machine, in order.
	Disks []int32
	// Args are the container arguments: the vmcopy command, then its flags.
	Args []string
}

// Hash is the first 10 hexadecimal characters of the SHA-256 of key.
func Hash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:10]
}

// JobName is mig-<h>-<step>.
func JobName(hashKey, step string) string {
	return "mig-" + Hash(hashKey) + "-" + step
}

// ClaimName is mig-<h>-d<key>, the claim of one target disk.
func ClaimName(hashKey string, key int32) string {
	return "mig-" + Hash(hashKey) + "-d" + strconv.Itoa(int(key))
}

// DevicePath is the path vmcopy writes disk key to: the block device, or the
// raw file on the mounted file system when mode is Filesystem.
func DevicePath(mode corev1.PersistentVolumeMode, key int32) string {
	if mode == corev1.PersistentVolumeFilesystem {
		return fileDeviceFolder + diskVolume(key) + "/disk.img"
	}
	return blockDeviceFolder + diskVolume(key)
}

// SecretProviderClass is the name of the class that mounts the login of a
// provider, source-<provider>.
func SecretProviderClass(provider string) string {
	return "source-" + provider
}

func diskVolume(key int32) string {
	return "disk-" + strconv.Itoa(int(key))
}

// mounts says what a role mounts.
type mounts struct {
	account     string
	credentials bool
	library     bool
	disks       bool
}

func roleMounts(role string, in Inputs) (mounts, bool) {
	switch role {
	case RoleCopy:
		fetch := len(in.Args) > 0 && in.Args[0] == fetchCommand
		return mounts{
			account:     ServiceAccountWorker,
			credentials: !fetch,
			library:     !fetch && in.LibraryImage != "",
			disks:       true,
		}, true
	case RoleConvert:
		return mounts{account: ServiceAccountHook, disks: true}, true
	case RoleSource:
		return mounts{account: ServiceAccountWorker, credentials: true}, true
	case RoleProbe:
		return mounts{account: ServiceAccountHook}, true
	}
	return mounts{}, false
}

// Render returns the Job of one step, or nil for an unknown role.
func Render(role, step string, in Inputs) *batchv1.Job {
	m, ok := roleMounts(role, in)
	if !ok {
		return nil
	}
	jobLabels := map[string]string{}
	addLabel(jobLabels, LabelMigration, in.Migration)
	addLabel(jobLabels, LabelVM, in.VM)
	addLabel(jobLabels, LabelHost, in.Host)
	podLabels := map[string]string{}
	for k, v := range jobLabels {
		podLabels[k] = v
	}
	podLabels[LabelRole] = role
	addLabel(podLabels, LabelProvider, in.Provider)
	if len(jobLabels) == 0 {
		jobLabels = nil
	}

	deadline := in.DeadlineSeconds
	if deadline <= 0 {
		deadline = defaultDeadline
	}

	user := nonRootUser
	if m.disks {
		user = 0
	}
	container := corev1.Container{
		Name:                   Container,
		Image:                  in.Image,
		Args:                   append([]string(nil), in.Args...),
		SecurityContext:        securityContext(user),
		TerminationMessagePath: TerminationMessagePath,
	}
	var volumes []corev1.Volume
	var initContainers []corev1.Container
	if m.library {
		initContainers = []corev1.Container{{
			Name:            "disk-library",
			Image:           in.LibraryImage,
			Command:         []string{"/bin/cp", "-a", librarySource, libraryStage},
			SecurityContext: securityContext(nonRootUser),
			VolumeMounts:    []corev1.VolumeMount{{Name: volLibrary, MountPath: libraryStageMount}},
		}}
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: volLibrary, MountPath: libraryPath, ReadOnly: true})
		volumes = append(volumes, corev1.Volume{Name: volLibrary, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	}
	if m.credentials {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: volCredentials, MountPath: SourceLoginDir, ReadOnly: true})
	}
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: volWork, MountPath: workPath})
	volumes = append(volumes, corev1.Volume{Name: volWork, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	if m.credentials {
		volumes = append(volumes, corev1.Volume{Name: volCredentials, VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
			Driver:           csiDriver,
			ReadOnly:         ptr(true),
			VolumeAttributes: map[string]string{"secretProviderClass": SecretProviderClass(in.Provider)},
		}}})
	}
	if m.disks {
		for _, key := range in.Disks {
			name := diskVolume(key)
			if in.VolumeMode == corev1.PersistentVolumeFilesystem {
				container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: fileDeviceFolder + name})
			} else {
				container.VolumeDevices = append(container.VolumeDevices, corev1.VolumeDevice{Name: name, DevicePath: blockDeviceFolder + name})
			}
			volumes = append(volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: ClaimName(in.HashKey, key)},
			}})
		}
	}

	var nodeSelector map[string]string
	if in.Pool != "" {
		nodeSelector = map[string]string{poolLabel: in.Pool}
	}
	return &batchv1.Job{
		TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      JobName(in.HashKey, step),
			Namespace: in.Namespace,
			Labels:    jobLabels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(0)),
			ActiveDeadlineSeconds:   ptr(deadline),
			TTLSecondsAfterFinished: ptr(ttlAfterFinished),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           m.account,
					AutomountServiceAccountToken: ptr(false),
					NodeSelector:                 nodeSelector,
					Tolerations: []corev1.Toleration{{
						Key:      migrationTaint,
						Operator: corev1.TolerationOpExists,
						Effect:   corev1.TaintEffectNoSchedule,
					}},
					InitContainers: initContainers,
					Containers:     []corev1.Container{container},
					Volumes:        volumes,
				},
			},
		},
	}
}

// securityContext is the context of a Job container running as user: no
// capability, no privilege escalation, a read-only root file system and the
// runtime's default seccomp profile. A user other than 0 also sets the group
// and runAsNonRoot.
func securityContext(user int64) *corev1.SecurityContext {
	sc := &corev1.SecurityContext{
		Privileged:               ptr(false),
		AllowPrivilegeEscalation: ptr(false),
		RunAsUser:                ptr(user),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		ReadOnlyRootFilesystem:   ptr(true),
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if user != 0 {
		sc.RunAsGroup = ptr(user)
		sc.RunAsNonRoot = ptr(true)
	}
	return sc
}

func addLabel(labels map[string]string, key, value string) {
	if value != "" {
		labels[key] = value
	}
}

func ptr[T any](v T) *T { return &v }

// ErrNoResult says the pod holds no result yet: the vmcopy container has not
// finished, or it ended without writing one.
var ErrNoResult = errors.New("no result")

// Result reads the result vmcopy wrote to the termination message of pod.
func Result(pod *corev1.Pod) (result.Result, error) {
	if pod == nil {
		return result.Result{}, fmt.Errorf("%w: no pod", ErrNoResult)
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != Container {
			continue
		}
		t := cs.State.Terminated
		if t == nil {
			return result.Result{}, fmt.Errorf("%w: container %s of pod %s has not finished", ErrNoResult, Container, pod.Name)
		}
		if t.Message == "" {
			return result.Result{}, fmt.Errorf("%w: container %s of pod %s ended with exit code %d and an empty termination message", ErrNoResult, Container, pod.Name, t.ExitCode)
		}
		return decode([]byte(t.Message))
	}
	return result.Result{}, fmt.Errorf("%w: pod %s has no status of container %s", ErrNoResult, pod.Name, Container)
}

func decode(b []byte) (result.Result, error) {
	var r result.Result
	if err := json.Unmarshal(b, &r); err != nil {
		return result.Result{}, fmt.Errorf("the termination message is not a vmcopy result: %w", err)
	}
	if r.Schema != result.Schema {
		return result.Result{}, fmt.Errorf("the termination message has schema %q, want %q", r.Schema, result.Schema)
	}
	if !r.OK && r.Error == nil {
		return result.Result{}, errors.New("the termination message says not ok and carries no error")
	}
	return r, nil
}
