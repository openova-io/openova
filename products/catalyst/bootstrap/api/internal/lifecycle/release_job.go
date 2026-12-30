package lifecycle

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"
)

// The release route composes only the BOOTSTRAP of a delivery (#7938): a Job
// whose stage container stages every region and renders the candidate's own
// cutover chart, and whose deliver container runs that chart's release scripts
// (release-run.sh compose), which build and run the delivery Job: the
// candidate's harbor-prewarm, then promote. The installed harbor-prewarm is never
// read, so a repair of the mechanism acts on the delivery that carries it.
//
// From the installed cutover chart the bootstrap reads only what staging needs:
// the image and the Gitea and upstream settings of the release base
// (cutover-release, not a step of the chain), the upstreamPrefix of the step
// upstream-flip and, on a Sovereign with follower regions, the follower Job
// of the release base. The charts a candidate moves are copied and named by
// harbor-prewarm (sovereign-ops closure-copy). Nothing is rewritten: the kit's chart
// sources name their registry through the variables upstream-flip sets. Its contract
// with a chart version: platform/self-sovereign-cutover/chart/README.md,
// "Release mechanism".
const (
	releaseBaseConfigMap = "cutover-release"
	flipStepConfigMap    = "cutover-step-05-upstream-flip"
	followerJobKey       = "follower-job.yaml"
	secondaryKubeconfigs = "cutover-secondary-kubeconfigs"

	// ReleaseStatusConfigMap holds the state of the last release request.
	ReleaseStatusConfigMap  = "sovereign-release"
	releaseScriptsConfigMap = "sovereign-release-scripts"
	releaseComponent        = "sovereign-release"
	releaseCandidateLabel   = "catalyst.openova.io/release-candidate"

	// defaultCutoverHelmRelease is the HelmRelease of the installed cutover
	// chart (bootstrap-kit slot 06a), whose values the candidate's copy of the
	// chart is rendered with.
	envCutoverHelmRelease     = "CATALYST_CUTOVER_HELMRELEASE"
	defaultCutoverHelmRelease = "flux-system/bp-self-sovereign-cutover"

	// releaseGitSeconds is the budget of the stage: a full clone of the
	// Sovereign's repository and a fetch of the candidate in every region, and
	// the render. releaseDeliverySeconds is what the deliver container waits
	// for the delivery Job: the candidate's harbor-prewarm and the promote.
	releaseGitSeconds      = 7200
	releaseDeliverySeconds = 6 * 3600
	releaseTTLSeconds      = 3 * 24 * 3600
)

//go:embed release/release-run.sh release/release-region.sh
var releaseScripts embed.FS

// dependencyError names a part of the installed cutover chart a release needs
// and does not find. The route answers 424.
type dependencyError struct{ what string }

func (e *dependencyError) Error() string { return e.what }

// releaseInputs are the parts of the installed cutover chart the bootstrap uses.
type releaseInputs struct {
	basePod        corev1.PodSpec
	base           corev1.Container
	upstreamPrefix string
	follower       *batchv1.Job
	followerNS     string
	followers      int
	followerNames  []string // the follower regions, as the state names them
	cutoverRelease string   // <namespace>/<name> of the cutover HelmRelease
	// promotedFrom and promotedTo are what the promote of the region a
	// rollback names recorded (SOV-521): the main of the stage and the commit
	// pushed.
	promotedFrom, promotedTo string
	// releasesRun is the release each region runs, as a promote recorded it
	// in the state (<region>.release): the release the report of release-region.sh
	// lists the charts of the candidate from. A region no promote recorded is
	// absent (a first release, or a rollback since).
	releasesRun map[string]string
}

// releaseFroms is releasesRun as RELEASE_FROMS: one "<region> <release>" line
// per region, in the order of the region names.
func (in *releaseInputs) releaseFroms() string {
	regions := make([]string, 0, len(in.releasesRun))
	for r := range in.releasesRun {
		regions = append(regions, r)
	}
	sort.Strings(regions)
	lines := make([]string, 0, len(regions))
	for _, r := range regions {
		lines = append(lines, r+" "+in.releasesRun[r])
	}
	return strings.Join(lines, "\n")
}

// releaseVolumeNames are the volumes the bootstrap and the follower Job own; a
// volume of the release base with one of these names is not carried over.
var releaseVolumeNames = map[string]bool{"release": true, "release-scripts": true, "release-state": true, "release-secondary-kubeconfigs": true}

