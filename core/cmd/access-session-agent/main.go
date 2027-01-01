// Command access-session-agent runs beside guacd in every session pod of the
// access plane (ADR-0033). It reads its configuration, posts ready to the
// access controller once guacd accepts a connection on the loopback address,
// relays the broker's tunnel to guacd after the handshake, ships the recording
// (none while chunkBytes is 0), and posts closed after the last chunk when the
// session ends: on SIGTERM, when guacd ends the connection, when a handshake
// fails, or when the recording fails. A tunnel the broker drops does not end
// the session; the broker may open the next connection.
//
// A session of kind database also needs the containers db-proxy and tool
// (ACC-132). Before it posts ready, the agent connects, within a bound, to
// PgBouncer's loopback port and to the tool's (dbproxy.ToolPort), and it holds
// both connections for the session's life without sending on them. It cannot
// see another container's exit without the API server; the end of the
// process behind a held connection closes it, and the agent then ends the
// session with the reason pooler-ended or tool-ended.
//
// A session of kind web (ACC-211) draws its browser on the display Xvnc
// serves on the loopback (127.0.0.1:5900), which xinit stops when the
// browser's process ends. Before it posts ready, the agent waits, within the
// same bound, for the display to answer with the greeting of the RFB protocol
// and for guacd to accept; it holds the display's connection for the
// session's life without sending on it. When that connection closes, the agent
// asks the display again after the settle time: a display that answers is held
// again (Xvnc may close a client that never ends its handshake), and a display
// that does not means the browser ended (out of memory, or closed by the
// user): the session ends with the reason browser-ended.
//
// A web target with a sign-in (ACC-212) adds a step before ready: the agent
// reads the two values from its mounted credential files, fills the target's
// form over the browser launcher's socket (package webfill) and has the
// launcher close the browser's pipe, then asks the display again. It posts
// ready only after the launcher answered that the pipe is closed, and it
// refuses every tunnel until then, so guacd attaches after the fill and no
// keystroke of it is in the recording. A fill that fails ends the session
// with the reason sign-in-failed.
//
// It reads no service-account token and opens no connection but to guacd, to
// PgBouncer, to the tool and to the display on the loopback address, to the
// launcher's socket, to the controller's internal port and on its own
// listener. It never logs a parameter value or a value of the sign-in.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/config"
	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/dbproxy"
	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/handshake"
	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/relay"
	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/shipper"
	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/webfill"
)

// exitConfig is the exit code of a configuration that is missing or not valid
// (EX_CONFIG).
const exitConfig = 78

// operator is the end reason the agent sends on SIGTERM: the controller ended
// the session and keeps the reason it chose.
const operator = "operator"

// The end reasons of a session of kind database whose db-proxy or tool
// container ended, of a session of kind web whose browser ended or whose
// sign-in failed, and of a session whose containers did not all accept within
// the start bound.
const (
	poolerEnded  = "pooler-ended"
	toolEnded    = "tool-ended"
	browserEnded = "browser-ended"
	signInFailed = "sign-in-failed"
	startFailed  = "start-failed"
)

// rfbGreeting starts the first bytes a display sends (RFC 6143, 7.1.1:
// "RFB 003.008\n"), and greetingWait bounds the wait for them; retryWait is
// the pause between two tries of a process that does not accept yet.
const (
	rfbGreeting  = "RFB "
	greetingWait = 2 * time.Second
	retryWait    = 200 * time.Millisecond
)

type options struct {
	config, guacd, rec, creds string
	// pooler and tool are the loopback addresses of PgBouncer and of the
	// tool container's process, which a session of kind database needs;
	// display is the loopback address of the display of a session of kind
	// web.
	pooler, tool, display string
	listeners             []net.Listener
	pause, giveUp, settle time.Duration
	// start bounds the wait of a session of kind database for PgBouncer, the
	// tool and guacd to accept, and of a session of kind web for the display
	// to answer and guacd to accept.
	start time.Duration
	// after is the clock of the start's waits and of the watch: time.After,
	// and in the tests a clock the test advances.
	after func(time.Duration) <-chan time.Time
	// fill fills the sign-in of a web target over the launcher's socket:
	// webfill.Run, and in the tests a fake.
	fill func(context.Context, webfill.Fill) error
	used func() (float64, error)
	log  *slog.Logger
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	lns, err := podListeners("8443")
	if err != nil {
		log.Error("listen on 8443", "error", err)
		os.Exit(1)
	}
	code := run(ctx, production(lns, log))
	stop()
	os.Exit(code)
}

