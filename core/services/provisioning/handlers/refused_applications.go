// refused_applications.go — an Application of an order that can never be
// installed ends with its reason, instead of the order coming again for ever.
//
// catalyst-api answers 200 or 201 when every initial Application of an
// Organization is committed or refused for good. A refusal is for good when
// the same request can never succeed: the Blueprint does not allow a placement
// this Sovereign can give it. Each one becomes a failed Job of the
// Organization, which the Jobs page shows to the customer and the operator,
// and the event provision.app_failed. The rest of the Organization completes.
package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// refusedApplication is one Application catalyst-api refused for good.
type refusedApplication struct {
	Name   string // the Application, e.g. stalwart-tenant
	Reason string // catalyst-api's code and sentence
}

// refusedApplications reads applications.refused of catalyst-api's answer.
func refusedApplications(answer map[string]any) []refusedApplication {
	apps, _ := answer["applications"].(map[string]any)
	rows, _ := apps["refused"].([]any)
	out := make([]refusedApplication, 0, len(rows))
	for _, row := range rows {
		m, _ := row.(map[string]any)
		name, _ := m["name"].(string)
		reason, _ := m["reason"].(string)
		if name != "" {
			out = append(out, refusedApplication{Name: name, Reason: reason})
		}
	}
	return out
}

// productOfApplication is the product of the catalogue an Application stands
// for, the reverse of applicationOfProduct; the Application's own name when no
// product names it.
func productOfApplication(application string) string {
	for product, app := range applicationOfProduct {
		if app == application {
			return product
		}
	}
	return application
}

// refusedJobKey names the one Job of a refused product of an order: a second
// delivery of the order finds it and records nothing twice. Its beginning keeps
// the Job from being removed by age (store.ForgetJobs).
func refusedJobKey(tenantID, product string) string {
	return store.RefusedJobPrefix + tenantID + "-" + product
}

// refusedSentence tells the customer what happened, in plain words.
func refusedSentence(appName string) string {
	return fmt.Sprintf("%s cannot be installed on this platform as it is offered today. "+
		"The rest of your order goes on without it; ordering again does not change this.", appName)
}

// recordRefusedApplications records each Application refused for good as a
// failed Job and publishes provision.app_failed for it. An error means the
// record could not be written: the caller naks, and the order comes again.
func (h *Handler) recordRefusedApplications(ctx context.Context, data tenantCreatedPayload, answer map[string]any) error {
	refused := refusedApplications(answer)
	if len(refused) == 0 {
		return nil
	}
	ids := map[string]string{}
	catalog, _ := h.fetchCatalogApps(ctx)
	for _, a := range catalog {
		ids[a.Slug] = a.ID
	}
	for _, r := range refused {
		product := productOfApplication(r.Name)
		slog.Error("tenant.created consumer: an Application of the order is refused for good — it is not sent again",
			"slug", data.Slug, "tenant_id", data.ID, "order_id", data.OrderID, "application", r.Name, "reason", r.Reason)
		job := h.newInstallJob(ctx, appChangeData{
			TenantID: data.ID, TenantSlug: strings.TrimSpace(data.Slug), AppSlug: product, AppID: ids[product],
			IdempotencyKey: refusedJobKey(data.ID, product),
		})
		sentence := refusedSentence(job.AppName)
		// The reason is for the operator; the Blueprint is named by the
		// product's name, as the page names it.
		reason := customerFacingMessage(strings.ReplaceAll(r.Reason, "bp-"+r.Name, job.AppName))
		now := time.Now().UTC()
		job.Status = "failed"
		job.Progress = 100
		job.CreatedAt, job.UpdatedAt = now, now
		job.Steps[0].Status = "failed"
		job.Steps[0].Message = sentence + " Reason: " + reason
		job.Steps[0].StartedAt, job.Steps[0].DoneAt = now, now
		deployIDs := []string{}
		if job.AppID != "" {
			deployIDs = append(deployIDs, job.AppID)
		}
		job.ID = uuid.New().String()
		event, err := events.NewEvent("provision.app_failed", "provisioning", data.ID, map[string]any{
			"app_slug":   product,
			"app_id":     job.AppID,
			"deploy_ids": deployIDs,
			"action":     "install",
			"error":      sentence,
		})
		// The Job is created with its event: a later delivery of the order that
		// finds the Job needs not announce it.
		end, err := newAnnouncement(data.ID, event, err, func(ctx context.Context, out store.Outgoing) error {
			job.Outgoing = &out
			return h.jobs().CreateJobIfAbsent(ctx, job)
		})
		if err != nil {
			return err
		}
		err = h.record(ctx, end)
		if errors.Is(err, store.ErrJobExists) {
			continue // recorded by an earlier delivery of the same order
		}
		if err != nil {
			return fmt.Errorf("record the refused Application %s of %s: %w", r.Name, data.Slug, err)
		}
		h.send(ctx, data.ID)
	}
	return nil
}

// refusedAtSignup reports whether the product was refused for good when the
// Organization was created, with the sentence for the customer.
func (h *Handler) refusedAtSignup(ctx context.Context, tenantID, product string) (string, bool) {
	job, err := h.jobs().GetJobByIdempotencyKey(ctx, refusedJobKey(tenantID, product))
	if err != nil {
		slog.Warn("cannot read whether the product was refused at sign-up", "tenant_id", tenantID, "app", product, "error", err)
		return "", false
	}
	if job == nil {
		return "", false
	}
	return refusedSentence(job.AppName), true
}

// waitForOrderedApp waits for one app of an order. refused is the sentence of
// a product that was refused for good: it never becomes ready, and it does not
// fail the rest of the order. The refusal is read again after a failed wait,
// because the Organization's create and this wait run beside each other.
func (h *Handler) waitForOrderedApp(ctx context.Context, tenantID, hostNS, product string, timeout time.Duration) (refused string, err error) {
	if sentence, ok := h.refusedAtSignup(ctx, tenantID, product); ok {
		return sentence, nil
	}
	if err := h.waitForVclusterApp(ctx, hostNS, product, timeout); err != nil {
		if sentence, ok := h.refusedAtSignup(ctx, tenantID, product); ok {
			return sentence, nil
		}
		return "", err
	}
	return "", nil
}
