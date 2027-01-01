// Package dispatch creates K8s Jobs that execute a single test pack
// against an arrival's stagingUrl. Each Job:
//
//  1. Clones <repoHost>/<repoOrg>/<service> at the highest-priority
//     refspec from the configured fallback chain
//  2. Waits for STAGING_URL/<healthEndpoint> to return 200 N times
//  3. Runs the test pack (end2end → bash run.sh, end2end-ui → playwright)
//  4. Uploads results.json + Playwright artifacts to the result-store
//     under the path template configured in chart values.paths
//  5. Exits 0 on success, non-zero on test failure or runner crash
//
// Path layout (CONTRACT — must match leartech-gate's reader):
//
//	gs://<bucket>/results/v1/post-deploy/<cluster>/<namespace>/<service>/<version>/<pack>/
//
// Runner env contract for test scripts:
//
//	STAGING_URL        — full service URL set ONLY in staging dispatches
//	                     (used as discriminator: `[ -z "$STAGING_URL" ]` →
//	                     PR-preview context, skip-in-staging tests; the
//	                     inverse for preview-only tests)
//	STAGING_HOST_BASE  — bare cluster domain (host minus "<service>-" prefix),
//	                     mirrors the catalog end2end-ui task's PREVIEW_HOST_BASE.
//	                     Compose peer URLs as "https://<peer>-${STAGING_HOST_BASE}".
//	SERVICE, VERSION, TEST_PACK, TEST_PACK_TYPE, NAMESPACE, CLUSTER_ID,
//	ARRIVAL_NAME — identifying metadata for results.json + artifact paths.
package dispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"text/template"
	"time"

	"github.com/rs/zerolog/log"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// Config controls dispatch behaviour. Fields populated from chart values
// via the observer's ConfigMap (see internal/config/config.go).
type Config struct {
	RunnerImage                string
	ResultStoreBucket          string
	GCSKeySecret               string
	ClusterID                  string
	ActiveDeadlineSeconds      int64
	JobTTLSecondsAfterFinished int32

	// RunnerServiceAccount is the KSA every dispatched pack Job runs as. On a customer
	// that KSA is Workload-Identity bound to the GSA that may write this project's own
	// test-artifacts bucket — which is how the results upload without a key file. Empty
	// leaves the pod on the namespace's default SA.
	RunnerServiceAccount string

	// Repo discovery
	RepoHost             string
	RepoOrg              string
	RefFallbackTemplates []string // each is a Go text/template

	// Health probe
	HealthEndpoint         string
	HealthTimeoutSeconds   int
	HealthCurlSeconds      int
	HealthPollSeconds      int
	HealthSuccessThreshold int

	// Resources for the dispatched Job pod.
	Resources corev1.ResourceRequirements

	// Git auth secret refs.
	GitSecretName string
	GitSecretKey  string

	// PostDeployPathTemplate is the result-store path template (Go
	// text/template). Rendered per (cluster, namespace, service, version,
	// pack) at Dispatch-time and passed as RESULT_STORE_PATH_PREFIX env.
	PostDeployPathTemplate string
}

// Test describes one test-pack to dispatch. Per-pack Resources + Env
// (optional; pointer for Resources so we can distinguish "unset" from
// "explicit empty") override the service-level equivalents in
// buildJob's precedence chain — see resolveResources + resolveEnv.
type Test struct {
	PackName string // e.g. "end2end-ui"
	PackType string // e.g. "end2end-ui"
	// Command, when set, REPLACES the built-in command for PackType. See
	// PackCommand — this is what makes a pack type a row rather than a Go case.
	Command string
	// Image, when set, replaces the dispatch runner image for this pack only.
	Image     string
	Resources *corev1.ResourceRequirements
	Env       []corev1.EnvVar
}

// packCommands are the BUILT-IN commands, one per pack TYPE that existed before a
// pack could declare its own. They are deliberately the only place a type is named:
// everything else reads Test.Command (which a pack row can set) or this map.
//
// proven-by: TestPackCommand_BuiltInsAndOverride
var packCommands = map[string]string{
	// NOT -x on run.sh: the script is run as "bash run.sh", so the executable bit
	// is not needed — and a repo scaffolded through a forge API has every file at
	// 100644 (measured: customer17's demo-board and demo-rates, 2026-12-30, both
	// "::FATAL no executable run.sh in end2end" while the template's own copies are
	// 100755). Existence is the question this needs to ask.
	"end2end": `[ -f run.sh ] || { echo "::FATAL no run.sh in $TEST_PACK"; exit 1; }
PREVIEW_URL="$STAGING_URL" bash run.sh`,
	// Trace/screenshot/video are config-only in Playwright (no CLI flag); the
	// service's playwright.config.ts enables them in 'use'. Add the html reporter
	// alongside list so we get a browsable report uploaded.
	//
	// THE IMAGE'S PLAYWRIGHT, NOT THE REPOSITORY'S — the same rule qa-pack --ui
	// learned: the BROWSERS belong to the runner image, and a repository that pins
	// its own `playwright` (a caret pin that drifted to 1.60 is the measured case)
	// fails with `Executable doesn't exist at /ms-playwright/chromium_headless_shell-1223`.
	// Hiding the repository's copy makes resolution fall through to the image's
	// (NODE_PATH=/usr/lib/node_modules), so the version that runs is the version
	// whose browsers are here.
	"end2end-ui": `npm ci --no-audit --no-fund || npm install --no-audit --no-fund
for nm in "$PWD/node_modules" "$(dirname "$PWD")/node_modules"; do
  for pkg in playwright @playwright/test; do
    if [ -d "$nm/$pkg" ]; then
      mkdir -p "$nm/.qa-pack-hidden/$(dirname "$pkg")"
      mv "$nm/$pkg" "$nm/.qa-pack-hidden/$pkg"
      echo "[end2end-ui] the repo ships its own $pkg; using the image's"
    fi
  done
done
PREVIEW_URL="$STAGING_URL" playwright test --reporter=list,html --trace=on`,
}

