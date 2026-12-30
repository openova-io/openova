package storefront

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// signInSubject is part of the subject of every sign-in mail of an
// installation's console, whichever of its services sends it.
const signInSubject = "sign-in code"

var signInText = regexp.MustCompile(`(?i)sign-in code(?: is)?:\s*(\d{6})\b`)

// SignInMail reads the console's sign-in mails to address in folder, read-only
// (EXAMINE, BODY.PEEK). It returns the highest UID found, 0 when there is no
// mail, and, when that UID is above after, the code of that mail. A caller
// reads the UID before it asks for a code, so that an old code is never used.
//
// No error holds the server's own words, the address or the password: a
// server may repeat what it was sent.
func (m Mailbox) SignInMail(ctx context.Context, folder, address string, after uint64) (uid uint64, code string, err error) {
	dial := m.Dial
	if dial == nil {
		dial = func(ctx context.Context, addr string) (net.Conn, error) {
			d := tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: m.ServerName}}
			return d.DialContext(ctx, "tcp", addr)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	conn, err := dial(ctx, m.Addr)
	if err != nil {
		return 0, "", errors.New("the mailbox's server cannot be reached")
	}
	defer func() { _ = conn.Close() }()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	s := &imapSession{r: bufio.NewReader(conn), w: conn}
	if line, err := s.line(); err != nil || !strings.HasPrefix(line, "* OK") {
		return 0, "", errors.New("the mailbox's server gave no greeting")
	}
	if _, _, err := s.cmd("LOGIN " + quote(m.User) + " " + quote(m.Password)); err != nil {
		return 0, "", errors.New("the mailbox refused the login")
	}
	defer func() { _, _, _ = s.cmd("LOGOUT") }()
	if _, _, err := s.cmd("EXAMINE " + quote(folder)); err != nil {
		return 0, "", errors.New("the folder of the mailbox cannot be opened")
	}
	lines, _, err := s.cmd("UID SEARCH TO " + quote(address) + " SUBJECT " + quote(signInSubject))
	if err != nil {
		return 0, "", errors.New("the mailbox cannot be searched")
	}
	for _, l := range lines {
		rest, ok := strings.CutPrefix(l, "* SEARCH")
		if !ok {
			continue
		}
		for _, f := range strings.Fields(rest) {
			if n, err := strconv.ParseUint(f, 10, 32); err == nil && n > uid {
				uid = n
			}
		}
	}
	if uid <= after {
		return uid, "", nil
	}
	_, literal, err := s.cmd(fmt.Sprintf("UID FETCH %d BODY.PEEK[TEXT]", uid))
	if err != nil {
		return uid, "", errors.New("the sign-in mail cannot be read")
	}
	body := strings.ReplaceAll(string(literal), "=\r\n", "")
	for _, re := range []*regexp.Regexp{signInText, codeInHTML} {
		if found := re.FindStringSubmatch(body); found != nil {
			return uid, found[1], nil
		}
	}
	return uid, "", errors.New("the newest sign-in mail holds no six-digit code")
}
