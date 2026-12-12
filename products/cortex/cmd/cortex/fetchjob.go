package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/cortex/internal/definitions"
	"github.com/openova-io/openova/products/cortex/internal/httpapi"
	"github.com/openova-io/openova/products/cortex/internal/ingest/connector"
	"github.com/openova-io/openova/products/cortex/internal/jobs"
	"github.com/openova-io/openova/products/cortex/internal/store"
)

// The fetch Jobs. A sync job's start step creates one Kubernetes Job per run that fetches the
// source in a sandbox and posts what it read to the result route; its check step, due at the
// run's deadline, ends a run the Job never ended as timed_out and deletes the Job. The index
// process holds no outside connection: only the Job talks to the outside.

// fetchRuns is the part of the store the fetch Jobs write; *store.Postgres is one.
type fetchRuns interface {
	SyncRun(ctx context.Context, id string) (store.SyncRun, error)
	BeginRun(ctx context.Context, id, jobName string, within time.Duration) (bool, error)
	EndRun(ctx context.Context, id, state, reason string) (bool, error)
}

// fetchJobs creates and ends the fetch Jobs of one Cortex release.
type fetchJobs struct {
	Kube        kubernetes.Interface
	Runs        fetchRuns
	Namespace   string
	Release     string // the Helm release: the Jobs' name prefix, labels and service account
	Image       string // the image that holds /cortex-fetch; empty: no fetch can run
	PullSecrets []string
	ResultsURL  string
	Deadline    time.Duration // the run time of a Job
	Limits      connector.Limits
	CIDRs       []string // the cluster's pod and service ranges, refused beside the fixed ones
	CPU, Memory string   // the limits of the Job's container
	Log         *slog.Logger
}

// Paths in the fetch Job's container: the projected token of the Job's identity, and the
// directory the secret store's driver mounts the remote's credential in.
const (
	fetchIdentityDir  = "/var/run/cortex/token"
	fetchMountDir     = "/var/run/cortex/credential"
	fetchTokenSeconds = 600
	fetchGrace        = time.Minute // after the Job's deadline, before its run times out
)

// fetchRoleLabel marks the pods of the fetch Jobs; the chart's fence selects them by it.
const fetchRoleLabel = "cortex.openova.io/role"

// Handle runs one sync job.
func (f *fetchJobs) Handle(ctx context.Context, j store.Job) error {
	var it store.SyncItem
	if err := json.Unmarshal(j.Item, &it); err != nil || it.RunID == "" {
		return fmt.Errorf("%w: the sync job holds no run", jobs.ErrPermanent)
	}
	switch it.Step {
	case "start":
		return f.start(ctx, it.RunID)
	case "check":
		return f.check(ctx, it.RunID)
	}
	return fmt.Errorf("%w: a sync job has no step %q", jobs.ErrPermanent, it.Step)
}

// jobName is the name of the fetch Job of run id: short enough that its pods' names, the Job's
// name and five characters, stay within a label value.
func (f *fetchJobs) jobName(id string) string {
	return f.Release + "-fetch-" + strings.ReplaceAll(id, "-", "")[:8]
}