// PackCommand resolves what a pack actually RUNS: its own Command when the pack
// declares one, else the built-in for its type, else "" (unknown — the runner
// script turns that into the same ::FATAL the switch used to emit, so an
// unconfigured pack still fails as a pack rather than silently passing).
//
// proven-by: TestPackCommand_BuiltInsAndOverride, TestPackCommand_UnknownTypeIsEmpty
func PackCommand(t Test) string {
	if c := strings.TrimSpace(t.Command); c != "" {
		return c
	}
	return packCommands[t.PackType]
}

// Args bundles the per-arrival fields needed to render a Job.
type Args struct {
	ArrivalName string
	Namespace   string
	Service     string
	Version     string
	StagingURL  string

	// Env carries per-service env injection from chart values
	// (services.<name>.env), threaded via the Arrival CR spec.env.
	// Appended to the Job's env after the standard set; literal
	// values + secretKeyRef both supported (corev1.EnvVar shape).
	Env []corev1.EnvVar

	// ServiceResources (optional) is the per-service Resources
	// override threaded through from chart values.services[<name>].resources
	// via the Arrival CR spec.resources. When set, overrides the
	// dispatch.Config global default; overridden in turn by any
	// per-pack Test.Resources set. Nil = fall back to Config.Resources.
	ServiceResources *corev1.ResourceRequirements
}

// Dispatcher creates Jobs.
type Dispatcher struct {
	cfg     Config
	clients kubernetes.Interface

	// Poll budgets for the delete-then-recreate path. Zero means the
	// production defaults below; tests shorten them so the wedged-finalizer
	// paths can be exercised without a 30s wait.
	deleteWait     time.Duration
	forceClearWait time.Duration
}

// deleteBudget is how long to wait for a Foreground deletion to cascade.
func (d *Dispatcher) deleteBudget() time.Duration {
	if d.deleteWait > 0 {
		return d.deleteWait
	}
	return 30 * time.Second
}

// forceClearBudget is how long to wait for the Job to vanish after its
// finalizers were cleared by hand.
func (d *Dispatcher) forceClearBudget() time.Duration {
	if d.forceClearWait > 0 {
		return d.forceClearWait
	}
	return 10 * time.Second
}

// New constructs a Dispatcher.
func New(cfg Config, clients kubernetes.Interface) *Dispatcher {
	return &Dispatcher{cfg: cfg, clients: clients}
}

// Dispatch creates one Job per Test. Returns a map test-pack-name → job-name
// for the controller to record on Arrival.status.tests[].jobName.
//
// On AlreadyExists (re-dispatch — e.g. rollout-restart retest via the
// controller's terminal→Pending path, #143), the existing Job is
// deleted then re-created. Without delete-before-create, a stale
// Failed Job blocks every retry: Create fails → controller finalize(Failed)
// → next reconcile sees terminal+stale deployedAt → re-trigger → Create
// fails → loop. Foreground propagation ensures the prior Job's Pods +
// trace ConfigMaps are cleaned up before the new Job creates its own.
func (d *Dispatcher) Dispatch(ctx context.Context, args Args, tests []Test) (map[string]string, error) {
	out := make(map[string]string, len(tests))
	for _, t := range tests {
		jobName := jobNameFor(args.ArrivalName, t.PackName)
		job, err := d.buildJob(args, t, jobName)
		if err != nil {
			return out, fmt.Errorf("build job %s: %w", jobName, err)
		}
		_, err = d.clients.BatchV1().Jobs(args.Namespace).Create(ctx, job, metav1.CreateOptions{})
		switch {
		case err == nil:
			log.Info().
				Str("arrival", args.ArrivalName).
				Str("job", jobName).
				Str("pack", t.PackName).
				Msg("dispatched test job")
		case apierrors.IsAlreadyExists(err):
			adopted, rerr := d.reconcileExistingJob(ctx, args.Namespace, jobName, job)
			if rerr != nil {
				// out is returned alongside the error, not discarded: packs
				// earlier in this loop have real Jobs running, and the caller
				// must be able to record them. Returning nil here is what left
				// Arrivals with status.tests=[] while their suites ran on.
				return out, fmt.Errorf("existing job %s: %w", jobName, rerr)
			}
			msg := "dispatched test job (after deleting stale)"
			if adopted {
				msg = "adopted the in-flight job under this name (not re-dispatched)"
			}
			log.Info().
				Str("arrival", args.ArrivalName).
				Str("job", jobName).
				Str("pack", t.PackName).
				Bool("adopted", adopted).
				Msg(msg)
		default:
			return out, fmt.Errorf("create job %s: %w", jobName, err)
		}
		out[t.PackName] = jobName
	}
	return out, nil
}

