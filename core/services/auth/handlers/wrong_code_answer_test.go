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
func (f *fakeValkey) useCode(key, countKey, presented, allowed string) (codeVerdict, int) {
	code, waits := f.values[key]
	if !waits {
		return codeNone, 0
	}
	n, err := strconv.Atoi(f.values[countKey])
	verdict := codeWrong
	limit, _ := strconv.Atoi(allowed)
	switch {
	case err != nil:
		verdict, n = codeNone, 0
	case code == presented:
		verdict, n = codeAccepted, 0
	default:
		if n++; n >= limit {
			verdict = codeExhausted
		}
	}
	if verdict == codeWrong {
		f.values[countKey] = strconv.Itoa(n)
	} else {
		delete(f.values, key)
		delete(f.values, countKey)
	}
	return verdict, n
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
	case "DEL":
		delete(f.values, cmd[1])
		return ":1\r\n"
	case "EVAL":
		// EVAL script count-of-keys keys... arguments...
		switch {
		case cmd[1] == putCodeScript && len(cmd) == 7:
			f.values[cmd[3]], f.values[cmd[4]] = cmd[5], "0"
			return ":1\r\n"
		case cmd[1] == useCodeScript && len(cmd) == 7:
			verdict, attempts := f.useCode(cmd[3], cmd[4], cmd[5], cmd[6])
			return fmt.Sprintf("*2\r\n:%d\r\n:%d\r\n", verdict, attempts)
		case cmd[1] == countCallerScript && len(cmd) == 5:
			n, _ := strconv.Atoi(f.values[cmd[3]])
			f.values[cmd[3]] = strconv.Itoa(n + 1)
			return fmt.Sprintf("*2\r\n:%d\r\n:%s\r\n", n+1, cmd[4])
		}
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
	if err := putCode(context.Background(), c, email, "123456", time.Minute); err != nil {
		t.Fatal(err)
	}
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

// A wrong code that cannot be counted would be free: without a usable count the
// code itself is taken away, also from the one who knows it.
func TestACodeWithoutItsCountIsNoCode(t *testing.T) {
	onEachStore(t, func(t *testing.T, c valkey.Client) {
		for name, spoil := range map[string]func(string){
			"the count is missing": func(email string) {
				if err := c.Do(context.Background(), c.B().Del().Key(attemptsKey(email)).Build()).Error(); err != nil {
					t.Fatal(err)
				}
			},
			"the count is no number": func(email string) { set(t, c, attemptsKey(email), "not a number") },
		} {
			for _, first := range []string{"000000", "123456"} {
				h, email := &Handler{Valkey: c}, waitingCode(t, c)
				spoil(email)
				for _, code := range []string{first, "123456"} {
					if got := refusalOf(t, present(h, email, code)); got["error"] != "invalid or expired code" {
						t.Errorf("%s: %s answered %v", name, code, got)
					}
				}
			}
		}
	})
}
