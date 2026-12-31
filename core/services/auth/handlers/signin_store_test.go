package handlers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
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

// realStore returns the address of the server that REDIS_ADDR names. What a key
// lives for, only a real server can say. The check round sets the variable and
// lets no test be skipped.
func realStore(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR names no Valkey (with-valkey go test ./...)")
	}
	return addr
}

// life returns how long key still lives: negative without an end or a key.
func life(t *testing.T, c valkey.Client, key string) time.Duration {
	t.Helper()
	ms, err := c.Do(context.Background(), c.B().Pttl().Key(key).Build()).AsInt64()
	if err != nil {
		t.Fatal(err)
	}
	return time.Duration(ms) * time.Millisecond
}

// mailbox is a mail server that hands over every code it is sent.
func mailbox(t *testing.T) (host, port string, codes <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	got := make(chan string, 100)
	serve := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		_, _ = fmt.Fprint(conn, "220 mail\r\n")
		for in := bufio.NewScanner(conn); in.Scan(); {
			switch line := in.Text(); {
			case strings.HasPrefix(line, "DATA"):
				_, _ = fmt.Fprint(conn, "354 go\r\n")
				continue
			case strings.HasPrefix(line, "Your login code: "):
				got <- strings.TrimPrefix(line, "Your login code: ")
				continue
			case strings.HasPrefix(line, "QUIT"):
				_, _ = fmt.Fprint(conn, "221 bye\r\n")
				return
			case line == "." || strings.HasPrefix(line, "EHLO") || strings.HasPrefix(line, "MAIL") || strings.HasPrefix(line, "RCPT"):
				_, _ = fmt.Fprint(conn, "250 ok\r\n")
			}
		}
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	host, port, _ = net.SplitHostPort(ln.Addr().String())
	return host, port, got
}

// replica is one running copy of the service: its own handler and its own
// connection to the shared store.
func replica(t *testing.T, addr, smtpHost, smtpPort string) *Handler {
	t.Helper()
	return &Handler{Valkey: clientOf(t, addr), SMTPHost: smtpHost, SMTPPort: smtpPort, FromEmail: "noreply@example.test"}
}

func ask(h *Handler, email, caller string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"email": email})
	req := httptest.NewRequest(http.MethodPost, "/auth/magic-link", strings.NewReader(string(body)))
	req.Header.Set("X-Forwarded-For", caller)
	rec := httptest.NewRecorder()
	h.SendMagicLink(rec, req)
	return rec
}

func otherThan(code string) string {
	if code == "000000" {
		return "000001"
	}
	return "000000"
}

// The count is one for all replicas, outlives a restart of the service, keeps
// the life of its code whatever is typed, and starts again with a new code.
func TestTheCountIsSharedOutlivesARestartAndEndsWithItsCode(t *testing.T) {
	addr := realStore(t)
	host, port, codes := mailbox(t)
	a, b := replica(t, addr, host, port), replica(t, addr, host, port)
	email := uuid.NewString() + "@example.test"
	newCode := func(h *Handler) string {
		t.Helper()
		if rec := ask(h, email, uuid.NewString()); rec.Code != http.StatusOK {
			t.Fatalf("a new code: %d %s", rec.Code, rec.Body)
		}
		return <-codes
	}
	left := func(h *Handler, code string, want int) {
		t.Helper()
		if got := refusalOf(t, present(h, email, code)); got["attemptsRemaining"] != float64(want) {
			t.Fatalf("answer %v, want %d attempts left", got, want)
		}
	}
	sameLife := func() {
		t.Helper()
		count, code := life(t, a.Valkey, attemptsKey(email)), life(t, a.Valkey, codeKey(email))
		if apart := (count - code).Abs(); count <= 0 || code <= 0 || code > magicCodeTTL || apart > 100*time.Millisecond {
			t.Fatalf("the count lives %v, its code %v, want the same and at most %v", count, code, magicCodeTTL)
		}
	}

	code := newCode(a)
	sameLife() // before the first wrong attempt
	// Shorten both, as time would: no wrong attempt may prolong the count.
	for _, key := range []string{codeKey(email), attemptsKey(email)} {
		if err := a.Valkey.Do(context.Background(), a.Valkey.B().Pexpire().Key(key).Milliseconds(60_000).Build()).Error(); err != nil {
			t.Fatal(err)
		}
	}
	left(a, otherThan(code), 4)
	left(b, otherThan(code), 3)
	sameLife()
	if got := life(t, a.Valkey, attemptsKey(email)); got > time.Minute {
		t.Fatalf("a wrong attempt prolonged the count to %v", got)
	}

	// Both replicas stop; a new one goes on with the count.
	a.Valkey.Close()
	b.Valkey.Close()
	a, b = replica(t, addr, host, port), replica(t, addr, host, port)
	left(a, otherThan(code), 2)

	// A new code while the count stands: five attempts of its own, and the old
	// code no longer signs in.
	old := code
	for code == old {
		code = newCode(b)
	}
	sameLife()
	left(b, old, 4)
	for want := 3; want > 0; want-- {
		left(a, otherThan(code), want)
	}
	if got := refusalOf(t, present(b, email, otherThan(code))); got["error"] != "code invalidated after too many attempts" {
		t.Fatalf("the last wrong attempt answered %v", got)
	}
	for _, key := range []string{codeKey(email), attemptsKey(email)} {
		if got := life(t, a.Valkey, key); got != -2*time.Millisecond {
			t.Errorf("%s is still there for %v", key, got)
		}
	}
}

