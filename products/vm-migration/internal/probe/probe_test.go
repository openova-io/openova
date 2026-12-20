package probe

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

func TestReasonsAreOneClosedList(t *testing.T) {
	seen := map[result.Reason]bool{}
	for _, r := range Reasons() {
		if seen[r] {
			t.Fatalf("reason %s listed twice", r)
		}
		seen[r] = true
	}
	if len(seen) != 11 {
		t.Fatalf("Reasons() = %d reasons, want 11", len(seen))
	}
	verdicts := map[result.Reason]bool{Answered: true, Refused: true, NoRoute: true, TimedOut: true}
	noAnswer := map[result.Reason]bool{Refused: true, NoRoute: true, TimedOut: true}
	for _, r := range append(Reasons(), result.ReadFailed, result.Timeout, "") {
		if got := Verdict(r); got != verdicts[r] {
			t.Errorf("Verdict(%q) = %v, want %v", r, got, verdicts[r])
		}
		if got := NoAnswer(r); got != noAnswer[r] {
			t.Errorf("NoAnswer(%q) = %v, want %v", r, got, noAnswer[r])
		}
	}
}

func dialErr(errno syscall.Errno) error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: errno}}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestClassify(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want result.Reason
	}{
		{"refused", dialErr(syscall.ECONNREFUSED), Refused},
		{"no route to host", dialErr(syscall.EHOSTUNREACH), NoRoute},
		{"network unreachable", dialErr(syscall.ENETUNREACH), NoNetwork},
		{"network down", dialErr(syscall.ENETDOWN), NoNetwork},
		{"no address of its own", dialErr(syscall.EADDRNOTAVAIL), NoNetwork},
		{"name not resolved", &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "src", IsNotFound: true}}, NotResolved},
		{"resolver timed out", &net.DNSError{Err: "timeout", Name: "src", IsTimeout: true}, NotResolved},
		{"attempt ran out of time", context.DeadlineExceeded, TimedOut},
		{"deadline of the connection", &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, TimedOut},
		{"a net error that timed out", &net.OpError{Op: "dial", Err: timeoutErr{}}, TimedOut},
		{"anything else", errors.New("socket: too many open files"), DialFailed},
	} {
		if got := Classify(c.err); got != c.want {
			t.Errorf("%s: Classify = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestCheck(t *testing.T) {
	long := strings.Repeat("a", 63)
	for _, c := range []struct {
		name    string
		address string
		ports   []string
		want    string // "" = accepted
	}{
		{"IPv4", "10.0.0.5", []string{"22"}, ""},
		{"IPv6", "fd00::5", []string{"22", "3389"}, ""},
		{"host name", "src-1.example", []string{"1", "65535"}, ""},
		{"longest label", long + ".example", []string{"22"}, ""},
		{"no address", "", []string{"22"}, "--address is required"},
		{"space in the name", "src 1", []string{"22"}, "neither an IP address"},
		{"empty label", "src..example", []string{"22"}, "neither an IP address"},
		{"label too long", long + "a.example", []string{"22"}, "neither an IP address"},
		{"name too long", strings.Repeat(long+".", 4) + "ab", []string{"22"}, "neither an IP address"},
		{"no port", "10.0.0.5", nil, "at least one --port"},
		{"port 0", "10.0.0.5", []string{"0"}, `--port "0"`},
		{"port above the range", "10.0.0.5", []string{"22", "65536"}, `--port "65536"`},
		{"port not a number", "10.0.0.5", []string{"ssh"}, `--port "ssh"`},
	} {
		ports, err := Check(c.address, c.ports)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: Check: %v", c.name, err)
		case c.want == "" && len(ports) != len(c.ports):
			t.Errorf("%s: Check = %v, want %d ports", c.name, ports, len(c.ports))
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: Check error = %v, want %q", c.name, err, c.want)
		}
	}
}

// conn is a connection that records its close.
type conn struct {
	net.Conn
	closed bool
}

func (c *conn) Close() error { c.closed = true; return nil }

// fake is a prober on a fake clock: Sleep moves the clock, and dial answers
// from a list per port, the last answer repeating.
type fake struct {
	now    time.Time
	sleeps int
	dials  []string
	ends   map[string][]error
	conn   *conn
	stop   error
}

func newFake(ends map[string][]error) *fake {
	return &fake{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), ends: ends, conn: &conn{}}
}

func (f *fake) prober(wait time.Duration) Prober {
	return Prober{
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if network != "tcp" {
				return nil, errors.New("network " + network)
			}
			f.dials = append(f.dials, address)
			list := f.ends[address]
			if len(list) == 0 {
				return nil, errors.New("no end for " + address)
			}
			err := list[0]
			if len(list) > 1 {
				f.ends[address] = list[1:]
			}
			if err == nil {
				return f.conn, nil
			}
			return nil, err
		},
		Now: func() time.Time { return f.now },
		Sleep: func(_ context.Context, d time.Duration) error {
			if f.stop != nil {
				return f.stop
			}
			f.sleeps++
			f.now = f.now.Add(d)
			return nil
		},
		Wait: wait, Try: time.Second, Pause: 10 * time.Second,
	}
}