// deleteJobAndWait deletes a Job with Foreground propagation (cascades
// to owned Pods) and polls until the Job is gone from the API server.
// Required because Create-after-Delete races otherwise: the apiserver
// returns AlreadyExists if the prior Job is still pending finalizer
// cleanup. Bounded poll — gives up after ~30s and lets the caller's
// Create attempt fail naturally with a clear error.
func (d *Dispatcher) deleteJobAndWait(ctx context.Context, namespace, jobName string) error {
	policy := metav1.DeletePropagationForeground
	err := d.clients.BatchV1().Jobs(namespace).Delete(ctx, jobName, metav1.DeleteOptions{
		PropagationPolicy: &policy,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete: %w", err)
	}
	// Poll until gone or timeout. 1s ticks.
	deadline := time.Now().Add(d.deleteBudget())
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
		case <-time.After(time.Second):
		}
	}
	// Escalation. Foreground deletion leaves a `foregroundDeletion` finalizer
	// that the garbage collector clears once every dependent is gone. That can
	// wedge permanently: on 2026-09-08, twenty succeeded Jobs across both
	// clusters sat in Terminating with no Pods left and the finalizer still
	// set. Every later re-dispatch timed out here, the controller returned
	// before writing status.tests, and five services whose suites had PASSED
	// reported Arrival.phase=Failed — blocking every GitOps PR for four days.
	//
	// A wedged finalizer is not a reason to fail an Arrival, so clear it and
	// let the deletion complete. Never for a Job with live Pods: see
	// clearWedgedFinalizers.
	if err := d.clearWedgedFinalizers(ctx, namespace, jobName); err != nil {
		return fmt.Errorf("timeout waiting for job %s deletion, and force-clearing its finalizers failed: %w", jobName, err)
	}
	return nil
}

// clearWedgedFinalizers removes the finalizers from a Job that is marked for
// deletion but whose cascade has stalled, then waits for it to disappear.
//
// It refuses to touch a Job with Active Pods: the finalizer is doing real work
// in that case, and forcing it would orphan a running suite — the mirror image
// of the bug this exists to fix.
func (d *Dispatcher) clearWedgedFinalizers(ctx context.Context, namespace, jobName string) error {
	existing, err := d.clients.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil // it completed while we were deciding
	}
	if err != nil {
		return fmt.Errorf("get before force-clear: %w", err)
	}
	if existing.Status.Active > 0 {
		return fmt.Errorf("job still has %d active pod(s); the cascade is progressing, not wedged", existing.Status.Active)
	}
	if len(existing.Finalizers) == 0 {
		return fmt.Errorf("no finalizers to clear — the deletion is blocked by something else")
	}

	log.Warn().
		Str("job", jobName).
		Strs("finalizers", existing.Finalizers).
		Msg("job deletion is wedged with no active pods — force-clearing finalizers")

	if _, err := d.clients.BatchV1().Jobs(namespace).Patch(
		ctx, jobName, types.MergePatchType,
		[]byte(`{"metadata":{"finalizers":null}}`),
		metav1.PatchOptions{},
	); err != nil {
		return fmt.Errorf("patch away finalizers: %w", err)
	}

	deadline := time.Now().Add(d.forceClearBudget())
	for time.Now().Before(deadline) {
		_, err := d.clients.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("poll after force-clear: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("job %s still present after clearing its finalizers", jobName)
}

// reconcileExistingJob resolves a Create that came back AlreadyExists.
//
// The Job name embeds arrival + version + pack, so a Job already holding this
// name is *this arrival's own* prior run rather than a foreign one. Two cases,
// and the distinction matters:
//
//   - Active Pods — the suite is running right now. Adopt it. The controller
//     polls the name returned here, so a duplicate reconcile can no longer
//     delete a suite out from under itself.
//   - terminal — a genuine re-dispatch (#143 rollout-restart retest). The old
//     verdict must NOT be reused as if it were fresh, so delete and recreate.
//
// Returns adopted=true when the caller should poll the existing Job.
func (d *Dispatcher) reconcileExistingJob(ctx context.Context, namespace, jobName string, want *batchv1.Job) (bool, error) {
	existing, err := d.clients.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		// Gone between our Create and this Get; the name is free again.
		if _, cerr := d.clients.BatchV1().Jobs(namespace).Create(ctx, want, metav1.CreateOptions{}); cerr != nil {
			return false, fmt.Errorf("recreate after it vanished: %w", cerr)
		}
		return false, nil
	case err != nil:
		return false, fmt.Errorf("get existing: %w", err)
	}

	if existing.DeletionTimestamp == nil && existing.Status.Active > 0 {
		return true, nil
	}

	delErr := d.deleteJobAndWait(ctx, namespace, jobName)
	if delErr == nil {
		if _, err := d.clients.BatchV1().Jobs(namespace).Create(ctx, want, metav1.CreateOptions{}); err != nil {
			return false, fmt.Errorf("recreate after delete: %w", err)
		}
		return false, nil
	}

	// The old Job cannot be removed, so this name can never be recreated.
	// If it already SUCCEEDED, its verdict is still this arrival's verdict:
	// the name encodes arrival + version + pack, so nothing else could have
	// produced it. Adopt it rather than failing the Arrival.
	//
	// This is the 2026-09-08 case. Twenty Jobs wedged in Terminating because
	// `spec.template` had drifted from what the apiserver now validates, so
	// every update to them — ours AND the garbage collector's finalizer
	// removal — was rejected as immutable. Unremovable and unrecreatable, they
	// failed every re-dispatch, and five services whose suites had PASSED
	// reported Arrival.phase=Failed and blocked every GitOps PR for four days.
	//
	// Reusing the verdict is weaker than a fresh run: the pods restarted since
	// it was produced. But the alternative here is not a fresh run — it is no
	// run at all and a false Failed. Warn loudly and take the real result.
	if existing.Status.Succeeded > 0 {
		log.Warn().
			Str("job", jobName).
			AnErr("deleteError", delErr).
			Time("terminatingSince", existing.DeletionTimestamp.Time).
			Msg("cannot replace this job, but its suite already succeeded — adopting that verdict " +
				"instead of failing the arrival")
		return true, nil
	}

	return false, delErr
}

