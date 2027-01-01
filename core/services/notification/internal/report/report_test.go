package report

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/smtp"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/notice"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

const (
	noticeID  = "01JD0000000000000000000001"
	domain    = "notify.example.org"
	recipient = "owner@example.net"
)

// dsn is a report in the shape the mail server writes.
func dsn(action, code string) string {
	return strings.Join([]string{
		"From: MAILER-DAEMON@mail.example.org", "To: " + noticeID + "@" + domain, "Subject: Delivery report",
		"MIME-Version: 1.0", `Content-Type: multipart/report; report-type="delivery-status";`, "\tboundary=\"b1\"", "",
		"--b1", "Content-Type: text/plain", "", "Your message to <" + recipient + "> ...", "",
		"--b1", "Content-Type: message/delivery-status", "",
		"Reporting-MTA: dns;mail.example.org", "Arrival-Date: Tue, 1 Dec 2026 08:00:00 +0000", "",
		"Final-Recipient: rfc822;" + recipient, "Action: " + action, "Status: " + code, "",
		"--b1", "Content-Type: message/rfc822", "", "Subject: notice", "", "text", "--b1--", "",
	}, "\r\n")
}

func TestParse(t *testing.T) {
	encoded := strings.Join([]string{
		`Content-Type: multipart/report; report-type=delivery-status; boundary="b1"`, "",
		"--b1", "Content-Type: message/delivery-status", "Content-Transfer-Encoding: base64", "",
		base64.StdEncoding.EncodeToString([]byte("Reporting-MTA: dns;x\r\n\r\nAction: failed (gone)\r\nStatus: 5.1.1 (unknown)\r\n")), "--b1--", "",
	}, "\r\n")
	failed := func(r notice.Reason) store.Reported { return store.Reported{State: notice.Failed, Reason: r} }
	for name, tc := range map[string]struct {
		message string
		want    store.Reported
		err     error
	}{
		"delivered":              {dsn("delivered", "2.1.5"), store.Reported{State: notice.Delivered}, nil},
		"waits in the queue":     {dsn("delayed", "4.4.1"), store.Reported{State: notice.Sent, Delivery: notice.Waiting}, nil},
		"no such mailbox":        {dsn("failed", "5.1.1"), failed(notice.RecipientRefused), nil},
		"mailbox full":           {dsn("Failed", "5.2.2"), failed(notice.RecipientRefused), nil},
		"refused by a policy":    {dsn("failed", "5.7.1"), failed(notice.ChannelUnavailable), nil},
		"waited too long":        {dsn("failed", "4.4.1"), failed(notice.ChannelUnavailable), nil},
		"base64 and comments":    {encoded, failed(notice.RecipientRefused), nil},
		"only relayed":           {dsn("relayed", "2.1.9"), store.Reported{}, errNoNews},
		"an unknown action":      {dsn("lost", "5.0.0"), store.Reported{}, errNoReport},
		"no action":              {dsn("", "5.0.0"), store.Reported{}, errNoReport},
		"an out-of-office reply": {"Subject: away\r\nContent-Type: text/plain\r\n\r\nAction: failed\r\n", store.Reported{}, errNoReport},
		"refused in one number":  {dsn("failed", "5.5.0\r\nDiagnostic-Code: smtp;550 no such user"), failed(notice.RecipientRefused), nil},
		"refused, no subject":    {dsn("failed", "5.0.0\r\nDiagnostic-Code: smtp; 550 no such user"), failed(notice.RecipientRefused), nil},
		"a protocol error":       {dsn("failed", "5.5.0\r\nDiagnostic-Code: smtp;500 what"), failed(notice.ChannelUnavailable), nil},
		"never answered":         {dsn("failed", "5.0.0"), failed(notice.ChannelUnavailable), nil},
		"cut off":                {dsn("failed", "5.1.1")[:300], store.Reported{}, errNoReport},
		"nothing":                {"", store.Reported{}, errNoReport},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parse(strings.NewReader(tc.message))
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}

type testStore struct {
	mu      sync.Mutex
	err     error
	reports []store.Reported
	ids     []string
	ref     string
}

func (s *testStore) Report(_ context.Context, id string, r store.Reported) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.ids, s.reports = append(s.ids, id), append(s.reports, r)
	return nil
}

func (s *testStore) ProviderRef(context.Context, string) (string, error) { return s.ref, s.err }

func (s *testStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reports)
}

type output struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

func serve(t *testing.T, s Store) (address string, log *output) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	log = &output{}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- New(domain, s, slog.New(slog.NewJSONHandler(log, nil))).Serve(ctx, l) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-ended:
			if err != nil {
				t.Errorf("stop: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the receiver does not stop")
		}
	})
	return l.Addr().String(), log
}

// code is the SMTP code of an answer; 0 is a yes.
func code(err error) int {
	var answer *textproto.Error
	switch {
	case err == nil:
		return 0
	case errors.As(err, &answer):
		return answer.Code
	}
	return -1
}

