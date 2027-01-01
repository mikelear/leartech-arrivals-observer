// Package chart runs helm-render assertions against the observer's
// bundled Helm chart. Mirrors the intent of
// orchestrator-controller/chart_crds_yaml_test.go +
// chart_deployment_yaml_test.go: catch chart-side regressions BEFORE
// they land in a cluster — specifically the bug-class where the code
// consumes one path (e.g. `container.resources`) but the chart writes
// another (e.g. `pod.resources`).
//
// Renders through the helm/v3 SDK so tests are hermetic — no external
// `helm` binary required, and the SDK invokes the SAME rendering
// engine `helm template` uses.
package chart

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"sigs.k8s.io/yaml"
)

const chartRelPath = "../../charts/leartech-arrivals-observer"

// renderChart runs the Helm engine over the observer's chart with the
// given values overlay layered ONTO the chart's default values.yaml.
// Returns a map of `templates/<file>` → rendered YAML string.
func renderChart(t *testing.T, valuesOverlay map[string]any) map[string]string {
	t.Helper()

	// Load the chart from disk.
	c, err := loader.Load(chartRelPath)
	require.NoError(t, err, "helm loader.Load must succeed on the chart directory %s", chartRelPath)

	// Merge overlay onto the chart's own default values.
	values, err := chartutil.CoalesceValues(c, valuesOverlay)
	require.NoError(t, err)

	// Standard capabilities + release metadata. Namespace + release
	// name mirror what Jenkins X installs on the canonical staging
	// deploy so the rendered output looks like production.
	rel := chartutil.ReleaseOptions{
		Name:      "leartech-arrivals-observer",
		Namespace: "jx-staging",
		IsInstall: true,
	}
	caps := chartutil.DefaultCapabilities.Copy()
	renderVals, err := chartutil.ToRenderValues(c, values, rel, caps)
	require.NoError(t, err)

	rendered, err := engine.Render(c, renderVals)
	require.NoError(t, err, "helm engine.Render must succeed")

	// Trim the leading chart-name/templates path prefix so callers can
	// key off simple filenames like `templates/deployment.yaml`.
	prefix := filepath.Join(c.Name(), "templates") + "/"
	out := make(map[string]string, len(rendered))
	for name, body := range rendered {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		out["templates/"+strings.TrimPrefix(name, prefix)] = body
	}
	return out
}

