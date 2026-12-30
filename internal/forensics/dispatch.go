// Package forensics dispatches a one-shot K8s Job that runs the
// leartech-forensics-runner image. The runner queries Tempo for two
// deployment windows (deployed_at ± windowMinutes), computes an
// endpoint-level diff, uploads diff.json to GCS, and patches
// Arrival.status.forensics with a summary.
//
// The controller calls this fire-and-forget when an Arrival reaches
// phase=Failed (or Timeout). Forensics is best-effort — if the Job
// can't be created or the runner crashes, the Arrival's terminal
// phase is preserved; only the .status.forensics field stays empty.
package forensics

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"text/template"
	"time"

	"github.com/rs/zerolog/log"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Config controls forensics Job creation.
type Config struct {
	Enabled       bool
	RunnerImage   string
	TempoBaseURL  string
	WindowMinutes int
	// GCSKeySecret + ResultStoreBucket reused from the dispatch path —
	// same shape, same secret, same upload semantics.
	GCSKeySecret      string
	ResultStoreBucket string
	ClusterID         string

	// JobTTLSecondsAfterFinished — see dispatch.Args of the same name.
	// Forensics was the worst offender for un-reaped Jobs: 205 completed
	// pods on az against 11 on gcp, owned by nothing.
	JobTTLSecondsAfterFinished int32

	// ForensicsPathTemplate — Go text/template, substituted with
	// .Cluster .Namespace .Service .Version. Result passed to runner
	// as FORENSICS_PATH_PREFIX env. Mirrors the post-deploy contract.
	ForensicsPathTemplate string

	// Diff thresholds — env-overridable, default-tuned.
	LatencyRatio   float64
	ErrorRateDelta float64
	// MinBaselineSamples — minimum sample count in the baseline window
	// per endpoint for a regression to be flaggable. 0 → runner uses
	// built-in default (3). Set 1 to opt out of the statistical guard
	// for low-traffic services (canary smoke, etc.).
	MinBaselineSamples int

	// Wall-clock cap for the runner's Tempo query / diff phase.
	ContextTimeoutMinutes int

	// EnableIssueCreation, when true, makes the runner open / update /
	// close a GitHub Issue on the service repo when latency or error-
	// rate regressions are detected (pairs with forensics-runner #9
	// Issue lifecycle code). Default off — flip to true via chart values
	// once the runner image carrying that code is deployed and validated.
	EnableIssueCreation bool

	// IssueRepoOwner is the GitHub org for service-repo Issues. Defaults
	// to "mikelear" on the runner side when unset.
	IssueRepoOwner string

	// ForgeAPIURL, when set, is leartech-forge-api's base: the runner's Issue
	// then lands on the repo on THIS cluster's forge instead of github.com.
	// ForgeAPITokenSecretName is the Secret the bearer comes from; empty leaves
	// the token env off.
	ForgeAPIURL             string
	ForgeAPITokenSecretName string
	ForgeAPITokenSecretKey  string

	// AuthServerURL / AuthClientID / AuthClientSecretName are the s2s client the runner
	// mints its forge-api bearer with. Server URL + client id are plain values; the secret
	// is a SecretKeyRef in the Arrival's namespace.
	AuthServerURL        string
	AuthClientID         string
	AuthClientSecretName string
	AuthClientSecretKey  string
}

// Args bundles the per-Arrival fields needed to render a forensics Job.
type Args struct {
	ArrivalName      string
	ArrivalNamespace string
	Service          string
	Version          string
	PreviousVersion  string // empty = first deploy of this service
	DeployedAt       string // RFC3339, copied from Arrival.spec.deployedAt
}

// Dispatcher creates the forensics Job.
type Dispatcher struct {
	cfg     Config
	clients kubernetes.Interface
}

// New constructs a Dispatcher.
func New(cfg Config, clients kubernetes.Interface) *Dispatcher {
	return &Dispatcher{cfg: cfg, clients: clients}
}

