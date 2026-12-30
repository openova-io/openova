package suite

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check BSS-G12, Usage statement accepted (BSS-301), on the first region,
// through a port forward to chargeback/chargeback. The sovereign-admin calls
// carry the first address of the engine's OPERATOR_EMAILS in
// X-Forwarded-Email; the statements carry none, since a child instance is a
// machine of another instance and is known only by the signature of its link
// secret:
//  1. A customer of the check's own (POST /api/v1/customers) gets a source of
//     kind bss-instance for a child instance id of the check's own, link mode
//     push (POST /api/v1/customers/{id}/sources): 201 with the link secret.
//     Asking again answers the same source and no secret.
//  2. The child's statement of the day, revision 1 with two lines, signed
//     with the link secret, is accepted
//     (POST /api/v1/instances/{instanceId}/usage-statements): 2 lines, no
//     revision replaced.
//  3. The customer's usage of the day holds exactly the two lines, under the
//     resource instance:<id>.
//  4. The same statement again is a duplicate and writes nothing; a statement
//     signed with another secret is 401 bad-signature; another statement under
//     revision 1 is 409 stale-revision with the revision held; the usage is
//     unchanged.
//  5. Revision 2 with one line is accepted and replaces revision 1: the usage
//     of the day holds only its line.
//  6. The customer is deleted with its source and its usage, also after a
//     failed step: DELETE /api/v1/customers/{id}, after which the customer
//     reads 404 and a statement of the child is 404 unknown-instance.
const statementIntakeID = "BSS-G12"

// statementSchema is the schema every usage statement names.
const statementSchema = "openova.io/usage-statement/v1"

// statementSignatureHeader carries the signature of a statement: sha256= and
// the hex of the HMAC-SHA256 of the body under the link secret.
const statementSignatureHeader = "X-BSS-Signature"

// statementLine is the total of one SKU of the day.
type statementLine struct {
	SKU      string `json:"sku"`
	Unit     string `json:"unit"`
	Quantity string `json:"quantity"`
}

// usageStatement is one day of a child instance's usage.
type usageStatement struct {
	Schema     string          `json:"schema"`
	InstanceID string          `json:"instanceId"`
	Day        string          `json:"day"`
	Revision   int             `json:"revision"`
	Lines      []statementLine `json:"lines"`
}

// The lines of the two revisions the check sends.
var (
	statementFirstLines = []statementLine{
		{SKU: "bss-g12.vcpu-hours", Unit: "Hours", Quantity: "24"},
		{SKU: "bss-g12.storage-gb-hours", Unit: "GB-Hours", Quantity: "1234.5"},
	}
	statementSecondLines = []statementLine{
		{SKU: "bss-g12.vcpu-hours", Unit: "Hours", Quantity: "48"},
	}
)

// intakeAnswer is the answer of the intake: the acceptance or the refusal.
type intakeAnswer struct {
	Status           int    `json:"-"`
	Accepted         bool   `json:"accepted"`
	Duplicate        bool   `json:"duplicate"`
	Lines            int    `json:"lines"`
	ReplacedRevision int    `json:"replacedRevision"`
	Code             string `json:"code"`
	Current          int    `json:"current"`
	Error            string `json:"error"`
}

type statementIntakeCheck struct {
	kubectl kubectlFunc
	forward forwardFunc
	http    *http.Client
	now     func() time.Time
}

func init() {
	RegisterCheck(statementIntakeCheck{kubectl: kube.Region.Run, forward: portForward, http: &http.Client{Timeout: 30 * time.Second}, now: time.Now})
}

func (statementIntakeCheck) ID() string { return statementIntakeID }