// parseYAMLDocs splits a multi-doc YAML string into a slice of typed
// maps (each doc = one k8s manifest). Empty docs are dropped.
//
// Tolerant of a leading comment block (Helm chart files often start
// with `{{- /* ... */ -}}` which renders to blank lines + `#`-lines).
// Splits on any `---` line, not just `\n---\n`, so a document that
// starts with `---` on the first line also parses.
func parseYAMLDocs(t *testing.T, body string) []map[string]any {
	t.Helper()
	var docs []string
	var cur strings.Builder
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "---" {
			if cur.Len() > 0 {
				docs = append(docs, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
	}
	if cur.Len() > 0 {
		docs = append(docs, cur.String())
	}

	var out []map[string]any
	for _, doc := range docs {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		// A doc that is entirely comments/blank lines is a no-op.
		nonComment := false
		for _, line := range strings.Split(doc, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			nonComment = true
			break
		}
		if !nonComment {
			continue
		}
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatalf("yaml decode: %v — doc:\n%s", err, doc)
		}
		if len(m) == 0 {
			continue
		}
		out = append(out, m)
	}
	return out
}

// TestChart_CRDArrival_HasResourcesAndEnvFields — the initiative asked
// specifically for a schema-round-trip test on the new Resources +
// Env fields. This asserts the rendered CRD advertises them.
func TestChart_CRDArrival_HasResourcesAndEnvFields(t *testing.T) {
	files := renderChart(t, nil)
	body, ok := files["templates/crd-arrival.yaml"]
	require.True(t, ok, "chart must render templates/crd-arrival.yaml with default values (crd.install=true)")

	docs := parseYAMLDocs(t, body)
	require.NotEmpty(t, docs, "CRD YAML must render at least one document — got body:\n%s", body)

	crd := docs[0]
	assert.Equal(t, "CustomResourceDefinition", crd["kind"])

	// Walk into spec.versions[0].schema.openAPIV3Schema.properties.spec.properties
	specProps := mustNested(t, crd, "spec", "versions", "[0]", "schema", "openAPIV3Schema", "properties", "spec", "properties")

	// Service-level `resources` and `env` — new fields the initiative asks
	// to survive the CRD schema.
	_, hasServiceResources := specProps["resources"]
	_, hasServiceEnv := specProps["env"]
	assert.True(t, hasServiceResources, "CRD.spec.versions[0].schema.…spec.properties.resources must be present so per-service Resources round-trip")
	assert.True(t, hasServiceEnv, "CRD.spec.versions[0].schema.…spec.properties.env must be present so per-service env round-trip")

	// Per-pack `resources` and `env` inside testPacks[].properties.
	testPacksItems := mustNested(t, specProps, "testPacks", "items", "properties")
	_, hasPackResources := testPacksItems["resources"]
	_, hasPackEnv := testPacksItems["env"]
	assert.True(t, hasPackResources, "CRD.…testPacks.items.properties.resources must be present so per-pack Resources round-trip")
	assert.True(t, hasPackEnv, "CRD.…testPacks.items.properties.env must be present so per-pack env round-trip")
}

// TestChart_ConfigMap_RendersServicesJSON — the ConfigMap must serialize
// values.services into SERVICES_JSON. When services carry per-service
// env + resources (or per-pack env + resources), those fields must
// survive the toJson round-trip.
func TestChart_ConfigMap_RendersServicesJSON(t *testing.T) {
	overlay := map[string]any{
		"services": map[string]any{
			"leartech-portal": map[string]any{
				"stagingUrl": "https://leartech-portal-jx-staging.gcp.leartech.com",
				"env": []map[string]any{
					{"name": "USER_EMAIL", "value": "user@example.com"},
				},
				"resources": map[string]any{
					"requests": map[string]any{"memory": "1Gi"},
				},
				"testPacks": []map[string]any{
					{
						"name": "heavy",
						"type": "end2end-ui",
						"resources": map[string]any{
							"requests": map[string]any{"memory": "3Gi"},
						},
						"env": []map[string]any{{"name": "PLAYWRIGHT_WORKERS", "value": "2"}},
					},
				},
			},
		},
	}
	files := renderChart(t, overlay)
	body, ok := files["templates/configmap.yaml"]
	require.True(t, ok)

	docs := parseYAMLDocs(t, body)
	require.Len(t, docs, 1)
	cm := docs[0]
	data := mustNested(t, cm, "data")

	svcJSONRaw, ok := data["SERVICES_JSON"].(string)
	require.True(t, ok, "data.SERVICES_JSON must be a string (toJson output)")

	var services map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(svcJSONRaw), &services), "SERVICES_JSON must be valid JSON")

	portal, ok := services["leartech-portal"]
	require.True(t, ok, "leartech-portal must be present in SERVICES_JSON")
	assert.Equal(t, "https://leartech-portal-jx-staging.gcp.leartech.com", portal["stagingUrl"])
	envList, ok := portal["env"].([]any)
	require.True(t, ok, "portal.env must be a list")
	require.NotEmpty(t, envList)
	envEntry := envList[0].(map[string]any)
	assert.Equal(t, "USER_EMAIL", envEntry["name"])
	// Per-pack values also survive the round-trip.
	packs := portal["testPacks"].([]any)
	require.Len(t, packs, 1)
	heavy := packs[0].(map[string]any)
	assert.Equal(t, "heavy", heavy["name"])
	packRes := heavy["resources"].(map[string]any)
	packMem := packRes["requests"].(map[string]any)["memory"]
	assert.Equal(t, "3Gi", packMem, "per-pack Resources memory must round-trip cleanly")
}

