// Package federation is the wire between a child billing instance and its
// parent: once a day the child sends the parent one usage statement per
// day, the total quantity of each SKU it metered, signed with the link
// secret the parent issued when it made the child a source of a customer.
// A statement names no customer, no resource, no user and no money: the
// parent prices it with the customer's own book.
//
// This file is the statement both sides share: its form, its parse and its
// signature.
package federation

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	// Schema names the form of a statement; a parent refuses any other.
	Schema = "openova.io/usage-statement/v1"
	// SignatureHeader carries the signature of the body:
	// "sha256=" followed by the hex HMAC-SHA256 of the body under the link
	// secret.
	SignatureHeader = "X-BSS-Signature"
	// MaxStatementBytes is the largest body a parent reads.
	MaxStatementBytes = 1 << 20
	// MaxLines is the most SKUs one statement may carry.
	MaxLines = 5000
	// maxSKU and maxUnit bound the length of a SKU and of a unit.
	maxSKU  = 128
	maxUnit = 32
)

// ErrInvalid is a statement that is not of the form this package reads.
var ErrInvalid = errors.New("invalid statement")

// Statement is one day of a child instance's usage.
type Statement struct {
	Schema     string `json:"schema"`
	InstanceID string `json:"instanceId"`
	// Day is the UTC date the statement covers, YYYY-MM-DD.
	Day string `json:"day"`
	// Revision orders the statements the child sends for one day: a later
	// one replaces an earlier one as a whole.
	Revision int    `json:"revision"`
	Lines    []Line `json:"lines"`
}

// Line is the day's total of one SKU.
type Line struct {
	SKU  string `json:"sku"`
	Unit string `json:"unit"`
	// Quantity is a decimal written as a string, at most 14 digits before
	// the point and 6 after it, never negative.
	Quantity string `json:"quantity"`
}

var (
	instanceIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	quantityPattern   = regexp.MustCompile(`^[0-9]{1,14}(\.[0-9]{1,6})?$`)
	dayPattern        = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
)

// Date is the UTC midnight of the statement's day; the zero time when the
// day does not parse, which Parse never returns.
func (s Statement) Date() time.Time {
	d, err := time.Parse(time.DateOnly, s.Day)
	if err != nil {
		return time.Time{}
	}
	return d
}

// Parse reads a statement the instance instanceID sent and checks every
// field: the schema, the instance, a day no later than today's UTC date, a
// revision of 1 or more, and lines each with a SKU met once, a unit and a
// quantity. Anything else in the body, a field it does not know included,
// is ErrInvalid.
func Parse(body []byte, instanceID string, today time.Time) (Statement, error) {
	var st Statement
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return Statement{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Statement{}, fmt.Errorf("%w: the body holds more than one statement", ErrInvalid)
	}
	if st.Schema != Schema {
		return Statement{}, fmt.Errorf("%w: schema must be %s", ErrInvalid, Schema)
	}
	if !instanceIDPattern.MatchString(st.InstanceID) || st.InstanceID != instanceID {
		return Statement{}, fmt.Errorf("%w: instanceId must be the instance the statement is sent for", ErrInvalid)
	}
	if !dayPattern.MatchString(st.Day) || st.Date().IsZero() {
		return Statement{}, fmt.Errorf("%w: day must be a date, YYYY-MM-DD", ErrInvalid)
	}
	todayUTC := today.UTC().Format(time.DateOnly)
	if st.Day > todayUTC {
		return Statement{}, fmt.Errorf("%w: day %s is after today, %s", ErrInvalid, st.Day, todayUTC)
	}
	if st.Revision < 1 || st.Revision > math.MaxInt32 {
		return Statement{}, fmt.Errorf("%w: revision must be from 1 to %d", ErrInvalid, math.MaxInt32)
	}
	if st.Lines == nil {
		return Statement{}, fmt.Errorf("%w: lines must be a list, empty on a day without usage", ErrInvalid)
	}
	if len(st.Lines) > MaxLines {
		return Statement{}, fmt.Errorf("%w: at most %d lines", ErrInvalid, MaxLines)
	}
	seen := make(map[string]bool, len(st.Lines))
	for i, l := range st.Lines {
		if !validName(l.SKU, maxSKU) {
			return Statement{}, fmt.Errorf("%w: line %d: sku must be 1 to %d characters, no control characters and no spaces around it", ErrInvalid, i+1, maxSKU)
		}
		if seen[l.SKU] {
			return Statement{}, fmt.Errorf("%w: line %d: sku %s appears twice", ErrInvalid, i+1, l.SKU)
		}
		seen[l.SKU] = true
		if !validName(l.Unit, maxUnit) {
			return Statement{}, fmt.Errorf("%w: line %d: unit must be 1 to %d characters, no control characters and no spaces around it", ErrInvalid, i+1, maxUnit)
		}
		if !quantityPattern.MatchString(l.Quantity) {
			return Statement{}, fmt.Errorf("%w: line %d: quantity must be a decimal string of at most 14 digits and 6 decimals", ErrInvalid, i+1)
		}
	}
	return st, nil
}

// validName is a SKU or unit: 1 to max characters, no control character and
// no space at either end.
func validName(s string, max int) bool {
	if s == "" || len([]rune(s)) > max || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return false
		}
	}
	return true
}

// Sign is the signature header value of body under the link secret.
func Sign(secret, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// Verify reports whether header is the signature of body under the link
// secret. An empty secret verifies nothing.
func Verify(secret, body []byte, header string) bool {
	if len(secret) == 0 {
		return false
	}
	hexSum, ok := strings.CutPrefix(header, "sha256=")
	if !ok || len(hexSum) != 2*sha256.Size {
		return false
	}
	got, err := hex.DecodeString(hexSum)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return hmac.Equal(got, m.Sum(nil))
}

// BodyHash is the hash a parent keeps of the body a statement came in, which
// tells a statement sent again from a different one under the same revision.
func BodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Encode is the body a child sends: the same statement always encodes to the
// same bytes, so a statement sent again verifies and hashes as it did the
// first time.
func Encode(st Statement) ([]byte, error) {
	if st.Lines == nil {
		st.Lines = []Line{}
	}
	return json.Marshal(st)
}

// IntakePath is the path, on the parent, a child instance sends its
// statements to.
func IntakePath(instanceID string) string {
	return "/api/v1/instances/" + instanceID + "/usage-statements"
}

// The codes of the parent's refusals the child acts on; any other refusal
// is retried.
const (
	// RefusalStaleRevision: the parent holds the day at revision Current,
	// and takes only a revision above it.
	RefusalStaleRevision = "stale-revision"
	// RefusalPeriodClosed: the parent billed the day, or closed its month,
	// and takes no more usage for it.
	RefusalPeriodClosed = "period-closed"
)

// Refusal is the body of a statement the parent refused.
type Refusal struct {
	Error         string `json:"error"`
	Code          string `json:"code"`
	Current       int    `json:"current,omitempty"`
	IssuedThrough string `json:"issuedThrough,omitempty"`
	ClosedMonth   string `json:"closedMonth,omitempty"`
}
