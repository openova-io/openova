package givenserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
)

// TestMain gives every server of this package's tests five seconds to answer: a
// try that gets no answer takes the whole time.
func TestMain(m *testing.M) {
	dialTimeout = 5 * time.Second
	os.Exit(m.Run())
}

// answerWithin shortens the time a server has to answer until t ends.
func answerWithin(t *testing.T, d time.Duration) {
	t.Helper()
	before := dialTimeout
	dialTimeout = d
	t.Cleanup(func() { dialTimeout = before })
}

// closedPort is an address on which nothing listens.
func closedPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	must(t, l.Close())
	return l.Addr().String()
}

// silentMachine is an address from which not even a refusal comes: a socket
// whose queue of waiting connections is full drops every further one.
func silentMachine(t *testing.T) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	must(t, err)
	t.Cleanup(func() { _ = syscall.Close(fd) })
	must(t, syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}))
	must(t, syscall.Listen(fd, 0))
	name, err := syscall.Getsockname(fd)
	must(t, err)
	addr := fmt.Sprintf("127.0.0.1:%d", name.(*syscall.SockaddrInet4).Port)
	for range 16 {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			return addr
		}
		t.Cleanup(func() { _ = c.Close() })
	}
	t.Fatal("the queue never filled")
	return ""
}

// listening is a machine that takes the connection and then does answer.
func listening(t *testing.T, answer func(net.Conn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go answer(c)
		}
	}()
	return l.Addr().String()
}

// INF-651: whatever way a server gives no answer, the try of its credentials,
// the look before the plan and the first boot end with the same sentence, after
// the same time. The sentence names no address and not what the connection said.
func TestAServerThatDoesNotAnswerIsOneSentence(t *testing.T) {
	const limit = 1500 * time.Millisecond
	outboundtest.StandIns(t)
	m := newStandIn(t)
	p := adapter(t, newRegistry(t, "amd64", false))
	answerWithin(t, limit)
	ways := map[string]func(providers.ProvisionSpec) error{
		"try": func(s providers.ProvisionSpec) error { return p.ValidateCreds(t.Context(), s.Creds) },
		"before the plan": func(s providers.ProvisionSpec) error {
			_, err := p.Preflight(t.Context(), providers.PreflightInput{Spec: s})
			return err
		},
		"first boot": func(s providers.ProvisionSpec) error {
			_, err := p.PostApply(t.Context(), providers.PostApplyInput{Spec: s, Outputs: map[string]any{outputDocument: map[string]any{"site-1": testDoc}}})
			return err
		},
	}
	for where, addr := range map[string]string{
		"a closed port":    closedPort(t),
		"a silent machine": silentMachine(t),
		"a silent service": listening(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) }),
		"another service":  listening(t, func(c net.Conn) { _, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n"); _ = c.Close() }),
	} {
		for way, run := range ways {
			s := m.spec()
			s.Creds.Raw[fieldAddress] = addr
			began := time.Now()
			err := run(s)
			took := time.Since(began)
			if err == nil || err.Error() != noAnswer || providers.NoAnswerText(err, "") != noAnswer || errors.Unwrap(err) == nil {
				t.Errorf("%s, %s: %v; want the one sentence with its cause", way, where, err)
			}
			if took < limit || took > limit+time.Second {
				t.Errorf("%s, %s: after %v; want %v", way, where, took, limit)
			}
		}
	}
	// A server that answers and refuses the key says so at once.
	s := m.spec()
	s.Creds.Raw[fieldKey], _ = newKey(t)
	began := time.Now()
	if err := p.ValidateCreds(t.Context(), s.Creds); !errors.Is(err, errRefusedKey) || time.Since(began) >= limit {
		t.Errorf("a refused key: %v after %v", err, time.Since(began))
	}
}

// NoAnswerSentence and UnansweredTries are for the test of the page, which is
// outside this package.
const NoAnswerSentence = noAnswer

// UnansweredTries are the credentials of servers that give no answer.
func UnansweredTries(t *testing.T) map[string]map[string]string {
	t.Helper()
	outboundtest.StandIns(t)
	answerWithin(t, time.Second)
	tries := map[string]map[string]string{"a closed port": owner(t), "a silent machine": owner(t)}
	tries["a closed port"][fieldAddress] = closedPort(t)
	tries["a silent machine"][fieldAddress] = silentMachine(t)
	return tries
}

// A run that is ended does not wait for the server.
func TestAnEndedRunDoesNotWaitForTheServer(t *testing.T) {
	outboundtest.StandIns(t)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, err := dial(ctx, login{addr: closedPort(t)})
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), noAnswer) || time.Since(began) > 5*time.Second {
		t.Errorf("%v after %v; want the end of the run", err, time.Since(began))
	}
}
