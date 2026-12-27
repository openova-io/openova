package runner

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The end of a cancelled scan. Closing an SSH session does not end its command: without a
// terminal the server sends it no signal, and the runner's user may not signal a process of
// root. So a command that writes into the work folder is told to stop through its standard
// input, and the folder is removed only once the command has ended. A command that changes
// the machine, the remediation of the task harden, is not stopped: see finishScript.
const (
	// stopWait is how long the runner waits after a cancel for the running command to end.
	// It covers the five seconds stopScript gives the command, and the kill after them.
	stopWait = 20 * time.Second
	// CancelGrace is the time a cancelled scan needs at most to end its command, remove its
	// work folder and store its result. The pod of an SSH Job gets it as its grace period.
	CancelGrace = stopWait + cleanupBudget + 10*time.Second
)

// stopBudget is stopWait; a test shortens it.
var stopBudget = stopWait

// stopScript runs its arguments as a command and ends when the command has ended, with the
// same exit status or signal. When its standard input ends first, because the run was
// cancelled or the connection was lost, it stops the command: TERM, and after five seconds
// KILL for the whole process group. It then ends only when no process of the group is left.
// The command is started through timeout(1), which leads a process group of its own and
// passes TERM on to it.
const stopScript = `exec 3<&0
"$@" </dev/null 3<&- &
p=$!
{
  while read -r x; do :; done <&3
  trap "" TERM
  kill -s TERM "$p"
  n=0
  while kill -s 0 -- "-$p" || kill -s 0 "$p"; do
    if [ "$n" -eq 5 ]; then kill -s KILL -- "-$p"; kill -s KILL "$p"; fi
    n=$((n+1))
    sleep 1
  done
} >/dev/null 2>&1 &
w=$!
exec 3<&-
wait "$p" 2>/dev/null
c=$?
{ kill -s TERM "$w"; wait "$w"; } 2>/dev/null
if [ "$c" -gt 128 ]; then kill "-$((c-128))" "$$" 2>/dev/null; fi
exit "$c"`

// stoppable is the command that runs line as root under stopScript.
func stoppable(line string) string {
	return "sudo -n sh -c " + shellWord(stopScript) + " sh " + line
}

// writingStep is step for a command that writes into the work folder. A cancel ends the
// standard input of the command, and the step returns only when the command has ended. One
// that has not ended within stopBudget is named in the message, because the removal that
// follows cannot be relied on.
func (s *scanSession) writingStep(ctx context.Context, what, command string, stdin io.Reader, ok ...int) *taskResult {
	held, release := context.WithCancel(ctx)
	defer release()
	wctx, cancel := outlive(ctx, stopBudget)
	defer cancel()
	code, stderr, err := s.run(wctx, command, &heldInput{ctx: held, r: stdin}, nil)
	t := verdict(ctx, what, code, stderr, err, ok)
	if t != nil && t.outcome == runresult.Cancelled && errors.Is(err, context.Canceled) {
		t.message += "; it had not ended on the machine " + stopBudget.String() +
			" later and may still write into the work folder " + s.dir
	}
	return t
}

// finishScript runs its arguments, after the name of a log file, as a command that the end
// of the connection does not reach. It gives the command no pipe of the session: a program
// that writes into a closed one is ended by SIGPIPE. The error output goes into the log file
// and from there to the runner once the command has ended.
const finishScript = `log=$1
shift
"$@" </dev/null >/dev/null 2>"$log"
c=$?
cat "$log" >&2
exit "$c"`

// unstopped is the command that runs line as root under finishScript, with its log in dir.
func unstopped(dir, line string) string {
	return "sudo -n sh -c " + shellWord(finishScript) + " sh " + shellWord(dir+"/finish.log") + " " + line
}

// unstoppedStep is step for a command that changes the machine and must not be cut: a cancel
// and a lost connection leave it running, for at most its own budget. goesOn says that the
// command may still run: only an exit code says that it has ended, a signal ends the shell or
// sudo around it. The caller then leaves the work folder, which the command uses, and the
// message names it.
func (s *scanSession) unstoppedStep(ctx context.Context, what, line string, budget time.Duration, ok ...int) (t *taskResult, goesOn bool) {
	if ctx.Err() != nil {
		return &taskResult{outcome: runresult.Cancelled, message: "cancelled before " + what}, false
	}
	code, stderr, err := s.run(ctx, unstopped(s.dir, line), nil, nil)
	t = verdict(ctx, what, code, stderr, err, ok)
	if err == nil {
		return t, false
	}
	t.message += "; " + what + " changes the machine, so it was not stopped: it may go on there for up to " +
		budget.String() + ", and its work folder " + s.dir + " is left on the machine"
	return t, true
}

// outlive gives a context that ends d after ctx has ended, or at the cancel.
func outlive(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			cancel()
		case <-out.Done():
		}
	})
	return out, func() {
		stop()
		cancel()
	}
}

// heldInput is the standard input of a command that a cancel ends: the content of r, or
// with no r nothing at all, until ctx ends.
type heldInput struct {
	ctx context.Context
	r   io.Reader
}

func (h *heldInput) Read(p []byte) (int, error) {
	if h.r == nil {
		<-h.ctx.Done()
	}
	if h.ctx.Err() != nil {
		return 0, io.EOF
	}
	return h.r.Read(p)
}
