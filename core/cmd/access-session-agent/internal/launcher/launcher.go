// Package launcher is the browser container's side of the sign-in fill of a
// web session (ACC-212). The launcher starts the browser with
// --remote-debugging-pipe, offers that pipe ONCE on a unix socket in the
// pod's shared scratch folder, relays the agent's fill over it and then
// closes it for good: it adds DeveloperToolsAvailability=2 to the browser's
// managed policy, probes the filled page over the pipe until the page can no
// longer be reached, and then drops its own write half of the pipe. There is
// no debugging port and no listener on the pod's network.
//
// The pipe carries the browser's DevTools protocol: JSON messages, each
// ended by a NUL byte, in both directions.
package launcher

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// Close is the method the agent sends when its fill has ended. The
	// launcher answers it only once the pipe is closed: with the result
	// {"closed":true}, or with an error that carries the launcher's reason.
	Close = "Launcher.close"
	// probeBase: the launcher's own commands carry the ids probeBase+1,
	// probeBase+2 and so on. The launcher refuses an agent message with an
	// id at or above it, so a reply can never be mistaken for the agent's.
	probeBase = 1 << 30
	// controlWait bounds the control before the rewrite: its three commands
	// are answered within 5 s or the pipe is not closed.
	controlWait = 5 * time.Second
	// tick is the time between the starts of two probe cycles after the
	// policy is rewritten.
	tick = 500 * time.Millisecond
	// stepWait bounds the wait for the reply to the attach, and to the
	// evaluate, of one probe cycle.
	stepWait = 400 * time.Millisecond
	// unreachableCycles: the page is unreachable when 7 probe cycles in a
	// row, each begun at least a tick after the one before, so over 3 s at
	// the least, got no result of an evaluate.
	unreachableCycles = 7
	// lateAfter: a result of an evaluate in a probe cycle begun more than
	// 15 s after the rewrite means the policy did not close the page.
	lateAfter = 15 * time.Second
	// limitAfter: no run of unreachable cycles begun within 20 s after the
	// rewrite is a failure. The launcher answers Close 26 s after it at the
	// latest: 5 s of control, 20 s, one cycle of at most 800 ms.
	limitAfter = 20 * time.Second
	// logCycles: the probe cycles of the first 5 s are logged, one line each.
	logCycles = 10
	// maxFrame bounds one message on the pipe or the socket.
	maxFrame = 8 << 20
	// devtools is the policy key that refuses the protocol on the pipe.
	devtools = "DeveloperToolsAvailability"
	// writeWait bounds one write to the agent.
	writeWait = 10 * time.Second
)

var (
	// errEnded is the failure when the browser or its pipe ends during the
	// fill.
	errEnded = errors.New("the browser ended")
	// ErrDropped is the launcher's own refusal of a write to the browser's
	// pipe once the pipe is closed: it comes from the Pipe before a byte
	// reaches the descriptor, never from the browser.
	ErrDropped = errors.New("the launcher dropped its write half of the pipe")
)

// Pipe is the launcher's write half of the browser's pipe: the browser's fd
// 3. When the pipe is closed the Pipe drops its writer: every later Write
// fails with ErrDropped, and no code of the launcher holds a writer of the
// pipe any more. The descriptor itself stays open, since the browser exits
// when its pipe closes: the Pipe keeps it in a field of type any, which no
// code writes to.
type Pipe struct {
	mu   sync.Mutex
	w    io.Writer
	keep any
}

// NewPipe wraps w, the write end of the browser's fd 3.
func NewPipe(w io.Writer) *Pipe { return &Pipe{w: w} }

// Write writes b to the browser, or fails with ErrDropped once the writer
// is dropped.
func (p *Pipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.w == nil {
		return 0, ErrDropped
	}
	return p.w.Write(b)
}

// drop takes the writer out of reach for good; the descriptor stays open.
func (p *Pipe) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.w != nil {
		p.keep, p.w = p.w, nil
	}
}

// WritePolicy writes the managed policy file session.json into the folder
// managed from the policy at path policy: with DeveloperToolsAvailability set
// to 2 when closed, without the key otherwise. It writes a temporary file
// first and renames it, so the browser never reads half a file; the
// temporary name does not end in .json, so the browser never reads it.
func WritePolicy(policy, managed string, closed bool) error {
	b, err := os.ReadFile(filepath.Clean(policy))
	if err != nil {
		return fmt.Errorf("read the policy: %w", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("the policy %s is not a JSON object: %w", policy, err)
	}
	if closed {
		m[devtools] = 2
	} else {
		delete(m, devtools)
	}
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(managed, 0o700); err != nil {
		return fmt.Errorf("make the policy folder: %w", err)
	}
	f, err := os.CreateTemp(managed, ".session-*.tmp")
	if err != nil {
		return fmt.Errorf("write the policy: %w", err)
	}
	_, err = f.Write(out)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(managed, "session.json"))
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return fmt.Errorf("write the policy: %w", err)
	}
	return nil
}