func TestReceiver(t *testing.T) {
	to := noticeID + "@" + domain
	for name, tc := range map[string]struct {
		from, to, message string
		err               error
		code, stored      int
	}{
		"a bounce":                    {"", to, dsn("failed", "5.1.1"), nil, 0, 1},
		"in lower case":               {"", strings.ToLower(to), dsn("failed", "5.1.1"), nil, 0, 1},
		"not a report":                {"", to, "Subject: hello\r\n\r\nhello\r\n", nil, 0, 0},
		"an unknown notice":           {"", to, dsn("failed", "5.1.1"), store.ErrNotFound, 0, 0},
		"overtakes the attempt":       {"", to, dsn("failed", "5.1.1"), store.ErrNotSettled, 451, 0},
		"the database is away":        {"", to, dsn("failed", "5.1.1"), errors.New("away"), 451, 0},
		"mail of a person":            {recipient, to, "", nil, 550, 0},
		"to somebody else's domain":   {"", noticeID + "@example.net", "", nil, 550, 0},
		"to no notice":                {"", "postmaster@" + domain, "", nil, 550, 0},
		"bigger than any real report": {"", to, dsn("failed", "5.1.1") + strings.Repeat(strings.Repeat("x", 70)+"\r\n", 16<<10), nil, 552, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := &testStore{err: tc.err}
			address, log := serve(t, s)
			client, err := smtp.Dial(address)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			if got := code(send(client, tc.from, tc.to, tc.message)); got != tc.code {
				t.Errorf("the answer is %d, want %d", got, tc.code)
			}
			if s.count() != tc.stored || (tc.stored == 1 && s.ids[0] != noticeID) {
				t.Errorf("stored %+v for %v", s.reports, s.ids)
			}
			if strings.Contains(log.String(), recipient) {
				t.Errorf("the log names the recipient: %s", log.String())
			}
		})
	}
}

func send(client *smtp.Client, from, to, message string) error {
	if err := client.Mail(from); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(message)); err != nil {
		return err
	}
	return w.Close()
}

// One session brings one report after another, and a cut one is not taken.
func TestSessionGoesOn(t *testing.T) {
	s := &testStore{}
	address, _ := serve(t, s)
	client, err := smtp.Dial(address)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"delayed", "failed"} {
		if err := send(client, "", noticeID+"@"+domain, dsn(action, "5.1.1")); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Quit(); err != nil {
		t.Fatal(err)
	}

	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"EHLO x", "MAIL FROM:<>", "RCPT TO:<" + noticeID + "@" + domain + ">", "DATA", dsn("delivered", "2.0.0")} {
		if _, err := conn.Write([]byte(line + "\r\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var answers bytes.Buffer
	_, _ = answers.ReadFrom(conn)
	if !strings.Contains(answers.String(), "354") || strings.Contains(answers.String(), "taken") {
		t.Errorf("a cut message was answered with %q", answers.String())
	}
	if s.count() != 2 {
		t.Errorf("%d reports, want 2", s.count())
	}
}

type testParent struct {
	got notice.Status
	err error
	ref string
}

func (p *testParent) Status(_ context.Context, ref string) (notice.Status, error) {
	p.ref = ref
	return p.got, p.err
}

func TestFollow(t *testing.T) {
	for name, tc := range map[string]struct {
		got  notice.Status
		err  error
		want []store.Reported
	}{
		"still only accepted": {notice.Status{State: notice.Sent, Delivery: notice.Accepted}, nil, nil},
		"an older parent":     {notice.Status{State: notice.Sent}, nil, nil},
		"still queued":        {notice.Status{State: notice.Queued}, nil, nil},
		"waits":               {notice.Status{State: notice.Sent, Delivery: notice.Waiting}, nil, []store.Reported{{State: notice.Sent, Delivery: notice.Waiting}}},
		"delivered":           {notice.Status{State: notice.Delivered}, nil, []store.Reported{{State: notice.Delivered}}},
		"bounced":             {notice.Status{State: notice.Failed, Reason: notice.RecipientRefused}, nil, []store.Reported{{State: notice.Failed, Reason: notice.RecipientRefused}}},
		"no answer":           {notice.Status{}, errors.New("away"), nil},
	} {
		t.Run(name, func(t *testing.T) {
			s, p := &testStore{ref: "at-the-parent"}, &testParent{got: tc.got, err: tc.err}
			NewFollower(p, s, slog.New(slog.NewJSONHandler(&output{}, nil))).Follow(context.Background(), noticeID)
			if p.ref != "at-the-parent" {
				t.Errorf("asked the parent for %q", p.ref)
			}
			if len(s.reports) != len(tc.want) || (len(tc.want) == 1 && s.reports[0] != tc.want[0]) {
				t.Errorf("stored %+v, want %+v", s.reports, tc.want)
			}
		})
	}
	s, p := &testStore{}, &testParent{}
	NewFollower(p, s, slog.Default()).Follow(context.Background(), noticeID)
	if p.ref != "" {
		t.Error("asked the parent for a notice it never took")
	}
}
