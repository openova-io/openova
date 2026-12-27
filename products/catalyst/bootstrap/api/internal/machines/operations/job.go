package operations

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

// Settings are the facts the operations controller gets from its arguments.
type Settings struct {
	JobNamespace     string        // the namespace of the runner Jobs: the controller's own
	RunnerImage      string        // the machine-runner image, by digest
	EvidenceEndpoint string        // the S3 endpoint of the evidence bucket (runner.CheckEndpoint)
	EvidenceRegion   string        // its region
	EvidenceBucket   string        // the bucket
	Retention        time.Duration // how long a finished run is kept
	VulnerabilityDB  string        // the OCI repository of the vulnerability database; empty: Trivy's own
	OpenBaoAddress   string        // OpenBao, which signs the SSH certificates (runner.CheckEndpoint); empty: no SSH run
	TestingEnabled   bool          // whether test runs may start Jobs; off: every test run is refused

	// Migration knows the machines under migration, which get no Job (migrationhold.go); nil:
	// none is held.
	Migration *MigrationHold
}

// The fixed parts of an SSH-mode runner Job.
const (
	IdentityMountPath = runner.TokenDir // the projected token OpenBao logs in with, where the runner reads it
	TokenAudience     = "openbao"
	TokenSeconds      = 600 // the shortest life the API server gives a projected token
	SSHRunAsUser      = 65532
)

// SSHServiceAccount is the service account of the SSH-mode Jobs on the Machines of one
// namespace: mr- and the namespace. OpenBao signs a certificate for the principal of
// that name only, and a machine created in the namespace trusts only that principal.
func SSHServiceAccount(machineNamespace string) string { return runner.Principal(machineNamespace) }

// The fixed parts of a node-mode runner Job.
const (
	NodeServiceAccount    = "mr-node"
	EvidenceProviderClass = "evidence-store-runner" // the class of the runner Jobs, OpenBao role machine-runner
	EvidenceMountPath     = "/var/run/secrets/evidence-store"
	WorkMountPath         = "/run/machine-runner"
	HostMountPath         = "/host"
	JobDeadlineSeconds    = 3600
	// PatchHardenDeadlineSeconds is the deadline of a patch Job that also applies a
	// hardening baseline: the patch and the remediation after it both fit in it.
	PatchHardenDeadlineSeconds = int64(runner.PatchThenHardenBudget / time.Second)
	JobTTLSeconds              = 86400
	AnnotationRun              = "machines.openova.io/run"
	AnnotationMachine          = "machines.openova.io/machine"
	// AnnotationMachineUID holds the uid of the Machine a Job was made for. collect drops
	// the result of a Job whose uid is not the uid of the Machine it reads under that name.
	AnnotationMachineUID = "machines.openova.io/machine-uid"
	LabelJobName         = "batch.kubernetes.io/job-name" // set by the Job controller on the Pods of a Job
	// LabelManagedBy names this controller on every runner Job. A Job is created by the
	// controller, never by Flux, and its MachineRun is in another namespace, so it cannot be
	// the Job's owner: the policy flux-managed of bp-kyverno-policies admits a Job of
	// namespace machine-ops that carries this label (templates/baseline/10-flux-managed.yaml).
	LabelManagedBy = "app.kubernetes.io/managed-by"
	ManagedBy      = "machine-controller-operations"
	// The requests of every runner container. The policy resource-requests of
	// bp-kyverno-policies (templates/baseline/05-resource-requests.yaml) judges Jobs and
	// denies one whose container requests no cpu or no memory once it enforces.
	NodeTaskCPU    = "50m"   // one task on a node: facts, inventory, hardening or patch
	NodeTaskMemory = "128Mi" // its tools read the node and write a few files
	MatchCPU       = "100m"  // the match: Trivy over the stored bills of materials
	MatchMemory    = "512Mi" // the vulnerability database is opened in memory
)

// requests are the resources a runner container asks the scheduler for.
func requests(cpu, memory string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory),
	}}
}

// Task is one container of a runner Job: the task name and the arguments of the runner.
type Task struct {
	Name string
	Args []string
}

// JobName is the name of the Job of one run and one target: mr- and the first 16 hex
// digits of the SHA-256 of <run namespace>/<run name>/<machine namespace>/<machine name>.
// The same run and target give the same name, so a target never gets two Jobs.
func JobName(run, machine string) string {
	sum := sha256.Sum256([]byte(run + "/" + machine))
	return "mr-" + hex.EncodeToString(sum[:8])
}