// Dispatch creates a forensics Job for the given Arrival. Returns the
// Job name (for recording in Arrival.status.forensics.jobName) or "" if
// the dispatcher is disabled / the runner image is unset.
func (d *Dispatcher) Dispatch(ctx context.Context, args Args) (string, error) {
	if !d.cfg.Enabled || d.cfg.RunnerImage == "" {
		return "", nil
	}
	jobName := jobNameFor(args.ArrivalName)
	job := d.buildJob(args, jobName)
	_, err := d.clients.BatchV1().Jobs(args.ArrivalNamespace).Create(ctx, job, metav1.CreateOptions{})
	switch {
	case err == nil:
		log.Info().
			Str("arrival", args.ArrivalName).
			Str("job", jobName).
			Msg("dispatched forensics job")
	case apierrors.IsAlreadyExists(err):
		// Re-dispatch path (e.g. #143 rollout-restart retest): the stale
		// Job from the prior cycle still exists and Create returns
		// AlreadyExists. Mirror the test-runner dispatcher (#144) and
		// delete-then-create so the new Arrival's forensics run actually
		// fires against the fresh test-execution window rather than
		// silently reusing the prior verdict. Without this, the
		// post-finalize forensics is a no-op and Arrival.status.forensics
		// keeps showing the stale diff (which on the canary slowdown
		// demo on 2026-05-20 hid the regression that should have opened
		// an Issue).
		log.Info().Str("job", jobName).Msg("forensics job already exists — deleting + recreating for re-dispatch")
		if err := d.deleteJobAndWait(ctx, args.ArrivalNamespace, jobName); err != nil {
			return "", fmt.Errorf("delete stale forensics job %s: %w", jobName, err)
		}
		if _, err := d.clients.BatchV1().Jobs(args.ArrivalNamespace).Create(ctx, job, metav1.CreateOptions{}); err != nil {
			return "", fmt.Errorf("recreate forensics job %s after delete: %w", jobName, err)
		}
		log.Info().
			Str("arrival", args.ArrivalName).
			Str("job", jobName).
			Msg("re-dispatched forensics job (deleted stale + created fresh)")
	default:
		return "", fmt.Errorf("create forensics job %s: %w", jobName, err)
	}
	return jobName, nil
}