// pathVars is the substitution context for the post-deploy path template.
type pathVars struct {
	Cluster   string
	Namespace string
	Service   string
	Version   string
	Pack      string
}

// refVars is the substitution context for refspec fallback templates.
// Pack/Service intentionally not exposed — refs are version+cluster-only.
type refVars struct {
	Version string
	Cluster string
}

// buildJob constructs the Job spec. The container runs an inline bash
// script that does clone+wait+test+upload — keeps the runner image
// generic and the per-pack logic visible in the Arrival CR's namespace.
func (d *Dispatcher) buildJob(args Args, t Test, jobName string) (*batchv1.Job, error) {
	const backoff int32 = 0 // no auto-retry; arrivals-observer manages retries
	deadline := d.cfg.ActiveDeadlineSeconds

	// Render path prefix once per Job — the runner script reads
	// RESULT_STORE_PATH_PREFIX directly without any shell substitution.
	prefix, err := renderTemplate(d.cfg.PostDeployPathTemplate, pathVars{
		Cluster:   d.cfg.ClusterID,
		Namespace: args.Namespace,
		Service:   args.Service,
		Version:   args.Version,
		Pack:      t.PackName,
	})
	if err != nil {
		return nil, fmt.Errorf("render postDeployPathTemplate: %w", err)
	}

	// Render refspec fallbacks — space-joined for the script's `for`-loop.
	refs, err := renderRefFallbacks(d.cfg.RefFallbackTemplates, refVars{
		Version: args.Version,
		Cluster: d.cfg.ClusterID,
	})
	if err != nil {
		return nil, fmt.Errorf("render refFallbacks: %w", err)
	}

	standardEnv := []corev1.EnvVar{
		{Name: "STAGING_URL", Value: args.StagingURL},
		// STAGING_HOST_BASE is the bare cluster domain (the part after the
		// service-name prefix). Mirrors PREVIEW_HOST_BASE set by the catalog
		// end2end-ui task in PR-preview contexts, so staging-aware end2end
		// scripts can compose peer-service URLs as
		// "https://<peer-service>-${STAGING_HOST_BASE}" without each service
		// having to hand-inject the value.
		//
		// Derived: parse STAGING_URL host, strip leading "<service>-".
		// Empty when args.StagingURL is empty (services with no stagingUrl).
		{Name: "STAGING_HOST_BASE", Value: stagingHostBase(args.StagingURL, args.Service)},
		{Name: "SERVICE", Value: args.Service},
		{Name: "VERSION", Value: args.Version},
		{Name: "TEST_PACK", Value: t.PackName},
		{Name: "TEST_PACK_TYPE", Value: t.PackType},
		// THE COMMAND THIS PACK RUNS. Resolved here (pack row > built-in by type)
		// so the runner script has no switch at all — it runs what it is given.
		{Name: "TEST_PACK_CMD", Value: PackCommand(t)},
		{Name: "RESULT_STORE_BUCKET", Value: d.cfg.ResultStoreBucket},
		{Name: "RESULT_STORE_PATH_PREFIX", Value: prefix},
		{Name: "CLUSTER_ID", Value: d.cfg.ClusterID},
		{Name: "NAMESPACE", Value: args.Namespace},
		{Name: "ARRIVAL_NAME", Value: args.ArrivalName},
		{Name: "REPO_HOST", Value: d.cfg.RepoHost},
		{Name: "REPO_ORG", Value: d.cfg.RepoOrg},
		{Name: "REF_FALLBACKS", Value: strings.Join(refs, " ")},
		{Name: "HEALTH_ENDPOINT", Value: d.cfg.HealthEndpoint},
		{Name: "HEALTH_TIMEOUT_SECONDS", Value: fmt.Sprintf("%d", d.cfg.HealthTimeoutSeconds)},
		{Name: "HEALTH_CURL_SECONDS", Value: fmt.Sprintf("%d", d.cfg.HealthCurlSeconds)},
		{Name: "HEALTH_POLL_SECONDS", Value: fmt.Sprintf("%d", d.cfg.HealthPollSeconds)},
		{Name: "HEALTH_SUCCESS_THRESHOLD", Value: fmt.Sprintf("%d", d.cfg.HealthSuccessThreshold)},
		{Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: "/var/run/secrets/test-artifacts/key.json"},
		{
			Name: "GIT_TOKEN",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: d.cfg.GitSecretName},
					Key:                  d.cfg.GitSecretKey,
					Optional:             ptrBool(true),
				},
			},
		},
	}
	// Layer env: standard → service (args.Env) → pack (t.Env). Last
	// value wins for duplicate names per K8s semantics — an intentional
	// hook so a heavy pack can override e.g. PLAYWRIGHT_WORKERS without
	// touching every other pack.
	envVars := resolveEnv(standardEnv, args.Env, t.Env)

	// Select image + inline script by pack type. Default (end2end /
	// end2end-ui) uses the universal playwright RunnerImage + the
	// clone+health+test+upload runnerScript.
	image := d.cfg.RunnerImage
	if img := strings.TrimSpace(t.Image); img != "" {
		image = img // a pack whose tooling is not in the shared runner image
	}
	script := runnerScript

	// Resolve resources with precedence pack > service > global > defensive
	// fallback. Isolated in a helper so unit tests can pin each rung.
	resources := resolveResources(t.Resources, args.ServiceResources, d.cfg.Resources)

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: args.Namespace,
			Labels: map[string]string{
				"qa.leartech.com/arrival":      args.ArrivalName,
				"qa.leartech.com/service":      args.Service,
				"qa.leartech.com/version":      sanitizeLabel(args.Version),
				"qa.leartech.com/test-pack":    t.PackName,
				"app.kubernetes.io/managed-by": "leartech-arrivals-observer",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptrInt32(backoff),
			ActiveDeadlineSeconds: &deadline,
			// Counted from completion, and independent of the run budget
			// above.  proven-by: TestTTLAndDeadlineAreIndependent
			// Without it nothing reaps this Job: it has no ownerReference,
			// no helm release and no chart.  proven-by: TestDispatchedJobCarriesATTL
			TTLSecondsAfterFinished: ptrInt32(d.cfg.JobTTLSecondsAfterFinished),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"qa.leartech.com/arrival":   args.ArrivalName,
						"qa.leartech.com/test-pack": t.PackName,
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: d.cfg.RunnerServiceAccount,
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
						Name:  "runner",
						Image: image,
						Env:   envVars,
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "gcs-key",
							MountPath: "/var/run/secrets/test-artifacts",
							ReadOnly:  true,
						}},
						Resources: resources,
						Command:   []string{"bash", "-c", script},
					}},
				},
			},
		},
	}, nil
}