// TaskArgs are the arguments of the runner for one task on one node. profile is the
// hardening profile and baseline its HardeningBaseline; both are used only for the tasks
// hardening and harden.
func (s Settings) TaskArgs(task string, run *v1alpha1.MachineRun, m *v1alpha1.Machine, profile string, baseline *v1alpha1.HardeningBaseline) []string {
	family, version := "", ""
	if m.Status.OS != nil {
		family, version = m.Status.OS.Family, m.Status.OS.Version
	}
	args := []string{
		"--task=" + task, "--mode=" + runner.ModeNode,
		"--machine=" + m.Namespace + "/" + m.Name, "--run=" + run.Namespace + "/" + run.Name,
		"--os-family=" + family, "--os-version=" + version,
		"--evidence-endpoint=" + s.EvidenceEndpoint, "--evidence-region=" + s.EvidenceRegion, "--evidence-bucket=" + s.EvidenceBucket,
		"--evidence-prefix=" + m.Namespace + "/" + m.Name + "/" + run.Name + "/",
	}
	if m.Status.PrimaryAddress != "" {
		args = append(args, "--address="+m.Status.PrimaryAddress)
	}
	if task == runner.TaskHardening || task == runner.TaskHarden {
		args = append(args, "--profile-id="+profile, "--content-release="+baseline.Spec.Content.Release)
		if baseline.Spec.Tailoring != nil && len(baseline.Spec.Tailoring.DisabledRules) > 0 {
			args = append(args, "--disabled-rules="+strings.Join(baseline.Spec.Tailoring.DisabledRules, ","))
		}
	}
	return args
}

// FactsArgs are the arguments of the runner for the task facts over SSH: the machine's
// address, OpenBao, the host keys pinned on the Machine and the fingerprint the
// inventory knows. A clearing run (see clearing) gets no pinned keys: it is the run that
// may take new keys, and the runner refuses every key it was not given as a pin;
// ApplyIdentity pins them only when an identifier of status.pinnedFingerprint compared
// equal or the run names the machine. The fingerprint stays: it follows the source's
// enumeration, so the run still proves the machine is the one the source names.
func (s Settings) FactsArgs(run *v1alpha1.MachineRun, m *v1alpha1.Machine, clearing bool) ([]string, error) {
	args := []string{
		"--task=" + runner.TaskFacts, "--mode=" + RemoteMode(m),
		"--machine=" + m.Namespace + "/" + m.Name, "--run=" + run.Namespace + "/" + run.Name,
		"--address=" + m.Status.PrimaryAddress, "--openbao-address=" + s.OpenBaoAddress,
		"--evidence-endpoint=" + s.EvidenceEndpoint, "--evidence-region=" + s.EvidenceRegion, "--evidence-bucket=" + s.EvidenceBucket,
		"--evidence-prefix=" + m.Namespace + "/" + m.Name + "/" + run.Name + "/",
	}
	return identityArgs(args, m, clearing)
}

// EnrolArgs are the arguments of the runner for the task enrol: those of a clearing
// FactsArgs, with no pinned key, since a machine not yet enrolled has none, and the
// version of the credential the run names. The runner first logs in with that version
// of the credential the enrol route stored for the machine in OpenBao.
func (s Settings) EnrolArgs(run *v1alpha1.MachineRun, m *v1alpha1.Machine) ([]string, error) {
	if run.Spec.CredentialVersion < 1 {
		return nil, fmt.Errorf("the enrol run %s/%s names no version of its credential", run.Namespace, run.Name)
	}
	args, err := s.FactsArgs(run, m, true)
	if err != nil {
		return nil, err
	}
	args[0] = "--task=" + runner.TaskEnrol
	return append(args, "--enrol-version="+strconv.FormatInt(run.Spec.CredentialVersion, 10)), nil
}

// SSHTaskArgs are the arguments of the runner for the task inventory or hardening on one
// machine reached over SSH: those of TaskArgs in the mode ssh, with OpenBao, the host
// keys pinned on the Machine and the fingerprint the inventory knows. The runner refuses
// a machine without pinned keys and collects nothing from one whose identifiers differ.
func (s Settings) SSHTaskArgs(task string, run *v1alpha1.MachineRun, m *v1alpha1.Machine, profile string, baseline *v1alpha1.HardeningBaseline) ([]string, error) {
	mode := RemoteMode(m)
	if mode == runner.ModeWinRM && task != runner.TaskPatch {
		return nil, fmt.Errorf("the task %s is not supported over HTTPS remote management: the machine %s/%s is reached for facts and patches only",
			task, m.Namespace, m.Name)
	}
	args := s.TaskArgs(task, run, m, profile, baseline)
	for i, a := range args {
		if a == "--mode="+runner.ModeNode {
			args[i] = "--mode=" + mode
		}
	}
	return identityArgs(append(args, "--openbao-address="+s.OpenBaoAddress), m, false)
}

