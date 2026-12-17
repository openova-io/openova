// frame-renderer draws the frames of sealed screen recordings for the review
// tool access_session_frame of the access controller (ACC-205). It runs as a
// Deployment of its own in bp-guacamole
// (platform/guacamole/chart/templates/frame-renderer.yaml), beside headless
// Chromium, which it drives over the DevTools protocol with the player the
// console replays recordings with; the access controller never links it.
//
// Port 8090 serves /healthz, and /v1/index and /v1/frame to the access
// controller alone: its projected token of audience access-frame, reviewed
// by the API server (internal/frame). The recordings' store is read and the
// index written with the renderer's own binding, mounted from OpenBao.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/openova-io/openova/core/controllers/access/internal/frame"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// options are the renderer's flags, rendered by the chart.
type options struct {
	addr, chrome, bindingDir, caller string
}

// parse reads the flags; each is required, and the caller is one account.
func parse(args []string, errOut io.Writer) (*options, error) {
	fs := flag.NewFlagSet("frame-renderer", flag.ContinueOnError)
	fs.SetOutput(errOut)
	o := &options{}
	fs.StringVar(&o.addr, "address", ":8090", "Address of /healthz, /v1/index and /v1/frame.")
	fs.StringVar(&o.chrome, "chrome", "/usr/lib/chromium/chromium", "The headless browser the frames are drawn in: its binary, not a launcher script.")
	fs.StringVar(&o.bindingDir, "recording-binding-dir", "/bindings/recordings", "Directory of the renderer's binding files of the recording bucket, mounted from OpenBao.")
	fs.StringVar(&o.caller, "caller", "", "The one account let in, system:serviceaccount:<namespace>:<account>: the access controller's.")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	parts := strings.Split(o.caller, ":")
	if o.addr == "" || o.chrome == "" || o.bindingDir == "" || len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" || parts[2] == "" || parts[3] == "" {
		return nil, fmt.Errorf("--address %q, --chrome %q, --recording-binding-dir %q and --caller %q (system:serviceaccount:<namespace>:<account>) are each needed",
			o.addr, o.chrome, o.bindingDir, o.caller)
	}
	return o, nil
}

func main() {
	o, err := parse(os.Args[1:], os.Stderr)
	if err != nil {
		log.Print(err)
		os.Exit(2)
	}
	os.Exit(run(o))
}

// run serves until a signal ends it (0) or the browser is gone (1): the pod
// is then restarted rather than refusing every frame.
func run(o *options) int {
	cfg, err := config.GetConfig()
	if err != nil {
		log.Printf("the API server: %v", err)
		return 1
	}
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		log.Printf("the API server: %v", err)
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	chrome, browser, stop, err := frame.StartChrome(ctx, o.chrome, log.Printf)
	if err != nil {
		log.Print(err)
		return 1
	}
	defer stop()
	s := &frame.Server{Store: recording.S3{Dir: o.bindingDir}, Browser: chrome, Authenticate: frame.TokenReview(c), Caller: o.caller, Logf: log.Printf}
	srv := &http.Server{Addr: o.addr, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go s.Run(ctx)
	gone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-browser.Done():
			log.Print("the browser is gone")
			close(gone)
		}
		shut, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		_ = srv.Shutdown(shut)
	}()
	log.Printf("frame-renderer serving %s for %s", o.addr, o.caller)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Print(err)
		return 1
	}
	select {
	case <-gone:
		return 1
	default:
		return 0
	}
}