// signStatement is the signature of body under secret, as the header carries
// it.
func signStatement(secret, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// newInstanceID is a random UUID of version 4 in lower case, the id of the
// child instance of the check's own.
func newInstanceID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

// statementBody is the statement of the day for the instance.
func statementBody(instance string, day time.Time, revision int, lines []statementLine) ([]byte, error) {
	return json.Marshal(usageStatement{Schema: statementSchema, InstanceID: instance, Day: day.Format(time.DateOnly), Revision: revision, Lines: lines})
}

// send posts a statement signed with secret, without X-Forwarded-Email, and
// reads the answer. Every answer of the intake is JSON; one that is not is an
// error.
func (c statementIntakeCheck) send(ctx context.Context, eng *engine.Client, instance string, secret, body []byte) (intakeAnswer, error) {
	var res intakeAnswer
	path := "/api/v1/instances/" + url.PathEscape(instance) + "/usage-statements"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, eng.Base+path, bytes.NewReader(body))
	if err != nil {
		return res, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(statementSignatureHeader, signStatement(secret, body))
	resp, err := c.http.Do(req)
	if err != nil {
		return res, fmt.Errorf("POST %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err == nil {
		err = json.Unmarshal(raw, &res)
	}
	if err != nil {
		return res, fmt.Errorf("POST %s answered %d: %.300s (%v); want the intake's JSON answer", path, resp.StatusCode, raw, err)
	}
	res.Status = resp.StatusCode
	return res, nil
}

// accepted reports how an answer differs from the acceptance of a new
// revision of lines lines that replaced revision replaced.
func (a intakeAnswer) accepted(lines, replaced int) error {
	if a.Status != http.StatusOK || !a.Accepted || a.Duplicate || a.Lines != lines || a.ReplacedRevision != replaced {
		return fmt.Errorf("the intake answered %d accepted %t duplicate %t with %d lines replacing revision %d (%s %q); want 200 accepted with %d lines replacing revision %d",
			a.Status, a.Accepted, a.Duplicate, a.Lines, a.ReplacedRevision, a.Code, a.Error, lines, replaced)
	}
	return nil
}

// refused reports how an answer differs from the refusal status with code.
func (a intakeAnswer) refused(what string, status int, code string) error {
	if a.Status != status || a.Code != code || a.Accepted {
		return fmt.Errorf("%s: the intake answered %d accepted %t code %q (%q); want %d %s", what, a.Status, a.Accepted, a.Code, a.Error, status, code)
	}
	return nil
}

// instanceUsage reads the customer's usage of the day by resource and SKU.
func instanceUsage(ctx context.Context, eng *engine.Client, customer string, day time.Time) ([]engine.UsageRow, error) {
	rows, err := eng.CustomerUsage(ctx, customer, day, day.AddDate(0, 0, 1))
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b engine.UsageRow) int {
		return strings.Compare(a.Key+"|"+a.SKU+"|"+a.Unit, b.Key+"|"+b.SKU+"|"+b.Unit)
	})
	return rows, nil
}

// usageOfTheStatement reports how rows differ from the lines of a statement of
// the instance: every line once, under the resource instance:<id>, and no
// other row.
func usageOfTheStatement(rows []engine.UsageRow, instance string, lines []statementLine) error {
	key := "instance:" + instance
	want := map[string]statementLine{}
	for _, l := range lines {
		want[l.SKU] = l
	}
	var wrong []string
	seen := map[string]bool{}
	for _, r := range rows {
		l, ok := want[r.SKU]
		switch {
		case r.Key != key || !ok:
			wrong = append(wrong, fmt.Sprintf("%s|%s %s %s is no line of the statement", r.Key, r.SKU, r.Quantity, r.Unit))
		case seen[r.SKU]:
			wrong = append(wrong, r.SKU+" is there twice")
		case r.Unit != l.Unit || !sameQuantity(r.Quantity.String(), l.Quantity):
			wrong = append(wrong, fmt.Sprintf("%s is %s %s; want %s %s", r.SKU, r.Quantity, r.Unit, l.Quantity, l.Unit))
		}
		if r.Key == key {
			seen[r.SKU] = true
		}
	}
	for _, l := range lines {
		if !seen[l.SKU] {
			wrong = append(wrong, l.SKU+" is missing")
		}
	}
	if len(wrong) > 0 {
		return fmt.Errorf("the usage of the day has %d rows, not the %d lines of the statement: %s", len(rows), len(lines), strings.Join(wrong, "; "))
	}
	return nil
}

