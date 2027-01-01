package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/storefront"
)

// The owner's sign-in of part two: the console mails a code to the owner's
// address, the gate reads it in its own mailbox, read-only, and exchanges it
// for a session. No session is minted. The code, the session and the
// mailbox's password stay in memory: no evidence, error or log line holds one.

// ownerMailbox is the gate's own mailbox. Its file is one JSON object:
//
//	{"address": "<the owner the create request named>", "imap": "<host:port>",
//	 "user": "<login name, absent: the address>", "password": "<password>",
//	 "folder": "<folder the mail is filed in>"}
type ownerMailbox struct {
	address, folder string
	box             storefront.Mailbox
}

// ownerTiers are the tiers the console gives an owner of the installation.
var ownerTiers = []string{"owner", "admin"}

const (
	signInMailWait  = 5 * time.Minute
	signInMailEvery = 5 * time.Second
	signInIssueWait = 2 * time.Minute // the longest pause the console may ask for

	signInCodes    = 3 // the codes one sign-in asks for before it fails
	signInCalls    = 4 // the calls for one code: a console that is busy answers 429 or 5xx
	signInRefusals = 2 // the codes tried for one request: the console ends it at the third wrong one
)

// errCodeHandedOut is a finding about the console, never a reason to try again.
var errCodeHandedOut = errors.New("the console answered the request for a sign-in code with the code itself: " +
	"anybody who knows the owner's address could sign in as the owner")

// sixDigits is a value of six digits in an answer: not a part of a longer
// number, a name or a fraction of a second.
var sixDigits = regexp.MustCompile(`(?:^|[^0-9A-Za-z_.-])[0-9]{6}(?:[^0-9A-Za-z_-]|$)`)

// sleeper is a wait that ends with its context.
type sleeper func(context.Context, time.Duration) error

