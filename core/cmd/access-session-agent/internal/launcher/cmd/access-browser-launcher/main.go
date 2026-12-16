// Command access-browser-launcher is the client xinit starts in the browser
// container of a web session (ACC-212), in place of the browser. It writes the
// browser's managed policy and starts the browser with the argument list the
// Plan wrote (core/controllers/access/internal/kinds/web.go).
//
// With -fill it first offers the browser's --remote-debugging-pipe once on the
// unix socket -socket (mode 0600, in the pod's shared scratch folder), relays
// the agent's sign-in fill over it, and then closes the pipe for good: the
// policy gains DeveloperToolsAvailability=2, the launcher probes the filled
// page until it can no longer be reached and then drops its write half of the
// pipe (internal/launcher). The pipe's descriptors stay open and unread until
// the browser ends, since the browser exits when its pipe closes.
// When the fill fails, the launcher ends the browser, and with it the session.
// Without -fill the policy carries DeveloperToolsAvailability=2 from the start.
//
// It never logs a message of the fill. It holds no credential: the values
// pass through the socket from the agent's container into the page.
package main

import (
	"context"
	"flag"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/launcher"
)

// bound is the longest time from the browser's start to the agent's Close.
const bound = 3 * time.Minute

func main() {
	os.Exit(run(os.Args[1:], os.Stderr, time.After, func() {}))
}

// run starts the browser and returns the code to exit with: the browser's,
// 1 when the launcher or the fill failed, 2 on a usage error. listening is
// called once the socket is offered.
func run(args []string, logs io.Writer, after func(time.Duration) <-chan time.Time, listening func()) int {
	log := slog.New(slog.NewTextHandler(logs, nil))
	fs := flag.NewFlagSet("access-browser-launcher", flag.ContinueOnError)
	fs.SetOutput(logs)
	socket := fs.String("socket", "", "the unix socket the fill's pipe is offered on")
	policy := fs.String("policy", "", "the browser's managed policy in the image")
	managed := fs.String("managed", "", "the folder the browser reads its managed policy from")
	fill := fs.Bool("fill", false, "offer the pipe for one sign-in fill")
	if fs.Parse(args) != nil {
		return 2
	}
	browser := fs.Args()
	if len(browser) == 0 || !filepath.IsAbs(browser[0]) || *policy == "" || *managed == "" || (*fill && *socket == "") {
		log.Error("usage: access-browser-launcher -policy=FILE -managed=DIR [-fill -socket=PATH] /ABSOLUTE/BROWSER [ARGUMENT...]")
		return 2
	}
	if err := launcher.WritePolicy(*policy, *managed, !*fill); err != nil {
		log.Error("the browser is not started", "err", err)
		return 1
	}
	if !*fill {
		cmd := exec.Command(browser[0], browser[1:]...) // #nosec G204 -- the browser of the Plan's argument list
		return start(cmd, log, func(<-chan struct{}) error { return nil })
	}
	l := &launcher.Launcher{Socket: *socket, Policy: *policy, Managed: *managed, After: after, Bound: bound, Log: log}
	if err := l.Listen(); err != nil {
		log.Error("the browser is not started", "err", err)
		return 1
	}
	listening()
	inR, inW, err := os.Pipe()
	if err != nil {
		log.Error("the browser is not started", "err", err)
		return 1
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		log.Error("the browser is not started", "err", err)
		return 1
	}
	cmd := exec.Command(browser[0], append(browser[1:], "--remote-debugging-pipe")...) // #nosec G204 -- the browser of the Plan's argument list
	cmd.ExtraFiles = []*os.File{inR, outW}                                             // the browser's fd 3 and fd 4
	// The pipe's write half is held by the launcher's Pipe alone: once the
	// pipe is closed it refuses every write, and the descriptor stays open.
	to := launcher.NewPipe(inW)
	code := start(cmd, log, func(exited <-chan struct{}) error {
		_ = inR.Close()
		_ = outW.Close()
		return l.Fill(context.Background(), to, outR, exited)
	})
	// The browser has ended; until then the pipe stayed open and unread.
	runtime.KeepAlive(to)
	runtime.KeepAlive(outR)
	return code
}

// start runs cmd, passes SIGTERM, SIGINT and SIGHUP on to it, runs fill
// while it lives, ends it when fill fails, and returns its exit code.
func start(cmd *exec.Cmd, log *slog.Logger, fill func(exited <-chan struct{}) error) int {
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		log.Error("the browser did not start", "err", err)
		return 1
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		for s := range signals {
			_ = cmd.Process.Signal(s)
		}
	}()
	defer func() { signal.Stop(signals); close(signals) }()
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	if err := fill(exited); err != nil {
		log.Error("the sign-in fill failed; the browser is ended", "err", err)
		_ = cmd.Process.Kill()
		<-exited
		return 1
	}
	<-exited
	if code := cmd.ProcessState.ExitCode(); code >= 0 {
		return code
	}
	return 1
}