// baseMounts are the volume mounts of a release base container the bootstrap
// keeps: every one but those of releaseVolumeNames (the sovereign-ops binary
// of LIST_CHARTS, among them).
func baseMounts(ms []corev1.VolumeMount) []corev1.VolumeMount {
	var out []corev1.VolumeMount
	for _, m := range ms {
		if !releaseVolumeNames[m.Name] {
			out = append(out, m)
		}
	}
	return out
}

// baseVolumes is baseMounts for the volumes of a release base pod.
func baseVolumes(vs []corev1.Volume) []corev1.Volume {
	var out []corev1.Volume
	for _, v := range vs {
		if !releaseVolumeNames[v.Name] {
			out = append(out, v)
		}
	}
	return out
}

// hasRegion reports whether name is a region of the Sovereign as the state
// ConfigMap names it: primary, or a follower's name.
func (in *releaseInputs) hasRegion(name string) bool {
	if name == primaryRegion {
		return true
	}
	for _, f := range in.followerNames {
		if f == name {
			return true
		}
	}
	return false
}

func podSpecOf(cm *corev1.ConfigMap) (corev1.PodSpec, error) {
	var ps corev1.PodSpec
	raw := cm.Data["podSpec"]
	if strings.TrimSpace(raw) == "" {
		return ps, &dependencyError{fmt.Sprintf("ConfigMap %s has no podSpec", cm.Name)}
	}
	if err := yaml.Unmarshal([]byte(raw), &ps); err != nil {
		return ps, &dependencyError{fmt.Sprintf("ConfigMap %s: the podSpec does not parse: %v", cm.Name, err)}
	}
	if len(ps.Containers) == 0 {
		return ps, &dependencyError{fmt.Sprintf("ConfigMap %s: the podSpec has no container", cm.Name)}
	}
	return ps, nil
}

func envValue(env []corev1.EnvVar, name string) (string, bool) {
	for _, e := range env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

// setEnv replaces the variable name, or appends it, keeping the order.
func setEnv(env []corev1.EnvVar, v corev1.EnvVar) []corev1.EnvVar {
	for i := range env {
		if env[i].Name == v.Name {
			env[i] = v
			return env
		}
	}
	return append(env, v)
}

func dropEnv(env []corev1.EnvVar, names ...string) []corev1.EnvVar {
	out := env[:0]
	for _, e := range env {
		keep := true
		for _, n := range names {
			keep = keep && e.Name != n
		}
		if keep {
			out = append(out, e)
		}
	}
	return out
}

func getConfigMap(ctx context.Context, cs kubernetes.Interface, ns, name string) (*corev1.ConfigMap, error) {
	cm, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, &dependencyError{fmt.Sprintf("ConfigMap %s/%s is not installed (bp-self-sovereign-cutover)", ns, name)}
	}
	return cm, err
}