// readOwnerMailbox reads the mailbox's file. No error repeats its content.
func readOwnerMailbox(path string) (ownerMailbox, error) {
	if path == "" {
		return ownerMailbox{}, errors.New("the file of the gate's mailbox is not named (--owner-mailbox)")
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- the path is a flag of the run
	if err != nil {
		return ownerMailbox{}, errors.New("the file of the gate's mailbox cannot be read")
	}
	var f struct {
		Address  string `json:"address"`
		IMAP     string `json:"imap"`
		User     string `json:"user"`
		Password string `json:"password"`
		Folder   string `json:"folder"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&f) != nil {
		return ownerMailbox{}, errors.New("the file of the gate's mailbox is not one JSON object of address, imap, user, password and folder")
	}
	host, _, err := net.SplitHostPort(f.IMAP)
	switch {
	case !strings.Contains(f.Address, "@"):
		return ownerMailbox{}, errors.New("the file of the gate's mailbox names no address")
	case err != nil || host == "":
		return ownerMailbox{}, errors.New("the file of the gate's mailbox names no IMAP server as host:port")
	case f.Password == "":
		return ownerMailbox{}, errors.New("the file of the gate's mailbox holds no password")
	case strings.TrimSpace(f.Folder) == "":
		return ownerMailbox{}, errors.New("the file of the gate's mailbox does not name the folder that is read (its key folder, for example INBOX)")
	}
	for _, v := range []string{f.Address, f.User, f.Password, f.Folder} {
		if strings.ContainsAny(v, "\r\n") {
			return ownerMailbox{}, errors.New("a value in the file of the gate's mailbox is not one line")
		}
	}
	return ownerMailbox{address: f.Address, folder: f.Folder,
		box: storefront.Mailbox{Addr: f.IMAP, User: nonEmpty(f.User, f.Address), Password: f.Password, ServerName: host}}, nil
}

// issuedCode is an open sign-in: the newest mail before it was asked for, and
// the request the console opened.
type issuedCode struct {
	before    uint64
	requestID string
}

// issue asks the console behind c to mail a code. A console that gives no
// answer, or says "later", is asked again, a bounded number of times.
func (m ownerMailbox) issue(ctx context.Context, c *api.Client, sleep sleeper, ev Evidence) (issuedCode, error) {
	var before uint64
	for read := 1; ; read++ {
		var err error
		if before, _, err = m.box.SignInMails(ctx, m.folder, m.address, ^uint64(0)); err == nil {
			break
		}
		if read == partTwoReads || sleep(ctx, partTwoReadAgain) != nil {
			return issuedCode{}, err
		}
	}
	for call := 1; ; call++ {
		ev["requests"] = call
		wait := partTwoReadAgain
		res, err := c.Do(ctx, http.MethodPost, "/api/v1/auth/pin/issue", map[string]string{"email": m.address})
		if err != nil {
			err = withoutAddress(err)
		} else {
			ev["http"] = res.Status
			var got struct {
				OK        bool   `json:"ok"`
				RequestID string `json:"requestId"`
				Pin       any    `json:"pin"`
			}
			bad := json.Unmarshal(res.Body, &got)
			// The code itself is never used and never recorded.
			// Six digits count in a JSON answer only: the error page of a proxy
			// holds colours and numbers of its own.
			handed := got.Pin != nil && got.Pin != "" || json.Valid(res.Body) && sixDigits.Match(res.Body)
			ev["code_in_answer"] = handed
			switch {
			case handed:
				return issuedCode{}, errCodeHandedOut
			case res.Status == http.StatusOK && bad == nil && got.OK:
				return issuedCode{before: before, requestID: got.RequestID}, nil
			}
			err = fmt.Errorf("the console did not issue a code: HTTP %d", res.Status)
			if !tryLater(res.Status) {
				return issuedCode{}, err
			}
			if res.Status == http.StatusTooManyRequests {
				wait = retryAfter(res.Header)
			}
		}
		if call == signInCalls || wait > signInIssueWait || sleep(ctx, wait) != nil {
			return issuedCode{}, err
		}
	}
}

// verify waits for the mail that answers open and exchanges its code for a
// session. It looks at every new mail and takes only those that name this
// console; another installation's code would be refused and spend a try.
func (m ownerMailbox) verify(ctx context.Context, c *api.Client, open issuedCode, sleep sleeper, ev Evidence) (string, error) {
	var last error
	seen, others, refused := map[uint64]bool{}, 0, 0
	for reads := 1; reads <= int(signInMailWait/signInMailEvery); reads++ {
		_, mails, err := m.box.SignInMails(ctx, m.folder, m.address, open.before)
		if err != nil {
			last = err
		}
		for _, mail := range mails {
			if seen[mail.UID] {
				continue
			}
			seen[mail.UID] = true
			if !namesConsole(mail.Text, c.Base) {
				others++
				continue
			}
			if mail.Code == "" {
				last = errors.New("a sign-in mail of this console holds no six-digit code")
				continue
			}
			session, err := m.exchange(ctx, c, open.requestID, mail.Code, ev)
			var u unread
			switch {
			case err == nil:
				ev["mailbox_reads"], ev["mails_of_others"] = reads, others
				return session, nil
			case errors.As(err, &u):
				seen[mail.UID] = false // it was not judged
			default:
				refused++
			}
			last = err
			if refused == signInRefusals {
				return "", err
			}
		}
		ev["mailbox_reads"], ev["mails_of_others"] = reads, others
		if err := sleep(ctx, signInMailEvery); err != nil {
			return "", err
		}
	}
	if last != nil {
		return "", fmt.Errorf("no sign-in within %s: %w", signInMailWait, last)
	}
	return "", fmt.Errorf("no new sign-in mail that names this console reached the mailbox within %s (%d name another)", signInMailWait, others)
}

// exchange gives the console a mailed code and returns the session.
func (m ownerMailbox) exchange(ctx context.Context, c *api.Client, requestID, code string, ev Evidence) (string, error) {
	res, err := c.Do(ctx, http.MethodPost, "/api/v1/auth/pin/verify",
		map[string]string{"email": m.address, "pin": code, "requestId": requestID})
	if err != nil {
		return "", unread{withoutAddress(err)}
	}
	ev["http"] = res.Status
	if res.Status != http.StatusOK {
		err := fmt.Errorf("the console refused the mailed code: HTTP %d", res.Status)
		if tryLater(res.Status) {
			return "", unread{err}
		}
		return "", err
	}
	for _, k := range (&http.Response{Header: res.Header}).Cookies() {
		if k.Name == "catalyst_session" && k.Value != "" {
			return k.Value, nil
		}
	}
	return "", errors.New("the console accepted the code and gave no session")
}

// namesConsole says whether a sign-in mail is of the console at base. The
// console's own mail names the address of its sign-in page; the mail of a
// notification service names the installation by its domain ("sign in to ...").
func namesConsole(text, base string) bool {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return false
	}
	page := regexp.QuoteMeta(strings.TrimRight(base, "/") + "/login")
	domain := regexp.QuoteMeta(strings.TrimPrefix(u.Hostname(), "console."))
	return regexp.MustCompile(`(?i)(?:^|[^\w.-])`+page+`(?:[^\w/-]|$)`).MatchString(text) ||
		regexp.MustCompile(`(?i)\bsign in to\s+`+domain+`(?:[^\w.-]|\.\s|\.?$)`).MatchString(text)
}

// session is verify with a new code when one is refused or does not come.
func (m ownerMailbox) session(ctx context.Context, c *api.Client, open issuedCode, sleep sleeper, ev Evidence) (string, error) {
	for codes := 1; ; codes++ {
		ev["codes"] = codes
		session, err := m.verify(ctx, c, open, sleep, ev)
		if err == nil || codes == signInCodes || ctx.Err() != nil {
			return session, err
		}
		if open, err = m.issue(ctx, c, sleep, ev); err != nil {
			return "", err
		}
	}
}

// signIn is a whole sign-in: a code asked for, read and exchanged.
func (m ownerMailbox) signIn(ctx context.Context, c *api.Client, sleep sleeper, ev Evidence) (string, error) {
	open, err := m.issue(ctx, c, sleep, ev)
	if err != nil {
		return "", err
	}
	return m.session(ctx, c, open, sleep, ev)
}

// whoami is the console's answer about a session.
type whoami struct {
	Email         string `json:"email"`
	Tier          string `json:"tier"`
	DeploymentID  string `json:"deploymentId"`
	SovereignFQDN string `json:"sovereignFQDN"`
	Mode          string `json:"mode"`
	OrgScoped     bool   `json:"orgScoped"`
}

// judgeOwner reads who the session of c is and refuses anybody but the owner
// of the installation that serves consoleURL. deployment may be empty.
func judgeOwner(ctx context.Context, c *api.Client, address, consoleURL, deployment string, ev Evidence) (whoami, error) {
	var who whoami
	res, err := c.Do(ctx, http.MethodGet, "/api/v1/whoami", nil)
	if err != nil {
		return who, unread{withoutAddress(err)}
	}
	if tryLater(res.Status) {
		return who, unread{fmt.Errorf("GET /api/v1/whoami: HTTP %d", res.Status)}
	}
	if res.Status != http.StatusOK || json.Unmarshal(res.Body, &who) != nil {
		return who, fmt.Errorf("the console does not know the session: HTTP %d", res.Status)
	}
	ev["tier"], ev["deploymentId"], ev["sovereignFQDN"], ev["mode"] = who.Tier, who.DeploymentID, who.SovereignFQDN, who.Mode
	mine := strings.EqualFold(who.Email, address)
	ev["is_the_mailbox"] = mine
	console, err := url.Parse(consoleURL)
	if err != nil {
		return who, errors.New("--console is not an address")
	}
	switch {
	case !mine:
		return who, errors.New("the session is of another person than the gate's mailbox")
	case !slices.Contains(ownerTiers, who.Tier) || who.OrgScoped:
		return who, fmt.Errorf("the session is not an owner's: tier %q, scoped to one Organization: %t", who.Tier, who.OrgScoped)
	case who.Mode != "sovereign":
		return who, fmt.Errorf("the console answers in mode %q, not sovereign", who.Mode)
	case who.SovereignFQDN == "" || console.Hostname() != "console."+who.SovereignFQDN:
		return who, errors.New("the console serves another installation than its address names")
	case who.DeploymentID == "":
		return who, errors.New("the console names no deployment")
	case deployment != "" && deployment != who.DeploymentID:
		return who, fmt.Errorf("the run is for deployment %s, but the console serves deployment %s", deployment, who.DeploymentID)
	}
	return who, nil
}

// withoutAddress keeps the kind of a failed call and drops its text, which may
// repeat what was sent.
func withoutAddress(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		if u.Timeout() {
			return errors.New("the console gave no answer in time")
		}
		return errors.New("the console cannot be reached")
	}
	return errors.New("the call to the console failed")
}

// retryAfter is the pause an answer HTTP 429 asks for, one minute without one.
func retryAfter(h http.Header) time.Duration {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	return time.Minute
}