// renderTemplate runs a Go text/template against the given data.
// Returns "" if the template is empty (nothing to render).
func renderTemplate(tmpl string, data any) (string, error) {
	if tmpl == "" {
		return "", nil
	}
	t, err := template.New("").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("parse: %w", err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("execute: %w", err)
	}
	return buf.String(), nil
}

// renderRefFallbacks renders each template in the list against the given
// version/cluster context. Empty entries are dropped.
func renderRefFallbacks(templates []string, vars refVars) ([]string, error) {
	out := make([]string, 0, len(templates))
	for _, tmpl := range templates {
		s, err := renderTemplate(tmpl, vars)
		if err != nil {
			return nil, fmt.Errorf("ref %q: %w", tmpl, err)
		}
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// ParseResources unmarshals a chart-rendered JSON string into a
// corev1.ResourceRequirements. Empty input → empty struct (controller
// will fall back to dispatch.go's defensive defaults).
func ParseResources(jsonStr string) (corev1.ResourceRequirements, error) {
	var out corev1.ResourceRequirements
	if jsonStr == "" || jsonStr == "{}" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(jsonStr), &out); err != nil {
		return out, fmt.Errorf("parse resources JSON: %w", err)
	}
	return out, nil
}

// resolveResources implements the precedence chain
//
//	pack > service > global > defensive-hardcoded-fallback
//
// A nil pointer means "not set at that rung, defer to the next". The
// global rung (dispatch.Config.Resources) is a value, not a pointer, so
// treat an all-empty Requests+Limits struct as "not set" and fall
// through to the defensive default. The defensive default is only
// exercised in unit tests + smoke deploys — Helm always sets Config.
func resolveResources(pack, service *corev1.ResourceRequirements, global corev1.ResourceRequirements) corev1.ResourceRequirements {
	if pack != nil && !isResourcesEmpty(*pack) {
		return *pack
	}
	if service != nil && !isResourcesEmpty(*service) {
		return *service
	}
	if !isResourcesEmpty(global) {
		return global
	}
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1500m"),
			corev1.ResourceMemory: resource.MustParse("2Gi"),
		},
	}
}

// isResourcesEmpty is true when neither Requests nor Limits carry any
// values. Callers use it to distinguish "unset" from "explicitly set to
// empty" — the latter isn't a user-meaningful state but the former is
// (means: skip this rung of the precedence chain).
func isResourcesEmpty(r corev1.ResourceRequirements) bool {
	return len(r.Requests) == 0 && len(r.Limits) == 0
}

// resolveEnv layers env slices in append-order — the K8s pod env
// deduplication rule ("last wins for duplicate names") is what makes
// the layering meaningful: later slices effectively override earlier
// ones for shared keys. Caller passes in whatever layering it wants;
// this helper just concatenates. Nil / empty slices are no-ops.
//
// Standard call order in buildJob: standard → service → pack.
func resolveEnv(layers ...[]corev1.EnvVar) []corev1.EnvVar {
	total := 0
	for _, l := range layers {
		total += len(l)
	}
	out := make([]corev1.EnvVar, 0, total)
	for _, l := range layers {
		out = append(out, l...)
	}
	return out
}

