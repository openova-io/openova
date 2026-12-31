// tenant_console_follow.go — NET-628 (ADR-0050, point 12). The console Gateway
// of a region moves when its firewall is switched on or off, and the firewall
// object of a region can be made again without the names of the Organizations.
// The Gateway watch (organization_watches.go) sees the controller's own cluster
// only, nothing watches the firewall object, and an Organization that is Ready
// has no next pass by itself. Without this loop its hosts in another region stay
// dark, or stay reachable past the firewall, until something else changes.
//
// It is level-triggered and per region, not per Organization: a read of the
// Gateway, and where that stands behind a firewall a read of the object. It
// writes only what differs.
package controller

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

// followConsoleGateways brings the Organizations' listeners and the names on
// the firewall in line with the console Gateway of every region that can be
// reached. A region that fails is logged and tried again; it holds up no other.
func (r *Reconciler) followConsoleGateways(ctx context.Context) {
	if r.consoleGatewayName() != consoleGatewayDefaultName || r.consoleGatewayNamespace() != consoleGatewayDefaultNamespace {
		return // a Sovereign without a console Gateway of its own
	}
	for _, tgt := range r.consoleRegionTargets(ctx).Targets {
		moved, err := r.moveGatewayListeners(ctx, tgt.Client)
		if err != nil {
			r.Log.Error(err, "move the Organizations' listeners with the console Gateway", "region", tgt.Region)
			continue
		}
		named, _, err := r.ensureConsoleFront(ctx, tgt.Client)
		if err != nil {
			r.Log.Error(err, "name the Organizations on the firewall of the console Gateway", "region", tgt.Region)
			continue
		}
		if moved || named {
			r.Log.Info("the Organizations' hosts follow the console Gateway", "region", tgt.Region, "listenersMoved", moved, "firewallNamed", named)
		}
	}
}

// moveGatewayListeners is moveOrganizationListeners on one region's live
// Gateway. A concurrent writer gives a conflict, and the next round reads again.
func (r *Reconciler) moveGatewayListeners(ctx context.Context, c client.Client) (bool, error) {
	gw := unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	key := client.ObjectKey{Namespace: r.consoleGatewayNamespace(), Name: r.consoleGatewayName()}
	if err := c.Get(ctx, key, &gw); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get Gateway %s: %w", key, err)
	}
	listeners, _, err := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	if err != nil {
		return false, fmt.Errorf("read Gateway %s listeners: %w", key, err)
	}
	if !moveOrganizationListeners(listeners) {
		return false, nil
	}
	if err := unstructured.SetNestedSlice(gw.Object, listeners, "spec", "listeners"); err != nil {
		return false, fmt.Errorf("set Gateway %s listeners: %w", key, err)
	}
	if err := c.Update(ctx, &gw); err != nil {
		return false, fmt.Errorf("update Gateway %s: %w", key, err)
	}
	return true, nil
}
