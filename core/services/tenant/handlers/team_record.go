package handlers

// team_record.go — the way of a team change into the Organization's record
// (ACC-630). The record is a document in Git with one committer, catalyst-api;
// this service asks it on the routes of shared/orgmembers and waits for the
// answer, so that what the Team page shows is what the record holds. The
// person who asks was judged by the caller (team.go) on one row; that row's id
// goes along with the name it holds, and catalyst-api changes no record that
// carries another id. catalyst-api admits this service by its ServiceAccount
// and never sees the person's token.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
)

// maxRecordAnswer bounds what is read of an answer of catalyst-api.
const maxRecordAnswer = 64 << 10

// recordClient follows no redirect: the token is for catalyst-api alone.
var recordClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// TeamRecord is the client of catalyst-api's member routes.
type TeamRecord struct {
	// URL is the in-cluster address of catalyst-api.
	URL string
	// TokenFile is this service's projected ServiceAccount token. It is read
	// at every call because the kubelet rotates it.
	TokenFile string
}

// teamRefusal is an answer that asking again does not change. message is for the
// person who asked; the error's own text, which is logged, goes without it,
// because it may name the invited person.
type teamRefusal struct {
	status  int
	code    string
	message string
}

func (e *teamRefusal) Error() string { return fmt.Sprintf("refused with %d %s", e.status, e.code) }

// recordAnswer is what catalyst-api says beside the status: error is a code,
// detail a sentence for the person.
type recordAnswer struct {
	Error  string `json:"error"`
	Detail string `json:"detail"`
}

var answerCode = regexp.MustCompile(`^[a-z][a-z-]{0,63}$`)

// code is the answer's code when it is one, and nothing of any other text.
func (a recordAnswer) code() string {
	if answerCode.MatchString(a.Error) {
		return a.Error
	}
	return "without a code"
}

func (a recordAnswer) sentence() string {
	for _, text := range []string{a.Detail, a.Error} {
		if text = strings.TrimSpace(text); text != "" {
			return text
		}
	}
	return "the change of the team was refused"
}

// set makes the record of the Organization slug name the person with the role:
// as an invitation, or for one who joined as a member.
func (c TeamRecord) set(ctx context.Context, slug string, change orgmembers.RecordChange) error {
	status, answer, err := c.post(ctx, slug, orgmembers.RecordSet(slug), change)
	if err != nil {
		return err
	}
	return recordError(status, answer)
}

// remove makes the record of the Organization slug, whose row is tenantID, not
// name the person. An Organization without a record holds nobody: that is the wanted state.
func (c TeamRecord) remove(ctx context.Context, slug, tenantID, email string) error {
	status, answer, err := c.post(ctx, slug, orgmembers.RecordRemove(slug), orgmembers.RecordChange{TenantID: tenantID, Email: email})
	if err != nil {
		return err
	}
	if status == http.StatusNotFound && answer.Error == orgmembers.NoOrganization {
		return nil
	}
	return recordError(status, answer)
}

// The two answers to an acceptance that asking again does not change.
var (
	errNotInvited      = errors.New("the organization's record does not name this person")
	errInvitationEnded = errors.New("the invitation has ended")
)

// accept makes the invited person one who is in, in the record of the
// Organization slug, whose row is tenantID.
func (c TeamRecord) accept(ctx context.Context, slug, tenantID, email string) error {
	status, answer, err := c.post(ctx, slug, orgmembers.RecordAccept(slug), orgmembers.RecordChange{TenantID: tenantID, Email: email})
	switch {
	case err != nil:
		return err
	case answer.Error == orgmembers.InvitationEnded:
		return errInvitationEnded
	case answer.Error == orgmembers.NotInvited, answer.Error == orgmembers.NoOrganization, answer.Error == orgmembers.NotThisOrganization:
		return errNotInvited
	}
	return recordError(status, answer)
}

// people returns whom the record of the Organization slug, whose row is
// tenantID, names.
func (c TeamRecord) people(ctx context.Context, slug, tenantID string) ([]orgmembers.RecordPerson, error) {
	var answer orgmembers.RecordPeople
	err := c.read(ctx, slug, orgmembers.RecordRead(slug, tenantID), &answer)
	return answer.People, err
}

// environments returns the names of the Environments of the Organization slug,
// whose row is tenantID.
func (c TeamRecord) environments(ctx context.Context, slug, tenantID string) ([]string, error) {
	answer := orgmembers.OrganizationEnvironments{Environments: []string{}}
	err := c.read(ctx, slug, orgmembers.RecordEnvironments(slug, tenantID), &answer)
	return answer.Environments, err
}

// read asks for what the record of the Organization slug holds.
func (c TeamRecord) read(ctx context.Context, slug, path string, answer any) error {
	if slug == "" {
		return errNoName
	}
	status, raw, err := c.send(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		refusal := answerOf(raw)
		if refusal.Error == orgmembers.NoOrganization || refusal.Error == orgmembers.NotThisOrganization {
			return errNotInvited // it names nobody of this Organization
		}
		return fmt.Errorf("catalyst-api answered %d %s", status, refusal.code())
	}
	if json.Unmarshal(raw, answer) != nil {
		return errors.New("catalyst-api answered 200 without what was asked")
	}
	return nil
}

// answerOf reads the answer to a change. A body that is not JSON is an answer
// without a code of its own.
func answerOf(raw []byte) (answer recordAnswer) {
	if json.Unmarshal(raw, &answer) != nil {
		return recordAnswer{}
	}
	return answer
}

var errNoName = errors.New("the organization has no name in the record")

// recordError reads an answer. Any error but a teamRefusal may pass.
func recordError(status int, answer recordAnswer) error {
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		// This service is refused, not the person who asks.
	case status == http.StatusRequestTimeout, status == http.StatusTooManyRequests:
	case status == http.StatusNotFound && answer.Error == "", status == http.StatusMethodNotAllowed:
		// A catalyst-api that does not have the route yet.
	case status >= 400 && status < 500:
		return &teamRefusal{status: status, code: answer.code(), message: answer.sentence()}
	}
	return fmt.Errorf("catalyst-api answered %d %s", status, answer.code())
}

func (c TeamRecord) post(ctx context.Context, slug, path string, change orgmembers.RecordChange) (int, recordAnswer, error) {
	if slug == "" {
		return 0, recordAnswer{}, errNoName
	}
	if change.TenantID == "" {
		return 0, recordAnswer{}, errors.New("the change names no organization id")
	}
	payload, err := json.Marshal(change)
	if err != nil {
		return 0, recordAnswer{}, fmt.Errorf("encode the change: %w", err)
	}
	status, raw, err := c.send(ctx, http.MethodPost, path, payload)
	if err != nil {
		return 0, recordAnswer{}, err
	}
	return status, answerOf(raw), nil
}

// send asks catalyst-api as this service.
func (c TeamRecord) send(ctx context.Context, method, path string, payload []byte) (int, []byte, error) {
	raw, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return 0, nil, fmt.Errorf("read the ServiceAccount token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return 0, nil, errors.New("the ServiceAccount token is empty")
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, fmt.Errorf("build the request: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := recordClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("ask catalyst-api: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRecordAnswer))
	if err != nil {
		return 0, nil, fmt.Errorf("read the answer of catalyst-api: %w", err)
	}
	return resp.StatusCode, body, nil
}
