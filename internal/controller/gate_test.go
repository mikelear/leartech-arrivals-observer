package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A pack that probes a peer must not run while the peer is mid-rollout: the
// check would fail for a reason that is not the service under test.
//
// proven-by: TestDispatchGate_DefersWhileAPeerDeploymentIsMidRollout
func TestDispatchGate_DefersWhileAPeerDeploymentIsMidRollout(t *testing.T) {
	arr := newArrival("demo-board-0-0-1-jx-staging", "demo-board", "0.0.1", PhasePending,
		[]map[string]any{{"name": "end2end", "type": "end2end"}})
	own := buildDeploy("demo-board", "jx-staging", 2, 1, 2, 1, 1, 0)
	peer := buildDeploy("demo-rates", "jx-staging", 2, 1, 2, 1, 0, 1) // unavailable
	c := newTestController(t, arr, own, peer)
	c.cfg.PeerRolloutGate = true

	if reason := c.dispatchGate(context.Background(), arr); reason == "" {
		t.Fatal("gate let the Arrival dispatch while its peer was mid-rollout")
	}
}

// Once every peer is rolled out the gate opens again.
//
// proven-by: TestDispatchGate_OpensWhenThePeersSettle
func TestDispatchGate_OpensWhenThePeersSettle(t *testing.T) {
	arr := newArrival("demo-board-0-0-1-jx-staging", "demo-board", "0.0.1", PhasePending,
		[]map[string]any{{"name": "end2end", "type": "end2end"}})
	own := buildDeploy("demo-board", "jx-staging", 2, 1, 2, 1, 1, 0)
	peer := buildDeploy("demo-rates", "jx-staging", 2, 1, 2, 1, 1, 0)
	c := newTestController(t, arr, own, peer)
	c.cfg.PeerRolloutGate = true

	if reason := c.dispatchGate(context.Background(), arr); reason != "" {
		t.Fatalf("gate deferred a settled namespace: %s", reason)
	}
}

// The Arrival's OWN Deployment is waited on by handlePending; the gate is about
// the peers, so an Arrival is not deferred by its own service's rollout.
//
// proven-by: TestDispatchGate_IgnoresTheArrivalsOwnDeployment
func TestDispatchGate_IgnoresTheArrivalsOwnDeployment(t *testing.T) {
	arr := newArrival("demo-board-0-0-1-jx-staging", "demo-board", "0.0.1", PhasePending,
		[]map[string]any{{"name": "end2end", "type": "end2end"}})
	own := buildDeploy("demo-board", "jx-staging", 2, 1, 2, 1, 0, 1) // own service mid-rollout
	c := newTestController(t, arr, own)
	c.cfg.PeerRolloutGate = true

	if reason := c.dispatchGate(context.Background(), arr); reason != "" {
		t.Fatalf("gate deferred on the Arrival's own Deployment: %s", reason)
	}
}

// With MaxConcurrentTesting Arrivals already Testing the next one waits: every
// Arrival is one Job per pack, and a fleet rollout would start them all.
//
// proven-by: TestDispatchGate_DefersAtTheConcurrentTestingCap
func TestDispatchGate_DefersAtTheConcurrentTestingCap(t *testing.T) {
	a1 := newArrival("a-0-0-1", "a", "0.0.1", PhaseTesting, []map[string]any{{"name": "end2end", "type": "end2end"}})
	a2 := newArrival("b-0-0-1", "b", "0.0.1", PhaseTesting, []map[string]any{{"name": "end2end", "type": "end2end"}})
	next := newArrival("c-0-0-1", "c", "0.0.1", PhasePending, []map[string]any{{"name": "end2end", "type": "end2end"}})
	c := newTestController(t, a1, a2, next)
	c.cfg.MaxConcurrentTesting = 2

	if reason := c.dispatchGate(context.Background(), next); reason == "" {
		t.Fatal("gate let a third Arrival dispatch into a namespace already at the cap")
	}
}

// A terminal Arrival does not count against the cap: its slots are free.
//
// proven-by: TestDispatchGate_CountsOnlyTestingArrivals
func TestDispatchGate_CountsOnlyTestingArrivals(t *testing.T) {
	done := newArrival("a-0-0-1", "a", "0.0.1", PhaseFailed, []map[string]any{{"name": "end2end", "type": "end2end"}})
	next := newArrival("b-0-0-1", "b", "0.0.1", PhasePending, []map[string]any{{"name": "end2end", "type": "end2end"}})
	c := newTestController(t, done, next)
	c.cfg.MaxConcurrentTesting = 1

	if reason := c.dispatchGate(context.Background(), next); reason != "" {
		t.Fatalf("a terminal Arrival counted against the cap: %s", reason)
	}
}

// A deployment that never settles must not park every other Arrival behind it:
// past MaxDeferral the Arrival dispatches anyway.
//
// proven-by: TestDispatchGate_StopsDeferringAfterMaxDeferral
func TestDispatchGate_StopsDeferringAfterMaxDeferral(t *testing.T) {
	arr := newArrival("demo-board-0-0-1-jx-staging", "demo-board", "0.0.1", PhasePending,
		[]map[string]any{{"name": "end2end", "type": "end2end"}})
	arr.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-20 * time.Minute)))
	peer := buildDeploy("demo-rates", "jx-staging", 2, 1, 2, 1, 0, 1)
	c := newTestController(t, arr, peer)
	c.cfg.PeerRolloutGate = true
	c.cfg.MaxDeferral = 10 * time.Minute

	if reason := c.dispatchGate(context.Background(), arr); reason != "" {
		t.Fatalf("gate deferred past MaxDeferral: %s", reason)
	}
}

// A deferred Arrival stays Pending and dispatches nothing: the gate returns
// before the in-flight guard is set, so the next reconcile retries it.
//
// proven-by: TestHandlePending_DeferredArrivalStaysPending
func TestHandlePending_DeferredArrivalStaysPending(t *testing.T) {
	arr := newArrival("demo-board-0-0-1-jx-staging", "demo-board", "0.0.1", PhasePending,
		[]map[string]any{{"name": "end2end", "type": "end2end"}})
	peer := buildDeploy("demo-rates", "jx-staging", 2, 1, 2, 1, 0, 1)
	c := newTestController(t, arr, peer)
	c.cfg.PeerRolloutGate = true

	c.handlePending(context.Background(), arr)

	if got := phaseAfterHandlePending(t, c, arr.GetName()); got != PhasePending {
		t.Fatalf("phase = %q, want %q (deferred, not dispatched)", got, PhasePending)
	}
	c.mu.Lock()
	_, tracked := c.inFlight[arr.GetName()]
	c.mu.Unlock()
	if tracked {
		t.Fatal("a deferred Arrival was recorded as in-flight, so no later reconcile could dispatch it")
	}
}

// phaseAfterHandlePending reads an Arrival's phase back from the fake client.
func phaseAfterHandlePending(t *testing.T, c *Controller, name string) string {
	t.Helper()
	got, err := c.dynamic.Resource(arrivalGVR).Namespace("jx-staging").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get arrival %s: %v", name, err)
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
	return phase
}
