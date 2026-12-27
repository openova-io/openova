package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/openova-io/openova/core/services/shared/tokenreview"
)

// The end of the upgrade's grace on the internal routes. Billing of a release
// that had no token for them keeps calling until its last Pod is gone. Which
// Pods exist is read at the call: the Deployment only says what is wanted, and
// its status leaves out a Pod that is terminating and still finishes an order.

// How a billing Pod is found, and what one that sends its token carries. The
// chart renders all three in org-services/billing.yaml;
// products/catalyst/chart/tests/organizations-tokenreview-rbac.sh holds them equal.
const (
	billingPodNamespace = "org-services"
	billingPodLabel     = "app=org-billing"
	billingTokenVolume  = "organizations-token"
)

// billingPodsURL lists the billing Pods that have not finished. A finished Pod
// (evicted, for example) stays as an object and calls nobody.
var billingPodsURL = "https://kubernetes.default.svc/api/v1/namespaces/" + billingPodNamespace + "/pods?" + url.Values{
	"labelSelector": {billingPodLabel},
	"fieldSelector": {"status.phase!=Succeeded,status.phase!=Failed"},
}.Encode()

// CheckInternalCallersWith wires both halves of the internal routes' caller
// check to the cluster's API: the review of a token, and the reading of the
// billing Pods that decides about a call without one.
func (h *Handler) CheckInternalCallersWith(api *tokenreview.KubeTokenReviewer) {
	h.InternalReviewer = api
	h.OlderBillingRuns = func(ctx context.Context) (bool, error) {
		return olderBillingRuns(ctx, api.Client, api.TokenFile)
	}
}

// olderBillingRuns reports whether a billing Pod without the token volume
// still exists. tokenFile is the pod's own token, read at every call because
// it rotates.
func olderBillingRuns(ctx context.Context, client *http.Client, tokenFile string) (bool, error) {
	own, err := os.ReadFile(tokenFile) //nolint:gosec // G304: the token file the kubelet mounts into the Pod
	if err != nil {
		return false, fmt.Errorf("billing pods: read pod token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, billingPodsURL, nil)
	if err != nil {
		return false, fmt.Errorf("billing pods: request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(own)))
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("billing pods: call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("billing pods: API server answered %d", resp.StatusCode)
	}
	var pods struct {
		Items []struct {
			Spec struct {
				Volumes []struct {
					Name string `json:"name"`
				} `json:"volumes"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&pods); err != nil {
		return false, fmt.Errorf("billing pods: decode answer: %w", err)
	}
	for _, pod := range pods.Items {
		sendsToken := false
		for _, v := range pod.Spec.Volumes {
			sendsToken = sendsToken || v.Name == billingTokenVolume
		}
		if !sendsToken {
			return true, nil
		}
	}
	return false, nil
}