// TestChart_GrafanaDashboard_HasCorrectLabelAndAnnotation — pins the
// two silent-failure modes: wrong sidecar label (grafana_dashboard vs
// jenkins-x.io/grafana-dashboard) and missing / mistyped
// grafana_folder annotation.
func TestChart_GrafanaDashboard_HasCorrectLabelAndAnnotation(t *testing.T) {
	files := renderChart(t, nil)
	body, ok := files["templates/grafana-dashboard.yaml"]
	require.True(t, ok, "chart must render the Grafana dashboard ConfigMap when grafana.dashboard.enabled=true (default)")

	docs := parseYAMLDocs(t, body)
	require.Len(t, docs, 1)
	cm := docs[0]

	// JX Grafana sidecar discovery label — literal key including the
	// slash. This is the one that bit orchestrator-controller: the
	// generic `grafana_dashboard: "1"` doesn't get picked up by the
	// JX sidecar.
	labels := mustNested(t, cm, "metadata", "labels")
	labelValue, ok := labels["jenkins-x.io/grafana-dashboard"]
	require.True(t, ok, "ConfigMap.metadata.labels['jenkins-x.io/grafana-dashboard'] must be present (JX sidecar discovery key)")
	assert.Equal(t, "1", labelValue, "label value must be literal string \"1\" (all label values are strings)")

	// grafana_folder annotation — plumbs the dashboard into the
	// configured Grafana folder.
	anns := mustNested(t, cm, "metadata", "annotations")
	folder, ok := anns["grafana_folder"]
	require.True(t, ok, "metadata.annotations.grafana_folder must be present so the sidecar drops the dashboard in the right folder")
	assert.Equal(t, "Leartech QA", folder, "default folder is Leartech QA (from values.yaml grafana.dashboard.folder)")

	// Body must be valid JSON — the dashboard is uploaded as-is; a
	// malformed JSON would crash the Grafana sidecar's importer.
	dataObj := mustNested(t, cm, "data")
	dashJSON, ok := dataObj["arrivals-observer.json"].(string)
	require.True(t, ok, "data['arrivals-observer.json'] must be a string carrying the dashboard JSON")
	var dash map[string]any
	require.NoError(t, json.Unmarshal([]byte(dashJSON), &dash), "dashboard body must be valid JSON")
}

// TestChart_Deployment_ResourcesAtContainerLevel — the bug-class the
// initiative called out specifically: chart writes container
// resources under `pod.resources` instead of `container.resources`,
// leaving the runtime container without a request/limit block.
//
// Confirms the deployment's container carries a `resources` field,
// AND that no pod-level `spec.resources` field exists (K8s pods don't
// support pod-level resources at all — but a broken chart could emit
// it and helm-render would accept the YAML).
func TestChart_Deployment_ResourcesAtContainerLevel(t *testing.T) {
	overlay := map[string]any{
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "200m", "memory": "256Mi"},
			"limits":   map[string]any{"cpu": "1", "memory": "1Gi"},
		},
	}
	files := renderChart(t, overlay)
	body, ok := files["templates/deployment.yaml"]
	require.True(t, ok)

	docs := parseYAMLDocs(t, body)
	require.Len(t, docs, 1)
	deploy := docs[0]

	assert.Equal(t, "Deployment", deploy["kind"])

	podSpec := mustNested(t, deploy, "spec", "template", "spec")

	// The bug-class: nobody should be writing spec.template.spec.resources.
	_, hasPodResources := podSpec["resources"]
	assert.False(t, hasPodResources, "resources block MUST NOT sit at pod level; container-level only")

	containers := podSpec["containers"].([]any)
	require.Len(t, containers, 1, "expected exactly one app container")
	c := containers[0].(map[string]any)

	res, ok := c["resources"].(map[string]any)
	require.True(t, ok, "container.resources must be present (this is what K8s actually reads)")
	req := res["requests"].(map[string]any)
	lim := res["limits"].(map[string]any)
	assert.Equal(t, "200m", req["cpu"])
	assert.Equal(t, "256Mi", req["memory"])
	assert.Equal(t, "1", lim["cpu"])
	assert.Equal(t, "1Gi", lim["memory"])
}