// next reads one NUL-ended message of at most maxFrame bytes.
func next(br *bufio.Reader) ([]byte, error) {
	var msg []byte
	for {
		part, err := br.ReadSlice(0)
		if len(msg)+len(part) > maxFrame {
			return nil, fmt.Errorf("a message is longer than %d bytes", maxFrame)
		}
		msg = append(msg, part...)
		switch {
		case err == nil:
			return msg[:len(msg)-1], nil
		case !errors.Is(err, bufio.ErrBufferFull):
			return nil, err
		}
	}
}

// Frames delivers the messages read from r until r ends or stop closes; the
// channel closes then. The agent's fill reads the socket with it too.
func Frames(r io.Reader, stop <-chan struct{}) <-chan []byte {
	c := make(chan []byte)
	go func() {
		defer close(c)
		br := bufio.NewReader(r)
		for {
			msg, err := next(br)
			if err != nil {
				return
			}
			select {
			case c <- msg:
			case <-stop:
				return
			}
		}
	}()
	return c
}

// frame is what the launcher reads of a message: never its parameters.
type frame struct {
	ID     *int64 `json:"id"`
	Method string `json:"method"`
}

// Launcher offers the browser's pipe on Socket for one fill.
type Launcher struct {
	// Socket is the unix socket in the pod's shared scratch folder; its
	// folder is made by Listen and must not exist before.
	Socket string
	// Policy is the browser's managed policy shipped in the image; Managed
	// is the folder the browser reads its managed policy from.
	Policy, Managed string
	// After is the clock: time.After in the command, a fake in tests.
	After func(time.Duration) <-chan time.Time
	// Bound is the longest time from Fill's start to the agent's Close.
	Bound time.Duration
	Log   *slog.Logger

	ln *net.UnixListener
}

// Listen makes the socket's folder with mode 0700 and the socket with mode
// 0600. It runs before the browser starts.
func (l *Launcher) Listen() error {
	if err := os.Mkdir(filepath.Dir(l.Socket), 0o700); err != nil {
		return fmt.Errorf("make the socket folder: %w", err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: l.Socket, Net: "unix"})
	if err != nil {
		return fmt.Errorf("listen on the socket: %w", err)
	}
	if err := os.Chmod(l.Socket, 0o600); err != nil {
		_ = ln.Close()
		return fmt.Errorf("set the socket's mode: %w", err)
	}
	l.ln = ln
	return nil
}

// Fill relays between the first connection on the socket and the browser's
// pipe (to holds its fd 3, from is its fd 4) until the agent sends Close,
// leaves, or Bound passes; then it closes the pipe. The socket is removed
// when the first connection is accepted, so a second one is refused. Fill
// returns nil only when the agent sent Close and the pipe is closed. When
// Fill returns, to is dropped, whatever the outcome. Fill never logs a
// message: the fill's values pass through it.
func (l *Launcher) Fill(ctx context.Context, to *Pipe, from io.Reader, exited <-chan struct{}) error {
	defer to.drop()
	stop := make(chan struct{})
	defer close(stop)
	defer func() { _ = l.ln.Close(); _ = os.Remove(l.Socket) }()
	browser := Frames(from, stop)
	bound := l.After(l.Bound)
	conns := make(chan *net.UnixConn, 1)
	go func() {
		if c, err := l.ln.AcceptUnix(); err == nil {
			conns <- c
		}
	}()
	var (
		agent     *net.UnixConn
		fromAgent <-chan []byte
	)
	end := func(reason string) error {
		err := l.shut(to, browser, exited)
		if agent != nil {
			_ = agent.Close()
		}
		if err != nil {
			return fmt.Errorf("%s; closing the pipe failed: %w", reason, err)
		}
		return errors.New(reason)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-exited:
			return errEnded
		case <-bound:
			if agent == nil {
				return end("no fill connected within " + l.Bound.String())
			}
			return end("the fill did not end within " + l.Bound.String())
		case c := <-conns:
			agent = c
			_ = l.ln.Close() // removes the socket: a second connection is refused
			fromAgent = Frames(c, stop)
			l.Log.Info("the fill connected; the socket is removed")
		case msg, ok := <-fromAgent:
			if !ok {
				return end("the fill left before " + Close)
			}
			var f frame
			if json.Unmarshal(msg, &f) != nil || f.ID == nil {
				return end("the fill sent a message that is not a command")
			}
			switch {
			case f.Method == Close:
				err := l.shut(to, browser, exited)
				l.reply(agent, *f.ID, err)
				_ = agent.Close()
				if err != nil {
					return fmt.Errorf("closing the pipe: %w", err)
				}
				l.Log.Info("the pipe is closed")
				return nil
			case *f.ID < 0 || *f.ID >= probeBase:
				l.reply(agent, *f.ID, errors.New("the id is reserved"))
			default:
				if _, err := to.Write(append(msg, 0)); err != nil {
					return errEnded
				}
			}
		case msg, ok := <-browser:
			if !ok {
				return errEnded
			}
			if agent != nil {
				_ = agent.SetWriteDeadline(time.Now().Add(writeWait))
				if _, err := agent.Write(append(msg, 0)); err != nil {
					return end("the fill does not read")
				}
			}
		}
	}
}

