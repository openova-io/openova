// Package probe is what `vmcopy probe` does and the closed list of what a
// probe can end in. The controller imports the list to tell a verdict on the
// source's address (it answered, or it did not) from a probe that could not
// try, which is no verdict and is tried again.
package probe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// The reasons a probe ends in. Answered is the only good end; it is written as
// an ok result whose data names the port. Every other reason is the reason of
// the result's error.
const (
	// Answered: a port took the connection.
	Answered result.Reason = "Answered"

	// Did not answer, for the whole wait: a verdict on the address.

	// Refused: the address answered that nothing listens on the port.
	Refused result.Reason = "ConnectionRefused"
	// NoRoute: the probe's own network has no route to the address; the host
	// is not there.
	NoRoute result.Reason = "NoRouteToHost"
	// TimedOut: no connection attempt ended before its time ran out.
	TimedOut result.Reason = "TimedOut"

	// Could not try: no verdict.

	// BadArguments: the address or the ports cannot be used.
	BadArguments result.Reason = "BadArguments"
	// NoNetwork: the probe has no network of its own to reach the address.
	NoNetwork result.Reason = "NoNetwork"
	// NotResolved: the name of the address did not resolve.
	NotResolved result.Reason = "NameNotResolved"
	// DialFailed: a connection attempt failed for a reason not named above.
	DialFailed result.Reason = "DialFailed"
	// Stopped: the probe was stopped before it ended.
	Stopped result.Reason = "Stopped"
	// SourceUnread: the address answered but the provider could not be read
	// to say whether the source is powered on and holds the address.
	SourceUnread result.Reason = "SourceUnread"
	// NotTheSource: the address answered but the provider reads the source
	// powered off, gone, or without the address on any of its cards.
	NotTheSource result.Reason = "NotTheSource"
)

// Reasons returns every reason a probe can end in.
func Reasons() []result.Reason {
	return []result.Reason{
		Answered,
		Refused, NoRoute, TimedOut,
		BadArguments, NoNetwork, NotResolved, DialFailed, Stopped, SourceUnread, NotTheSource,
	}
}

// NoAnswer says the reason is the verdict that the address did not answer.
func NoAnswer(r result.Reason) bool {
	return r == Refused || r == NoRoute || r == TimedOut
}

// Verdict says the reason is a verdict on the address: it answered, or it did
// not. Every other reason is a probe that could not try.
func Verdict(r result.Reason) bool {
	return r == Answered || NoAnswer(r)
}

// Data is the data of a probe's result: the port that answered, or that was
// tried last, and what the provider reads of the source's power, when the
// probe is tied to the source and could read it.
type Data struct {
	Port      int   `json:"port,omitempty"`
	PoweredOn *bool `json:"poweredOn,omitempty"`
}

// SourceOff says the data of a probe's result holds the provider's reading
// that the source is powered off. Data without the reading is not that.
func SourceOff(raw json.RawMessage) bool {
	var d Data
	if json.Unmarshal(raw, &d) != nil {
		return false
	}
	return d.PoweredOn != nil && !*d.PoweredOn
}

// Outcome is the end of a probe: its reason, the port it ended on and what
// happened.
type Outcome struct {
	Reason  result.Reason
	Port    int
	Message string
}

// The waits of a probe that New sets.
const (
	DefaultWait = 5 * time.Minute
	tryFor      = 5 * time.Second
	pauseFor    = 5 * time.Second
)

// Prober tries the ports of an address in rounds until one answers, a probe
// cannot try, or the wait is over.
type Prober struct {
	Dial  func(ctx context.Context, network, address string) (net.Conn, error)
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
	// Wait is how long the probe keeps trying before no answer is its end.
	Wait time.Duration
	// Try is how long one connection attempt may take.
	Try time.Duration
	// Pause is the pause between two rounds over the ports.
	Pause time.Duration
}

// New returns a prober that dials over the network and waits on the clock.
func New(wait time.Duration) Prober {
	d := &net.Dialer{}
	return Prober{Dial: d.DialContext, Now: time.Now, Sleep: sleep, Wait: wait, Try: tryFor, Pause: pauseFor}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Check reads the address and the ports of a probe: an IP address or a host
// name, and at least one port from 1 to 65535.
func Check(address string, ports []string) ([]int, error) {
	if address == "" {
		return nil, errors.New("--address is required")
	}
	if net.ParseIP(address) == nil && !hostName(address) {
		return nil, fmt.Errorf("--address %q is neither an IP address nor a host name", address)
	}
	if len(ports) == 0 {
		return nil, errors.New("at least one --port is required")
	}
	out := make([]int, 0, len(ports))
	for _, s := range ports {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("--port %q is not a port from 1 to 65535", s)
		}
		out = append(out, n)
	}
	return out, nil
}

const hostChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-"

func hostName(s string) bool {
	if len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || strings.Trim(label, hostChars) != "" {
			return false
		}
	}
	return true
}

// Probe tries each port of the address in turn. The first port that answers,
// or the first attempt that cannot try, ends the probe at once. No answer is
// the end only when a round over the ports ends after the whole wait.
func (p Prober) Probe(ctx context.Context, address string, ports []int) Outcome {
	raw := make([]string, len(ports))
	for i, port := range ports {
		raw[i] = strconv.Itoa(port)
	}
	if _, err := Check(address, raw); err != nil {
		return Outcome{Reason: BadArguments, Message: err.Error()}
	}
	end := p.Now().Add(p.Wait)
	for {
		var last Outcome
		for _, port := range ports {
			o := p.try(ctx, address, port)
			if !NoAnswer(o.Reason) {
				return o
			}
			last = o
		}
		if !p.Now().Before(end) {
			last.Message = fmt.Sprintf("nothing answered on %s within %s; last: %s", address, p.Wait, last.Message)
			return last
		}
		if err := p.Sleep(ctx, p.Pause); err != nil {
			return Outcome{Reason: Stopped, Port: last.Port, Message: "the probe was stopped before an answer: " + err.Error()}
		}
	}
}

func (p Prober) try(ctx context.Context, address string, port int) Outcome {
	at := net.JoinHostPort(address, strconv.Itoa(port))
	tctx, cancel := context.WithTimeout(ctx, p.Try)
	defer cancel()
	conn, err := p.Dial(tctx, "tcp", at)
	if err == nil {
		_ = conn.Close()
		return Outcome{Reason: Answered, Port: port, Message: at + " answered"}
	}
	if ctx.Err() != nil {
		return Outcome{Reason: Stopped, Port: port, Message: "the probe was stopped: " + ctx.Err().Error()}
	}
	return Outcome{Reason: Classify(err), Port: port, Message: err.Error()}
}

// Classify names why a connection attempt failed.
func Classify(err error) result.Reason {
	var dns *net.DNSError
	var ne net.Error
	switch {
	case errors.As(err, &dns):
		return NotResolved
	case errors.Is(err, syscall.ECONNREFUSED):
		return Refused
	case errors.Is(err, syscall.EHOSTUNREACH):
		return NoRoute
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.ENETDOWN), errors.Is(err, syscall.EADDRNOTAVAIL):
		return NoNetwork
	case errors.As(err, &ne) && ne.Timeout():
		return TimedOut
	}
	return DialFailed
}