// TestChart_Deployment_LivenessProbeConfigured — surface probe wiring so
// a chart-side regression that removes probes (which would break
// K8s pod healthiness gates) is caught here rather than in a live cluster.
func TestChart_Deployment_LivenessProbeConfigured(t *testing.T) {
	files := renderChart(t, nil)
	body, ok := files["templates/deployment.yaml"]
	require.True(t, ok)
	docs := parseYAMLDocs(t, body)
	require.Len(t, docs, 1)

	c := mustNested(t, docs[0], "spec", "template", "spec", "containers", "[0]")
	// Probe names must match the go template output.
	for _, key := range []string{"livenessProbe", "readinessProbe", "startupProbe"} {
		if _, ok := c[key]; !ok {
			t.Errorf("container.%s must be present so K8s can gate rollouts on health", key)
		}
	}
}

// TestChart_CRDArrival_PhaseEnumMatches confirms the CRD's phase enum
// enumerates exactly the values the controller writes. If someone
// adds a new phase in code but forgets the CRD, the apiserver would
// reject the patch — helm-render can't catch that but this test can.
func TestChart_CRDArrival_PhaseEnumMatches(t *testing.T) {
	files := renderChart(t, nil)
	body, ok := files["templates/crd-arrival.yaml"]
	require.True(t, ok)

	docs := parseYAMLDocs(t, body)
	require.NotEmpty(t, docs)

	phaseObj := mustNested(t, docs[0], "spec", "versions", "[0]", "schema", "openAPIV3Schema", "properties", "status", "properties", "phase")
	enum, _ := phaseObj["enum"].([]any)
	require.NotEmpty(t, enum, "status.phase must carry an enum")

	got := map[string]bool{}
	for _, e := range enum {
		got[e.(string)] = true
	}
	// These are the controller.PhaseX constants. If a new phase is
	// added on either side, both must move.
	for _, want := range []string{"Pending", "Testing", "Passed", "Failed", "Timeout", "Skipped"} {
		assert.True(t, got[want], "CRD status.phase.enum must contain %q — controller writes this value", want)
	}
}

// TestChart_ConfigMap_RunnerImageRegistryIsOverridable proves the portability
// the default value depends on.
//
// dispatch.runnerImageRegistry defaults to gcp's Artifact Registry, which an
// AI reviewer flagged as tying the chart to one cluster. It does not, because
// az overrides it — its live config reads
// modernburro.azurecr.io/mikelear/playwright-runner — but "it does not"
// was an assertion about the chart with nothing behind it.
//
// It matters because the registry is per cluster while the TAG is not: a tag
// present in one registry and absent from the other is what left az's staging
// packs Pending on
//
//	ErrImagePull: modernburro.azurecr.io/mikelear/playwright-runner:0.51.5 ... NotFound
//
// and an Arrival stuck in phase=Testing keeps the qa-gate red on every
// promotion PR. No chart test can check two registries; what it can pin is
// that the override path works, so the tag is the only shared part.
func TestChart_ConfigMap_RunnerImageRegistryIsOverridable(t *testing.T) {
	const azRegistry = "modernburro.azurecr.io/mikelear"

	files := renderChart(t, map[string]any{
		"dispatch": map[string]any{"runnerImageRegistry": azRegistry},
	})
	body, ok := files["templates/configmap.yaml"]
	require.True(t, ok)
	docs := parseYAMLDocs(t, body)
	require.Len(t, docs, 1)
	img, ok := mustNested(t, docs[0], "data")["DISPATCH_RUNNER_IMAGE"].(string)
	require.True(t, ok)

	assert.True(t, strings.HasPrefix(img, azRegistry+"/"),
		"overriding dispatch.runnerImageRegistry did not change the image: got %q. The "+
			"default would then be baked in and az could not point at its own ACR.", img)
	assert.NotContains(t, img, "us-central1-docker.pkg.dev",
		"the gcp default survived an override in %q", img)

	// The tag is NOT per cluster, which is the asymmetry that bit us.
	vals := chartValues(t)
	dispatch, ok := vals["dispatch"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "0.56.19", dispatch["runnerImageTag"],
		"the pinned tag must exist in BOTH registries. 0.51.5 was released to gcp only "+
			"(leartech-dockerfiles #145 ran no az build), and this one value is shared, so "+
			"az's packs could not start at all. 0.56.19 is leartech-testing — the image "+
			"carrying qa-pack, which is what the built-in pack commands call.")
}

