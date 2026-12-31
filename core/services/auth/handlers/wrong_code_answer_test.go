package handlers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

// fakeValkey speaks the few commands the verify handler sends, so the real
// client and the real handler run without a server. It takes one command at a
// time, as the server does.
type fakeValkey struct {
	mu     sync.Mutex
	values map[string]string
}

// useCode does what useCodeScript does. That the two agree is shown by the same
// tests on a real server (onEachStore).
func (f *fakeValkey) useCode(key, attemptsKey, presented, allowed string) (codeVerdict, int) {
	code, waits := f.values[key]
	if !waits {
		return codeNone, 0
	}
	if code == presented {
		delete(f.values, key)
		delete(f.values, attemptsKey)
		return codeAccepted, 0
	}
	n := 0
	if counted, ok := f.values[attemptsKey]; ok {
		var err error
		if n, err = strconv.Atoi(counted); err != nil {
			return codeWrong, 0
		}
	}
	n++
	f.values[attemptsKey] = strconv.Itoa(n)
	if limit, _ := strconv.Atoi(allowed); n >= limit {
		delete(f.values, key)
		delete(f.values, attemptsKey)
		return codeExhausted, n
	}
	return codeWrong, n
}

func (f *fakeValkey) reply(cmd []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch strings.ToUpper(cmd[0]) {
	case "PING":
		return "+PONG\r\n"
	case "SET":
		f.values[cmd[1]] = cmd[2]
		return "+OK\r\n"
	case "EVAL":
		// EVAL script 2 code-key attempts-key code allowed life
		if len(cmd) != 8 || cmd[1] != useCodeScript || cmd[2] != "2" {
			return "-ERR unknown script\r\n"
		}
		verdict, attempts := f.useCode(cmd[3], cmd[4], cmd[5], cmd[6])
		return fmt.Sprintf("*2\r\n:%d\r\n:%d\r\n", verdict, attempts)
	case "INCR":
		n, _ := strconv.Atoi(f.values[cmd[1]])
		f.values[cmd[1]] = strconv.Itoa(n + 1)
		return fmt.Sprintf(":%d\r\n", n+1)
	case "EXPIRE":
		return ":1\r\n"
	}
	return "-ERR unknown command\r\n"
}

func (f *fakeValkey) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	number := func(prefix string) (int, error) {
		line, err := r.ReadString('\n')
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(line), prefix))
	}
	for {
		n, err := number("*")
		if err != nil || n < 1 {
			return
		}
		cmd := make([]string, n)
		for i := range cmd {
			size, err := number("$")
			if err != nil {
				return
			}
			buf := make([]byte, size+2)
			if _, err := io.ReadFull(r, buf); err != nil {
				return
			}
			cmd[i] = string(buf[:size])
		}
		if _, err := io.WriteString(conn, f.reply(cmd)); err != nil {
			return
		}
	}
}

func fakeClient(t *testing.T) valkey.Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	f := &fakeValkey{values: map[string]string{}}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return clientOf(t, ln.Addr().String())
}

func clientOf(t *testing.T, addr string) valkey.Client {
	t.Helper()
	client, err := valkey.NewClient(valkey.ClientOption{
		InitAddress:       []string{addr},
		AlwaysRESP2:       true,
		DisableCache:      true,
		ForceSingleClient: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

// onEachStore runs test on the fake and, where REDIS_ADDR names a server
// (`with-valkey go test`), on a real one.
func onEachStore(t *testing.T, test func(*testing.T, valkey.Client)) {
	t.Run("fake", func(t *testing.T) { test(t, fakeClient(t)) })
	if addr := os.Getenv("REDIS_ADDR"); addr != "" {
		t.Run("valkey", func(t *testing.T) { test(t, clientOf(t, addr)) })
	}
}

// waitingCode lays the code 123456 for a new address and returns the address.
func waitingCode(t *testing.T, c valkey.Client) string {
	t.Helper()
	email := uuid.NewString() + "@example.test"
	set(t, c, "magic:"+email, "123456")
	return email
}

func set(t *testing.T, c valkey.Client, key, value string) {
	t.Helper()
	if err := c.Do(context.Background(), c.B().Set().Key(key).Value(value).Ex(time.Minute).Build()).Error(); err != nil {
		t.Fatal(err)
	}
}

// present sends one code, each time from another address of the network: the
// limit per source is not what these tests are about.
func present(h *Handler, email, code string) *httptest.ResponseRecorder {
	body := strings.NewReader(`{"email":"` + strings.ToUpper(email) + `","code":"` + code + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/auth/verify", body)
	req.Header.Set("X-Forwarded-For", uuid.NewString())
	rec := httptest.NewRecorder()
	h.VerifyMagicLink(rec, req)
	return rec
}

func refusalOf(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401: %s", rec.Code, rec.Body)
	}
	var answer map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatalf("answer is not JSON: %v", err)
	}
	return answer
}

func TestAWrongCodeSaysHowManyAttemptsAreLeft(t *testing.T) {
	onEachStore(t, func(t *testing.T, c valkey.Client) {
		h, email := &Handler{Valkey: c}, waitingCode(t, c)
		for left := magicMaxAttempts - 1; left > 0; left-- {
			got := refusalOf(t, present(h, email, "000000"))
			if got["error"] != "pin-invalid" || got["attemptsRemaining"] != float64(left) {
				t.Fatalf("answer %v, want pin-invalid with %d attempts left", got, left)
			}
		}
		if got := refusalOf(t, present(h, email, "000000")); got["error"] != "code invalidated after too many attempts" {
			t.Fatalf("the last wrong attempt answered %v", got)
		}
		// The code is gone: the right one no longer signs in.
		if got := refusalOf(t, present(h, email, "123456")); got["error"] != "invalid or expired code" {
			t.Fatalf("the code outlived its attempts: %v", got)
		}
	})
}

func TestAnUncountedWrongCodeCarriesNoNumber(t *testing.T) {
	onEachStore(t, func(t *testing.T, c valkey.Client) {
		h, email := &Handler{Valkey: c}, waitingCode(t, c)
		set(t, c, "magic:"+email+":attempts", "not a number")

		got := refusalOf(t, present(h, email, "000000"))
		if got["error"] != "pin-invalid" {
			t.Fatalf("answer %v, want pin-invalid", got)
		}
		if n, ok := got["attemptsRemaining"]; ok {
			t.Fatalf("an attempt that was not counted answered with %v left", n)
		}
	})
}