// scriptPrologue is the shared bash prologue for BOTH the default
// (playwright) runnerScript and the planConformanceRunnerScript: strict
// mode, the durable-log path, and the log_json helper. Kept as one
// fragment so the log schema + durability guarantee stay identical
// across pack types (every path reuses the same Loki
// view + GCS logs.jsonl upload as end2end / end2end-ui).
//
// Log durability: stdout+stderr are teed to /tmp/logs.jsonl for the
// entire run so, after the pod is GC'd (K8s reaps completed Job pods
// after ttlSecondsAfterFinished), the log survives at
// gs://<bucket>/<prefix>/logs.jsonl. Each line is prefixed with an
// RFC3339 timestamp and the arrival/service/pack/version identifiers
// so a single line stands alone in a Loki-imported JSON view — mirrors
// the "survives pod GC" pattern the automated-agent dashboards use for
// agent pods.
const scriptPrologue = `set -euo pipefail

LOG_PATH=/tmp/logs.jsonl
: > "$LOG_PATH"
# log_json <level> <event> [key=value ...]
# Emits one JSON line to both the pod's stdout (kubectl logs) and the
# durable $LOG_PATH which is later uploaded. Uses printf to escape
# quotes in values; the schema mirrors the observer's own JSON log
# shape (timestamp, level, event, service, version, pack, arrival, msg).
log_json() {
  local level="$1"; shift
  local event="$1"; shift
  local msg=""
  local kv=""
  for arg in "$@"; do
    case "$arg" in
      msg=*) msg="${arg#msg=}" ;;
      *) kv="$kv,\"${arg%%=*}\":\"${arg#*=}\"" ;;
    esac
  done
  local now
  now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  printf '{"time":"%s","level":"%s","event":"%s","service":"%s","version":"%s","pack":"%s","arrival":"%s","cluster":"%s","msg":"%s"%s}\n' \
    "$now" "$level" "$event" "${SERVICE:-}" "${VERSION:-}" "${TEST_PACK:-}" "${ARRIVAL_NAME:-}" "${CLUSTER_ID:-}" "$msg" "$kv" \
    | tee -a "$LOG_PATH"
}`

// resultsUploadFragment is the shared "auth gcloud + upload results.json"
// tail used by BOTH pack paths. Factored out (rather than duplicated)
// so the GCS path contract with leartech-gate's reader is written from
// exactly one place. Expects DEST_PREFIX-derivable env (RESULT_STORE_*)
// and a results.json in the current working directory. Does NOT upload
// Playwright artifacts (that stays in the default runnerScript) and does
// NOT do the end2end exit-translation (only the default path needs it;
// a runner that already exits non-zero on failure).
const resultsUploadFragment = `
# Auth gcloud once for all uploads.
gcloud auth activate-service-account --key-file="$GOOGLE_APPLICATION_CREDENTIALS" 2>/dev/null || \
  echo "::WARN gcloud auth failed (key-file missing?); uploads may fail"

# Upload destination: pre-rendered template prefix from controller
# (CONTRACT — must match leartech-gate's reader).
DEST_PREFIX="gs://${RESULT_STORE_BUCKET}/${RESULT_STORE_PATH_PREFIX}"

if [ -f results.json ]; then
  echo "==> uploading results.json to ${DEST_PREFIX}/results.json"
  gsutil cp results.json "${DEST_PREFIX}/results.json" || \
    echo "::WARN results.json upload failed"
fi`

// logsUploadFragment is the shared "upload durable logs.jsonl then exit
// with $TEST_EXIT" tail used by BOTH pack paths. Uploaded LAST so it
// captures everything the script emitted (including the results.json
// upload above). Even on failure the log lands, so "why did this pack
// fail" is debuggable long after K8s reaps the pod.
const logsUploadFragment = `
log_json info pack_runner_done \
  msg="pack runner finished" \
  testExit="$TEST_EXIT"
if [ -f "$LOG_PATH" ]; then
  # Best-effort — a log-upload failure never masks the test verdict
  # (we still exit with $TEST_EXIT below).
  gsutil cp "$LOG_PATH" "${DEST_PREFIX}/logs.jsonl" 2>/dev/null || \
    echo "::WARN logs.jsonl upload failed (bucket=${DEST_PREFIX})"
fi

echo "==> done; test exit code=${TEST_EXIT}"
exit $TEST_EXIT`