// deleteJobAndWait removes the existing Job + its child pods (foreground
// propagation) and blocks until the apiserver confirms it's gone — a
// subsequent Create otherwise races finalizer cleanup and returns
// AlreadyExists. Bounded poll (1s ticks, 30s budget). Mirrors the
// test-runner dispatcher's pattern (internal/dispatch/dispatch.go:169).
func (d *Dispatcher) deleteJobAndWait(ctx context.Context, namespace, jobName string) error {
	policy := metav1.DeletePropagationForeground
	err := d.clients.BatchV1().Jobs(namespace).Delete(ctx, jobName, metav1.DeleteOptions{
		PropagationPolicy: &policy,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete: %w", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		_, err := d.clients.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("poll get: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
	return fmt.Errorf("timeout waiting for job %s to be deleted", jobName)
}

func (d *Dispatcher) buildJob(args Args, jobName string) *batchv1.Job {
	const backoff int32 = 0
	deadline := int64(15 * 60) // 15min wall-clock — Tempo queries should be fast

	// Render forensics path prefix once. Empty template ⇒ empty string;
	// the runner falls back to its built-in default for backward compat.
	prefix, err := renderTemplate(d.cfg.ForensicsPathTemplate, struct {
		Cluster, Namespace, Service, Version string
	}{
		Cluster:   d.cfg.ClusterID,
		Namespace: args.ArrivalNamespace,
		Service:   args.Service,
		Version:   args.Version,
	})
	if err != nil {
		log.Warn().Err(err).Msg("forensics path template render failed; runner will use default")
		prefix = ""
	}

	envVars := []corev1.EnvVar{
		{Name: "SERVICE", Value: args.Service},
		{Name: "VERSION", Value: args.Version},
		{Name: "PREVIOUS_VERSION", Value: args.PreviousVersion},
		{Name: "DEPLOYED_AT", Value: args.DeployedAt},
		{Name: "CLUSTER_ID", Value: d.cfg.ClusterID},
		{Name: "ARRIVAL_NAME", Value: args.ArrivalName},
		{Name: "ARRIVAL_NAMESPACE", Value: args.ArrivalNamespace},
		{Name: "TEMPO_BASE_URL", Value: d.cfg.TempoBaseURL},
		{Name: "RESULT_STORE_BUCKET", Value: d.cfg.ResultStoreBucket},
		{Name: "RESULT_STORE_PATH_PREFIX", Value: prefix},
		{Name: "WINDOW_MINUTES", Value: fmt.Sprintf("%d", d.cfg.WindowMinutes)},
		{Name: "LATENCY_RATIO", Value: fmt.Sprintf("%g", d.cfg.LatencyRatio)},
		{Name: "ERROR_RATE_DELTA", Value: fmt.Sprintf("%g", d.cfg.ErrorRateDelta)},
		{Name: "MIN_BASELINE_SAMPLES", Value: fmt.Sprintf("%d", d.cfg.MinBaselineSamples)},
		{Name: "CONTEXT_TIMEOUT_MINUTES", Value: fmt.Sprintf("%d", d.cfg.ContextTimeoutMinutes)},
		{Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: "/var/run/secrets/test-artifacts/key.json"},
		// gcloud writes its config to $HOME/.config/gcloud by default.
		// Runner pod is non-root (UID 1001) without a writable $HOME, so
		// gcloud auth fails with "Could not create directory [/.config/
		// gcloud/configurations]". Override CLOUDSDK_CONFIG to a writable
		// path; this also keeps gcloud state out of the Job's tmp lifetime.
		{Name: "CLOUDSDK_CONFIG", Value: "/tmp/gcloud"},
		{Name: "HOME", Value: "/tmp"},
		// Issue-opening lifecycle for performance regressions (runner #9).
		// Default behaviour stays off (chart enableIssueCreation:false)
		// until validated end-to-end on staging; then flip per-cluster.
		{Name: "ENABLE_ISSUE_CREATION", Value: fmt.Sprintf("%t", d.cfg.EnableIssueCreation)},
		{Name: "ISSUE_REPO_OWNER", Value: d.cfg.IssueRepoOwner},
		// The forge the Issue is written to. FORGE_API_URL empty keeps the
		// direct-GitHub path (the build cluster's repos live on github.com).
		{Name: "FORGE_API_URL", Value: d.cfg.ForgeAPIURL},
		// The Hydra the runner mints its forge-api bearer from (see forgetoken.go in the
		// runner): forge-api verifies a JWT, so the client is what a cluster hands it.
		{Name: "LEARTECH_AUTH_SERVER_URL", Value: d.cfg.AuthServerURL},
		{Name: "LEARTECH_AUTH_CLIENT_ID", Value: d.cfg.AuthClientID},
		// GITHUB_TOKEN from tekton-git secret — the same secret the
		// dispatch test-runner uses for private repo clones. Optional:
		// if missing the runner logs a warning and skips issue
		// management (best-effort by design).
		{Name: "GITHUB_TOKEN", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "tekton-git"},
				Key:                  "password",
				Optional:             ptrBool(true),
			},
		}},
	}
	if d.cfg.AuthClientSecretName != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name: "LEARTECH_AUTH_CLIENT_SECRET",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: d.cfg.AuthClientSecretName},
					Key:                  d.cfg.AuthClientSecretKey,
					Optional:             ptrBool(true),
				},
			},
		})
	}
	if d.cfg.ForgeAPITokenSecretName != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name: "FORGE_API_TOKEN",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: d.cfg.ForgeAPITokenSecretName},
					Key:                  d.cfg.ForgeAPITokenSecretKey,
					Optional:             ptrBool(true),
				},
			},
		})
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: args.ArrivalNamespace,
			Labels: map[string]string{
				"qa.leartech.com/arrival":      args.ArrivalName,
				"qa.leartech.com/service":      args.Service,
				"qa.leartech.com/job-kind":     "forensics",
				"app.kubernetes.io/managed-by": "leartech-arrivals-observer",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptrInt32(backoff),
			ActiveDeadlineSeconds: &deadline,
			// See dispatch.Args.JobTTLSecondsAfterFinished. Forensics jobs
			// were the worst offender: 205 completed pods on az, 11 on gcp.
			TTLSecondsAfterFinished: ptrInt32(d.cfg.JobTTLSecondsAfterFinished),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"qa.leartech.com/arrival":  args.ArrivalName,
						"qa.leartech.com/job-kind": "forensics",
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: "leartech-arrivals-observer",
					Volumes: []corev1.Volume{{
						Name: "gcs-key",
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								SecretName: d.cfg.GCSKeySecret,
								Optional:   ptrBool(true),
							},
						},
					}},
					Containers: []corev1.Container{{
						Name:  "forensics",
						Image: d.cfg.RunnerImage,
						Env:   envVars,
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "gcs-key",
							MountPath: "/var/run/secrets/test-artifacts",
							ReadOnly:  true,
						}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("100m"),
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("512Mi"),
							},
						},
					}},
				},
			},
		},
	}
}

// renderTemplate runs a Go text/template against the given data.
// Empty input ⇒ empty output (no error).
func renderTemplate(tmpl string, data any) (string, error) {
	if tmpl == "" {
		return "", nil
	}
	t, err := template.New("").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func jobNameFor(arrivalName string) string {
	name := fmt.Sprintf("forensics-%s", arrivalName)
	name = strings.ReplaceAll(name, "_", "-")
	name = strings.ToLower(name)
	if len(name) > 63 {
		name = name[:63]
	}
	return name
}

func ptrInt32(v int32) *int32 { return &v }
func ptrBool(v bool) *bool    { return &v }
