package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// defaultMaxConcurrentTesting is how many Arrivals may be in Testing at once in
// one namespace when no cap is configured.
const defaultMaxConcurrentTesting = 2

// dispatchGate decides whether an Arrival in Pending may dispatch its packs now.
// It returns "" when dispatch may proceed, otherwise the reason it is deferred.
//
// Two conditions defer a dispatch, both about what the OTHER deployments in the
// namespace are doing at this moment:
//
//   - a peer Deployment is mid-rollout. A pack that probes a peer (the fleet
//     packs do) then fails through no fault of the service under test. This is
//     a better gate than a fixed sleep: it reads the real state.
//   - the namespace already has MaxConcurrentTesting Arrivals in Testing. Each
//     Arrival is one Job per pack, and a fleet rollout would otherwise start
//     every one at once — node pressure, pods Pending, a pack that times out
//     and an Arrival marked Failed for a service that is fine.
//
// A deferral is bounded: past MaxDeferral the Arrival dispatches regardless.
//
// proven-by: TestDispatchGate_DefersWhileAPeerDeploymentIsMidRollout
func (c *Controller) dispatchGate(ctx context.Context, u *unstructured.Unstructured) string {
	name := u.GetName()

	created := u.GetCreationTimestamp()
	if c.cfg.MaxDeferral > 0 && !created.IsZero() && time.Since(created.Time) > c.cfg.MaxDeferral {
		return ""
	}

	if c.cfg.PeerRolloutGate {
		if dep := c.peerMidRollout(ctx, u); dep != "" {
			return fmt.Sprintf("peer deployment %s is mid-rollout", dep)
		}
	}

	limit := c.cfg.MaxConcurrentTesting
	if limit <= 0 {
		limit = defaultMaxConcurrentTesting
	}
	testing, err := c.countTesting(ctx, name)
	if err != nil {
		log.Warn().Err(err).Str("arrival", name).Msg("dispatch gate: list arrivals failed; proceeding")
		return ""
	}
	if testing >= limit {
		return fmt.Sprintf("%d Arrival(s) already Testing (cap %d)", testing, limit)
	}
	return ""
}

// peerMidRollout returns the name of a Deployment in the namespace that is not
// rolled out, other than this Arrival's own service. Empty when every peer is
// settled.
func (c *Controller) peerMidRollout(ctx context.Context, u *unstructured.Unstructured) string {
	service, _, _ := unstructured.NestedString(u.Object, "spec", "service")
	deps, err := c.dynamic.Resource(deploymentGVR).Namespace(c.cfg.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		// A read failure does not hold the Arrival; its own rollout wait still
		// runs before dispatch.
		log.Warn().Err(err).Str("arrival", u.GetName()).Msg("peer rollout gate: list deployments failed; proceeding")
		return ""
	}
	for i := range deps.Items {
		d := &deps.Items[i]
		if d.GetName() == service {
			continue
		}
		if !isDeploymentRolledOut(d) {
			return d.GetName()
		}
	}
	return ""
}

// countTesting counts the Arrivals in the namespace that are in Testing, other
// than the one named except.
func (c *Controller) countTesting(ctx context.Context, except string) (int, error) {
	list, err := c.dynamic.Resource(arrivalGVR).Namespace(c.cfg.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range list.Items {
		it := &list.Items[i]
		if it.GetName() == except {
			continue
		}
		phase, _, _ := unstructured.NestedString(it.Object, "status", "phase")
		if phase == PhaseTesting {
			n++
		}
	}
	return n, nil
}