func (f *fetchJobs) start(ctx context.Context, id string) error {
	run, err := f.Runs.SyncRun(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if run.State != "requested" {
		return nil // begun by an earlier attempt of this job
	}
	name := f.jobName(id)
	began, err := f.Runs.BeginRun(ctx, id, name, f.Deadline+fetchGrace)
	if err != nil || !began {
		return err
	}
	fail := func(reason string) error {
		_, err := f.Runs.EndRun(ctx, id, "failed", reason)
		return err
	}
	src, refused := fetchSourceOf(run)
	switch {
	case refused != "":
		return fail(refused)
	case f.Image == "":
		return fail("this Cortex has no fetch image")
	}
	job, err := f.spec(name, id, src)
	if err != nil {
		return fail("the fetch Job has no limits: " + err.Error())
	}
	if _, err := f.Kube.BatchV1().Jobs(f.Namespace).Create(ctx, job, metav1.CreateOptions{}); err != nil {
		f.log().Error("the fetch Job was not created", "run", id, "error", err.Error())
		reason := string(apierrors.ReasonForError(err))
		if reason == "" {
			reason = "the cluster did not answer"
		}
		return fail("the fetch Job was not created: " + reason)
	}
	return nil
}

// fetchSource is what a fetch Job reads: the arguments that name the source to /cortex-fetch,
// and the name of the source's credential, empty for none.
type fetchSource struct {
	args       []string
	credential string
}

// fetchSourceOf is the fetch of the run's connector block, or why the run has none. A web
// source has no credential: its pages are public.
func fetchSourceOf(run store.SyncRun) (fetchSource, string) {
	switch run.Connector {
	case "git":
		var cfg definitions.GitConfig
		if json.Unmarshal(run.Config, &cfg) != nil || cfg.URL == "" {
			return fetchSource{}, "the source's connector block is not a git block"
		}
		args := []string{"--connector=git", "--url=" + cfg.URL, "--ref=" + cfg.Ref}
		for _, p := range cfg.Paths {
			args = append(args, "--path="+p)
		}
		return fetchSource{args: args, credential: cfg.Credential}, ""
	case "web":
		var cfg definitions.WebConfig
		if json.Unmarshal(run.Config, &cfg) != nil || len(cfg.URLs) == 0 {
			return fetchSource{}, "the source's connector block is not a web block"
		}
		args := []string{"--connector=web"}
		for _, u := range cfg.URLs {
			args = append(args, "--url="+u)
		}
		return fetchSource{args: args}, ""
	}
	return fetchSource{}, fmt.Sprintf("the connector %q has no fetch", run.Connector)
}

// check ends run id timed_out when its Job did not end it by the deadline, and deletes the Job.
func (f *fetchJobs) check(ctx context.Context, id string) error {
	ended, err := f.Runs.EndRun(ctx, id, "timed_out", "the fetch did not report before its deadline")
	if err != nil {
		return err
	}
	if !ended {
		run, err := f.Runs.SyncRun(ctx, id)
		if err == nil && run.State == "running" {
			return errors.New("the run is running before its deadline") // the clocks differ: retry
		}
		return nil
	}
	policy := metav1.DeletePropagationBackground
	err = f.Kube.BatchV1().Jobs(f.Namespace).Delete(ctx, f.jobName(id), metav1.DeleteOptions{PropagationPolicy: &policy})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (f *fetchJobs) log() *slog.Logger {
	if f.Log == nil {
		return slog.Default()
	}
	return f.Log
}

// spec is the fetch Job of run id: no shell, non-root, a read-only root filesystem, no
// capability, no host path and no API token; bounded in CPU, memory, run time and bytes; ended
// by its own deadline and removed after it. Its token is the projected token of the fetch
// service account for the result route only; the credential is a file from the secret store,
// named by the source, never a value in the spec. A CPU or memory limit that does not parse is
// an error: never a Job without a limit.
func (f *fetchJobs) spec(name, id string, src fetchSource) (*batchv1.Job, error) {
	labels := map[string]string{
		"app.kubernetes.io/name":      "bp-cortex",
		"app.kubernetes.io/instance":  f.Release,
		"app.kubernetes.io/component": "fetch",
		fetchRoleLabel:                "fetch",
	}
	args := append(append([]string{}, src.args...),
		"--run="+id,
		"--results-url="+f.ResultsURL,
		"--token-file="+fetchIdentityDir+"/token",
		"--max-items="+strconv.Itoa(f.Limits.MaxItems),
		"--max-item-bytes="+strconv.FormatInt(f.Limits.MaxItemBytes, 10),
		"--max-bytes="+strconv.FormatInt(f.Limits.MaxBytes, 10),
		"--cluster-cidrs="+strings.Join(f.CIDRs, ","),
	)
	mounts := []corev1.VolumeMount{{Name: "token", MountPath: fetchIdentityDir, ReadOnly: true}}
	volumes := []corev1.Volume{{Name: "token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
			Audience: httpapi.FetchAudience, ExpirationSeconds: ptr(int64(fetchTokenSeconds)), Path: "token"}}},
	}}}}
	if src.credential != "" {
		args = append(args, "--credential-file="+fetchMountDir+"/value")
		mounts = append(mounts, corev1.VolumeMount{Name: "credential", MountPath: fetchMountDir, ReadOnly: true})
		volumes = append(volumes, corev1.Volume{Name: "credential", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
			Driver: "secrets-store.csi.k8s.io", ReadOnly: ptr(true),
			VolumeAttributes: map[string]string{"secretProviderClass": f.Release + "-credential-" + src.credential},
		}}})
	}
	limits := corev1.ResourceList{}
	for k, v := range map[corev1.ResourceName]string{corev1.ResourceCPU: f.CPU, corev1.ResourceMemory: f.Memory} {
		q, err := resource.ParseQuantity(v)
		if err != nil {
			return nil, fmt.Errorf("the %s limit %q: %w", k, v, err)
		}
		limits[k] = q
	}
	var pull []corev1.LocalObjectReference
	for _, s := range f.PullSecrets {
		pull = append(pull, corev1.LocalObjectReference{Name: s})
	}
	nobody := int64(65534)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(0)),
			ActiveDeadlineSeconds:   ptr(int64(f.Deadline.Seconds())),
			TTLSecondsAfterFinished: ptr(int32(300)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           f.Release + "-fetch",
					AutomountServiceAccountToken: ptr(false),
					EnableServiceLinks:           ptr(false),
					ImagePullSecrets:             pull,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptr(true), RunAsUser: &nobody, RunAsGroup: &nobody, FSGroup: &nobody,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:      "fetch",
						Image:     f.Image,
						Command:   []string{"/cortex-fetch"},
						Args:      args,
						Resources: corev1.ResourceRequirements{Limits: limits, Requests: limits},
						SecurityContext: &corev1.SecurityContext{
							RunAsNonRoot: ptr(true), RunAsUser: &nobody, RunAsGroup: &nobody,
							ReadOnlyRootFilesystem: ptr(true), AllowPrivilegeEscalation: ptr(false), Privileged: ptr(false),
							Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
							SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
						},
						VolumeMounts: mounts,
					}},
					Volumes: volumes,
				},
			},
		},
	}, nil
}

func ptr[T any](v T) *T { return &v }