// AnnotationRemoteManagement on a Machine names how a run reaches it. The value winrm is
// a Windows Server before 2022 reached over HTTPS remote management, whose password is
// enrolled in OpenBao; without the annotation a run reaches the machine over SSH. It is
// an annotation and not a label: each enumeration of the inventory replaces the labels
// with those of inventory.LabelsOf, which keeps no key of the group but the ring and the
// exposure, and never writes the annotations.
const (
	AnnotationRemoteManagement = "machines.openova.io/remote-management"
	RemoteManagementWinRM      = "winrm"
	labelMode                  = "machines.openova.io/mode"
)

// RemoteMode is the runner's mode for a run that reaches the machine from the cluster.
func RemoteMode(m *v1alpha1.Machine) string {
	if m.Annotations[AnnotationRemoteManagement] == RemoteManagementWinRM {
		return runner.ModeWinRM
	}
	return runner.ModeSSH
}

// RemotePort is the machine's port the Job of a mode reaches.
func RemotePort(mode string) string {
	if mode == runner.ModeWinRM {
		return "5986"
	}
	return "22"
}

// jobMode is the mode of a Job's tasks: winrm when a task reaches the machine over
// HTTPS remote management, otherwise ssh.
func jobMode(tasks []Task) string {
	for _, t := range tasks {
		if slices.Contains(t.Args, "--mode="+runner.ModeWinRM) {
			return runner.ModeWinRM
		}
	}
	return runner.ModeSSH
}

// identityArgs adds the host keys pinned on the Machine, unless the run is a clearing
// run, and the fingerprint the inventory knows.
func identityArgs(args []string, m *v1alpha1.Machine, clearing bool) ([]string, error) {
	if len(m.Status.HostKeys) > 0 && !clearing {
		pins := make([]runresult.HostKey, 0, len(m.Status.HostKeys))
		for _, k := range m.Status.HostKeys {
			pins = append(pins, runresult.HostKey{Type: k.Type, SHA256: k.SHA256})
		}
		data, err := json.Marshal(pins)
		if err != nil {
			return nil, err
		}
		args = append(args, "--pinned-host-keys="+string(data))
	}
	if f := m.Status.Fingerprint; f != nil && *f != (v1alpha1.Fingerprint{}) {
		data, err := json.Marshal(f)
		if err != nil {
			return nil, err
		}
		args = append(args, "--expected-fingerprint="+string(data))
	}
	return args, nil
}

// SSHServiceAccountObject is the service account of the SSH runs on the machines of one
// namespace, in the namespace of the Jobs. Its name is the SSH principal those machines
// accept and the role of OpenBao that signs for it. It mounts no token of its own: the
// Job projects one for the audience openbao. The account is shared by the runs of the
// namespace and stays when a run ends.
func (s Settings) SSHServiceAccountObject(machineNamespace string) *corev1.ServiceAccount {
	no := false
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: SSHServiceAccount(machineNamespace), Namespace: s.JobNamespace,
			Labels: map[string]string{"app.kubernetes.io/name": "machine-runner", LabelManagedBy: ManagedBy}},
		AutomountServiceAccountToken: &no,
	}
}

// SSHJob builds the Job of one run on one machine reached over SSH: one container per
// task, each as a user other than root with a read-only root file system, under the
// service account of the machine's namespace, whose projected token (audience openbao)
// is the runner's only credential for OpenBao, and the listener CA of OpenBao, which the
// runner trusts for its calls there. It gets no token of the Kubernetes API, a
// memory volume per task as the work folder and the evidence binding as a CSI volume.
// The policy of Egress lets it reach the machine, OpenBao, the evidence store and DNS
// only.
func (s Settings) SSHJob(run *v1alpha1.MachineRun, m *v1alpha1.Machine, tasks []Task) *batchv1.Job {
	no, yes, user := false, true, int64(SSHRunAsUser)
	backoff, deadline, ttl, life := int32(0), int64(JobDeadlineSeconds), int32(JobTTLSeconds), int64(TokenSeconds)
	grace := int64(runner.CancelGrace / time.Second) // a cancelled scan still removes its work folder from the machine
	labels := map[string]string{"app.kubernetes.io/name": "machine-runner", labelMode: jobMode(tasks), LabelManagedBy: ManagedBy}
	annotations := map[string]string{AnnotationRun: run.Namespace + "/" + run.Name, AnnotationMachine: m.Namespace + "/" + m.Name, AnnotationMachineUID: string(m.UID)}
	pod := corev1.PodSpec{
		ServiceAccountName:            SSHServiceAccount(m.Namespace),
		AutomountServiceAccountToken:  &no,
		RestartPolicy:                 corev1.RestartPolicyNever,
		EnableServiceLinks:            &no,
		TerminationGracePeriodSeconds: &grace,
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: &yes, RunAsUser: &user, RunAsGroup: &user, FSGroup: &user,
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Volumes: []corev1.Volume{
			{Name: "evidence-store", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
				Driver: "secrets-store.csi.k8s.io", ReadOnly: &yes,
				VolumeAttributes: map[string]string{"secretProviderClass": EvidenceProviderClass},
			}}},
			{Name: "openbao-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
				ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Audience: TokenAudience, ExpirationSeconds: &life, Path: runner.TokenName},
			}}}}},
			{Name: "openbao-listener-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: runner.StoreCAConfigMap}, Optional: &yes,
			}}},
		},
	}
	for _, t := range tasks {
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "work-" + t.Name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}})
		pod.Containers = append(pod.Containers, corev1.Container{
			Name: t.Name, Image: s.RunnerImage, Args: t.Args,
			Env:                    []corev1.EnvVar{{Name: openbao.CAFileEnv, Value: runner.StoreCAPath}},
			Resources:              requests(NodeTaskCPU, NodeTaskMemory),
			TerminationMessagePath: corev1.TerminationMessagePathDefault,
			SecurityContext: &corev1.SecurityContext{ReadOnlyRootFilesystem: &yes, AllowPrivilegeEscalation: &no,
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "work-" + t.Name, MountPath: WorkMountPath},
				{Name: "evidence-store", MountPath: EvidenceMountPath, ReadOnly: true},
				{Name: "openbao-token", MountPath: IdentityMountPath, ReadOnly: true},
				{Name: "openbao-listener-ca", MountPath: runner.StoreCADir, ReadOnly: true},
			},
		})
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: JobName(run.Namespace+"/"+run.Name, m.Namespace+"/"+m.Name), Namespace: s.JobNamespace, Labels: labels, Annotations: annotations},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoff, ActiveDeadlineSeconds: &deadline, TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations}, Spec: pod},
		},
	}
}

