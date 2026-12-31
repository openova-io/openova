package parentcall

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"
)

// The one trace of a call of the parent. The four routes stand on a public
// address, so a line of the access log says only that somebody called. This line
// is written for a call that carried the parent's valid signature and for no
// other: one per call, once it is answered, whatever the answer was. Whoever
// asks whether the parent still calls counts these lines alone: the console's
// report (internal/parentaccess) with ReadLine, and the acceptance suite, a
// module of its own, with a function that is held to the same lines
// (testdata/signed-call-lines.json).
//
// One other line matters to them: a call that was refused because the parent's
// key could not be read (ReadUnknown). It may have been the parent's or
// anybody's, so it is no call of the parent, and no silence either.

// LineMessage names the line in the API's log.
const LineMessage = "signed call of the parent"

// lineCaller is who called: the holder of the key this Sovereign was born with.
const lineCaller = "parent"

const (
	refusedMessage = "hand-over call refused" // the line of every refusal
	keyNotRead     = "parent-key-unavailable" // its error, when no signature could be verified
)

// Outcome is what became of a call.
type Outcome string

const (
	LetIn     Outcome = "let-in"     // the route's handler answered with success
	Refused   Outcome = "refused"    // answered 4xx, by the handler or before it
	NotServed Outcome = "not-served" // answered 5xx: called, and nothing was done for it
)

func outcomeOf(status int) Outcome {
	switch {
	case status >= 200 && status < 300:
		return LetIn
	case status >= 500:
		return NotServed
	}
	return Refused
}

// Call is one signed call of the parent as its line tells it.
type Call struct {
	At      time.Time // when the kubelet took the line
	Route   string
	Status  int
	Outcome Outcome
}

// ReadLine reads a line of the API's log as the kubelet gives it with
// timestamps. Any other line is no call. A caller cannot make one: what he sends
// reaches the log only as an encoded value inside another line.
func ReadLine(line []byte) (Call, bool) {
	var l struct {
		Msg     string  `json:"msg"`
		Caller  string  `json:"caller"`
		Route   string  `json:"route"`
		Status  int     `json:"status"`
		Outcome Outcome `json:"outcome"`
	}
	at, ok := read(line, &l)
	if !ok || l.Msg != LineMessage || l.Caller != lineCaller {
		return Call{}, false
	}
	return Call{At: at, Route: l.Route, Status: l.Status, Outcome: l.Outcome}, true
}

// ReadUnknown reads the line of a call that was refused because the parent's key
// could not be read, and gives its time. Whose call it was is not known.
func ReadUnknown(line []byte) (time.Time, bool) {
	var l struct {
		Msg   string `json:"msg"`
		Error string `json:"error"`
	}
	at, ok := read(line, &l)
	return at, ok && l.Msg == refusedMessage && l.Error == keyNotRead
}

// read takes the kubelet's time and the JSON object of a line apart.
func read(line []byte, into any) (time.Time, bool) {
	stamp, rest, _ := bytes.Cut(line, []byte(" "))
	if !bytes.HasPrefix(rest, []byte("{")) || json.Unmarshal(rest, into) != nil {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, string(stamp))
	return at, err == nil
}

// answer keeps the status of what is written through it.
type answer struct {
	http.ResponseWriter
	status int
}

func (a *answer) WriteHeader(status int) {
	if a.status == 0 && status >= 200 { // a 1xx is not the answer yet
		a.status = status
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a *answer) Write(b []byte) (int, error) {
	if a.status == 0 {
		a.status = http.StatusOK
	}
	return a.ResponseWriter.Write(b)
}

// Unwrap gives http.ResponseController the writer below.
func (a *answer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// signed runs serve for a request whose signature has been verified and writes
// its line. Never the token nor any part of it.
func (v Verifier) signed(w http.ResponseWriter, r *http.Request, serve func(http.ResponseWriter)) {
	a := &answer{ResponseWriter: w}
	returned := false
	defer func() {
		switch {
		case a.status != 0:
		case returned:
			a.status = http.StatusOK // net/http answers so for a handler that wrote nothing
		default:
			a.status = http.StatusInternalServerError // it panics
		}
		if v.Log != nil {
			v.Log.LogAttrs(r.Context(), slog.LevelInfo, LineMessage, slog.String("caller", lineCaller),
				slog.String("route", r.URL.Path), slog.Int("status", a.status), slog.String("outcome", string(outcomeOf(a.status))))
		}
	}()
	serve(a)
	returned = true
}