// statementDay is the child's UTC day at now, an hour back so the engine's
// clock never reads it as a day still to come.
func statementDay(now time.Time) time.Time {
	return now.UTC().Add(-time.Hour).Truncate(24 * time.Hour)
}

func (c statementIntakeCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	day := statementDay(c.now())
	var eng *engine.Client
	var customer, instance string
	var secret []byte
	stop := func() {}
	defer func() { stop() }()
	defer func() {
		if customer == "" {
			return
		}
		checkStep(rec, statementIntakeID, 6, "the customer is deleted with its source and its usage, and the child is no longer taken (DELETE /api/v1/customers/{id})", func(ev Evidence) error {
			end, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute) // also when the run is interrupted
			defer cancel()
			path := "/api/v1/customers/" + url.PathEscape(customer)
			ev["customer"] = customer
			var del struct {
				Deleted bool   `json:"deleted"`
				ID      string `json:"id"`
			}
			if err := eng.Do(end, http.MethodDelete, path, nil, &del); err != nil {
				return err
			}
			if !del.Deleted || del.ID != customer {
				return fmt.Errorf("DELETE %s answered deleted %t for %q; want the customer deleted", path, del.Deleted, del.ID)
			}
			var se *engine.StatusError
			err := eng.Do(end, http.MethodGet, path, nil, nil)
			if !errors.As(err, &se) || se.Status != http.StatusNotFound {
				return fmt.Errorf("GET %s after the delete: %v; want 404", path, err)
			}
			if secret == nil {
				return nil
			}
			body, err := statementBody(instance, day, 3, statementSecondLines)
			if err != nil {
				return err
			}
			got, err := c.send(end, eng, instance, secret, body)
			if err != nil {
				return err
			}
			return got.refused("a statement after the delete", http.StatusNotFound, "unknown-instance")
		})
	}()
	if !checkStep(rec, statementIntakeID, 1, "a customer of the check's own gets a source of kind bss-instance with link mode push and its link secret once (POST /api/v1/customers, POST /api/v1/customers/{id}/sources)", func(ev Evidence) error {
		var err error
		var end func()
		if instance, err = newInstanceID(); err != nil {
			return fmt.Errorf("no instance id can be drawn: %w", err)
		}
		if eng, end, err = (billFileCheck{kubectl: c.kubectl, forward: c.forward, http: c.http}).connect(ctx, region); err != nil {
			return err
		}
		stop = end
		slug := "bss-g12-" + strings.ToLower(NewRunID(time.Now()))
		var cust struct {
			ID string `json:"id"`
		}
		if err := eng.Do(ctx, http.MethodPost, "/api/v1/customers", map[string]string{"slug": slug, "name": "BSS-G12 usage statement", "admin_email": slug + "@acceptance.invalid"}, &cust); err != nil {
			return err
		}
		if cust.ID == "" {
			return fmt.Errorf("POST /api/v1/customers %s answered no id", slug)
		}
		customer = cust.ID
		ev["customer"], ev["slug"], ev["instance"] = customer, slug, instance
		path := "/api/v1/customers/" + url.PathEscape(customer) + "/sources"
		type source struct {
			ID         string `json:"id"`
			Kind       string `json:"kind"`
			ProjectID  string `json:"project_id"`
			LinkMode   string `json:"link_mode"`
			LinkSecret string `json:"link_secret"`
		}
		in := map[string]string{"kind": "bss-instance", "project_id": instance, "link_mode": "push"}
		var src source
		if err := eng.Do(ctx, http.MethodPost, path, in, &src); err != nil {
			return err
		}
		if src.ID == "" || src.Kind != "bss-instance" || src.ProjectID != instance || src.LinkMode != "push" {
			return fmt.Errorf("POST %s answered the source %q of kind %q for %q with link mode %q; want a source of kind bss-instance for %s with link mode push", path, src.ID, src.Kind, src.ProjectID, src.LinkMode, instance)
		}
		if src.LinkSecret == "" {
			return fmt.Errorf("POST %s answered the source %s without its link secret; want it once, on creation", path, src.ID)
		}
		secret = []byte(src.LinkSecret)
		ev["source"] = src.ID
		var again source
		if err := eng.Do(ctx, http.MethodPost, path, in, &again); err != nil {
			return err
		}
		if again.ID != src.ID || again.LinkSecret != "" {
			return fmt.Errorf("POST %s again answered the source %q with a link secret %t; want the source %s and no secret", path, again.ID, again.LinkSecret != "", src.ID)
		}
		return nil
	}) {
		return nil
	}
	var first []byte
	var held []engine.UsageRow
	if !checkStep(rec, statementIntakeID, 2, "the child's signed statement of the day, revision 1 with two lines, is accepted (POST /api/v1/instances/{instanceId}/usage-statements)", func(ev Evidence) error {
		ev["day"], ev["revision"] = day.Format(time.DateOnly), 1
		var err error
		if first, err = statementBody(instance, day, 1, statementFirstLines); err != nil {
			return err
		}
		got, err := c.send(ctx, eng, instance, secret, first)
		if err != nil {
			return err
		}
		return got.accepted(len(statementFirstLines), 0)
	}) {
		return nil
	}
	if !checkStep(rec, statementIntakeID, 3, "the customer's usage of the day holds exactly the two lines under the resource instance:<id> (GET /api/v1/customers/{id}/usage)", func(ev Evidence) error {
		rows, err := instanceUsage(ctx, eng, customer, day)
		ev["rows"] = len(rows)
		if err != nil {
			return err
		}
		held = rows
		return usageOfTheStatement(rows, instance, statementFirstLines)
	}) {
		return nil
	}
	if !checkStep(rec, statementIntakeID, 4, "the same statement again is a duplicate, one signed with another secret is 401 bad-signature, another under revision 1 is 409 stale-revision, and the usage is unchanged", func(ev Evidence) error {
		got, err := c.send(ctx, eng, instance, secret, first)
		if err != nil {
			return err
		}
		if got.Status != http.StatusOK || !got.Accepted || !got.Duplicate || got.Lines != 0 {
			return fmt.Errorf("the same statement again: the intake answered %d accepted %t duplicate %t with %d lines (%s %q); want 200 accepted as a duplicate with no line written", got.Status, got.Accepted, got.Duplicate, got.Lines, got.Code, got.Error)
		}
		other := append(slices.Clone(secret), "-not-the-link-secret"...)
		if got, err = c.send(ctx, eng, instance, other, first); err != nil {
			return err
		}
		if err := got.refused("a statement signed with another secret", http.StatusUnauthorized, "bad-signature"); err != nil {
			return err
		}
		stale, err := statementBody(instance, day, 1, statementSecondLines)
		if err != nil {
			return err
		}
		if got, err = c.send(ctx, eng, instance, secret, stale); err != nil {
			return err
		}
		if err := got.refused("another statement under revision 1", http.StatusConflict, "stale-revision"); err != nil {
			return err
		}
		if got.Current != 1 {
			return fmt.Errorf("another statement under revision 1: the refusal names revision %d as held; want 1", got.Current)
		}
		rows, err := instanceUsage(ctx, eng, customer, day)
		ev["rows"] = len(rows)
		if err != nil {
			return err
		}
		if !slices.Equal(rows, held) {
			return fmt.Errorf("the refused statements changed the usage from %v to %v", held, rows)
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, statementIntakeID, 5, "revision 2 with one line is accepted and replaces revision 1: the usage of the day holds only its line", func(ev Evidence) error {
		ev["revision"] = 2
		body, err := statementBody(instance, day, 2, statementSecondLines)
		if err != nil {
			return err
		}
		got, err := c.send(ctx, eng, instance, secret, body)
		if err != nil {
			return err
		}
		if err := got.accepted(len(statementSecondLines), 1); err != nil {
			return err
		}
		rows, err := instanceUsage(ctx, eng, customer, day)
		ev["rows"] = len(rows)
		if err != nil {
			return err
		}
		return usageOfTheStatement(rows, instance, statementSecondLines)
	})
	return nil
}