// onNode lets a pod run on the Node of this name alone and leaves the placing to the
// scheduler, the way a DaemonSet's pods are placed. A pod that names its Node itself
// passes the scheduler by: on a Node without room the kubelet refuses it at once
// (OutOfcpu), which fails the Job. Through the scheduler it waits until the Node has
// room, at most until the Job's deadline.
func onNode(name string) *corev1.Affinity {
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchFields: []corev1.NodeSelectorRequirement{{Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{name}}},
		}}},
	}}
}

// NodeJob builds the Job of one run on one Machine of class node: one container per
// task, on the target's Node, as root with a read-only root file system, the Node's file
// system read-only at /host, a memory volume of its own as the work folder and the
// evidence binding as a CSI volume. The pod gets no token of the Kubernetes API.
func (s Settings) NodeJob(run *v1alpha1.MachineRun, m *v1alpha1.Machine, tasks []Task) *batchv1.Job {
	no, yes, root := false, true, int64(0)
	backoff, deadline, ttl := int32(0), int64(JobDeadlineSeconds), int32(JobTTLSeconds)
	labels := map[string]string{"app.kubernetes.io/name": "machine-runner", "machines.openova.io/mode": runner.ModeNode, LabelManagedBy: ManagedBy}
	annotations := map[string]string{AnnotationRun: run.Namespace + "/" + run.Name, AnnotationMachine: m.Namespace + "/" + m.Name, AnnotationMachineUID: string(m.UID)}
	pod := corev1.PodSpec{
		ServiceAccountName:           NodeServiceAccount,
		AutomountServiceAccountToken: &no,
		Affinity:                     onNode(m.Spec.ExternalID),
		RestartPolicy:                corev1.RestartPolicyNever,
		EnableServiceLinks:           &no,
		Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
		Volumes: []corev1.Volume{
			{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}},
			{Name: "evidence-store", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
				Driver: "secrets-store.csi.k8s.io", ReadOnly: &yes,
				VolumeAttributes: map[string]string{"secretProviderClass": EvidenceProviderClass},
			}}},
		},
	}
	for _, t := range tasks {
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "work-" + t.Name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}})
		pod.Containers = append(pod.Containers, corev1.Container{
			Name: t.Name, Image: s.RunnerImage, Args: t.Args,
			Resources:              requests(NodeTaskCPU, NodeTaskMemory),
			TerminationMessagePath: corev1.TerminationMessagePathDefault,
			SecurityContext:        &corev1.SecurityContext{RunAsUser: &root, ReadOnlyRootFilesystem: &yes, AllowPrivilegeEscalation: &no},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "host", MountPath: HostMountPath, ReadOnly: true},
				{Name: "work-" + t.Name, MountPath: WorkMountPath},
				{Name: "evidence-store", MountPath: EvidenceMountPath, ReadOnly: true},
			},
		})
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: JobName(run.Namespace+"/"+run.Name, m.Namespace+"/"+m.Name), Namespace: s.JobNamespace, Labels: labels, Annotations: annotations},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoff, ActiveDeadlineSeconds: &deadline, TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations}, Spec: pod},
		},
	}
}