// readReleaseInputs reads the parts of the installed cutover chart a release
// reuses from namespace ns. A missing part is a *dependencyError.
func readReleaseInputs(ctx context.Context, cs kubernetes.Interface, ns string) (*releaseInputs, error) {
	in := &releaseInputs{}
	base, err := getConfigMap(ctx, cs, ns, releaseBaseConfigMap)
	if err != nil {
		return nil, err
	}
	ps, err := podSpecOf(base)
	if err != nil {
		return nil, err
	}
	in.basePod, in.base = ps, ps.Containers[0]
	for _, n := range []string{"GITEA_INTERNAL_URL", "GITEA_ORG", "GITEA_REPO", "GITEA_USERNAME", "UPSTREAM_REPO_URL", "UPSTREAM_BRANCH",
		"PAT_SOURCE_NAMESPACE", "PAT_SOURCE_SECRET_NAME", "PAT_SOURCE_KEY"} {
		if v, ok := envValue(in.base.Env, n); !ok || v == "" {
			return nil, &dependencyError{fmt.Sprintf("the release base (%s) sets no %s", releaseBaseConfigMap, n)}
		}
	}

	// The prefix under which the kit names a chart upstream is upstream-flip's
	// upstreamPrefix. harbor-prewarm is not read.
	flip, err := getConfigMap(ctx, cs, ns, flipStepConfigMap)
	if err != nil {
		return nil, err
	}
	if in.upstreamPrefix = strings.TrimSpace(flip.Data["upstreamPrefix"]); in.upstreamPrefix == "" {
		return nil, &dependencyError{fmt.Sprintf("ConfigMap %s/%s has no upstreamPrefix", ns, flipStepConfigMap)}
	}

	sec, err := cs.CoreV1().Secrets(ns).Get(ctx, secondaryKubeconfigs, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, err
	default:
		for k, v := range sec.Data {
			if strings.HasSuffix(k, ".yaml") && len(v) > 0 {
				in.followers++
				in.followerNames = append(in.followerNames, strings.TrimSuffix(k, ".yaml"))
			}
		}
		sort.Strings(in.followerNames)
	}
	if in.followers > 0 {
		var job batchv1.Job
		if err := yaml.Unmarshal([]byte(base.Data[followerJobKey]), &job); err != nil || len(job.Spec.Template.Spec.Containers) == 0 || job.Namespace == "" {
			return nil, &dependencyError{fmt.Sprintf("%d follower region(s) in Secret %s, but ConfigMap %s/%s carries no usable %s",
				in.followers, secondaryKubeconfigs, ns, releaseBaseConfigMap, followerJobKey)}
		}
		in.follower, in.followerNS = &job, job.Namespace
	}

	// The release each region runs, which a promote recorded in the state. The
	// route rewrites the state for the request after this read; release-run.sh
	// records these values again when the stage starts.
	st, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, ReleaseStatusConfigMap, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, err
	default:
		for k, v := range st.Data {
			if r, ok := strings.CutSuffix(k, ".release"); ok && r != "" && strings.TrimSpace(v) != "" {
				if in.releasesRun == nil {
					in.releasesRun = map[string]string{}
				}
				in.releasesRun[r] = strings.TrimSpace(v)
			}
		}
	}
	return in, nil
}

// releaseRequest is the body of PUT /api/v1/sovereign/release. Region names
// the one region a delivery promotes, or a rollback puts back (SOV-521).
// Credential is the upstream registry's, which a delivery needs and a dry run
// and a rollback refuse (release_credential.go).
type releaseRequest struct {
	Candidate  string              `json:"candidate"`
	DryRun     bool                `json:"dryRun"`
	Credential *registryCredential `json:"credential,omitempty"`
	Region     string              `json:"region,omitempty"`
	Rollback   bool                `json:"rollback,omitempty"`
	// RemovedPullSecret is the field pullSecret, which named a Secret a
	// sovereign-admin had made by hand; it is removed, and a request that
	// still sends it is refused with what replaces it.
	RemovedPullSecret json.RawMessage `json:"pullSecret,omitempty"`
}

// primaryRegion is the name of the primary region in the state ConfigMap.
const primaryRegion = "primary"

