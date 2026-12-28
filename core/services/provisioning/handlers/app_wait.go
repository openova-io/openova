// app_wait.go — the wait for the workload of one ordered product, and what the
// customer reads while it waits for the Organization's sign-in.
package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"
)

const (
	// appReadyTimeout bounds the install of one product, counted from the
	// moment nothing holds it back.
	appReadyTimeout = 10 * time.Minute
	// signInTimeout bounds the time a product waits for the Organization's
	// sign-in before its own install starts: the 15 minutes the sign-in's
	// release has, and room for its first pass. The sentence is written again
	// every appReadyTimeout/2 of it, so the order never looks abandoned
	// (staleProvisionTimeout).
	signInTimeout = 20 * time.Minute
	appPollEvery  = 10 * time.Second

	// The reason the application controller writes while it holds the first
	// install back (core/controllers/application, ReasonPreparingSignIn).
	reasonPreparingSignIn = "PreparingSignIn"

	// preparingSignInSentence is what the customer reads meanwhile.
	preparingSignInSentence = "Preparing sign-in for your Organization. The app installs by itself as soon as sign-in is ready."
)

// appWait is one wait. get reads the Kubernetes API; say, when set, is told the
// sentence the step shows: preparingSignInSentence while the product waits for
// the sign-in, "" when its own install starts.
type appWait struct {
	get       func(path string) ([]byte, error)
	say       func(sentence string)
	ready     time.Duration
	signIn    time.Duration
	pollEvery time.Duration
}

// waitForVclusterApp waits until the workload pod of the product's Application
// (orgAppPodMatches) is Running and Ready in the Organization's host
// namespace, or the time passes.
func (h *Handler) waitForVclusterApp(ctx context.Context, namespace, product string, timeout time.Duration, say func(string)) error {
	return appWait{get: h.k8sGet, say: say, ready: timeout, signIn: signInTimeout, pollEvery: appPollEvery}.
		run(ctx, namespace, product)
}

// run polls. The time a product waits for the Organization's sign-in is no
// time of its own install: the install's limit starts again when it ends.
func (w appWait) run(ctx context.Context, namespace, product string) error {
	start := time.Now()
	deadline := start.Add(w.ready)
	preparing := false
	var said time.Time
	for time.Now().Before(deadline) {
		if body, err := w.get(fmt.Sprintf("/api/v1/namespaces/%s/pods", namespace)); err == nil {
			if pod := readyWorkloadPod(body, product); pod != "" {
				slog.Info("vcluster app pod ready", "namespace", namespace, "pod", pod)
				return nil
			}
		}
		if waits, known := w.preparesSignIn(namespace, product); known && waits != preparing {
			preparing = waits
			said = time.Time{}
			deadline = time.Now().Add(w.ready)
			if waits {
				deadline = start.Add(w.signIn)
			} else if w.say != nil {
				w.say("")
			}
		}
		if preparing && w.say != nil && time.Since(said) >= w.ready/2 {
			said = time.Now()
			w.say(preparingSignInSentence)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(w.pollEvery):
		}
	}
	if preparing {
		return fmt.Errorf("the sign-in of your Organization was not ready after %s, so %s is not installed yet; it installs by itself when the sign-in is ready", w.signIn, product)
	}
	return fmt.Errorf("app %s not ready in %s after %s", product, namespace, w.ready)
}

// preparesSignIn reads whether the application controller holds the product's
// Application back for the sign-in. known is false when it cannot be read; the
// wait then keeps what it knew.
func (w appWait) preparesSignIn(namespace, product string) (waits, known bool) {
	app, ok := applicationOf(product)
	if !ok {
		return false, false
	}
	body, err := w.get(fmt.Sprintf("/apis/apps.openova.io/v1/namespaces/%s/applications/%s", namespace, app))
	if err != nil {
		return false, false
	}
	var cr struct {
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Reason string `json:"reason"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if json.Unmarshal(body, &cr) != nil {
		return false, false
	}
	for _, c := range cr.Status.Conditions {
		if c.Type == "Ready" {
			return c.Reason == reasonPreparingSignIn, true
		}
	}
	return false, false
}

// readyWorkloadPod is the name of the product's Running and Ready workload pod
// in a pod list, "" when there is none.
func readyWorkloadPod(body []byte, product string) string {
	var pods struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Phase      string `json:"phase"`
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(body, &pods) != nil {
		return ""
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != "Running" || !orgAppPodMatches(pod.Metadata.Name, pod.Metadata.Labels, product) {
			continue
		}
		for _, c := range pod.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				return pod.Metadata.Name
			}
		}
	}
	return ""
}
