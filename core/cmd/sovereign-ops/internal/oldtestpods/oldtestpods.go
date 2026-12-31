// Package oldtestpods is the subcommand old-test-pods: it deletes the test
// Pods that an older release of a component left behind and that nothing else
// deletes.
//
//	sovereign-ops old-test-pods
//
// The function test of a component is a Job that runs again until it passes
// (docs/RUNBOOKS.md section 4.5). In older releases it was a bare Pod that ran
// once. Helm deletes the hook of a former run by its kind and name, so the
// Job never replaces the Pod, and a Pod that had failed stays failed on every
// installation that was updated. The same holds for the test Pod of an
// upstream chart that its release now leaves out (spec.test.filters).
//
// One run looks at one Pod for each name that has a successor:
//   - the name and namespace of a function test Job (label Label), and
//   - each name the platform's releases (namespace flux-system) leave out of
//     their tests, in the namespace the release installs into.
//
// It deletes that Pod only when it is a Helm test hook, no object owns it and
// it is no newer than its successor Job. So the Pod of a Job, a Pod somebody
// else made, and the test of a release that still has the older form stay. The
// delete names the UID that was read: a Pod created since then stays too. A
// run that finds nothing changes nothing.
package oldtestpods

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	usage = "usage: old-test-pods"
	// Label marks the Job of a function test.
	Label = "catalyst.openova.io/function-test"
	// releases is the namespace of the platform's own HelmReleases. A release
	// of any other namespace names no Pod for this run to delete.
	releases = "flux-system"
	hook     = "helm.sh/hook"
	// answerLimit bounds an answer of the API server. A larger one is an
	// error, never cut short.
	answerLimit = 32 << 20
)

// serviceAccount is where Kubernetes mounts the Pod's token and the cluster's
// certificate authority; a test points it at its own directory.
var serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

type meta struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace"`
	UID         string            `json:"uid"`
	Created     time.Time         `json:"creationTimestamp"`
	Deleted     *time.Time        `json:"deletionTimestamp"`
	Annotations map[string]string `json:"annotations"`
	Owners      []json.RawMessage `json:"ownerReferences"`
}

type job struct {
	Metadata meta `json:"metadata"`
}

type helmRelease struct {
	Metadata meta `json:"metadata"`
	Spec     struct {
		TargetNamespace string          `json:"targetNamespace"`
		KubeConfig      json.RawMessage `json:"kubeConfig"`
		Test            struct {
			Filters []struct {
				Name    string `json:"name"`
				Exclude bool   `json:"exclude"`
			} `json:"filters"`
		} `json:"test"`
	} `json:"spec"`
}

// podKey names a Pod whose place something else has taken.
type podKey struct{ namespace, name string }

// Main runs the subcommand and returns one evidence line for each deleted
// Pod. One Pod that cannot be read or deleted does not keep the others.
func Main(ctx context.Context, args []string, _ io.Writer) ([]string, error) {
	if len(args) != 0 {
		return nil, errors.New(usage)
	}
	a, err := inCluster()
	if err != nil {
		return nil, err
	}
	return a.sweep(ctx)
}

func (a *apiServer) sweep(ctx context.Context) ([]string, error) {
	var jobs struct {
		Items []job `json:"items"`
	}
	if _, err := a.call(ctx, http.MethodGet, "/apis/batch/v1/jobs?labelSelector="+url.QueryEscape(Label+"=true"), nil, &jobs); err != nil {
		return nil, err
	}
	var hrs struct {
		Items []helmRelease `json:"items"`
	}
	if _, err := a.call(ctx, http.MethodGet, "/apis/helm.toolkit.fluxcd.io/v2/namespaces/"+releases+"/helmreleases", nil, &hrs); err != nil {
		return nil, err
	}

	// The value is the time from which a Pod of that name is not older any
	// more; zero = the release runs no such Pod at all.
	left := map[podKey]time.Time{}
	for _, h := range hrs.Items {
		if len(h.Spec.KubeConfig) > 0 && string(h.Spec.KubeConfig) != "null" {
			continue // it installs into another cluster
		}
		ns := h.Spec.TargetNamespace
		if ns == "" {
			ns = h.Metadata.Namespace
		}
		for _, f := range h.Spec.Test.Filters {
			if f.Exclude && f.Name != "" {
				left[podKey{ns, f.Name}] = time.Time{}
			}
		}
	}
	for _, j := range jobs.Items {
		left[podKey{j.Metadata.Namespace, j.Metadata.Name}] = j.Metadata.Created
	}
	keys := make([]podKey, 0, len(left))
	for k := range left {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, k int) bool {
		if keys[i].namespace != keys[k].namespace {
			return keys[i].namespace < keys[k].namespace
		}
		return keys[i].name < keys[k].name
	})

	evidence := []string{}
	var failed error
	for _, k := range keys {
		gone, err := a.remove(ctx, k, left[k])
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		if gone {
			evidence = append(evidence, "deleted the old test Pod "+k.namespace+"/"+k.name)
		}
	}
	return evidence, failed
}

