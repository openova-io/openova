package accessintent

// holds.go — the hold of a reviewed session (ACC-204). When the session
// reconciler or the review service decides "hold" for a finding, it ends the
// session and sends catalyst.access.session_finding.v1 with action "hold";
// catalyst-api then suspends every grant of the session's subject in the
// session's namespace that has not ended, in one commit, Via event, with the
// reason review:<rule id>. A suspended grant opens no session until another
// approver resumes it (the approval-forced mark stays).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// HoldSubject is the subject of a session's finding (contract C3); the
// producer is the access controller.
const HoldSubject = "catalyst.access.session_finding.v1"

// HoldDurable is the durable consumer of HoldSubject on the stream CATALYST_ORG.
const HoldDurable = "catalyst-api-access-hold"

// holdEvent is the part of HoldSubject's data a hold reads.
type holdEvent struct {
	Namespace string `json:"namespace"`
	Session   string `json:"session"`
	Subject   string `json:"subject"`
	Finding   struct {
		ID     string `json:"id"`
		RuleID string `json:"ruleId"`
		Action string `json:"action"`
	} `json:"finding"`
}

// HandleHoldEvent applies one delivery of HoldSubject. It reports whether the
// delivery is acknowledged: true when it is done or is no hold, false when it
// is delivered again (the intent library or the cache is not ready, or the
// commit failed).
func (rt *Routes) HandleHoldEvent(ctx context.Context, body []byte, log *slog.Logger) bool {
	ce, err := natsbus.DecodeCloudEvent(body)
	var ev holdEvent
	if err == nil && ce.Type != "io.openova."+HoldSubject {
		err = fmt.Errorf("type %q is not io.openova.%s", ce.Type, HoldSubject)
	}
	if err == nil {
		err = json.Unmarshal(ce.Data, &ev)
	}
	if err == nil && ev.Finding.Action == "hold" && (ev.Namespace == "" || ev.Subject == "" || ev.Finding.RuleID == "") {
		err = errors.New("a hold names no namespace, subject or rule")
	}
	if err != nil {
		log.Error("access hold: event refused; acknowledged without a commit", "event", ce.ID, "err", err)
		return true
	}
	if ev.Finding.Action != "hold" {
		return true
	}
	n, err := rt.hold(ctx, ev)
	if err != nil {
		log.Warn("access hold: grants not suspended; the event is delivered again", "event", ce.ID, "session", ev.Namespace+"/"+ev.Session, "err", err)
		return false
	}
	log.Info("access hold: grants suspended", "event", ce.ID, "session", ev.Namespace+"/"+ev.Session, "subject", ev.Subject, "rule", ev.Finding.RuleID, "grants", n)
	return true
}

// hold suspends, in one commit, the grants of ev's subject in ev's namespace
// that are neither suspended nor ended; it returns how many it suspended.
func (rt *Routes) hold(ctx context.Context, ev holdEvent) (int, error) {
	if rt.Deps == nil || rt.List == nil {
		return 0, errors.New("the access routes are not configured")
	}
	d, err := rt.Deps()
	if err != nil {
		return 0, err
	}
	if rt.Synced != nil && !rt.Synced(d.ClusterID, k8scache.KindAccessGrant) {
		return 0, errors.New("the cache has not listed the grants yet")
	}
	reason := summary("review:" + ev.Finding.RuleID)
	for try := 0; ; try++ {
		items, err := rt.List(d.ClusterID, k8scache.KindAccessGrant)
		if err != nil {
			return 0, err
		}
		var objs []*unstructured.Unstructured
		for _, o := range items {
			var g accessv1.AccessGrant
			if o.GetNamespace() != ev.Namespace || typed(o, &g) != nil || !holdable(&g, ev.Subject, rt.now()) {
				continue
			}
			f, err := readFile(ctx, d, kindGrant, pluralGrants, o.GetNamespace(), o.GetName())
			if err != nil {
				return 0, fmt.Errorf("grant %s/%s: %w", o.GetNamespace(), o.GetName(), err)
			}
			var fg accessv1.AccessGrant
			if typed(f.obj, &fg) != nil || !holdable(&fg, ev.Subject, rt.now()) {
				continue
			}
			if err := suspendObject(f.obj, reason); err != nil {
				return 0, err
			}
			objs = append(objs, f.obj)
		}
		if len(objs) == 0 {
			return 0, nil
		}
		_, err = intent.Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, objs, nil, filePath(d.FQDN),
			summary(fmt.Sprintf("Hold %d access grants of %s in %s", len(objs), ev.Subject, ev.Namespace)),
			gitwrite.Identity{}, gitwrite.ViaEvent, "", map[string]string{"Session": ev.Namespace + "/" + ev.Session})
		if gitwrite.IsConflict(err) && try < 1 {
			continue
		}
		return len(objs), err
	}
}

// holdable reports whether a hold suspends grant g of subject at now.
func holdable(g *accessv1.AccessGrant, subject string, now time.Time) bool {
	return strings.EqualFold(g.Spec.Subject.Email, subject) && !g.Spec.Suspended && now.Before(g.Spec.Window.NotAfter.Time)
}

// suspendObject makes the change of the suspend route on obj.
func suspendObject(obj *unstructured.Unstructured, reason string) error {
	unstructured.RemoveNestedField(obj.Object, "spec", "approvals")
	if err := unstructured.SetNestedField(obj.Object, true, "spec", "suspended"); err != nil {
		return err
	}
	if err := unstructured.SetNestedField(obj.Object, "true", "metadata", "annotations", accessv1.AnnotationApprovalForced); err != nil {
		return err
	}
	return unstructured.SetNestedField(obj.Object, reason, "spec", "suspendReason")
}

// ConsumeHolds binds the durable pull consumer HoldDurable of HoldSubject on
// the stream CATALYST_ORG and hands its messages to HandleHoldEvent one at a
// time until ctx ends; a message it does not acknowledge is delivered again
// after retry. It returns ctx's error or the error that ended the consumer.
func (rt *Routes) ConsumeHolds(ctx context.Context, js jetstream.JetStream, log *slog.Logger, retry time.Duration) error {
	cons, err := js.CreateOrUpdateConsumer(ctx, natsbus.StreamCatalystOrg, jetstream.ConsumerConfig{
		Durable: HoldDurable, FilterSubject: HoldSubject, AckPolicy: jetstream.AckExplicitPolicy,
		AckWait: 2 * time.Minute, MaxDeliver: -1, MaxAckPending: 1,
	})
	if err != nil {
		return fmt.Errorf("consumer %s on %s: %w", HoldDurable, natsbus.StreamCatalystOrg, err)
	}
	for ctx.Err() == nil {
		batch, err := cons.Fetch(1, jetstream.FetchMaxWait(5*time.Second))
		if err != nil {
			return err
		}
		for m := range batch.Messages() {
			if rt.HandleHoldEvent(ctx, m.Data(), log) {
				err = m.Ack()
			} else {
				err = m.NakWithDelay(retry)
			}
			if err != nil {
				log.Warn("access hold: answer to the event failed; it is delivered again", "err", err)
			}
		}
		if err := batch.Error(); err != nil && !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	return ctx.Err()
}
