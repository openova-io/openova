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
//	 "folder": "<folder the mail is filed in, absent: INBOX>"}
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
)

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
	}
	for _, v := range []string{f.Address, f.User, f.Password, f.Folder} {
		if strings.ContainsAny(v, "\r\n") {
			return ownerMailbox{}, errors.New("a value in the file of the gate's mailbox is not one line")
		}
	}
	return ownerMailbox{address: f.Address, folder: nonEmpty(f.Folder, "INBOX"),
		box: storefront.Mailbox{Addr: f.IMAP, User: nonEmpty(f.User, f.Address), Password: f.Password, ServerName: host}}, nil
}

// issuedCode is an open sign-in: the newest mail before it was asked for, and
// the request the console opened.
type issuedCode struct {
	before    uint64
	requestID string
}

// issue asks the console behind c to mail a code.
func (m ownerMailbox) issue(ctx context.Context, c *api.Client, sleep sleeper, ev Evidence) (issuedCode, error) {
	before, _, err := m.box.SignInMail(ctx, m.folder, m.address, ^uint64(0))
	if err != nil {
		return issuedCode{}, err
	}
	for try := 1; ; try++ {
		res, err := c.Do(ctx, http.MethodPost, "/api/v1/auth/pin/issue", map[string]string{"email": m.address})
		if err != nil {
			return issuedCode{}, withoutAddress(err)
		}
		ev["http"], ev["requests"] = res.Status, try
		if wait := retryAfter(res.Header); res.Status == http.StatusTooManyRequests && try == 1 && wait <= signInIssueWait {
			if err := sleep(ctx, wait); err != nil {
				return issuedCode{}, err
			}
			continue
		}
		var got struct {
			OK        bool    `json:"ok"`
			RequestID string  `json:"requestId"`
			Pin       *string `json:"pin"`
		}
		if res.Status != http.StatusOK || json.Unmarshal(res.Body, &got) != nil || !got.OK {
			return issuedCode{}, fmt.Errorf("the console did not issue a code: HTTP %d", res.Status)
		}
		// A console set up for tests may answer with the code itself. It is
		// never used; the record says that it was there, for its reader.
		ev["code_in_answer"] = got.Pin != nil && *got.Pin != ""
		return issuedCode{before: before, requestID: got.RequestID}, nil
	}
}

// verify reads the mailed code and exchanges it for a session.
func (m ownerMailbox) verify(ctx context.Context, c *api.Client, open issuedCode, sleep sleeper, ev Evidence) (string, error) {
	code, err := m.waitForCode(ctx, open.before, ev, sleep)
	if err != nil {
		return "", err
	}
	res, err := c.Do(ctx, http.MethodPost, "/api/v1/auth/pin/verify",
		map[string]string{"email": m.address, "pin": code, "requestId": open.requestID})
	if err != nil {
		return "", withoutAddress(err)
	}
	ev["http"] = res.Status
	if res.Status != http.StatusOK {
		return "", fmt.Errorf("the console refused the mailed code: HTTP %d", res.Status)
	}
	for _, k := range (&http.Response{Header: res.Header}).Cookies() {
		if k.Name == "catalyst_session" && k.Value != "" {
			return k.Value, nil
		}
	}
	return "", errors.New("the console accepted the code and gave no session")
}

// signIn is issue and verify in one.
func (m ownerMailbox) signIn(ctx context.Context, c *api.Client, sleep sleeper, ev Evidence) (string, error) {
	open, err := m.issue(ctx, c, sleep, ev)
	if err != nil {
		return "", err
	}
	return m.verify(ctx, c, open, sleep, ev)
}

// waitForCode reads the mailbox until a mail newer than before is there.
func (m ownerMailbox) waitForCode(ctx context.Context, before uint64, ev Evidence, sleep sleeper) (string, error) {
	var last error
	for reads := 1; reads <= int(signInMailWait/signInMailEvery); reads++ {
		ev["mailbox_reads"] = reads
		_, code, err := m.box.SignInMail(ctx, m.folder, m.address, before)
		if code != "" {
			return code, nil
		}
		last = err
		if err := sleep(ctx, signInMailEvery); err != nil {
			return "", err
		}
	}
	if last != nil {
		return "", fmt.Errorf("no sign-in code within %s: %w", signInMailWait, last)
	}
	return "", fmt.Errorf("no new sign-in mail reached the mailbox within %s", signInMailWait)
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
		return who, withoutAddress(err)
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