func boolString(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func plain(name, value string) corev1.EnvVar { return corev1.EnvVar{Name: name, Value: value} }

// runContainer is a container of the bootstrap: release-run.sh <phase> (stage,
// deliver or rollback) with the image, environment, resources and security
// context of the release base. A whole delivery sets no RELEASE_REGION.
func (in *releaseInputs) runContainer(name, phase, ns, job string, req releaseRequest) corev1.Container {
	c := *in.base.DeepCopy()
	c.Name = name
	c.Command = []string{"/bin/sh", "/release/release-run.sh", phase}
	c.Args = nil
	for _, v := range []corev1.EnvVar{
		plain("HOME", "/tmp"),
		plain("CANDIDATE", req.Candidate),
		plain("DRY_RUN", boolString(req.DryRun)),
		plain("RELEASE_NAMESPACE", ns),
		plain("RELEASE_STATUS_CM", ReleaseStatusConfigMap),
		plain("RELEASE_SCRIPTS", "/release"),
		plain("RELEASE_JOB", job),
		plain("STATE", "/release-state"),
		plain("UPSTREAM_PREFIX", in.upstreamPrefix),
		plain("SECONDARY_KUBECONFIGS", "/secondary-kubeconfigs"),
		plain("SECONDARY_GITEA_NAMESPACE", in.followerNS),
		plain("CUTOVER_HELMRELEASE", in.cutoverRelease),
		plain("RELEASE_FROMS", in.releaseFroms()),
	} {
		c.Env = setEnv(c.Env, v)
	}
	c.Env = setEnvs(c.Env, credentialEnv(req)...)
	if req.Region != "" {
		c.Env = setEnv(c.Env, plain("RELEASE_REGION", req.Region))
	}
	if req.Rollback {
		c.Env = setEnvs(c.Env, plain("PROMOTED_FROM", in.promotedFrom), plain("PROMOTED_TO", in.promotedTo))
	}
	c.VolumeMounts = append([]corev1.VolumeMount{
		{Name: "release-scripts", MountPath: "/release", ReadOnly: true},
		{Name: "release-state", MountPath: "/release-state"},
		{Name: "release-secondary-kubeconfigs", MountPath: "/secondary-kubeconfigs", ReadOnly: true},
	}, baseMounts(in.base.VolumeMounts)...)
	return c
}

// credentialEnv names the pull Secret the route made from the request's
// credential, which the stage copies into every follower and the candidate's
// prewarm deletes in every region when it ends (the bootstrap deletes it when
// the stage fails or refuses, and its deliver container when the delivery
// ends, however it ended). A dry run and a rollback name none, so they delete
// none.
func credentialEnv(req releaseRequest) []corev1.EnvVar {
	if req.DryRun || req.Rollback || req.Credential == nil {
		return nil
	}
	return []corev1.EnvVar{plain("PULL_SECRET", releasePullSecret)}
}

// setEnvs is setEnv for several variables.
func setEnvs(env []corev1.EnvVar, vs ...corev1.EnvVar) []corev1.EnvVar {
	for _, v := range vs {
		env = setEnv(env, v)
	}
	return env
}

// followerJobManifest is the follower Job of the installed release base,
// turned into one phase of release-region.sh. release-run.sh replaces __JOB__,
// __REGION__, __PHASE__, __MAIN_SHA__ and __STAGED_SHA__ and applies it in each
// follower region.
func (in *releaseInputs) followerJobManifest(req releaseRequest) (string, error) {
	j := in.follower.DeepCopy()
	j.Name = "__JOB__"
	j.ResourceVersion, j.UID = "", ""
	if j.Labels == nil {
		j.Labels = map[string]string{}
	}
	j.Labels["app.kubernetes.io/component"] = releaseComponent
	j.Labels[releaseCandidateLabel] = req.Candidate
	j.Labels["catalyst.openova.io/secondary-region"] = "__REGION__"
	deadline, ttl := int64(releaseGitSeconds), int32(releaseTTLSeconds)
	j.Spec.ActiveDeadlineSeconds, j.Spec.TTLSecondsAfterFinished = &deadline, &ttl
	retryOneEviction(&j.Spec)
	if j.Spec.Template.Labels == nil {
		j.Spec.Template.Labels = map[string]string{}
	}
	j.Spec.Template.Labels["app.kubernetes.io/component"] = releaseComponent
	pod := &j.Spec.Template.Spec
	c := &pod.Containers[0]
	c.Name = "release"
	c.Command, c.Args = []string{"/bin/sh", "/release/release-region.sh"}, nil
	upstreamRepo, _ := envValue(in.base.Env, "UPSTREAM_REPO_URL")
	c.Env = dropEnv(c.Env, "SOURCE_REF")
	for _, v := range []corev1.EnvVar{
		plain("HOME", "/tmp"),
		plain("REGION", "__REGION__"),
		plain("PHASE", "__PHASE__"),
		plain("CANDIDATE", req.Candidate),
		plain("DRY_RUN", boolString(req.DryRun)),
		plain("MAIN_SHA", "__MAIN_SHA__"),
		plain("STAGED_SHA", "__STAGED_SHA__"),
		plain("UPSTREAM_REPO_URL", upstreamRepo),
		plain("UPSTREAM_PREFIX", in.upstreamPrefix),
		plain("RELEASE_FROM", "__RELEASE_FROM__"),
		plain("RELEASE_PUBLIC_KEY_B64", "__RELEASE_PUBLIC_KEY_B64__"),
	} {
		c.Env = setEnv(c.Env, v)
	}
	c.VolumeMounts = append(baseMounts(c.VolumeMounts), corev1.VolumeMount{Name: "release", MountPath: "/release", ReadOnly: true})
	mode := int32(0o755)
	pod.Volumes = append(baseVolumes(pod.Volumes), corev1.Volume{Name: "release", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: releaseScriptsConfigMap}, DefaultMode: &mode}}})
	b, err := yaml.Marshal(j)
	return string(b), err
}

