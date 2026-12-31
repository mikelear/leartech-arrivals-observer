package dispatch

import (
	"strings"
	"testing"
)

// TestRunnerScript_EmitsStructuredLogAndUploadsLogsJsonl asserts the
// pack-runner script emits the durability primitives the initiative
// requires:
//
//	log_json — JSON emitter with time/level/event/service/pack/msg
//	tee -a "$LOG_PATH" — every echo also lands in the local log file
//	logs.jsonl upload beside results.json in the result-store bucket
//
// These live inside a bash string constant so any refactor drops one
// silently. Pin them here.
func TestRunnerScript_EmitsStructuredLogAndUploadsLogsJsonl(t *testing.T) {
	required := []string{
		// The JSON-log helper function name.
		"log_json() {",
		// The path used in-container to accumulate the log.
		"LOG_PATH=/tmp/logs.jsonl",
		// The runner-start structured event.
		`log_json info pack_runner_start`,
		// The runner-done event, emitted before the upload so the log
		// captures its own finalisation record.
		`log_json info pack_runner_done`,
		// The exec redirection that captures the rest of the script.
		`exec > >(tee -a "$LOG_PATH") 2>&1`,
		// The upload path that mirrors results.json' shape.
		`gsutil cp "$LOG_PATH" "${DEST_PREFIX}/logs.jsonl"`,
	}
	for _, sub := range required {
		if !strings.Contains(runnerScript, sub) {
			t.Errorf("runnerScript missing required piece %q", sub)
		}
	}
}

// TestRunnerScript_LogJsonHelperStampsFullFieldSet — the emitted JSON
// must include every field the observer's Loki pivot relies on:
// time/level/event/service/version/pack/arrival/cluster/msg.
// Regression-guard against a partial rename that would break the
// Loki `| json | arrival="…" | event=~"pack_.*"` query.
func TestRunnerScript_LogJsonHelperStampsFullFieldSet(t *testing.T) {
	required := []string{
		`"time":"%s"`,
		`"level":"%s"`,
		`"event":"%s"`,
		`"service":"%s"`,
		`"version":"%s"`,
		`"pack":"%s"`,
		`"arrival":"%s"`,
		`"cluster":"%s"`,
		`"msg":"%s"`,
	}
	for _, field := range required {
		if !strings.Contains(runnerScript, field) {
			t.Errorf("runnerScript log_json missing field placeholder %q — Loki query would break", field)
		}
	}
}

// A PACK'S run.sh IS RUN WITH bash, so it does NOT need the executable bit — and a repository
// scaffolded through a forge API has every file at mode 100644: measured on customer17's
// demo-board and demo-rates on 2026-12-30, both `::FATAL no executable run.sh in end2end` while
// the template's own copies are 100755. The check asks for existence.
//
// proven-by: TestRunnerScript_RunsAPackWhoseRunShIsNotExecutable
func TestRunnerScript_RunsAPackWhoseRunShIsNotExecutable(t *testing.T) {
	// The check lives in the BUILT-IN end2end command (dispatch.packCommands):
	// the runner script no longer has a per-type switch — the controller
	// resolves the command and the script runs what it is handed.
	if strings.Contains(packCommands["end2end"], "[ -x run.sh ]") {
		t.Error("the end2end command refuses a pack whose run.sh lacks the executable bit, though it runs it with bash")
	}
	if !strings.Contains(packCommands["end2end"], "[ -f run.sh ]") {
		t.Error("the end2end command must ask whether run.sh exists")
	}
	for _, cmd := range packCommands {
		if strings.Contains(cmd, "[ -x ") {
			t.Error("a built-in pack command requires an executable bit it does not need (bash runs it)")
		}
	}
}

// A pack Job runs as the KSA the observer names, so on a customer that KSA is the one
// Workload-Identity bound to the GSA that writes this project's own test-artifacts
// bucket. Without it the Job runs as the namespace default, which no binding names.
//
// proven-by: TestBuildJob_RunnerRunsAsTheConfiguredServiceAccount
func TestBuildJob_RunnerRunsAsTheConfiguredServiceAccount(t *testing.T) {
	d := &Dispatcher{cfg: Config{RunnerImage: "x:1", RunnerServiceAccount: "leartech-arrivals-observer"}}
	job, err := d.buildJob(Args{Namespace: "staging", Service: "demo-board"}, Test{PackName: "end2end", PackType: "end2end"}, "j")
	if err != nil {
		t.Fatalf("buildJob: %v", err)
	}
	if got := job.Spec.Template.Spec.ServiceAccountName; got != "leartech-arrivals-observer" {
		t.Errorf("pack Job ServiceAccountName = %q", got)
	}
}