// production is the options of the agent in a session pod.
func production(lns []net.Listener, log *slog.Logger) options {
	return options{config: config.Path, guacd: "127.0.0.1:4822", rec: handshake.RecPath, creds: "/var/run/secrets/openova",
		pooler: net.JoinHostPort(dbproxy.ListenAddr, dbproxy.ListenPort), tool: net.JoinHostPort(dbproxy.ListenAddr, dbproxy.ToolPort),
		display: "127.0.0.1:5900", listeners: lns, pause: 500 * time.Millisecond, giveUp: 30 * time.Second, settle: 500 * time.Millisecond, start: time.Minute, after: time.After,
		fill: webfill.Run, used: shipper.VolumeUsed(handshake.RecPath), log: log}
}

// podListeners listens on port of each address of the pod but loopback and
// link-local: the broker dials status.podIP; loopback is guacd's alone.
func podListeners(port string) ([]net.Listener, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []net.Listener
	for _, a := range addrs {
		ip, ok := a.(*net.IPNet)
		if !ok || ip.IP.IsLoopback() || ip.IP.IsLinkLocalUnicast() {
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(ip.IP.String(), port))
		if err != nil {
			return nil, err
		}
		out = append(out, ln)
	}
	if len(out) == 0 {
		return nil, errors.New("the pod has no address but loopback")
	}
	return out, nil
}

func run(ctx context.Context, o options) int {
	cfg, err := config.Load(o.config)
	if err != nil {
		o.log.Error("the configuration cannot be used", "path", o.config, "error", err)
		return exitConfig
	}
	credentialID, err := handshake.CredentialID(cfg, o.creds)
	if err != nil {
		o.log.Error("no credential identifier", "kind", cfg.Kind, "error", err)
		return 1
	}
	accessor, err := handshake.TokenAccessor(cfg, o.creds)
	if err != nil {
		o.log.Error("no accessor of the pod's token", "kind", cfg.Kind, "error", err)
		return 1
	}
	client := &shipper.Client{Base: strings.TrimSuffix(cfg.Ingest, "/"), UID: cfg.SessionUID, HTTP: &http.Client{Timeout: 10 * time.Second}, Pause: o.pause}
	rec := &shipper.Recorder{Client: client, Dir: o.rec, ChunkBytes: cfg.ChunkBytes, ChunkTime: time.Duration(cfg.ChunkSeconds) * time.Second,
		Terminal: cfg.Terminal, GiveUp: o.giveUp, Settle: o.settle, Used: o.used}
	work, cancelWork := context.WithCancel(context.WithoutCancel(ctx)) // outlives SIGTERM until the last chunk
	defer cancelWork()

	ended := make(chan shipper.Failure, 4) // the first end the agent sees ends the session
	end := func(f shipper.Failure) {
		select {
		case ended <- f:
		default:
		}
	}
	var mu sync.Mutex
	var current *shipper.Connection
	// filling holds every tunnel off until the sign-in of a web target ended:
	// guacd attaches to the display only after the fill.
	var filling atomic.Bool
	filling.Store(cfg.Fill != nil)
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	srv := &relay.Server{Config: cfg, CredDir: o.creds, Now: time.Now, Log: o.log, Held: filling.Load,
		Dial: func(ctx context.Context) (net.Conn, error) { return dialer.DialContext(ctx, "tcp", o.guacd) },
		Begin: func(n int) {
			if !cfg.Recording() {
				return
			}
			c, err := rec.Follow(work, n, end)
			if err != nil {
				end(shipper.Failure{Reason: shipper.RecordingFailed, Err: err})
				return
			}
			mu.Lock()
			current = c
			mu.Unlock()
		},
		Finish: func(n int, how relay.End, err error) {
			mu.Lock()
			c := current
			current = nil
			mu.Unlock()
			if c != nil {
				c.Stop()
			}
			switch {
			case how == relay.GuacdEnded:
				end(shipper.Failure{Reason: "user"})
			case how == relay.Refused && errors.Is(err, handshake.ErrCredentialExpired):
				end(shipper.Failure{Reason: "credential-expired", Err: err})
			case how == relay.Refused:
				end(shipper.Failure{Reason: startFailed, Err: err})
			}
		},
	}
	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second}
	for _, ln := range o.listeners {
		go func() { _ = hs.Serve(ln) }()
	}
	go func() {
		switch cfg.Kind {
		case "database", "web":
			start := needs
			if cfg.Kind == "web" {
				start = shows
			}
			if err := start(ctx, work, o, dialer, srv.Dial, end); err != nil {
				end(shipper.Failure{Reason: startFailed, Err: err})
				return
			}
			if cfg.Kind == "web" && cfg.Fill != nil {
				if err := signIn(work, o, dialer, cfg.Fill); err != nil {
					end(shipper.Failure{Reason: signInFailed, Err: err})
					return
				}
				filling.Store(false)
			}
		default:
			if err := waitForGuacd(work, o.after, srv.Dial); err != nil {
				return
			}
		}
		if err := client.Ready(work, credentialID, accessor); err != nil {
			o.log.Error("ready was not delivered", "error", err)
			return
		}
		o.log.Info("ready delivered", "credentialID", credentialID)
	}()

	code, reason := 0, operator
	select {
	case <-ctx.Done():
	case f := <-ended:
		reason = f.Reason
		if f.Reason == shipper.RecordingFailed || f.Reason == shipper.RecordingVolumeFull {
			code = 1
		}
		o.log.Info("the session ends", "reason", f.Reason, "error", f.Err)
	}
	srv.Close()
	_ = hs.Close()
	srv.Wait()
	closing, cancel := context.WithTimeout(work, 15*time.Second)
	defer cancel()
	var recorded []shipper.Stream
	if cfg.Recording() {
		if recorded = rec.Recorded(); recorded == nil {
			o.log.Error("the recording is not whole; closed says nothing of its end")
		}
	}
	if err := client.Closed(closing, reason, accessor, recorded); err != nil {
		o.log.Error("closed was not delivered", "reason", reason, "error", err)
		return 1
	}
	return code
}