// Wrong codes that reach two replicas at the same moment: together no more are
// compared than one code allows.
func TestTwoReplicasCountTogether(t *testing.T) {
	addr := realStore(t)
	both := []*Handler{replica(t, addr, "", ""), replica(t, addr, "", "")}
	email := waitingCode(t, both[0].Valkey)
	bodies := make([]map[string]int, len(both))
	var wg sync.WaitGroup
	for i, h := range both {
		wg.Add(1)
		go func(i int, h *Handler) {
			defer wg.Done()
			_, bodies[i] = atOnce(h, email, "000000", 40)
		}(i, h)
	}
	wg.Wait()
	const gone = `{"error":"invalid or expired code"}` + "\n"
	if compared := 80 - bodies[0][gone] - bodies[1][gone]; compared != magicMaxAttempts {
		t.Errorf("%d wrong codes were compared, want %d: %v", compared, magicMaxAttempts, bodies)
	}
}

// The count ends by itself, together with its code: nobody stays locked out.
func TestTheCountEnds(t *testing.T) {
	c := clientOf(t, realStore(t))
	h, email := &Handler{Valkey: c}, uuid.NewString()+"@example.test"
	if err := putCode(context.Background(), c, email, "123456", 300*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if got := refusalOf(t, present(h, email, "000000")); got["attemptsRemaining"] != float64(4) {
		t.Fatalf("answer %v, want 4 attempts left", got)
	}
	time.Sleep(400 * time.Millisecond)
	if got := refusalOf(t, present(h, email, "123456")); got["error"] != "invalid or expired code" {
		t.Fatalf("after its life the code answered %v", got)
	}
	if got := life(t, c, attemptsKey(email)); got != -2*time.Millisecond {
		t.Fatalf("the count is still there for %v", got)
	}
}

// No address makes the key of a code equal to the key of a count.
func TestNoAddressReachesACount(t *testing.T) {
	for _, victim := range []string{"ada@example.test", "ada@example.test:attempts", ""} {
		for _, address := range []string{victim + ":attempts", "-attempts:" + victim, "magic-attempts:" + victim, victim} {
			if codeKey(address) == attemptsKey(victim) {
				t.Errorf("the code of %q lies on the count of %q", address, victim)
			}
		}
	}
	if strings.HasPrefix(attemptsKey(""), codeKey("")) {
		t.Errorf("a count %q begins like a code %q", attemptsKey(""), codeKey(""))
	}
}

// Both routes take one bare address. Anything else is refused before a request
// is counted, a code is laid or a mail is composed: this handler has no store.
func TestOnlyOneBareAddressIsTaken(t *testing.T) {
	h := &Handler{}
	for _, address := range []string{
		"ada", "ada@example.test:attempts", "Ada <ada@example.test>", "<ada@example.test>",
		"ada@example.test, eve@example.test", "ada@example.test\r\nBcc: eve@example.test",
		"ada@example.test (home)", `"a b"@example.test`, "ada@", "@example.test",
	} {
		body, _ := json.Marshal(map[string]string{"email": address, "code": "123456"})
		for name, route := range map[string]http.HandlerFunc{"issue": h.SendMagicLink, "verify": h.VerifyMagicLink} {
			rec := httptest.NewRecorder()
			route(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body))))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"invalid-email"`) {
				t.Errorf("%s of %q answered %d %s, want 400 invalid-email", name, address, rec.Code, rec.Body)
			}
		}
	}
}

// One caller gets so many requests a minute, on every replica together, and
// reads how long to wait; another caller is not touched.
func TestEachCallerHasALimitWithItsTime(t *testing.T) {
	onEachStore(t, func(t *testing.T, c valkey.Client) {
		both := []*Handler{{Valkey: c}, {Valkey: c}}
		verify := func(h *Handler, caller string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/auth/verify",
				strings.NewReader(`{"email":"`+uuid.NewString()+`@example.test","code":"123456"}`))
			// The gateway puts the caller first and its own peer behind it.
			req.Header.Set("X-Forwarded-For", caller+", 10.0.0.1")
			rec := httptest.NewRecorder()
			h.VerifyMagicLink(rec, req)
			return rec
		}
		caller := uuid.NewString()
		for i := range magicRateMax {
			if rec := verify(both[i%2], caller); rec.Code != http.StatusUnauthorized {
				t.Fatalf("request %d answered %d", i+1, rec.Code)
			}
		}
		rec := verify(both[0], caller)
		var answer struct {
			RetryAfter int `json:"retry_after"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusTooManyRequests || answer.RetryAfter < 50 || answer.RetryAfter > 60 ||
			rec.Header().Get("Retry-After") != strconv.Itoa(answer.RetryAfter) {
			t.Errorf("over the limit: %d, header %q, body %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
		}
		if rec := verify(both[1], uuid.NewString()); rec.Code != http.StatusUnauthorized {
			t.Errorf("another caller answered %d", rec.Code)
		}
	})
}