// chartValues loads the chart's own values.yaml, so a test can assert the
// TYPE a value has in YAML. Rendering flattens everything to strings, which
// is precisely how an unquoted numeric tag hides.
func chartValues(t *testing.T) map[string]any {
	t.Helper()
	c, err := loader.Load(chartRelPath)
	require.NoError(t, err)
	require.NotEmpty(t, c.Values, "chart has no values.yaml")
	return c.Values
}

// TestChart_ConfigMap_RunnerImageIsCompleteAndTagIsAString guards two ways
// this pin has already gone wrong.
//
// A tag without /usr/local/bin/authtoken turns the end2end packs' token
// reads into skips: leartech-go-service-template 0.1.117's staging pack
// reported "no authtoken binary at /workspace/source/authtoken", because the
// PR pipeline compiles that binary and this Job does not. That is a version
// question this test cannot answer, but it CAN insist the three fields are
// all present, because a missing one silently yields an image reference like
// "registry//playwright-runner:" that only fails at pod start.
//
// And the tag has to be a string. Unquoted 0.28 is a YAML float, so it would
// reach the Job as "0.28" — an image tag that does not exist. The current
// value 0.51.5 happens not to parse as a number, which is exactly why this
// needs asserting rather than assuming.
func TestChart_ConfigMap_RunnerImageIsCompleteAndTagIsAString(t *testing.T) {
	files := renderChart(t, nil)
	body, ok := files["templates/configmap.yaml"]
	require.True(t, ok)
	docs := parseYAMLDocs(t, body)
	require.Len(t, docs, 1)
	data := mustNested(t, docs[0], "data")

	img, ok := data["DISPATCH_RUNNER_IMAGE"].(string)
	require.True(t, ok, "configmap must set DISPATCH_RUNNER_IMAGE")

	parts := strings.Split(img, ":")
	require.Len(t, parts, 2, "runner image %q must be repository:tag", img)
	assert.NotEmpty(t, parts[0], "empty repository in %q", img)
	assert.NotEmpty(t, parts[1], "empty tag in %q — a missing runnerImageTag renders "+
		"an image reference that only fails at pod start", img)
	// An empty registry renders "/playwright-runner:0.51.5" — no double
	// slash, nothing empty after splitting on ":", and still unpullable. The
	// first version of this assertion looked for "//" and missed it, which a
	// mutation caught.
	assert.NotContains(t, parts[0], "//", "double slash in %q means an empty value", img)
	assert.False(t, strings.HasPrefix(img, "/"), "image %q starts with / — the registry "+
		"value is empty", img)
	assert.Contains(t, parts[0], "/", "image %q has no registry component", img)

	// The tag as the chart's values hold it, before rendering flattens it.
	vals := chartValues(t)
	dispatch, ok := vals["dispatch"].(map[string]any)
	require.True(t, ok, "values.yaml has no dispatch map")
	tag, ok := dispatch["runnerImageTag"]
	require.True(t, ok, "dispatch.runnerImageTag must be set")
	_, isString := tag.(string)
	assert.True(t, isString, "dispatch.runnerImageTag is %T (%v), not a string. Unquoted "+
		"0.28 is a YAML float and would reach the Job as the tag \"0.28\", which does "+
		"not exist.", tag, tag)
}

// mustNested walks a nested map/list structure with mixed string keys
// and "[N]" list indices, failing the test on the first missing rung.
// Preferred over unstructured.NestedMap since we're operating on
// yaml.Unmarshal output (map[string]any, not *unstructured.Unstructured).
func mustNested(t *testing.T, root any, path ...string) map[string]any {
	t.Helper()
	cur := root
	for i, key := range path {
		if strings.HasPrefix(key, "[") && strings.HasSuffix(key, "]") {
			var idx int
			_, err := fmtscanf(strings.Trim(key, "[]"), &idx)
			if err != nil {
				t.Fatalf("bad index %q at step %d in %v", key, i, path)
			}
			list, ok := cur.([]any)
			require.Truef(t, ok, "step %d %q: expected []any, got %T (path: %v)", i, key, cur, path)
			require.Lessf(t, idx, len(list), "step %d %q: index out of range (path: %v)", i, key, path)
			cur = list[idx]
			continue
		}
		m, ok := cur.(map[string]any)
		require.Truef(t, ok, "step %d %q: expected map[string]any, got %T (path: %v)", i, key, cur, path)
		next, ok := m[key]
		require.Truef(t, ok, "step %d %q: key not found (path: %v; available keys: %v)", i, key, path, mapKeys(m))
		cur = next
	}
	m, ok := cur.(map[string]any)
	if !ok {
		// Wrap non-map leaves as a single-entry map with well-known
		// key "value" so callers can still assert on them.
		return map[string]any{"value": cur}
	}
	return m
}

func mapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// fmtscanf is a tiny sscanf wrapper.
func fmtscanf(s string, ptr *int) (int, error) {
	return fmt.Sscanf(s, "%d", ptr)
}

// The watch namespace is a fact about a cluster, not about the chart, so it is a
// value the release sets: jx-staging on the build cluster, staging on a customer.
// Rendered into the ConfigMap the pod reads its env from.
//
// proven-by: TestChart_ConfigMap_WatchNamespaceComesFromTheValue
func TestChart_ConfigMap_WatchNamespaceComesFromTheValue(t *testing.T) {
	files := renderChart(t, map[string]any{"watchNamespace": "staging"})
	docs := parseYAMLDocs(t, files["templates/configmap.yaml"])
	require.Len(t, docs, 1)
	data := mustNested(t, docs[0], "data")
	assert.Equal(t, "staging", data["WATCH_NAMESPACE"])

	defaults := parseYAMLDocs(t, renderChart(t, nil)["templates/configmap.yaml"])
	def := mustNested(t, defaults[0], "data")
	assert.Equal(t, "jx-staging", def["WATCH_NAMESPACE"], "the build cluster's namespace stays the default")
}

// When the watch namespace is not the release's own, the observer needs the same
// permissions THERE: the ReplicaSet informer lists in it and the watcher creates Arrivals
// and Jobs in it. A Role in the release namespace grants none of that, and without it the
// observer starts, lists nothing, and reports every Arrival Skipped.
//
// proven-by: TestChart_RBACIsRenderedInTheWatchNamespace
func TestChart_RBACIsRenderedInTheWatchNamespace(t *testing.T) {
	files := renderChart(t, map[string]any{"watchNamespace": "staging"})
	body, ok := files["templates/rbac-watch-namespace.yaml"]
	require.True(t, ok, "the chart must render permissions in the watch namespace when it differs from the release's")

	docs := parseYAMLDocs(t, body)
	require.Len(t, docs, 2, "a Role and its RoleBinding")
	for _, d := range docs {
		md := mustNested(t, d, "metadata")
		assert.Equal(t, "staging", md["namespace"])
	}
}

// The observer reads SERVICES_JSON and WATCH_NAMESPACE once at startup, from the ConfigMap this
// chart renders. Without a checksum on the pod template a ConfigMap edit applies and the running
// pod keeps the old map — a service added to `services` is then never tested, and its Arrival
// says Skipped with no cause named.
//
// proven-by: TestChart_DeploymentRollsWhenTheConfigChanges
func TestChart_DeploymentRollsWhenTheConfigChanges(t *testing.T) {
	body := renderChart(t, nil)["templates/deployment.yaml"]
	docs := parseYAMLDocs(t, body)
	require.Len(t, docs, 1)
	md := mustNested(t, docs[0], "spec", "template", "metadata")
	ann, _ := md["annotations"].(map[string]any)
	_, ok := ann["checksum/config"]
	require.True(t, ok, "the pod template must carry checksum/config so a ConfigMap change rolls the pod")
}