// waitForGuacd returns once guacd accepts a connection.
func waitForGuacd(ctx context.Context, after func(time.Duration) <-chan time.Time, dial func(context.Context) (net.Conn, error)) error {
	c, err := accepted(ctx, after, dial)
	if err != nil {
		return err
	}
	return c.Close()
}

// accepted returns the first connection dial opens, trying again retryWait
// after each failure until ctx ends.
func accepted(ctx context.Context, after func(time.Duration) <-chan time.Time, dial func(context.Context) (net.Conn, error)) (net.Conn, error) {
	for {
		if c, err := dial(ctx); err == nil {
			return c, nil
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-after(retryWait):
		}
	}
}

// bounded is parent, ended when the wait d of after ends.
func bounded(parent context.Context, after func(time.Duration) <-chan time.Time, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	fired := after(d)
	go func() {
		select {
		case <-fired:
			cancel(context.DeadlineExceeded)
		case <-ctx.Done():
		}
	}()
	return ctx, func() { cancel(context.Canceled) }
}

// needs is the start of a session of kind database: within o.start, PgBouncer
// (o.pooler), then the tool (o.tool), then guacd accept a connection. It holds
// the first two and watches each until it closes. A start that does not
// complete within the bound returns an error, and the session never reports
// ready.
func needs(ctx, work context.Context, o options, dialer *net.Dialer, guacd func(context.Context) (net.Conn, error), end func(shipper.Failure)) error {
	start, cancel := bounded(work, o.after, o.start)
	defer cancel()
	for _, n := range []struct{ addr, what, reason string }{{o.pooler, "PgBouncer", poolerEnded}, {o.tool, "the tool", toolEnded}} {
		c, err := accepted(start, o.after, func(ctx context.Context) (net.Conn, error) { return dialer.DialContext(ctx, "tcp", n.addr) })
		if err != nil {
			return fmt.Errorf("%s does not accept on %s within %s: %w", n.what, n.addr, o.start, err)
		}
		go watch(ctx, work, c, o, n.reason, end, nil)
	}
	if err := waitForGuacd(start, o.after, guacd); err != nil {
		return fmt.Errorf("guacd does not accept within %s: %w", o.start, err)
	}
	return nil
}