// Asking for codes has its own limit per caller.
func TestEachCallerHasALimitOfNewCodes(t *testing.T) {
	onEachStore(t, func(t *testing.T, c valkey.Client) {
		host, port, _ := mailbox(t)
		h := &Handler{Valkey: c, SMTPHost: host, SMTPPort: port, FromEmail: "noreply@example.test"}
		caller := uuid.NewString()
		for i := range magicIssueRateMax {
			if rec := ask(h, uuid.NewString()+"@example.test", caller); rec.Code != http.StatusOK {
				t.Fatalf("code %d: %d %s", i+1, rec.Code, rec.Body)
			}
		}
		if rec := ask(h, uuid.NewString()+"@example.test", caller); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Errorf("over the limit: %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
		}
	})
}

// A caller's count ends after its window, is not prolonged by more requests,
// and gets an end when it was left without one.
func TestACallersCountEnds(t *testing.T) {
	c := clientOf(t, realStore(t))
	ctx, key := context.Background(), "ratelimit:magic-verify:"+uuid.NewString()
	count := func(window time.Duration) (int64, time.Duration) {
		t.Helper()
		n, left, err := countCaller(ctx, c, key, window)
		if err != nil {
			t.Fatal(err)
		}
		return n, left
	}
	if n, left := count(300 * time.Millisecond); n != 1 || left <= 0 || left > 300*time.Millisecond {
		t.Fatalf("the first request: count %d, %v left", n, left)
	}
	if n, left := count(time.Hour); n != 2 || left > 300*time.Millisecond {
		t.Fatalf("the second request: count %d, %v left, want the first one's window", n, left)
	}
	time.Sleep(400 * time.Millisecond)
	if n, _ := count(time.Minute); n != 1 {
		t.Fatalf("after its window the count is %d, want a new one", n)
	}
	if err := c.Do(ctx, c.B().Persist().Key(key).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if _, left := count(time.Minute); left <= 0 || left > time.Minute {
		t.Fatalf("a count without an end got %v", left)
	}
}