// runnerScript is the inline bash that runs inside the default (playwright)
// Job container. Reads env, clones, waits, runs the test pack, uploads
// results. Composed from scriptPrologue + the clone/health/test body +
// the shared resultsUploadFragment + Playwright-artifact uploads +
// end2end exit-translation + logsUploadFragment.
const runnerScript = scriptPrologue + `
log_json info pack_runner_start \
  msg="pack runner started" \
  stagingUrl="${STAGING_URL:-}" \
  packType="${TEST_PACK_TYPE:-}"
echo "==> arrival=$ARRIVAL_NAME service=$SERVICE version=$VERSION pack=$TEST_PACK type=$TEST_PACK_TYPE" | tee -a "$LOG_PATH"
echo "==> stagingUrl=$STAGING_URL cluster=$CLUSTER_ID namespace=$NAMESPACE bucket=$RESULT_STORE_BUCKET" | tee -a "$LOG_PATH"
echo "==> resultPathPrefix=$RESULT_STORE_PATH_PREFIX" | tee -a "$LOG_PATH"

# From this point on, every stdout+stderr line is also captured to $LOG_PATH.
# The exec redirection remains for the lifetime of the script; the final
# upload step reads the file back before the container exits.
exec > >(tee -a "$LOG_PATH") 2>&1

WORK=/tmp/work
mkdir -p "$WORK" && cd "$WORK"

# Most service repos are PRIVATE; embed the GitHub token in the clone
# URL when available. Fall back to anonymous for public repos. Without
# auth, private-repo clones get HTTP 401 which git reports as
# "branch not found" — masks the real failure.
if [ -n "${GIT_TOKEN:-}" ]; then
  REPO_URL="https://x-access-token:${GIT_TOKEN}@${REPO_HOST}/${REPO_ORG}/${SERVICE}.git"
else
  REPO_URL="https://${REPO_HOST}/${REPO_ORG}/${SERVICE}.git"
  echo "::WARN GIT_TOKEN not set; private-repo clones will fail with 401"
fi

# REF_FALLBACKS is a space-separated list rendered by the controller from
# chart values.dispatch.refFallbacks. Try most-specific refspec first.
clone_with_fallback() {
  for ref in $REF_FALLBACKS; do
    [ -z "$ref" ] && continue
    echo "==> trying clone --branch=$ref"
    if git clone --depth=1 --branch "$ref" "$REPO_URL" repo 2>/dev/null; then
      echo "==> cloned at ref=$ref"
      return 0
    fi
  done
  echo "::FATAL no matching ref found (tried: $REF_FALLBACKS)"
  return 1
}
clone_with_fallback
cd repo

# Health-probe the staging URL — N consecutive successes within
# HEALTH_TIMEOUT_SECONDS. Each curl times out after HEALTH_CURL_SECONDS.
END=$(( $(date +%s) + HEALTH_TIMEOUT_SECONDS ))
HEALTH=0
while [ "$(date +%s)" -lt "$END" ]; do
  if curl -sSf -o /dev/null -m "$HEALTH_CURL_SECONDS" "${STAGING_URL}${HEALTH_ENDPOINT}"; then
    HEALTH=$((HEALTH+1))
    [ "$HEALTH" -ge "$HEALTH_SUCCESS_THRESHOLD" ] && break
  else
    HEALTH=0
  fi
  sleep "$HEALTH_POLL_SECONDS"
done
[ "$HEALTH" -ge "$HEALTH_SUCCESS_THRESHOLD" ] || { echo "::FATAL stagingUrl health failed"; exit 1; }
echo "==> staging healthy"

cd "$TEST_PACK"
TEST_EXIT=0
# NO SWITCH HERE: the command was resolved by the controller (the pack's own
# command: in config/qa-services.yaml, else the built-in for its type) and
# arrives as TEST_PACK_CMD. An empty one is a pack type with no built-in AND no
# declared command — still a FAILED pack, not a silent pass.
if [ -z "${TEST_PACK_CMD:-}" ]; then
  echo "::FATAL TEST_PACK_TYPE=$TEST_PACK_TYPE has no built-in command and the pack declares none (set command: on the pack in qa-services.yaml)"
  exit 1
fi
echo "==> pack command: $(printf '%s' "$TEST_PACK_CMD" | head -1)"
PREVIEW_URL="$STAGING_URL" bash -c "$TEST_PACK_CMD" || TEST_EXIT=$?
` + resultsUploadFragment + `

# Playwright artifacts — trace.zip + screenshots + videos + HTML report.
if [ -d "test-results" ]; then
  echo "==> uploading Playwright artifacts (test-results/) to ${DEST_PREFIX}/test-results/"
  gsutil -m cp -r test-results "${DEST_PREFIX}/" 2>&1 | tail -3 || \
    echo "::WARN test-results upload failed"
fi
if [ -d "playwright-report" ]; then
  echo "==> uploading Playwright HTML report to ${DEST_PREFIX}/playwright-report/"
  gsutil -m cp -r playwright-report "${DEST_PREFIX}/" 2>&1 | tail -3 || \
    echo "::WARN playwright-report upload failed"
fi

# Contract translation: catalog-shared run.sh exits 0 regardless of
# individual test outcomes (so the catalog's PR-time task uploads
# artifacts then reads results.json.success). Our K8s Job-based
# dispatcher needs the OPPOSITE — the Job's exit code MUST reflect
# actual test pass/fail so arrivals-observer's controller marks
# Arrival.phase correctly (which gates the qa-gate verdict downstream
# and triggers forensics-runner on Failed). Read results.json here,
# AFTER uploads but BEFORE final exit, and override TEST_EXIT when
# success=false. Only relevant for end2end (Playwright end2end-ui
# already propagates real exit codes via npx playwright test).
# Verified 2026-05-11: without this translation, canary 0.0.7's
# deliberate-fail test pack reached Arrival.phase=Passed despite
# results.json.success=false.
if [ "$TEST_PACK_TYPE" = "end2end" ] && [ "$TEST_EXIT" -eq 0 ] && [ -f results.json ]; then
  REPORTED_SUCCESS=""
  if command -v jq >/dev/null 2>&1; then
    # Read .success directly — do NOT use the jq alternative operator
    # (.success // true) because it returns true when .success is the
    # literal value false (falsy). On missing key or malformed JSON,
    # jq output is empty/null; || true swallows the exit code under
    # set -e (jq exits non-zero on parse errors).
    REPORTED_SUCCESS=$(jq -r '.success' results.json 2>/dev/null || true)
  else
    # Grep fallback for runner images without jq. Matches "success": false
    # with optional whitespace.
    if grep -qE '"success"[[:space:]]*:[[:space:]]*false' results.json; then
      REPORTED_SUCCESS="false"
    fi
  fi
  if [ "$REPORTED_SUCCESS" = "false" ]; then
    echo "==> results.json.success=false — overriding TEST_EXIT 0 → 1 so Arrival.phase=Failed"
    TEST_EXIT=1
  fi
fi
` + logsUploadFragment

