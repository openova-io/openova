package main

// The function test of the chart (`helm test`, templates/tests/function-test.yaml)
// runs this binary as `vm-migration-controller function-test`. It proves the
// controller of the release reconciles: it creates a SourceProvider of type
// image, which needs no source and no login, waits until the controller marks
// it Ready for its current generation, removes it and waits until it is gone.
// The NetworkPolicy the controller made for it goes with it, through its owner
// reference.
//
// It prints one line: the pass line, or the fail line, with the reason in the
// place of {reason}.
// Exit codes: 0 passed; 1 failed; 2 a wrong flag.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

const (
	// functionTestPrefix is the name prefix of the SourceProvider the test makes.
	functionTestPrefix = "function-test-"
	// functionTestInterval is the pause between two reads.
	functionTestInterval = 2 * time.Second
	// functionTestCleanup bounds the removal once the wait has run out.
	functionTestCleanup = time.Minute
	// functionTestReason is the place in the pass and fail lines where the
	// reason goes, so the chart writes each line whole.
	functionTestReason = "{reason}"
)

// functionTest is one run; the clock and the pause are injected.
type functionTest struct {
	client    client.Client
	namespace string
	wait      time.Duration
	now       func() time.Time
	sleep     func(context.Context, time.Duration) error
}

// functionTestDeps reaches the cluster; a test replaces it.
type functionTestDeps struct {
	client func() (client.Client, error)
	now    func() time.Time
	sleep  func(context.Context, time.Duration) error
}

// clusterClient is the client of the Pod's own service account.
func clusterClient() (client.Client, error) {
	scheme, err := newScheme()
	if err != nil {
		return nil, err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("kubernetes client configuration: %w", err)
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

// pause waits d or until ctx ends.
func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func runFunctionTest(ctx context.Context, args []string, getenv func(string) string, out io.Writer, d functionTestDeps) int {
	fs := flag.NewFlagSet("vm-migration-controller function-test", flag.ContinueOnError)
	fs.SetOutput(out)
	namespace := fs.String("namespace", getenv("POD_NAMESPACE"), "the namespace of the controller (default POD_NAMESPACE)")
	wait := fs.Duration("wait", 3*time.Minute, "how long it waits for the controller, 1s to 1h")
	passLine := fs.String("pass-line", "", "the line of a pass; "+functionTestReason+" stands for what passed")
	failLine := fs.String("fail-line", "", "the line of a failure; "+functionTestReason+" stands for the cause")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	say := func(code int, line, format string, a ...any) int {
		_, _ = fmt.Fprintln(out, strings.Replace(line, functionTestReason, fmt.Sprintf(format, a...), 1))
		return code
	}
	switch {
	case !strings.Contains(*passLine, functionTestReason) || !strings.Contains(*failLine, functionTestReason):
		_, _ = fmt.Fprintf(out, "--pass-line and --fail-line are required, each with %s in it\n", functionTestReason)
		return 2
	case fs.NArg() != 0:
		return say(2, *failLine, "unexpected arguments %q", fs.Args())
	case *namespace == "":
		return say(2, *failLine, "no namespace: set --namespace or POD_NAMESPACE")
	case *wait < time.Second || *wait > time.Hour:
		return say(2, *failLine, "--wait %s is outside 1s to 1h", *wait)
	}
	c, err := d.client()
	if err != nil {
		return say(1, *failLine, "%v", err)
	}
	t := &functionTest{client: c, namespace: *namespace, wait: *wait, now: d.now, sleep: d.sleep}
	name, err := t.run(ctx)
	if err != nil {
		return say(1, *failLine, "%v", err)
	}
	return say(0, *passLine, "the controller made the image SourceProvider %s/%s Ready and let it go", *namespace, name)
}

// run creates the SourceProvider, waits for it to be Ready and removes it.
// The removal runs even when the wait fails, on a context of its own.
func (t *functionTest) run(ctx context.Context) (name string, err error) {
	sp := &migrationv1alpha1.SourceProvider{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: functionTestPrefix,
			Namespace:    t.namespace,
			Labels:       map[string]string{"app.kubernetes.io/component": "function-test"},
		},
		Spec: migrationv1alpha1.SourceProviderSpec{Type: migrationv1alpha1.SourceProviderTypeImage},
	}
	if err := t.client.Create(ctx, sp); err != nil {
		return "", fmt.Errorf("create an image SourceProvider in %s: %w", t.namespace, err)
	}
	name = sp.Name
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), functionTestCleanup)
		defer cancel()
		err = errors.Join(err, t.remove(cleanup, name))
	}()
	key := client.ObjectKey{Namespace: t.namespace, Name: name}
	err = t.await(ctx, "SourceProvider "+name+" is Ready", func() (bool, string) {
		got := &migrationv1alpha1.SourceProvider{}
		if err := t.client.Get(ctx, key, got); err != nil {
			return false, err.Error()
		}
		return readyNow(got)
	})
	return name, err
}

// readyNow tells whether the controller marked sp Ready for its generation,
// and describes the state it read.
func readyNow(sp *migrationv1alpha1.SourceProvider) (bool, string) {
	c := meta.FindStatusCondition(sp.Status.Conditions, migrationv1alpha1.ConditionReady)
	if c == nil {
		return false, "no Ready condition"
	}
	state := fmt.Sprintf("Ready=%s reason %s for generation %d of %d: %s",
		c.Status, c.Reason, c.ObservedGeneration, sp.Generation, c.Message)
	return c.Status == metav1.ConditionTrue && c.ObservedGeneration == sp.Generation, state
}

// remove deletes the SourceProvider and waits until it is gone.
func (t *functionTest) remove(ctx context.Context, name string) error {
	sp := &migrationv1alpha1.SourceProvider{ObjectMeta: metav1.ObjectMeta{Namespace: t.namespace, Name: name}}
	if err := t.client.Delete(ctx, sp); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove SourceProvider %s: %w", name, err)
	}
	return t.await(ctx, "SourceProvider "+name+" is gone", func() (bool, string) {
		err := t.client.Get(ctx, client.ObjectKeyFromObject(sp), &migrationv1alpha1.SourceProvider{})
		switch {
		case apierrors.IsNotFound(err):
			return true, ""
		case err != nil:
			return false, err.Error()
		}
		return false, "still present"
	})
}

// await reads probe until it holds or the wait runs out, and then names the
// last state it read.
func (t *functionTest) await(ctx context.Context, what string, probe func() (bool, string)) error {
	deadline := t.now().Add(t.wait)
	for {
		ok, state := probe()
		if ok {
			return nil
		}
		if !t.now().Before(deadline) {
			return fmt.Errorf("%s: not within %s; last state: %s", what, t.wait, state)
		}
		if err := t.sleep(ctx, functionTestInterval); err != nil {
			return fmt.Errorf("%s: %w; last state: %s", what, err, state)
		}
	}
}