// reply answers the agent's message id: closed, or the error.
func (l *Launcher) reply(c net.Conn, id int64, err error) {
	var v any = map[string]any{"id": id, "result": map[string]bool{"closed": true}}
	if err != nil {
		v = map[string]any{"id": id, "error": map[string]any{"code": -32000, "message": err.Error()}}
	}
	b, _ := json.Marshal(v)
	_ = c.SetWriteDeadline(time.Now().Add(writeWait))
	_, _ = c.Write(append(b, 0))
}

// shut closes the pipe. The control comes first: the page target the fill
// used, the first target of type page as the agent's fill picks it, must
// take an attach and evaluate 1 over the session, so the probe can see an
// open page. Then the policy is rewritten with DeveloperToolsAvailability=2
// and a probe cycle begins every tick: the attach to that target and, when a
// session comes back, the evaluate of 1 over it, each given 400 ms. A cycle
// is unreachable when either is refused or goes unanswered. The page is
// unreachable, and the pipe closed, when 7 cycles in a row were unreachable
// while the browser lives: the launcher drops its write half of the pipe
// then. A result of an evaluate in a cycle begun more than 15 s after the
// rewrite, no such run within 20 s, or the browser's end is a failure.
//
// Only the page counts: a reply to a command of the browser itself, such as
// Browser.getVersion, which some browsers keep answering under the policy,
// proves nothing about the page, and the launcher sends none after the
// control. A result of an evaluate that comes after its cycle ended counts
// as the page answering all the same.
func (l *Launcher) shut(to *Pipe, browser <-chan []byte, exited <-chan struct{}) error {
	p := &prober{l: l, to: to, browser: browser, exited: exited, id: probeBase, evals: map[int64]int{}}
	if err := p.control(); err != nil {
		return err
	}
	if err := WritePolicy(l.Policy, l.Managed, true); err != nil {
		return err
	}
	p.rewritten = true
	late, limit := l.After(lateAfter), l.After(limitAfter)
	for n := 1; ; n++ {
		select {
		case <-limit:
			return errors.New("the page was not unreachable for 3 s in a row within 20 s after the policy")
		default:
		}
		select {
		case <-late:
			p.lateFrom, late = n, nil
		default:
		}
		pace := l.After(tick)
		attach, eval, err := p.cycle(n)
		if err != nil {
			return err
		}
		if n <= logCycles {
			l.Log.Info("page probe", "cycle", n, "attach", attach.String(), "evaluate", eval.String())
		}
		if eval.kind != "result" {
			p.run++
		}
		if p.run >= unreachableCycles {
			select {
			case <-exited:
				return errEnded
			default:
			}
			to.drop()
			l.Log.Info("the page is unreachable", "cycles", p.run)
			return nil
		}
		if _, err := p.read(0, pace); err != nil {
			return err
		}
	}
}

// prober runs the launcher's own commands on the pipe for shut.
type prober struct {
	l       *Launcher
	to      *Pipe
	browser <-chan []byte
	exited  <-chan struct{}
	// target is the page target the probe attaches to.
	target string
	// id is the id of the launcher's last command.
	id int64
	// evals maps the id of each evaluate sent after the rewrite to its
	// probe cycle.
	evals map[int64]int
	// lateFrom is the first probe cycle begun more than 15 s after the
	// rewrite; 0 until then.
	lateFrom int
	// run counts the unreachable cycles in a row.
	run       int
	rewritten bool
	detached  bool
}

// answer is what the launcher reads of the reply to one of its own
// commands: the reason of a refusal, the targets' ids and types, the
// session, the evaluate's value. It never reads a reply meant for the fill.
type answer struct {
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Result struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
		SessionID string `json:"sessionId"`
		Result    *struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
	} `json:"result"`
}

// step is the outcome of one command of a probe cycle, as logged.
type step struct{ kind, why string }

func (s step) String() string {
	if s.why == "" {
		return s.kind
	}
	return s.kind + ": " + s.why
}