// jobNameFor builds the K8s Job name for an arrival × pack pair.
//
// K8s Pods derived from Jobs are named "<job-name>-<random-suffix>"
// (~6 chars). Pod names must be DNS-1123 LABELS — max 63 chars — so the
// Job name itself is effectively capped at 63 to leave room. K8s
// enforces this at create time.
//
// Naïve truncation (name[:63]) chops mid-string and can lose the pack
// suffix entirely — e.g. "ar-leartech-angular-service-template-0-0-13-
// jx-staging-end2end-ui" cuts to "...jx-stagi" with no pack name, and
// the controller's job-status polling can't find the Job back.
//
// Strategy: short names pass through unchanged. Long names get a
// deterministic 8-char SHA-256 hash of the arrival name, then the pack
// suffix concatenated verbatim — pack stays visible for `kubectl get
// jobs | grep <pack>` and the hash is stable across observer restarts
// so the status-poll keeps working.
func jobNameFor(arrivalName, pack string) string {
	arr := strings.ToLower(strings.ReplaceAll(arrivalName, "_", "-"))
	p := strings.ToLower(strings.ReplaceAll(pack, "_", "-"))
	name := fmt.Sprintf("ar-%s-%s", arr, p)
	if len(name) <= 63 {
		return name
	}

	h := sha256.Sum256([]byte(arr))
	hashPart := hex.EncodeToString(h[:4]) // 8 chars; collision risk negligible per service
	// Budget: "ar-" + 8 + "-" + len(p) = 12 + len(p). If pack alone exceeds
	// 51 chars, truncate the pack too (extreme edge — real pack names are
	// "end2end", "smoke", "end2end-ui" etc.).
	const maxPack = 51
	if len(p) > maxPack {
		p = strings.TrimRight(p[:maxPack], "-")
	}
	return fmt.Sprintf("ar-%s-%s", hashPart, p)
}

// stagingHostBase returns the bare cluster domain part of a staging URL —
// the host with the leading "<service>-" prefix stripped. Mirrors the
// catalog end2end-ui task's PREVIEW_HOST_BASE so staging-aware end2end
// scripts can compose peer URLs as "https://<peer>-${STAGING_HOST_BASE}".
//
// Examples:
//
//	stagingHostBase("https://leartech-auth-service-jx-staging.az.leartech.com",
//	                "leartech-auth-service") = "jx-staging.az.leartech.com"
//	stagingHostBase("", "x")                     = ""
//	stagingHostBase("https://only-host", "svc")  = "only-host" (no service prefix)
//
// Returns empty on parse errors. Callers that genuinely need the bare
// domain in staging should test for empty explicitly (and most won't —
// the standard pattern is to source it from this env when present).
func stagingHostBase(stagingURL, service string) string {
	if stagingURL == "" {
		return ""
	}
	u, err := url.Parse(stagingURL)
	if err != nil || u.Host == "" {
		return ""
	}
	if service != "" {
		return strings.TrimPrefix(u.Host, service+"-")
	}
	return u.Host
}

func sanitizeLabel(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '.', c == '_':
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			out = append(out, c-'A'+'a')
		default:
			out = append(out, '-')
		}
	}
	return string(out)
}

func ptrInt32(v int32) *int32 { return &v }
func ptrBool(v bool) *bool    { return &v }

// JobStatus summarises a Job's phase for the controller.
type JobStatus int

// JobStatus enum values. JobUnknown covers both NotFound and "no terminal
// signal yet" — controller treats it as "keep polling".
const (
	JobUnknown JobStatus = iota
	JobRunning
	JobPassed
	JobFailed
)

// GetStatus reads a Job and returns its summarised state.
func (d *Dispatcher) GetStatus(ctx context.Context, namespace, jobName string) (JobStatus, error) {
	job, err := d.clients.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return JobUnknown, nil
		}
		return JobUnknown, err
	}
	if job.Status.Succeeded > 0 {
		return JobPassed, nil
	}
	if job.Status.Failed > 0 {
		return JobFailed, nil
	}
	return JobRunning, nil
}

// GetFailureReason returns the termination reason of the newest failed
// pod owned by the Job (e.g. "OOMKilled", "Error", "DeadlineExceeded").
// Returns empty string when the Job has no failed pods or the pod
// hasn't reported a terminated state yet — callers treat "" as "no
// signal, don't classify".
//
// Used by the controller's OOM metric — see metrics.IsOOMReason. The
// method is on *Dispatcher (not a package-level func) so tests can
// swap in a fake Dispatcher that returns a synthetic reason without
// standing up a full K8s fixture.
func (d *Dispatcher) GetFailureReason(ctx context.Context, namespace, jobName string) (string, error) {
	pods, err := d.clients.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("job-name=%s", jobName),
	})
	if err != nil {
		return "", err
	}
	// Walk containerStatuses on every pod; return the first non-empty
	// terminated.reason. There's typically exactly one pod (RestartPolicy
	// = Never, BackoffLimit = 0) but tolerate more.
	for _, pod := range pods.Items {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Terminated != nil && cs.State.Terminated.Reason != "" {
				return cs.State.Terminated.Reason, nil
			}
			if cs.LastTerminationState.Terminated != nil && cs.LastTerminationState.Terminated.Reason != "" {
				return cs.LastTerminationState.Terminated.Reason, nil
			}
		}
	}
	return "", nil
}
