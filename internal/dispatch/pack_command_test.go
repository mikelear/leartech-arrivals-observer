package dispatch

import (
	"strings"
	"testing"
)

// A pack's command is CONFIG: the two built-ins are the two types that existed
// before, and a pack row that declares its own command overrides them. That is
// what makes a new pack type a row in qa-services.yaml rather than a case in an
// inline bash switch plus an observer release.
//
// proven-by: TestPackCommand_BuiltInsAndOverride
func TestPackCommand_BuiltInsAndOverride(t *testing.T) {
	// BOTH BUILT-INS ARE qa-pack — the same entrypoint the catalog's preview tasks call, in
	// the same image. The observer owned a copy of each command and the copies drifted from
	// the catalog's (a repo's own playwright shadowing the image's browsers was the last).
	// proven-by: TestPackCommand_BuiltInsAndOverride
	// --pack "$PWD": the runner script has already cd'd into the pack directory (and the
	// pack's directory name is not always the pack's name), so the pack is WHERE WE ARE.
	for _, tc := range []struct{ typ string }{{"end2end"}, {"end2end-ui"}} {
		got := PackCommand(Test{PackType: tc.typ})
		if !strings.Contains(got, `qa-pack run --pack "$PWD"`) {
			t.Errorf("%s built-in = %q, want qa-pack run --pack \"$PWD\"", tc.typ, got)
		}
		if !strings.Contains(got, `--url "$STAGING_URL"`) {
			t.Errorf("%s built-in = %q, want the staging url passed as --url", tc.typ, got)
		}
		if !strings.Contains(got, "--staging") {
			t.Errorf("%s built-in = %q: a staging run must say --staging, or the service's "+
				"playwright config reads mode=preview and skips its staging-only specs", tc.typ, got)
		}
	}
	if got := PackCommand(Test{PackType: "end2end-ui"}); !strings.Contains(got, "--ui") {
		t.Errorf("end2end-ui built-in = %q, want qa-pack --ui (the Playwright pack)", got)
	}
	if got := PackCommand(Test{PackType: "end2end"}); strings.Contains(got, "--ui") {
		t.Errorf("end2end built-in = %q, must not be the Playwright pack", got)
	}
	// A pack that declares its own command runs THAT, whatever its type says.
	custom := Test{PackType: "end2end", Command: "make contract-check"}
	if got := PackCommand(custom); got != "make contract-check" {
		t.Errorf("declared command = %q, want the row's own command", got)
	}
	// ABOVE all: a type with no built-in is enabled by its command alone.
	third := Test{PackType: "contract", Command: "bash contract/run.sh"}
	if got := PackCommand(third); got != "bash contract/run.sh" {
		t.Errorf("pack type contract with a declared command = %q", got)
	}
	// Whitespace-only is not a command.
	if got := PackCommand(Test{PackType: "end2end", Command: "   "}); !strings.Contains(got, "qa-pack run --pack") {
		t.Errorf("blank declared command = %q, want the built-in", got)
	}
}

// An unknown type with no declared command resolves to NOTHING — the runner
// script turns that into a ::FATAL, so an unconfigured pack still fails as a
// pack instead of silently passing.
//
// proven-by: TestPackCommand_UnknownTypeIsEmpty
func TestPackCommand_UnknownTypeIsEmpty(t *testing.T) {
	if got := PackCommand(Test{PackType: "quantum"}); got != "" {
		t.Errorf("unknown type resolved to %q, want empty", got)
	}
	if !strings.Contains(runnerScript, `TEST_PACK_TYPE=$TEST_PACK_TYPE has no built-in command`) {
		t.Error("the runner must fail loudly when the resolved command is empty")
	}
}

// The resolved command REACHES the Job as TEST_PACK_CMD, and the runner script
// runs what it is given (no per-type switch left in the script).
//
// proven-by: TestBuildJob_CarriesTheResolvedCommand
func TestBuildJob_CarriesTheResolvedCommand(t *testing.T) {
	d := &Dispatcher{cfg: Config{RunnerImage: "runner:1"}}
	job, err := d.buildJob(Args{Namespace: "staging", Service: "demo-board"},
		Test{PackName: "contract", PackType: "contract", Command: "bash contract/run.sh"}, "j")
	if err != nil {
		t.Fatalf("buildJob: %v", err)
	}
	var got string
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "TEST_PACK_CMD" {
			got = e.Value
		}
	}
	if got != "bash contract/run.sh" {
		t.Errorf("TEST_PACK_CMD = %q, want the pack's declared command", got)
	}
	if strings.Contains(runnerScript, `case "$TEST_PACK_TYPE" in`) {
		t.Error("the runner script still switches on TEST_PACK_TYPE — the command must be resolved by the controller")
	}
	if !strings.Contains(runnerScript, `bash -c "$TEST_PACK_CMD"`) {
		t.Error("the runner script must run the resolved command")
	}
}

// A pack may name its own image — for a pack whose tooling is not in the shared
// runner image. Unset means the observer's RunnerImage, exactly as before.
//
// proven-by: TestBuildJob_PackImageOverride
func TestBuildJob_PackImageOverride(t *testing.T) {
	d := &Dispatcher{cfg: Config{RunnerImage: "runner:1"}}
	base, err := d.buildJob(Args{Namespace: "staging", Service: "s"}, Test{PackName: "end2end", PackType: "end2end"}, "j")
	if err != nil {
		t.Fatalf("buildJob: %v", err)
	}
	if img := base.Spec.Template.Spec.Containers[0].Image; img != "runner:1" {
		t.Errorf("default image = %q, want the observer's RunnerImage", img)
	}
	own, err := d.buildJob(Args{Namespace: "staging", Service: "s"},
		Test{PackName: "load", PackType: "load", Command: "k6 run load.js", Image: "qa/load:2"}, "j")
	if err != nil {
		t.Fatalf("buildJob: %v", err)
	}
	if img := own.Spec.Template.Spec.Containers[0].Image; img != "qa/load:2" {
		t.Errorf("pack image = %q, want the pack's own image", img)
	}
}