// composeRelease builds the bootstrap Job and the ConfigMap of the scripts it
// runs. A dry run is the stage container alone: it stages every region in a
// scratch copy and renders the candidate's mechanism, and pushes nothing. A
// delivery runs the stage as the init container and deliver as the container,
// which runs the candidate's release-run.sh compose: Kubernetes starts deliver
// only when the stage succeeded, and the delivery Job it runs promotes only
// when its prewarm succeeded. A rollback (SOV-521) is the rollback container
// alone: no stage, no prewarm.
func composeRelease(in *releaseInputs, req releaseRequest, ns, name string, labels, annotations map[string]string) (*batchv1.Job, *corev1.ConfigMap, error) {
	scripts := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: releaseScriptsConfigMap, Namespace: ns, Labels: map[string]string{
			"app.kubernetes.io/component": releaseComponent}},
		Data: map[string]string{},
	}
	for _, f := range []string{"release-run.sh", "release-region.sh"} {
		b, err := releaseScripts.ReadFile("release/" + f)
		if err != nil {
			return nil, nil, err
		}
		scripts.Data[f] = string(b)
	}
	if in.follower != nil {
		m, err := in.followerJobManifest(req)
		if err != nil {
			return nil, nil, err
		}
		scripts.Data["follower-job.yaml"] = m
	}

	mode := int32(0o755)
	optional := true
	vols := []corev1.Volume{
		{Name: "release-scripts", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: releaseScriptsConfigMap}, DefaultMode: &mode}}},
		{Name: "release-state", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "release-secondary-kubeconfigs", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: secondaryKubeconfigs, Optional: &optional}}},
	}
	pod := corev1.PodSpec{
		ServiceAccountName: in.basePod.ServiceAccountName,
		RestartPolicy:      corev1.RestartPolicyNever,
		SecurityContext:    in.basePod.SecurityContext,
		ImagePullSecrets:   in.basePod.ImagePullSecrets,
		NodeSelector:       in.basePod.NodeSelector,
		Tolerations:        in.basePod.Tolerations,
		Affinity:           in.basePod.Affinity,
		// The release base's own init containers and volumes (the
		// sovereign-ops binary LIST_CHARTS runs) come first and are kept.
		Volumes:        append(vols, baseVolumes(in.basePod.Volumes)...),
		InitContainers: append([]corev1.Container(nil), in.basePod.InitContainers...),
	}
	deadline := int64(releaseGitSeconds)
	switch {
	case req.Rollback:
		pod.Containers = []corev1.Container{in.runContainer("rollback", "rollback", ns, name, req)}
	case req.DryRun:
		pod.Containers = []corev1.Container{in.runContainer("stage", "stage", ns, name, req)}
	default:
		deadline += releaseDeliverySeconds
		pod.InitContainers = append(pod.InitContainers, in.runContainer("stage", "stage", ns, name, req))
		pod.Containers = []corev1.Container{in.runContainer("deliver", "deliver", ns, name, req)}
	}
	ttl := int32(releaseTTLSeconds)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels, Annotations: annotations},
		Spec: batchv1.JobSpec{
			ActiveDeadlineSeconds:   &deadline,
			TTLSecondsAfterFinished: &ttl,
			Template:                corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: pod},
		},
	}
	retryOneEviction(&job.Spec)
	return job, scripts, nil
}

// retryOneEviction lets a Job of a delivery replace ONE Pod that a disruption
// took (an eviction, say by a drained node; SOV-523) and no other: any exit of
// the release scripts fails the Job, as they record their cause; and no Pod
// starts before the one it replaces is gone. The new Pod resumes from what the
// state records (release-run.sh, "An eviction"), which sets the same on the
// Jobs it makes (RELEASE_RETRY).
func retryOneEviction(spec *batchv1.JobSpec) {
	one, gone := int32(1), batchv1.Failed
	spec.BackoffLimit, spec.PodReplacementPolicy = &one, &gone
	spec.PodFailurePolicy = &batchv1.PodFailurePolicy{Rules: []batchv1.PodFailurePolicyRule{
		{Action: batchv1.PodFailurePolicyActionCount, OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{
			{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}}},
		{Action: batchv1.PodFailurePolicyActionFailJob, OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{
			Operator: batchv1.PodFailurePolicyOnExitCodesOpNotIn, Values: []int32{0}}},
	}}
}
