package sourcehandover

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Main runs the subcommand: args are the arguments after the subcommand name,
// config builds the in-cluster (or KUBECONFIG) client configuration. It
// returns the process exit code: 0 when the source is released or absent, 1
// when it cannot make sure, 2 on bad arguments.
func Main(args []string, config func() (*rest.Config, error), out io.Writer) int {
	fs := flag.NewFlagSet(Command, flag.ContinueOnError)
	fs.SetOutput(out)
	timeout := fs.Duration("timeout", 3*time.Minute, "How long to wait for kustomize-controller to handle the patched Kustomization.")
	interval := fs.Duration("interval", 2*time.Second, "How often to read the Kustomization's status.")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	logf := func(format string, a ...any) { _, _ = fmt.Fprintf(out, Command+": "+format+"\n", a...) }

	cfg, err := config()
	if err != nil {
		logf("FAIL: no Kubernetes client configuration: %v", err)
		return 1
	}
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		logf("FAIL: build the Kubernetes client: %v", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	r := &Releaser{Client: c, Interval: *interval, Timeout: *timeout, Log: logf}
	outcome, err := r.Release(ctx)
	if err != nil {
		logf("FAIL: %v", err)
		return 1
	}
	logf("done: %s", outcome)
	return 0
}