// judge is the step of the reply a, nil when unanswered.
func judge(a *answer, ok string) step {
	switch {
	case a == nil:
		return step{kind: "unanswered"}
	case a.Error != nil:
		return step{kind: "refused", why: a.Error.Message}
	}
	return step{kind: ok}
}

// send writes the launcher's command method, over session when not empty,
// and returns its id.
func (p *prober) send(method, session string, params any) (int64, error) {
	p.id++
	m := map[string]any{"id": p.id, "method": method}
	if session != "" {
		m["sessionId"] = session
	}
	if params != nil {
		m["params"] = params
	}
	b, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	if _, err := p.to.Write(append(b, 0)); err != nil {
		return 0, errEnded
	}
	return p.id, nil
}

// read reads the browser until the reply to the launcher's command id, or
// until wait fires: then the reply is nil. It skips every other message
// but the result of an evaluate sent after the rewrite: the page answered,
// and in a cycle begun more than 15 s after the rewrite that is the failure.
func (p *prober) read(id int64, wait <-chan time.Time) (*answer, error) {
	for {
		select {
		case <-p.exited:
			return nil, errEnded
		case <-wait:
			return nil, nil
		case msg, ok := <-p.browser:
			if !ok {
				return nil, errEnded
			}
			var f frame
			if json.Unmarshal(msg, &f) != nil {
				continue
			}
			if f.ID == nil {
				if p.rewritten && !p.detached && f.Method == "Target.detachedFromTarget" {
					p.detached = true
					p.l.Log.Info("the browser detached its target after the policy")
				}
				continue
			}
			if *f.ID <= probeBase {
				continue // a reply meant for the fill: never read further
			}
			var a answer
			if json.Unmarshal(msg, &a) != nil {
				continue
			}
			if n, sent := p.evals[*f.ID]; sent && a.Error == nil {
				p.run = 0
				if p.lateFrom > 0 && n >= p.lateFrom {
					return nil, fmt.Errorf("the page answered the evaluate of probe cycle %d, which began more than 15 s after the policy", n)
				}
			}
			if *f.ID == id {
				return &a, nil
			}
		}
	}
}

// control runs the control before the rewrite, all within 5 s: the first
// page target, the attach to it, and the evaluate of 1 over the session,
// which must return 1.
func (p *prober) control() error {
	wait := p.l.After(controlWait)
	ask := func(method, session string, params any) (*answer, error) {
		id, err := p.send(method, session, params)
		if err != nil {
			return nil, err
		}
		a, err := p.read(id, wait)
		switch {
		case err != nil:
			return nil, err
		case a == nil:
			return nil, errors.New("the browser did not answer the control within 5 s")
		case a.Error != nil:
			return nil, fmt.Errorf("the browser refused the control's %s: %s", method, a.Error.Message)
		}
		return a, nil
	}
	a, err := ask("Target.getTargets", "", nil)
	if err != nil {
		return err
	}
	for _, t := range a.Result.TargetInfos {
		if t.Type == "page" {
			p.target = t.TargetID
			break
		}
	}
	if p.target == "" {
		return errors.New("the browser shows no page to probe")
	}
	if a, err = ask("Target.attachToTarget", "", map[string]any{"targetId": p.target, "flatten": true}); err != nil {
		return err
	}
	if a.Result.SessionID == "" {
		return errors.New("the control's attach gave no session")
	}
	if a, err = ask("Runtime.evaluate", a.Result.SessionID, map[string]string{"expression": "1"}); err != nil {
		return err
	}
	if a.Result.Result == nil || string(a.Result.Result.Value) != "1" {
		return errors.New("the control's evaluate did not return 1")
	}
	return nil
}

// cycle runs probe cycle n: the attach to the page target and, when a
// session comes back, the evaluate of 1 over it.
func (p *prober) cycle(n int) (attach, eval step, err error) {
	eval = step{kind: "not sent"}
	id, err := p.send("Target.attachToTarget", "", map[string]any{"targetId": p.target, "flatten": true})
	if err != nil {
		return attach, eval, err
	}
	a, err := p.read(id, p.l.After(stepWait))
	if err != nil {
		return attach, eval, err
	}
	attach = judge(a, "session")
	if attach.kind == "session" && a.Result.SessionID == "" {
		attach = step{kind: "refused", why: "the reply holds no session"}
	}
	if attach.kind != "session" {
		return attach, eval, nil
	}
	if id, err = p.send("Runtime.evaluate", a.Result.SessionID, map[string]string{"expression": "1"}); err != nil {
		return attach, eval, err
	}
	p.evals[id] = n
	if a, err = p.read(id, p.l.After(stepWait)); err != nil {
		return attach, eval, err
	}
	return attach, judge(a, "result"), nil
}