// shows is the start of a session of kind web: within o.start, the display
// (o.display) answers with the greeting of the RFB protocol, then guacd
// accepts. It holds the display's connection and watches it, asking the
// display again when it closes. A start that does not complete within the
// bound returns an error, and the session never reports ready.
func shows(ctx, work context.Context, o options, dialer *net.Dialer, guacd func(context.Context) (net.Conn, error), end func(shipper.Failure)) error {
	start, cancel := bounded(work, o.after, o.start)
	defer cancel()
	answer := func(ctx context.Context) (net.Conn, error) { return answers(ctx, dialer, o.display, o.after) }
	c, err := accepted(start, o.after, answer)
	if err != nil {
		return fmt.Errorf("the display does not answer on %s within %s: %w", o.display, o.start, err)
	}
	go watch(ctx, work, c, o, browserEnded, end, answer)
	if err := waitForGuacd(start, o.after, guacd); err != nil {
		return fmt.Errorf("guacd does not accept within %s: %w", o.start, err)
	}
	return nil
}

// signIn fills the sign-in of a session of kind web: it reads the two values
// from the credential files the agent mounts, has o.fill fill the form over
// the launcher's socket and close the browser's pipe, then asks the display
// again, since the browser must live on after its pipe closed. An error names
// the step, never a value.
func signIn(ctx context.Context, o options, dialer *net.Dialer, f *config.Fill) error {
	name, err := webfill.Value(filepath.Join(o.creds, f.UsernameFile))
	if err != nil {
		return err
	}
	second, err := webfill.Value(filepath.Join(o.creds, f.PasswordFile))
	if err != nil {
		return err
	}
	if err := o.fill(ctx, webfill.Fill{Socket: f.Socket, UsernameSelector: f.UsernameSelector, PasswordSelector: f.PasswordSelector,
		SubmitSelector: f.SubmitSelector, SuccessSelector: f.SuccessSelector, Username: name, Password: second, After: o.after}); err != nil {
		return err
	}
	c, err := answers(ctx, dialer, o.display, o.after)
	if err != nil {
		return fmt.Errorf("the display does not answer after the sign-in: %w", err)
	}
	return c.Close()
}

// answers opens a connection to the display at addr and returns it once the
// display sent the greeting of the RFB protocol; a display that accepts and
// does not greet within the wait greetingWait of after, or before ctx ends,
// is not answering.
func answers(ctx context.Context, dialer *net.Dialer, addr string, after func(time.Duration) <-chan time.Time) (net.Conn, error) {
	c, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	read := make(chan error, 1)
	go func() {
		b := make([]byte, len("RFB 003.008\n"))
		_, err := io.ReadFull(c, b)
		if err == nil && !strings.HasPrefix(string(b), rfbGreeting) {
			err = fmt.Errorf("the display sent %q, not the greeting of the RFB protocol", b)
		}
		read <- err
	}()
	select {
	case err = <-read:
	case <-after(greetingWait):
		err = fmt.Errorf("the display did not greet within %s", greetingWait)
	case <-ctx.Done():
		err = context.Cause(ctx)
	}
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// watch holds c, on which the agent never sends, until it closes: the process
// on its other end ended, and the session ends with reason. It waits o.settle
// on o.after first, so that a pod stopped as a whole ends with the SIGTERM the agent
// receives at the same time (the reason the controller chose) and not with
// reason. With again set, it then asks once more: a connection that again
// opens is held in turn, and only an again that fails ends the session.
func watch(ctx, work context.Context, c net.Conn, o options, reason string, end func(shipper.Failure), again func(context.Context) (net.Conn, error)) {
	for {
		stop := context.AfterFunc(work, func() { _ = c.Close() })
		_, err := io.Copy(io.Discard, c)
		_ = c.Close()
		stop()
		select {
		case <-ctx.Done():
			return
		case <-work.Done():
			return
		case <-o.after(o.settle):
		}
		if err == nil {
			err = errors.New("the connection was closed by its peer")
		}
		if again != nil {
			next, aerr := again(work)
			if aerr == nil {
				c = next
				continue
			}
			err = errors.Join(err, aerr)
		}
		end(shipper.Failure{Reason: reason, Err: err})
		return
	}
}