// remove deletes the Pod k when it is an old test Pod, and says whether it
// did. A Pod that is absent, or that another one has replaced since the read,
// is no fault.
func (a *apiServer) remove(ctx context.Context, k podKey, successor time.Time) (bool, error) {
	path := "/api/v1/namespaces/" + url.PathEscape(k.namespace) + "/pods/" + url.PathEscape(k.name)
	var pod struct {
		Metadata meta `json:"metadata"`
	}
	if found, err := a.call(ctx, http.MethodGet, path, nil, &pod); err != nil || !found {
		return false, err
	}
	if !old(pod.Metadata, successor) {
		return false, nil
	}
	return a.call(ctx, http.MethodDelete, path, map[string]any{
		"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": map[string]string{"uid": pod.Metadata.UID},
	}, nil)
}

// old decides on one Pod: a Helm test hook that no object owns, not being
// deleted already, and no newer than its successor Job, if that is a Job.
func old(m meta, successor time.Time) bool {
	hooks := strings.FieldsFunc(m.Annotations[hook], func(r rune) bool { return r == ',' || r == ' ' })
	test := slices.Contains(hooks, "test") || slices.Contains(hooks, "test-success")
	return test && len(m.Owners) == 0 && m.Deleted == nil && m.UID != "" &&
		(successor.IsZero() || !m.Created.After(successor))
}

// apiServer calls the cluster's API with the Pod's service account.
type apiServer struct {
	base, token string
	client      *http.Client
}

func inCluster() (*apiServer, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	token, terr := os.ReadFile(serviceAccount + "/token")
	ca, cerr := os.ReadFile(serviceAccount + "/ca.crt")
	pool := x509.NewCertPool()
	if host == "" || port == "" || terr != nil || cerr != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("old-test-pods runs in a Pod of the region's cluster: no Kubernetes service address or service account")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return &apiServer{base: "https://" + net.JoinHostPort(host, port), token: strings.TrimSpace(string(token)),
		client: &http.Client{Transport: tr, Timeout: 30 * time.Second}}, nil
}

// call sends one request and reads the answer into out. It says false for a
// single object that is not there (404) or, on a delete, is another one by
// now (409). 429, 5xx and no answer may be retried; every other code is a
// failure in the API server's own words.
func (a *apiServer) call(ctx context.Context, method, path string, in, out any) (bool, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return false, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, body)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return false, ops.Transient(err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, answerLimit+1))
	if err != nil {
		return false, ops.Transient(fmt.Errorf("%s %s: %w", method, path, err))
	}
	if len(answer) > answerLimit {
		return false, fmt.Errorf("%s %s: the answer is larger than %d bytes, so it is not read", method, path, answerLimit)
	}
	code := resp.StatusCode
	single := strings.Contains(path, "/pods/")
	switch {
	case single && (code == http.StatusNotFound || method == http.MethodDelete && code == http.StatusConflict):
		return false, nil
	case code < 200 || code > 299:
		var st struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(answer, &st)
		err := fmt.Errorf("%s %s: HTTP %d %s", method, path, code, st.Message)
		if code == http.StatusTooManyRequests || code >= 500 {
			return false, ops.Transient(err)
		}
		return false, err
	}
	if out != nil {
		if err := json.Unmarshal(answer, out); err != nil {
			return false, fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	return true, nil
}
