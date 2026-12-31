package handlers

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/valkey-io/valkey-go"
)

// fakeValkey speaks the few commands the verify handler sends, so the real
// client and the real handler run without a server.
type fakeValkey struct {
	mu       sync.Mutex
	values   map[string]string
	failIncr string // an INCR of this key answers with an error
}

func (f *fakeValkey) reply(cmd []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch strings.ToUpper(cmd[0]) {
	case "PING":
		return "+PONG\r\n"
	case "GET":
		v, ok := f.values[cmd[1]]
		if !ok {
			return "$-1\r\n"
		}
		return fmt.Sprintf("$%d\r\n%s\r\n", len(v), v)
	case "INCR":
		if cmd[1] == f.failIncr {
			return "-ERR not counted\r\n"
		}
		n, _ := strconv.Atoi(f.values[cmd[1]])
		f.values[cmd[1]] = strconv.Itoa(n + 1)
		return fmt.Sprintf(":%d\r\n", n+1)
	case "EXPIRE":
		return ":1\r\n"
	case "DEL":
		delete(f.values, cmd[1])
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

func handlerOn(t *testing.T, f *fakeValkey) *Handler {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	client, err := valkey.NewClient(valkey.ClientOption{
		InitAddress:       []string{ln.Addr().String()},
		AlwaysRESP2:       true,
		DisableCache:      true,
		ForceSingleClient: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return &Handler{Valkey: client}
}

func verifyCode(t *testing.T, h *Handler, code string) map[string]any {
	t.Helper()
	body := strings.NewReader(`{"email":"Buyer@example.test","code":"` + code + `"}`)
	rec := httptest.NewRecorder()
	h.VerifyMagicLink(rec, httptest.NewRequest(http.MethodPost, "/auth/verify", body))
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
	h := handlerOn(t, &fakeValkey{values: map[string]string{"magic:buyer@example.test": "123456"}})

	for left := magicMaxAttempts - 1; left > 0; left-- {
		got := verifyCode(t, h, "000000")
		if got["error"] != "pin-invalid" || got["attemptsRemaining"] != float64(left) {
			t.Fatalf("answer %v, want pin-invalid with %d attempts left", got, left)
		}
	}
	if got := verifyCode(t, h, "000000"); got["error"] != "code invalidated after too many attempts" {
		t.Fatalf("the last wrong attempt answered %v", got)
	}
	// The code is gone: the right one no longer signs in.
	if got := verifyCode(t, h, "123456"); got["error"] != "invalid or expired code" {
		t.Fatalf("the code outlived its attempts: %v", got)
	}
}

func TestAnUncountedWrongCodeCarriesNoNumber(t *testing.T) {
	h := handlerOn(t, &fakeValkey{
		values:   map[string]string{"magic:buyer@example.test": "123456"},
		failIncr: "magic:buyer@example.test:attempts",
	})

	got := verifyCode(t, h, "000000")
	if got["error"] != "pin-invalid" {
		t.Fatalf("answer %v, want pin-invalid", got)
	}
	if n, ok := got["attemptsRemaining"]; ok {
		t.Fatalf("an attempt that was not counted answered with %v left", n)
	}
}