func TestProbe(t *testing.T) {
	refused, noRoute, timedOut := dialErr(syscall.ECONNREFUSED), dialErr(syscall.EHOSTUNREACH), context.DeadlineExceeded
	for _, c := range []struct {
		name   string
		ports  []int
		ends   map[string][]error
		stop   error
		want   result.Reason
		port   int
		dials  int
		sleeps int
		msg    string
	}{
		{"the second port answers", []int{22, 3389}, map[string][]error{"10.0.0.5:22": {refused}, "10.0.0.5:3389": {nil}}, nil, Answered, 3389, 2, 0, "10.0.0.5:3389 answered"},
		{"a later round answers", []int{22}, map[string][]error{"10.0.0.5:22": {refused, timedOut, nil}}, nil, Answered, 22, 3, 2, "answered"},
		{"refused for the whole wait", []int{22}, map[string][]error{"10.0.0.5:22": {refused}}, nil, Refused, 22, 4, 3, "nothing answered on 10.0.0.5 within 30s"},
		{"no route for the whole wait", []int{22, 80}, map[string][]error{"10.0.0.5:22": {noRoute}, "10.0.0.5:80": {noRoute}}, nil, NoRoute, 80, 8, 3, "within 30s"},
		{"timed out for the whole wait", []int{22}, map[string][]error{"10.0.0.5:22": {timedOut}}, nil, TimedOut, 22, 4, 3, "deadline exceeded"},
		{"could not try ends at once", []int{22, 80}, map[string][]error{"10.0.0.5:22": {dialErr(syscall.ENETUNREACH)}}, nil, NoNetwork, 22, 1, 0, "network is unreachable"},
		{"stopped in the pause", []int{22}, map[string][]error{"10.0.0.5:22": {refused}}, context.Canceled, Stopped, 22, 1, 0, "stopped before an answer"},
		{"bad port", []int{0}, nil, nil, BadArguments, 0, 0, 0, `--port "0"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(c.ends)
			f.stop = c.stop
			o := f.prober(30*time.Second).Probe(context.Background(), "10.0.0.5", c.ports)
			if o.Reason != c.want || o.Port != c.port || !strings.Contains(o.Message, c.msg) {
				t.Fatalf("Probe = %+v, want %s on port %d with %q", o, c.want, c.port, c.msg)
			}
			if len(f.dials) != c.dials || f.sleeps != c.sleeps {
				t.Fatalf("dials %v, sleeps %d; want %d dials, %d sleeps", f.dials, f.sleeps, c.dials, c.sleeps)
			}
			if o.Reason == Answered && !f.conn.closed {
				t.Fatal("the connection that answered was not closed")
			}
		})
	}
}

func TestProbeStoppedDuringAnAttempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := newFake(map[string][]error{"10.0.0.5:22": {context.Canceled}})
	o := f.prober(time.Minute).Probe(ctx, "10.0.0.5", []int{22})
	if o.Reason != Stopped {
		t.Fatalf("Probe = %+v, want Stopped", o)
	}
}

func TestProbeOnTheNetwork(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	port := l.Addr().(*net.TCPAddr).Port
	if o := New(0).Probe(context.Background(), "127.0.0.1", []int{port}); o.Reason != Answered || o.Port != port {
		t.Fatalf("Probe of a listener = %+v, want Answered", o)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	if o := New(0).Probe(context.Background(), "127.0.0.1", []int{closed}); o.Reason != Refused {
		t.Fatalf("Probe of a closed port = %+v, want ConnectionRefused", o)
	}
}

func TestSleep(t *testing.T) {
	if err := sleep(context.Background(), 0); err != nil {
		t.Fatalf("sleep(0) = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("sleep on a stopped context = %v, want canceled", err)
	}
}

func TestSourceOff(t *testing.T) {
	off, on := false, true
	for _, c := range []struct {
		data any
		want bool
	}{
		{Data{Port: 22, PoweredOn: &off}, true},
		{Data{Port: 22, PoweredOn: &on}, false},
		{Data{Port: 22}, false},
		{nil, false},
		{"not data", false},
		// The reading is there but the data does not parse: not a reading.
		{json.RawMessage(`{"poweredOn":false,"port":"22"}`), false},
	} {
		raw, err := json.Marshal(c.data)
		if err != nil {
			t.Fatal(err)
		}
		if got := SourceOff(raw); got != c.want {
			t.Errorf("SourceOff(%s) = %v, want %v", raw, got, c.want)
		}
	}
	if SourceOff(nil) {
		t.Error("SourceOff(no data) = true")
	}
}
