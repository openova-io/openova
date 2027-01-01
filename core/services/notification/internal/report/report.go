// Package report takes the delivery reports of the own mail server and writes
// them to the state of their notices (ADR-0044 N7). It is a small mail receiver:
// the mail server hands on what comes back to the envelope sender of a notice,
// `<notice id>@<bounce domain>`, and nothing else is taken.
package report

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/textproto"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/store"
)

const (
	commandLimit = 30 * time.Second
	messageLimit = time.Minute
	storeLimit   = 5 * time.Second
	commandBytes = 16 << 10
	messageBytes = 1 << 20
	sessionsMax  = 16
)

var noticeIDForm = regexp.MustCompile(`^[0-9A-Z]{26}$`)

// Store writes what a report says.
type Store interface {
	Report(ctx context.Context, noticeID string, r store.Reported) error
}

// Receiver answers the mail server.
type Receiver struct {
	domain string
	store  Store
	log    *slog.Logger
	places chan struct{}
}

// New returns the receiver of the reports for one bounce domain.
func New(domain string, s Store, log *slog.Logger) *Receiver {
	return &Receiver{domain: domain, store: s, log: log, places: make(chan struct{}, sessionsMax)}
}

// Serve answers on l until ctx ends, and returns when every session has ended.
// A report that is cut off was not acknowledged, so the mail server brings it
// again.
func (r *Receiver) Serve(ctx context.Context, l net.Listener) error {
	defer context.AfterFunc(ctx, func() { _ = l.Close() })()
	defer func() { _ = l.Close() }()
	var sessions sync.WaitGroup
	defer sessions.Wait()
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case r.places <- struct{}{}:
		default:
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			_, _ = io.WriteString(conn, "421 4.3.2 too many sessions, come back later\r\n")
			_ = conn.Close()
			continue
		}
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			defer func() { <-r.places }()
			defer func() { _ = conn.Close() }()
			defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
			r.session(ctx, conn)
		}()
	}
}

// session speaks as much SMTP as a mail server needs to hand on one message
// after another.
func (r *Receiver) session(ctx context.Context, conn net.Conn) {
	in := &io.LimitedReader{R: conn}
	lines := textproto.NewReader(bufio.NewReader(in))
	say := func(reply string) bool {
		_, err := io.WriteString(conn, reply+"\r\n")
		return err == nil
	}
	allow := func(size int64, within time.Duration) {
		in.N = size
		_ = conn.SetDeadline(time.Now().Add(within))
	}

	allow(commandBytes, commandLimit)
	open := say("220 notices ready")
	sender, noticeID := false, ""
	for open {
		allow(commandBytes, commandLimit)
		line, err := lines.ReadLine()
		if err != nil {
			return
		}
		verb, rest, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO":
			sender, noticeID = false, ""
			open = say("250-notices\r\n250-SIZE 1048576\r\n250-8BITMIME\r\n250-SMTPUTF8\r\n250 ENHANCEDSTATUSCODES")
		case "HELO":
			sender, noticeID = false, ""
			open = say("250 notices")
		case "MAIL":
			// A report has no sender (RFC 3461): so no answer to it can loop.
			address, ok := path(rest, "FROM:")
			sender, noticeID = ok && address == "", ""
			if sender {
				open = say("250 2.1.0 ok")
			} else {
				open = say("550 5.7.1 only delivery reports are taken here")
			}
		case "RCPT":
			id, ok := r.notice(rest)
			switch {
			case !sender:
				open = say("503 5.5.1 MAIL first")
			case !ok:
				open = say("550 5.1.1 no such notice")
			case noticeID != "":
				open = say("452 4.5.3 one notice at a time")
			default:
				noticeID = id
				open = say("250 2.1.5 ok")
			}
		case "DATA":
			if noticeID == "" {
				open = say("503 5.5.1 RCPT first")
				break
			}
			if !say("354 go on") {
				return
			}
			allow(8*messageBytes, messageLimit)
			whole := lines.DotReader()
			message := &io.LimitedReader{R: whole, N: messageBytes + 1}
			got, parseErr := parse(message)
			if _, err := io.Copy(io.Discard, message); err == nil {
				_, err = io.Copy(io.Discard, whole)
				if err != nil {
					return // cut off: never acknowledged
				}
			} else {
				return
			}
			if message.N == 0 {
				open = say("552 5.3.4 too big for a report")
			} else {
				open = say(r.write(ctx, noticeID, got, parseErr))
			}
			sender, noticeID = false, ""
		case "RSET":
			sender, noticeID = false, ""
			open = say("250 2.0.0 ok")
		case "NOOP":
			open = say("250 2.0.0 ok")
		case "QUIT":
			say("221 2.0.0 bye")
			return
		default:
			open = say("502 5.5.2 unknown command")
		}
	}
}

// write stores the report and returns the reply. A message that can never
// become a state is taken and dropped: refusing it would only make the mail
// server write to nobody. Everything that can still turn out well is refused
// for now, and the mail server's queue brings it again.
func (r *Receiver) write(ctx context.Context, noticeID string, got store.Reported, parseErr error) string {
	const taken = "250 2.0.0 taken"
	if parseErr != nil {
		r.log.Info("a message to a notice changed nothing", "notice", noticeID, "why", parseErr)
		return taken
	}
	ctx, cancel := context.WithTimeout(ctx, storeLimit)
	defer cancel()
	err := r.store.Report(ctx, noticeID, got)
	switch {
	case err == nil:
		r.log.Info("delivery report", "notice", noticeID, "state", got.State, "delivery", got.Delivery, "reason", got.Reason)
		return taken
	case errors.Is(err, store.ErrNotFound):
		r.log.Info("a delivery report names no known notice", "notice", noticeID)
		return taken
	case !errors.Is(err, store.ErrNotSettled):
		r.log.Warn("a delivery report was not stored; the mail server brings it again", "notice", noticeID, "error", err)
	}
	return "451 4.3.0 not now, bring it again"
}

// notice is the id in a RCPT line. A mail server may have changed the case.
func (r *Receiver) notice(rest string) (string, bool) {
	address, ok := path(rest, "TO:")
	at := strings.LastIndex(address, "@")
	if !ok || at < 0 || !strings.EqualFold(address[at+1:], r.domain) {
		return "", false
	}
	id := strings.ToUpper(address[:at])
	return id, noticeIDForm.MatchString(id)
}

// path is the address between the angle brackets of a MAIL or RCPT line.
func path(rest, word string) (string, bool) {
	rest = strings.TrimSpace(rest)
	if len(rest) < len(word) || !strings.EqualFold(rest[:len(word)], word) {
		return "", false
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(rest[len(word):]), "<")
	if !ok {
		return "", false
	}
	address, _, ok := strings.Cut(rest, ">")
	return address, ok
}