// CLUSTER_ID is this cluster's OWN name, not a choice of two. gcp and az are the build
// clusters' names; a customer's is its slug (customer17). The schema allowed only
// "", "gcp", "az", so the qa world's overlay — which sets config.cluster from
// config/cluster.yaml's `customer` — failed helm's schema validation on every customer
// cluster: the Application rendered an error and the observer never deployed there.
//
// proven-by: TestChart_Schema_ClusterAcceptsACustomerSlug
func TestChart_Schema_ClusterAcceptsACustomerSlug(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(chartRelPath, "values.schema.json"))
	require.NoError(t, err)
	var schema struct {
		Properties struct {
			Config struct {
				Properties struct {
					Cluster struct {
						Type string   `json:"type"`
						Enum []string `json:"enum"`
					} `json:"cluster"`
				} `json:"properties"`
			} `json:"config"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))
	c := schema.Properties.Config.Properties.Cluster
	assert.Equal(t, "string", c.Type)
	assert.Empty(t, c.Enum, "config.cluster must not be an enum: a cluster's name is not a choice of two")
}

// `externalSecrets` is a MAP on the build cluster (gcp/azure toggles) and a BOOLEAN in
// config/features.yaml, whose top-level keys are merged into every chart's values. A cluster
// that carries features.yaml into this chart made .Values.externalSecrets `true` and the
// tekton-git template's field access failed the render:
//
//	can't evaluate field gcp in type interface {}
//
// measured on customer17's qa world on 2026-12-29 — the Application rendered an error and the
// observer never deployed. The template reads it only when it IS a map.
//
// proven-by: TestChart_ExternalSecretsBooleanDoesNotFailTheRender
func TestChart_ExternalSecretsBooleanDoesNotFailTheRender(t *testing.T) {
	files := renderChart(t, map[string]any{"externalSecrets": true, "config": map[string]any{"cluster": "customer17"}})
	require.NotEmpty(t, files["templates/deployment.yaml"], "the chart renders with externalSecrets as a boolean")
}

// The leader Lease is in the WATCH namespace (main.go passes cfg.WatchNamespace to leader
// election), not in the release's. Without leases in the watch-namespace Role the observer
// starts, serves /health/ready 200, and can never become leader — so it records no Arrival:
//
//	leases.coordination.k8s.io "leartech-arrivals-observer-leader" is forbidden:
//	User "system:serviceaccount:qa:leartech-arrivals-observer" cannot get resource "leases"
//	in API group "coordination.k8s.io" in the namespace "staging"
//
// measured on customer17 on 2026-12-30, with the whole qa world deployed and watching nothing.
//
// proven-by: TestChart_WatchNamespaceRBACGrantsTheLeaderLease
func TestChart_WatchNamespaceRBACGrantsTheLeaderLease(t *testing.T) {
	files := renderChart(t, map[string]any{"watchNamespace": "staging"})
	body, ok := files["templates/rbac-watch-namespace.yaml"]
	require.True(t, ok)
	assert.Contains(t, body, "coordination.k8s.io", "the watch-namespace Role must grant the leader Lease")
	assert.Contains(t, body, "leases")
}

// The dispatcher runs the forensics Job (and the pack Jobs) as the ServiceAccount in the
// WATCH namespace. That ServiceAccount is a different object from the release namespace's,
// so the watch-namespace RoleBinding has to bind BOTH — measured on customer17: the forensics
// runner's first call failed with
//
//	arrivals.qa.leartech.com "demo-board-0-1-4-staging" is forbidden:
//	User "system:serviceaccount:staging:leartech-arrivals-observer" cannot get resource "arrivals"
//
// because the binding named only the release namespace's ServiceAccount.
//
// proven-by: TestChart_WatchNamespaceRoleBindingBindsTheJobsServiceAccount
func TestChart_WatchNamespaceRoleBindingBindsTheJobsServiceAccount(t *testing.T) {
	files := renderChart(t, map[string]any{"watchNamespace": "staging"})
	body, ok := files["templates/rbac-watch-namespace.yaml"]
	require.True(t, ok)
	docs := parseYAMLDocs(t, body)
	require.Len(t, docs, 2)
	subjects, ok := docs[1]["subjects"].([]any)
	require.True(t, ok)

	var namespaces []string
	for _, s := range subjects {
		m, ok := s.(map[string]any)
		if !ok {
			continue
		}
		if ns, ok := m["namespace"].(string); ok {
			namespaces = append(namespaces, ns)
		}
	}
	assert.Contains(t, namespaces, "staging", "the bind must name the watch-namespace ServiceAccount the Jobs run as")
}
