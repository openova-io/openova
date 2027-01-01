// tenant_console_follow.go — NET-628 (ADR-0050, point 12). The console Gateway
// of a region moves when its firewall is switched on or off, and the firewall
// object of a region can be made again without the names of the Organizations.
// The Gateway watch (organization_watches.go) sees the controller's own cluster
// only, nothing watches the firewall object, and an Organization that is Ready
// has no next pass by itself. Without this loop its hosts in another region stay
// dark, or stay reachable past the firewall, until something else changes.
//
// It is level-triggered and per region, not per Organization: a read of the
// Gateway and of the firewall object. It writes only what differs, and it moves
// no listener itself: the names go on the front first, and the one move of
// tenant_console_move.go decides whether the front carries them yet.
package controller

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

const consoleFollowInterval = time.Minute

// addConsoleFollower runs the loop on the leader, as the reconciler itself.
func (r *Reconciler) addConsoleFollower(mgr ctrl.Manager) error {
	run := manager.RunnableFunc(func(ctx context.Context) error {
		wait.JitterUntilWithContext(ctx, r.followConsoleGateways, consoleFollowInterval, 0.1, true)
		return nil
	})
	if err := mgr.Add(run); err != nil {
		return fmt.Errorf("run the follower of the console Gateways: %w", err)
	}
	return nil
}

// followConsoleGateways brings the names on the firewall and the
// Organizations' listeners in line with the console Gateway of every region that can be
// reached. A region that fails is logged and tried again; it holds up no other.
func (r *Reconciler) followConsoleGateways(ctx context.Context) {
	if r.consoleGatewayName() != consoleGatewayDefaultName || r.consoleGatewayNamespace() != consoleGatewayDefaultNamespace {
		return // a Sovereign without a console Gateway of its own
	}
	for _, tgt := range r.consoleRegionTargets(ctx).Targets {
		named, _, err := r.ensureConsoleFront(ctx, tgt.Client)
		if err != nil {
			r.Log.Error(err, "name the Organizations on the firewall of the console Gateway", "region", tgt.Region)
			continue
		}
		if named {
			r.Log.Info("the firewall of the console Gateway names the Organizations' hosts", "region", tgt.Region)
		}
		if _, _, err := r.moveOrganizationListeners(ctx, tgt.Client); err != nil {
			r.Log.Error(err, "move the Organizations' listeners with the console Gateway", "region", tgt.Region)
		}
	}
}
