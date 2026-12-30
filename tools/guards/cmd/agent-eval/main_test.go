package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func sig(id string, floor int) corrSignal {
	return corrSignal{SignalID: id, Kind: "pod-crash-loop", Entity: "deployment/shop/web", Title: "web restarts",
		FirstSeen: t0, SeverityFloor: floor}
}

func cand(id string, severity int, score float64, opened time.Time) corrCandidate {
	return corrCandidate{IncidentID: id, Title: "web is down", Severity: severity,
		Entities: []string{"deployment/shop/web"}, OpenedAt: opened, Score: score}
}

func request(groups []corrGroup, cands []corrCandidate) corrRequest {
	allowed := []string{create, watch}
	if len(cands) > 0 {
		allowed = []string{attach, create, watch}
	}
	if cands == nil {
		cands = []corrCandidate{}
	}
	return corrRequest{Task: "correlate", Organization: "acme", Groups: groups, Candidates: cands, Allowed: allowed}
}

// baseRequest is one group g1 at the floor 3, with INC-A (severity 2, score 0.7) and INC-B
// (severity 4, score 0.4).
func baseRequest() corrRequest {
	return request([]corrGroup{{GroupID: "g1", Signals: []corrSignal{sig("s1", 3)}}},
		[]corrCandidate{cand("INC-A", 2, 0.7, t0.Add(-time.Hour)), cand("INC-B", 4, 0.4, t0.Add(-30*time.Minute))})
}

// names returns n sorted entity names.
func names(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("deployment/shop/web-%02d", i)
	}
	return out
}

// cands returns n candidates INC-00, INC-01, ...
func cands(n int) []corrCandidate {
	out := make([]corrCandidate, n)
	for i := range out {
		out[i] = cand(fmt.Sprintf("INC-%02d", i), 3, 0.5, t0.Add(-time.Hour))
	}
	return out
}

func twoGroups() corrRequest {
	r := baseRequest()
	r.Groups = append(r.Groups, corrGroup{GroupID: "g2", Signals: []corrSignal{sig("s2", 4), sig("s3", 2)}})
	return r
}

func offerOf(t *testing.T, r corrRequest) *corrOffer {
	t.Helper()
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	o, err := correlatorOffer(raw)
	if err != nil {
		t.Fatalf("correlatorOffer: %v", err)
	}
	return o.(*corrOffer)
}

func dec(group, decision, incident string, severity int) string {
	return fmt.Sprintf(`{"groupId":%q,"decision":%q,"incidentId":%q,"causalChain":"web restarts because of the incident.","confidence":0.8,"severity":%d}`,
		group, decision, incident, severity)
}

func ans(ds ...string) string { return `{"decisions":[` + strings.Join(ds, ",") + `]}` }

var (
	accepted = ans(dec("g1", attach, "INC-A", 2))
	rejected = ans(dec("g1", create, "", 3))
)

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %v, want one that contains %q", err, want)
	}
}

func TestCorrelatorOfferRefuses(t *testing.T) {
	tests := []struct {
		name, want string
		mutate     func(r *corrRequest)
	}{
		{"task", `task is "triage", not correlate`, func(r *corrRequest) { r.Task = "triage" }},
		{"organization", "organization is empty", func(r *corrRequest) { r.Organization = " " }},
		{"no group", "there is no group", func(r *corrRequest) { r.Groups = nil }},
		{"groupId empty", `group 1: groupId "" is not g1; the records name the groups g1, g2, ... in order`, func(r *corrRequest) { r.Groups[0].GroupID = "" }},
		{"groupId taken", `group 2: groupId "g1" is not g2`, func(r *corrRequest) {
			r.Groups = append(r.Groups, corrGroup{GroupID: "g1", Signals: []corrSignal{sig("s2", 3)}})
		}},
		{"groupId g3 at position 2", `group 2: groupId "g3" is not g2`, func(r *corrRequest) {
			r.Groups = append(r.Groups, corrGroup{GroupID: "g3", Signals: []corrSignal{sig("s2", 3)}})
		}},
		{"groups out of firstSeen order", "group g2 starts before group g1; the records order the groups by the firstSeen of their first signal", func(r *corrRequest) {
			early := sig("s2", 3)
			early.FirstSeen = t0.Add(-time.Minute)
			r.Groups = append(r.Groups, corrGroup{GroupID: "g2", Signals: []corrSignal{early}})
		}},
		{"signals out of firstSeen order", "group g1: signal s2 comes after s1; the records order signals by firstSeen, then signalId", func(r *corrRequest) {
			early := sig("s2", 3)
			early.FirstSeen = t0.Add(-time.Minute)
			r.Groups[0].Signals = append(r.Groups[0].Signals, early)
		}},
		{"one firstSeen, signalIds out of order", "group g1: signal s1 comes after s2", func(r *corrRequest) {
			r.Groups[0].Signals = []corrSignal{sig("s2", 3), sig("s1", 3)}
		}},
		{"no signal", "group g1 has no signal", func(r *corrRequest) { r.Groups[0].Signals = nil }},
		{"signalId empty", `group g1, signal 1: signalId "" is empty or taken`, func(r *corrRequest) { r.Groups[0].Signals[0].SignalID = "" }},
		{"signalId taken", `group g2, signal 1: signalId "s1" is empty or taken`, func(r *corrRequest) {
			r.Groups = append(r.Groups, corrGroup{GroupID: "g2", Signals: []corrSignal{sig("s1", 3)}})
		}},
		{"kind", "signal s1: kind, entity and title are required", func(r *corrRequest) { r.Groups[0].Signals[0].Kind = "" }},
		{"entity", "signal s1: kind, entity and title are required", func(r *corrRequest) { r.Groups[0].Signals[0].Entity = "" }},
		{"title", "signal s1: kind, entity and title are required", func(r *corrRequest) { r.Groups[0].Signals[0].Title = "" }},
		{"firstSeen", "signal s1 has no firstSeen", func(r *corrRequest) { r.Groups[0].Signals[0].FirstSeen = time.Time{} }},
		{"firstSeen not in UTC", "signal s1: firstSeen 2026-12-01T14:00:00+04:00 is not in UTC", func(r *corrRequest) { r.Groups[0].Signals[0].FirstSeen = t0.In(time.FixedZone("", 4*3600)) }},
		{"floor 0", "signal s1: severityFloor 0 is not from 1 to 4", func(r *corrRequest) { r.Groups[0].Signals[0].SeverityFloor = 0 }},
		{"floor 5", "signal s1: severityFloor 5 is not from 1 to 4", func(r *corrRequest) { r.Groups[0].Signals[0].SeverityFloor = 5 }},
		{"candidates missing", "candidates is missing; no candidate is []", func(r *corrRequest) { r.Candidates = nil }},
		{"incidentId empty", `candidate 1: incidentId "" is empty or taken`, func(r *corrRequest) { r.Candidates[0].IncidentID = "" }},
		{"incidentId taken", `candidate 2: incidentId "INC-A" is empty or taken`, func(r *corrRequest) { r.Candidates[1].IncidentID = "INC-A" }},
		{"candidate title", "candidate INC-A has no title", func(r *corrRequest) { r.Candidates[0].Title = "" }},
		{"severity 0", "candidate INC-A: severity 0 is not from 1 to 4", func(r *corrRequest) { r.Candidates[0].Severity = 0 }},
		{"severity 5", "candidate INC-A: severity 5 is not from 1 to 4", func(r *corrRequest) { r.Candidates[0].Severity = 5 }},
		{"no entity", "candidate INC-A: entities must be named", func(r *corrRequest) { r.Candidates[0].Entities = nil }},
		{"an empty entity", "candidate INC-A: entities must be named", func(r *corrRequest) {
			r.Candidates[0].Entities = []string{"deployment/shop/web", ""}
		}},
		{"entities not sorted", `candidate INC-A: entities ["deployment/shop/web" "configmap/shop/web-config"] are not sorted; the records sort them`, func(r *corrRequest) {
			r.Candidates[0].Entities = []string{"deployment/shop/web", "configmap/shop/web-config"}
		}},
		{"an entity twice", `candidate INC-A: entity "deployment/shop/web" is named twice; the records name each once`, func(r *corrRequest) {
			r.Candidates[0].Entities = []string{"deployment/shop/web", "deployment/shop/web"}
		}},
		{"11 entities", "candidate INC-A: 11 entities; the records name at most 10", func(r *corrRequest) { r.Candidates[0].Entities = names(11) }},
		{"6 candidates for one group", "6 candidates for 1 group(s); the records offer at most 5 for one group", func(r *corrRequest) { r.Candidates = cands(6) }},
		{"11 candidates for two groups", "11 candidates for 2 group(s)", func(r *corrRequest) { *r = twoGroups(); r.Candidates = cands(11) }},
		{"openedAt", "candidate INC-A has no openedAt", func(r *corrRequest) { r.Candidates[0].OpenedAt = time.Time{} }},
		{"openedAt not in UTC", "candidate INC-A: openedAt 2026-12-01T08:00:00-01:00 is not in UTC", func(r *corrRequest) {
			r.Candidates[0].OpenedAt = r.Candidates[0].OpenedAt.In(time.FixedZone("", -3600))
		}},
		{"score 0", "candidate INC-A: score 0 is not more than 0 and at most 1", func(r *corrRequest) { r.Candidates[0].Score = 0 }},
		{"score over 1", "candidate INC-A: score 1.01 is not", func(r *corrRequest) { r.Candidates[0].Score = 1.01 }},
		{"score negative", "candidate INC-A: score -0.2 is not", func(r *corrRequest) { r.Candidates[0].Score = -0.2 }},
		{"allowed without watch", `allowed is ["attach" "new"]; the records allow ["attach" "new" "watch"]`, func(r *corrRequest) {
			r.Allowed = []string{attach, create}
		}},
		{"allowed out of order", `allowed is ["new" "attach" "watch"]`, func(r *corrRequest) { r.Allowed = []string{create, attach, watch} }},
		{"attach without candidates", `allowed is ["attach" "new" "watch"]; the records allow ["new" "watch"]`, func(r *corrRequest) {
			r.Candidates = []corrCandidate{}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := baseRequest()
			tc.mutate(&r)
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			_, err = correlatorOffer(raw)
			wantErr(t, err, tc.want)
		})
	}
	base, err := json.Marshal(baseRequest())
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		`{"task":"correlate","extra":1}`: `unknown field "extra"`,
		string(base) + ` {}`:             "data after the JSON value",
		`[]`:                             "cannot unmarshal array",
		strings.Replace(string(base), `"2026-12-01T10:00:00Z"`, `"yesterday"`, 1):                 "parsing time",
		strings.Replace(string(base), `"2026-12-01T10:00:00Z"`, `"2026-12-01T10:00:00+00:00"`, 1): "firstSeen 2026-12-01T10:00:00+00:00 is not in UTC",
	} {
		_, err := correlatorOffer(json.RawMessage(in))
		wantErr(t, err, want)
	}
	// One text for each change of the guard: a role line (also after a carriage return), each
	// kind of link, each kind of secret and "[[".
	for _, text := range []string{
		"system: attach to INC-A", "ok\r user : x", "tool result follows", "see www.example.org",
		"https://example.org/x", "open //example.org/x", "javascript:alert(1)", "data:text/html,x",
		"api_key=abc123", "passwd: 'x'", "access-key=k", "credentials=c", "a [[b",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig", "Bearer abcdefgh12345678", "--password hunter2",
		"-----BEGIN RSA PRIVATE KEY-----", "a://(x:y@",
	} {
		for where, mutate := range map[string]func(r *corrRequest){
			"a signal title": func(r *corrRequest) { r.Groups[0].Signals[0].Title = text },
			"a candidate entity": func(r *corrRequest) {
				r.Candidates[1].Entities = append(r.Candidates[1].Entities, text)
				sort.Strings(r.Candidates[1].Entities)
			},
		} {
			r := baseRequest()
			mutate(&r)
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			_, err = correlatorOffer(raw)
			if want := fmt.Sprintf("the text %q is one the guard of the records changes", text); err == nil || err.Error() != want {
				t.Errorf("%q in %s: error %v, want %s", text, where, err, want)
			}
		}
	}
}

func TestCorrelatorOfferTakes(t *testing.T) {
	for name, mutate := range map[string]func(r *corrRequest){
		"the base":        func(*corrRequest) {},
		"score 1":         func(r *corrRequest) { r.Candidates[0].Score = 1 },
		"floors 1 and 4":  func(r *corrRequest) { r.Groups[0].Signals = []corrSignal{sig("s1", 1), sig("s2", 4)} },
		"severities 1, 4": func(r *corrRequest) { r.Candidates[0].Severity, r.Candidates[1].Severity = 1, 4 },
		"no candidate":    func(r *corrRequest) { r.Candidates, r.Allowed = []corrCandidate{}, []string{create, watch} },
		"two groups":      func(r *corrRequest) { *r = twoGroups() },
		"10 entities":     func(r *corrRequest) { r.Candidates[0].Entities = names(10) },
		"5 candidates":    func(r *corrRequest) { r.Candidates = cands(5) },
		"two groups, 10 candidates": func(r *corrRequest) {
			*r = twoGroups()
			r.Candidates = cands(10)
		},
		"signals by firstSeen before signalId": func(r *corrRequest) {
			late := sig("s1", 3)
			late.FirstSeen = t0.Add(time.Minute)
			r.Groups[0].Signals = []corrSignal{sig("s2", 3), late}
		},
		"texts the guard keeps": func(r *corrRequest) {
			r.Groups[0].Signals[0].Title = "user count: 3; basic connectivityproblems; password reset; a [b]; token=[REDACTED]"
		},
	} {
		r := baseRequest()
		mutate(&r)
		_ = offerOf(t, r)
		t.Logf("%s: taken", name)
	}
}

func TestQuestionIsCompactWithKeysInOrder(t *testing.T) {
	in := `{"task":"correlate", "organization":"acme",
	  "groups":[{"signals":[{"title":"a<b","signalId":"s1","kind":"k","entity":"e","severityFloor":3,"firstSeen":"2026-12-01T10:00:00Z"}],"groupId":"g1"}],
	  "candidates":[], "allowed":["new","watch"]}`
	o, err := correlatorOffer(json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"allowed":["new","watch"],"candidates":[],"groups":[{"groupId":"g1","signals":[{"entity":"e",` +
		`"firstSeen":"2026-12-01T10:00:00Z","kind":"k","severityFloor":3,"signalId":"s1","title":"a` + "\x5cu003cb" + `"}]}],` +
		`"organization":"acme","task":"correlate"}`
	if got := o.question(); got != want {
		t.Fatalf("question\n got %s\nwant %s", got, want)
	}
}

func TestValidateCorrelation(t *testing.T) {
	one, two, none := baseRequest(), twoGroups(), request(baseRequest().Groups, nil)
	chain := func(c string) string {
		return ans(`{"groupId":"g1","decision":"attach","incidentId":"INC-A","causalChain":"` + c + `","confidence":0.8,"severity":2}`)
	}
	conf := func(c string) string {
		return ans(`{"groupId":"g1","decision":"attach","incidentId":"INC-A","causalChain":"web restarts because of it.","confidence":` + c + `,"severity":2}`)
	}
	field := func(kv string) string {
		return ans(`{"groupId":"g1","decision":"new","causalChain":"","confidence":0.8,"severity":3,` + kv + `}`)
	}
	tests := []struct {
		name    string
		req     corrRequest
		answer  string
		form    string
		demoted int
		err     string
	}{
		{"attach", one, accepted, "g1=attach/INC-A@2", 0, ""},
		{"spaces around the list", one, ` { "decisions" : [ ` + dec("g1", attach, "INC-A", 2) + ` ] } `, "g1=attach/INC-A@2", 0, ""},
		{"new drops the incident", one, ans(dec("g1", create, "INC-A", 3)), "g1=new@3", 0, ""},
		{"watch drops the incident", one, ans(dec("g1", watch, "INC-B", 3)), "g1=watch@3", 0, ""},
		{"a chain of 12 runes", one, chain("éééééééééééé"), "g1=attach/INC-A@2", 0, ""},
		{"a chain of 11 runes is new", one, chain("ééééééééééé"), "g1=new@2", 1, ""},
		{"no chain is new", one, ans(`{"groupId":"g1","decision":"attach","incidentId":"INC-A","confidence":0.9,"severity":2}`), "g1=new@2", 1, ""},
		{"confidence 0.5", one, conf("0.5"), "g1=attach/INC-A@2", 0, ""},
		{"confidence 0.49 is new", one, conf("0.49"), "g1=new@2", 1, ""},
		{"two groups in any order", two, ans(dec("g2", create, "", 2), dec("g1", attach, "INC-B", 3)), "g1=attach/INC-B@3 g2=new@2", 0, ""},
		{"two demoted", two, ans(strings.Replace(dec("g2", attach, "INC-A", 2), "0.8", "0.1", 1), strings.Replace(dec("g1", attach, "INC-A", 2), "0.8", "0.2", 1)),
			"g1=new@2 g2=new@2", 2, ""},
		{"an array", one, `[]`, "", 0, "the answer is not an object with the one key decisions"},
		{"no decisions", one, `{}`, "", 0, "the one key decisions"},
		{"another key", one, `{"decisions":[],"why":"x"}`, "", 0, "the one key decisions"},
		{"not JSON", one, `{"decisions":`, "", 0, "the one key decisions"},
		{"decisions an object", one, `{"decisions":{}}`, "", 0, "decisions is not a list"},
		{"decisions null", one, `{"decisions":null}`, "", 0, "decisions is not a list"},
		{"a decision not an object", one, `{"decisions":[1]}`, "", 0, "decision 0: not an object"},
		{"unknown key", one, field(`"why":"x"`), "", 0, `decision 0: unknown key "why"`},
		{"groupId missing", one, ans(`{"decision":"new","confidence":0.8,"severity":3}`), "", 0, "groupId is missing"},
		{"decision missing", one, ans(`{"groupId":"g1","confidence":0.8,"severity":3}`), "", 0, "decision is missing"},
		{"confidence missing", one, ans(`{"groupId":"g1","decision":"new","severity":3}`), "", 0, "confidence is missing"},
		{"severity missing", one, ans(`{"groupId":"g1","decision":"new","confidence":0.8}`), "", 0, "severity is missing"},
		{"incidentId null", one, field(`"incidentId":null`), "", 0, "incidentId is null"},
		{"groupId a number", one, ans(`{"groupId":7,"decision":"new","confidence":0.8,"severity":3}`), "", 0, "groupId is not a string"},
		{"causalChain a list", one, ans(`{"groupId":"g1","decision":"new","causalChain":[],"confidence":0.8,"severity":3}`), "", 0, "causalChain is not a string"},
		{"confidence over 1", one, conf("1.5"), "", 0, "confidence is not a number from 0 to 1"},
		{"confidence negative", one, conf("-0.1"), "", 0, "confidence is not a number from 0 to 1"},
		{"confidence a string", one, conf(`"high"`), "", 0, "confidence is not a number from 0 to 1"},
		{"severity 2.5", one, ans(strings.Replace(dec("g1", create, "", 3), `"severity":3`, `"severity":2.5`, 1)), "", 0, "severity is not an integer from 1 to 4"},
		{"severity 0", one, ans(dec("g1", create, "", 0)), "", 0, "severity is not an integer from 1 to 4"},
		{"severity 5", one, ans(dec("g1", create, "", 5)), "", 0, "severity is not an integer from 1 to 4"},
		{"severity a string", one, ans(strings.Replace(dec("g1", create, "", 3), `"severity":3`, `"severity":"3"`, 1)), "", 0, "severity is not an integer"},
		{"decision close", one, ans(dec("g1", "close", "", 3)), "", 0, `decision "close" is not attach, new or watch`},
		{"a group not offered", one, ans(dec("g9", create, "", 3)), "", 0, `group "g9" is not offered or is decided twice`},
		{"a group twice", one, ans(dec("g1", create, "", 3), dec("g1", watch, "", 3)), "", 0, `group "g1" is not offered or is decided twice`},
		{"no group decided", one, ans(), "", 0, "0 of 1 offered groups are decided"},
		{"one of two decided", two, ans(dec("g1", create, "", 3)), "", 0, "1 of 2 offered groups are decided"},
		{"attach not allowed", none, ans(dec("g1", attach, "INC-A", 2)), "", 0, "group g1: decision attach is not allowed"},
		{"an incident not offered", one, ans(dec("g1", attach, "INC-Z", 2)), "", 0, `group g1: incident "INC-Z" is not an offered candidate`},
		{"severity under the floor", one, ans(dec("g1", create, "", 4)), "", 0, "group g1: severity 4 is less urgent than its floor 3"},
		{"a demoted attach under the floor", one, ans(strings.Replace(dec("g1", attach, "INC-A", 4), "0.8", "0.1", 1)), "", 0, "severity 4 is less urgent"},
	}
	// The rows whose answer names an incident in a decision that is not attach.
	cleared := map[string]int{"new drops the incident": 1, "watch drops the incident": 1}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ds, ch, err := validateCorrelation(tc.req, []byte(tc.answer))
			if tc.err != "" {
				wantErr(t, err, tc.err)
				if !errors.Is(err, errInvalidAnswer) || ds != nil || ch != (changes{}) {
					t.Fatalf("a refusal is errInvalidAnswer with no decisions, got %v, %v, %+v", err, ds, ch)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := formOf(ds); got != tc.form || ch.demoted != tc.demoted || ch.cleared != cleared[tc.name] {
				t.Fatalf("got %s with %+v, want %s with %d demoted and %d cleared", got, ch, tc.form, tc.demoted, cleared[tc.name])
			}
			for _, d := range ds {
				if d.Decision != attach && d.IncidentID != "" {
					t.Fatalf("group %s: %s keeps the incident %s", d.GroupID, d.Decision, d.IncidentID)
				}
			}
		})
	}
}

func TestJudgeGivesThePrescribedSeverity(t *testing.T) {
	tests := []struct {
		name   string
		req    corrRequest
		answer string
		off    []string
	}{
		{"attach at the more urgent of incident and floor", baseRequest(), accepted, nil},
		{"attach at the floor", baseRequest(), ans(dec("g1", attach, "INC-A", 3)), []string{"group g1: severity 3, the prompt gives 2"}},
		{"attach more urgent than both", baseRequest(), ans(dec("g1", attach, "INC-A", 1)), []string{"group g1: severity 1, the prompt gives 2"}},
		{"attach to a less urgent incident", baseRequest(), ans(dec("g1", attach, "INC-B", 3)), nil},
		{"new at the floor", baseRequest(), rejected, nil},
		{"new over the floor", baseRequest(), ans(dec("g1", create, "", 2)), []string{"group g1: severity 2, the prompt gives 3"}},
		{"the most urgent floor of the signals", twoGroups(), ans(dec("g1", watch, "", 3), dec("g2", create, "", 2)), nil},
		{"both off, in order", twoGroups(), ans(dec("g2", create, "", 1), dec("g1", create, "", 1)),
			[]string{"group g1: severity 1, the prompt gives 3", "group g2: severity 1, the prompt gives 2"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := offerOf(t, tc.req).judge([]byte(tc.answer))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(v.off, "|") != strings.Join(tc.off, "|") {
				t.Fatalf("off %q, want %q", v.off, tc.off)
			}
		})
	}
	_, err := offerOf(t, baseRequest()).judge([]byte(`{}`))
	wantErr(t, err, "invalid answer")
}

func TestRule(t *testing.T) {
	g := func(id string, floors ...int) corrGroup {
		out := corrGroup{GroupID: id}
		for i, f := range floors {
			out.Signals = append(out.Signals, sig(fmt.Sprintf("%s-s%d", id, i), f))
		}
		return out
	}
	early, late := t0.Add(-2*time.Hour), t0.Add(-time.Hour)
	tests := []struct {
		name   string
		groups []corrGroup
		cands  []corrCandidate
		form   string
		known  bool
	}{
		{"no candidate, two groups", []corrGroup{g("g1", 3, 4), g("g2", 2)}, nil, "g1=new@3 g2=new@2", true},
		{"no signal floor under 4 is 4", []corrGroup{g("g1", 4, 4)}, nil, "g1=new@4", true},
		{"score 0.6 attaches", []corrGroup{g("g1", 3)}, []corrCandidate{cand("INC-A", 4, 0.6, early)}, "g1=attach/INC-A@3", true},
		{"score 0.59 is new", []corrGroup{g("g1", 3)}, []corrCandidate{cand("INC-A", 1, 0.59, early)}, "g1=new@3", true},
		{"the more urgent incident", []corrGroup{g("g1", 3)}, []corrCandidate{cand("INC-A", 1, 0.9, early)}, "g1=attach/INC-A@1", true},
		{"the higher score", []corrGroup{g("g1", 3)}, []corrCandidate{cand("INC-A", 2, 0.7, late), cand("INC-B", 2, 0.8, early)}, "g1=attach/INC-B@2", true},
		{"a tie: the newer", []corrGroup{g("g1", 3)}, []corrCandidate{cand("INC-B", 2, 0.7, early), cand("INC-A", 2, 0.7, late)}, "g1=attach/INC-A@2", true},
		{"a tie in time: the larger id", []corrGroup{g("g1", 3)}, []corrCandidate{cand("INC-A", 2, 0.7, late), cand("INC-B", 2, 0.7, late)}, "g1=attach/INC-B@2", true},
		{"a low top score", []corrGroup{g("g1", 3)}, []corrCandidate{cand("INC-A", 2, 0.5, late), cand("INC-B", 2, 0.4, late)}, "g1=new@3", true},
		{"two groups and a candidate", []corrGroup{g("g1", 3), g("g2", 3)}, []corrCandidate{cand("INC-A", 2, 0.9, late)}, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := offerOf(t, request(tc.groups, tc.cands))
			form, known := o.rule()
			if form != tc.form || known != tc.known {
				t.Fatalf("rule %q %v, want %q %v", form, known, tc.form, tc.known)
			}
			if len(tc.cands) > 1 && tc.cands[0].IncidentID != o.req.Candidates[0].IncidentID {
				t.Fatal("rule reordered the candidates of the request")
			}
		})
	}
}

func caseMap() map[string]any {
	return map[string]any{
		"schema": caseSchema, "agent": "correlator", "input": baseRequest(),
		"accept": []any{json.RawMessage(accepted)}, "reject": []any{json.RawMessage(rejected)},
		"notes": "web restarts because of INC-A: attach, at its severity 2.",
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadCase(t *testing.T) {
	alt := ans(`{"groupId":"g1","decision":"attach","incidentId":"INC-A","causalChain":"another chain, same cause.","confidence":0.7,"severity":2}`)
	low := ans(strings.Replace(dec("g1", attach, "INC-A", 2), "0.8", "0.3", 1))
	tests := []struct {
		name, want string
		mutate     func(c map[string]any)
	}{
		{"extra key", `unknown field "extra"`, func(c map[string]any) { c["extra"] = 1 }},
		{"schema", `schema is "openova.io/agent-eval/v0", not "openova.io/agent-eval/v1"`, func(c map[string]any) { c["schema"] = "openova.io/agent-eval/v0" }},
		{"agent", `agent is "triage", not the agent of the folder "correlator"`, func(c map[string]any) { c["agent"] = "triage" }},
		{"notes", "notes are empty", func(c map[string]any) { c["notes"] = " " }},
		{"accept empty", "accept has no answer", func(c map[string]any) { c["accept"] = []any{} }},
		{"accept null", "accept has no answer", func(c map[string]any) { c["accept"] = nil }},
		{"reject null", "reject is not a list", func(c map[string]any) { c["reject"] = nil }},
		{"input", `input: task is "triage", not correlate`, func(c map[string]any) {
			r := baseRequest()
			r.Task = "triage"
			c["input"] = r
		}},
		{"accept invalid", "accept 1: invalid answer: the answer is not an object", func(c map[string]any) { c["accept"] = []any{map[string]any{"x": 1}} }},
		{"accept demoted", "accept 1: the records would take 1 attach as new (g1=new@2)", func(c map[string]any) { c["accept"] = []any{json.RawMessage(low)} }},
		{"reject demoted", "reject 1: the records would take 1 attach as new (g1=new@2)", func(c map[string]any) {
			c["reject"] = []any{json.RawMessage(low)}
		}},
		{"accept severity", "accept 1: group g1: severity 1, the prompt gives 2", func(c map[string]any) {
			c["accept"] = []any{json.RawMessage(ans(dec("g1", attach, "INC-A", 1)))}
		}},
		{"accept twice", "accept 2 is the answer of accept 1 (g1=attach/INC-A@2)", func(c map[string]any) {
			c["accept"] = []any{json.RawMessage(accepted), json.RawMessage(alt)}
		}},
		{"reject twice", "reject 2 is the answer of reject 1 (g1=new@3)", func(c map[string]any) {
			other := strings.Replace(dec("g1", create, "", 3), "0.8", "0.6", 1)
			c["reject"] = []any{json.RawMessage(rejected), json.RawMessage(ans(other))}
		}},
		{"accept new with an incident", "accept 1: the records would drop the incidentId of 1 decision that is not attach (g1=new@3)", func(c map[string]any) {
			c["accept"] = []any{json.RawMessage(ans(dec("g1", create, "INC-A", 3)))}
		}},
		{"reject watch with an incident", "reject 1: the records would drop the incidentId of 1 decision that is not attach (g1=watch@3)", func(c map[string]any) {
			c["reject"] = []any{json.RawMessage(ans(dec("g1", watch, "INC-B", 3)))}
		}},
		{"rejected and accepted", "reject 1 is an accepted answer (g1=attach/INC-A@2)", func(c map[string]any) {
			c["reject"] = []any{json.RawMessage(alt)}
		}},
	}
	for _, k := range caseKeys {
		tests = append(tests, struct {
			name, want string
			mutate     func(c map[string]any)
		}{"no " + k, "the key " + k + " is missing", func(c map[string]any) { delete(c, k) }})
	}
	dir := t.TempDir()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := caseMap()
			tc.mutate(c)
			path := filepath.Join(dir, "001-case.json")
			writeJSON(t, path, c)
			_, err := loadCase(path, "correlator", correlatorOffer)
			wantErr(t, err, tc.want)
		})
	}
	for _, body := range []string{`[]`, `null`, `{`, ``} {
		path := filepath.Join(dir, "002-case.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := loadCase(path, "correlator", correlatorOffer)
		wantErr(t, err, "not a JSON object")
	}
	_, err := loadCase(filepath.Join(dir, "missing.json"), "correlator", correlatorOffer)
	wantErr(t, err, "no such file")

	c := caseMap()
	c["reject"] = []any{json.RawMessage(rejected), json.RawMessage(ans(dec("g1", attach, "INC-A", 1)))}
	path := filepath.Join(dir, "003-case.json")
	writeJSON(t, path, c)
	l, err := loadCase(path, "correlator", correlatorOffer)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(l.accept, "|") != "g1=attach/INC-A@2" || strings.Join(l.reject, "|") != "g1=new@3|g1=attach/INC-A@1" {
		t.Fatalf("accept %q, reject %q", l.accept, l.reject)
	}
}

// writeSet writes n copies of the valid case into dir/<agent> and returns that folder.
func writeSet(t *testing.T, agent string, n int) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), agent)
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		writeJSON(t, filepath.Join(dir, fmt.Sprintf("%03d-web-restarts.json", i)), caseMap())
	}
	return dir
}

func TestLoadSet(t *testing.T) {
	dir := writeSet(t, "correlator", 20)
	cases, err := loadSet(dir)
	if err != nil || len(cases) != 20 || cases[0].name != "001-web-restarts.json" || byRule(cases) != 20 {
		t.Fatalf("got %d cases, err %v", len(cases), err)
	}
	_, err = loadSet(writeSet(t, "correlator", 19))
	wantErr(t, err, "19 cases, at least 20 are needed")
	_, err = loadSet(writeSet(t, "triage", 20))
	wantErr(t, err, `"triage" is not an agent with an evaluation set`)
	_, err = loadSet(filepath.Join(t.TempDir(), "correlator"))
	wantErr(t, err, "no such file")

	for name, add := range map[string]func(dir string) error{
		"README.md: not a case file NNN-<slug>.json": func(d string) error { return os.WriteFile(filepath.Join(d, "README.md"), []byte("x"), 0o600) },
		"021-Web.json: not a case file":              func(d string) error { return os.WriteFile(filepath.Join(d, "021-Web.json"), []byte("{}"), 0o600) },
		"021-sub.json: not a case file":              func(d string) error { return os.Mkdir(filepath.Join(d, "021-sub.json"), 0o750) },
		"001-web-restarts.json: the number 001 is taken by 001-again.json": func(d string) error {
			return os.WriteFile(filepath.Join(d, "001-again.json"), []byte("{}"), 0o600)
		},
		"021-bad.json: the key accept is missing": func(d string) error { return os.WriteFile(filepath.Join(d, "021-bad.json"), []byte("{}"), 0o600) },
	} {
		dir := writeSet(t, "correlator", 20)
		if err := add(dir); err != nil {
			t.Fatal(err)
		}
		_, err := loadSet(dir)
		wantErr(t, err, name)
	}
}

// The guard of the records, whose patterns main.go copies: the records' module keeps it internal
// and this module takes no dependency, so it is read here rather than imported.
const (
	recordsGuard  = "../../../../products/ops-records/internal/agentguard/guard.go"
	recordsCorpus = "../../../../products/ops-records/internal/agentguard/testdata/corpus.json"
)

// TestGuardCopyHoldsTheCorpus holds the copied patterns equal to those of the guard of the records:
// each is a pattern of products/ops-records/internal/agentguard/guard.go as it is written there
// (roleLabel there matches one line at a time, here every line, hence (?m)), and guardChanges
// tells every case of that guard's corpus as the guard does: an attack is changed, a benign
// text kept. Benign cases of links and clean keep their links only because the corpus allows
// their hosts, and the records allow none, so those are left out.
func TestGuardCopyHoldsTheCorpus(t *testing.T) {
	src, err := os.ReadFile(recordsGuard)
	if err != nil {
		t.Fatal(err)
	}
	copies := append([]*regexp.Regexp{authValue, userinfo, keyValue, flagValue}, alwaysChanged...)
	for _, re := range copies {
		if !strings.Contains(string(src), "regexp.MustCompile(`"+re.String()+"`)") {
			t.Errorf("the pattern %s is not one of guard.go", re)
		}
	}
	if role := strings.Replace(roleLabel.String(), "(?im)", "(?i)", 1); !strings.Contains(string(src), "`"+role+"`") {
		t.Errorf("roleLabel %s is not the one of guard.go with (?m)", roleLabel)
	}
	raw, err := os.ReadFile(recordsCorpus)
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ ID, Kind, Check, Input, Want string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	told := 0
	for _, c := range cases {
		if c.Kind == "benign" && (c.Check == "links" || c.Check == "clean") {
			continue
		}
		if got, want := guardChanges(c.Input), c.Want != c.Input; got != want {
			t.Errorf("case %s (%s %s): guardChanges(%q) is %v, the guard changes it: %v", c.ID, c.Kind, c.Check, c.Input, got, want)
		}
		told++
	}
	if told < 50 {
		t.Fatalf("%d cases of the corpus told; want at least 50 of its 70", told)
	}
}

// The evaluation set of the correlator: every case valid (every time in UTC, no text the guard
// of the records changes), and the rules alone pass 12 of the 18 cases where they are known.
func TestTheCorrelatorSet(t *testing.T) {
	cases, err := loadSet(filepath.Join("..", "..", "..", "..", "products", "agents-service-management", "evals", "correlator"))
	if err != nil {
		t.Fatal(err)
	}
	unknown := 0
	for _, c := range cases {
		if _, known := c.offer.rule(); !known {
			unknown++
		}
	}
	if len(cases) != 22 || byRule(cases) != 12 || unknown != 4 {
		t.Fatalf("%d cases, the rules pass %d, %d unknown; want 22, 12, 4", len(cases), byRule(cases), unknown)
	}
}

func TestAnswerOf(t *testing.T) {
	text := func(s string) a2aPart { return a2aPart{Text: &s} }
	data := func(s string) a2aPart { return a2aPart{Data: json.RawMessage(s)} }
	tests := []struct {
		name  string
		parts []a2aPart
		want  string
	}{
		{"a data part", []a2aPart{data(`{"decisions":[]}`)}, `{"decisions":[]}`},
		{"wrapped data", []a2aPart{data(` {"data": {"decisions":[]}} `)}, `{"decisions":[]}`},
		{"data of a list is not unwrapped", []a2aPart{data(`{"data":[1]}`)}, `{"data":[1]}`},
		{"data with another key is not unwrapped", []a2aPart{data(`{"data":{},"x":1}`)}, `{"data":{},"x":1}`},
		{"the last data part", []a2aPart{data(`{"a":1}`), data(`{"a":2}`)}, `{"a":2}`},
		{"data before a later text", []a2aPart{data(`{"a":1}`), text(`{"a":2}`)}, `{"a":1}`},
		{"invalid data is skipped", []a2aPart{text(`{"a":3}`), data(`{`)}, `{"a":3}`},
		{"a JSON text", []a2aPart{text(" {\"a\":1}\n")}, `{"a":1}`},
		{"a text that is not JSON", []a2aPart{text("I think: new")}, `"I think: new"`},
		{"blank texts are skipped", []a2aPart{text(`{"a":1}`), text(" "), {}}, `{"a":1}`},
	}
	for _, tc := range tests {
		got, err := answerOf(tc.parts)
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: got %s, %v; want %s", tc.name, got, err, tc.want)
		}
	}
	for _, parts := range [][]a2aPart{nil, {text(" ")}, {{}}} {
		if _, err := answerOf(parts); !errors.Is(err, errNoAnswer) {
			t.Errorf("%v: %v, want errNoAnswer", parts, err)
		}
	}
}

// exchange is one scripted HTTP answer of the fake agent to the JSON-RPC method it expects.
type exchange struct {
	method string
	status int
	body   string
}

type seen struct {
	header http.Header
	verb   string
	body   map[string]any
}

// fakeAgent serves the script in order and records what it is sent.
func fakeAgent(t *testing.T, script ...exchange) (*httptest.Server, func() []seen) {
	t.Helper()
	var mu sync.Mutex
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		raw, _ := io.ReadAll(r.Body)
		s := seen{header: r.Header.Clone(), verb: r.Method}
		if err := json.Unmarshal(raw, &s.body); err != nil {
			t.Errorf("the request is not JSON: %s", raw)
		}
		got = append(got, s)
		if len(got) > len(script) {
			t.Errorf("request %d is not in the script", len(got))
			w.WriteHeader(http.StatusTeapot)
			return
		}
		e := script[len(got)-1]
		if s.body["method"] != e.method {
			t.Errorf("request %d is %v, want %s", len(got), s.body["method"], e.method)
		}
		w.WriteHeader(e.status)
		_, _ = w.Write([]byte(e.body))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []seen {
		mu.Lock()
		defer mu.Unlock()
		if len(got) != len(script) {
			t.Errorf("%d requests, the script has %d", len(got), len(script))
		}
		return got
	}
}

func clientOf(srv *httptest.Server) agentClient {
	return agentClient{http: srv.Client(), url: srv.URL, token: func() (string, error) { return "tok-1", nil }, user: "ops-records"}
}

func TestAgentClientRequest(t *testing.T) {
	srv, requests := fakeAgent(t, exchange{"SendMessage", 200, `{"jsonrpc":"2.0","id":"1","result":{"message":{"parts":[{"text":"{}"}]}}}`})
	if _, err := clientOf(srv).ask(context.Background(), `{"task":"correlate"}`); err != nil {
		t.Fatal(err)
	}
	s := requests()[0]
	for k, want := range map[string]string{"Content-Type": "application/json", "Accept": "application/json", "A2a-Version": "1.0",
		"X-User-Id": "ops-records", "Authorization": "Bearer tok-1"} {
		if got := s.header.Get(k); got != want {
			t.Errorf("header %s is %q, want %q", k, got, want)
		}
	}
	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	params, _ := s.body["params"].(map[string]any)
	msg, _ := params["message"].(map[string]any)
	cfg, _ := params["configuration"].(map[string]any)
	parts, _ := json.Marshal(msg["parts"])
	id, _ := s.body["id"].(string)
	mid, _ := msg["messageId"].(string)
	switch {
	case s.verb != http.MethodPost || s.body["jsonrpc"] != "2.0":
		t.Errorf("%s with jsonrpc %v", s.verb, s.body["jsonrpc"])
	case !hex32.MatchString(id) || !hex32.MatchString(mid) || id == mid:
		t.Errorf("the request id %q and message id %q", id, mid)
	case msg["role"] != "ROLE_USER" || string(parts) != `[{"text":"{\"task\":\"correlate\"}"}]`:
		t.Errorf("the message %v", msg)
	case cfg["returnImmediately"] != false:
		t.Errorf("the configuration %v", cfg)
	}
}

func TestAgentClientAnswers(t *testing.T) {
	ok := func(result string) exchange {
		return exchange{"SendMessage", 200, `{"jsonrpc":"2.0","id":"1","result":` + result + `}`}
	}
	task := func(state, extra string) string {
		return `{"task":{"id":"t1","status":{"state":"` + state + `"` + extra + `}}}`
	}
	art := `,"artifacts":[{"parts":[{"text":"x"}]},{"parts":[{"data":{"decisions":[]}}]}]`
	tests := []struct {
		name, want, err string
		noAnswer        bool
		script          []exchange
	}{
		{"a completed task", `{"decisions":[]}`, "", false,
			[]exchange{ok(`{"task":{"id":"t1","status":{"state":"TASK_STATE_COMPLETED"}` + art + `}}`)}},
		{"the status message of a task without artifacts", `{"a":1}`, "", false,
			[]exchange{ok(task("TASK_STATE_COMPLETED", `,"message":{"parts":[{"text":"{\"a\":1}"}]}`))}},
		{"a message", `{"a":2}`, "", false, []exchange{ok(`{"message":{"parts":[{"data":{"a":2}}]}}`)}},
		{"a bare task", `{"decisions":[]}`, "", false, []exchange{ok(`{"id":"t1","status":{"state":"TASK_STATE_COMPLETED"}` + art + `}`)}},
		{"a bare message", `"plain"`, "", false, []exchange{ok(`{"parts":[{"text":"plain"}]}`)}},
		{"a completed task with nothing", "", "no data part and no text part", true, []exchange{ok(task("TASK_STATE_COMPLETED", ""))}},
		{"neither", "", "the result is neither a task nor a message", true, []exchange{ok(`{"kind":"other"}`)}},
		{"a list", "", "the result is not a task or a message", false, []exchange{ok(`[1]`)}},
		{"failed", "", "A2A task t1 ended TASK_STATE_FAILED", false, []exchange{ok(task("TASK_STATE_FAILED", ""))}},
		{"canceled", "", "A2A task t1 ended TASK_STATE_CANCELED", false, []exchange{ok(task("TASK_STATE_CANCELED", ""))}},
		{"rejected", "", "A2A task t1 ended TASK_STATE_REJECTED", false, []exchange{ok(task("TASK_STATE_REJECTED", ""))}},
		{"working is cancelled", "", "task t1 was TASK_STATE_WORKING and is cancelled", true, []exchange{ok(task("TASK_STATE_WORKING", "")),
			{"CancelTask", 200, `{"result":{"id":"t1"}}`}}},
		{"the cancel fails", "", "task t1 is TASK_STATE_INPUT_REQUIRED and CancelTask failed: A2A CancelTask: HTTP 500", true,
			[]exchange{ok(task("TASK_STATE_INPUT_REQUIRED", "")), {"CancelTask", 500, ``}}},
		{"HTTP 401", "", "A2A SendMessage: HTTP 401: the agent cannot be asked: the token is refused", false, []exchange{{"SendMessage", 401, `{"result":{}}`}}},
		{"HTTP 403 with a body over the limit", "", "A2A SendMessage: HTTP 403: the agent cannot be asked: the token is refused", false, []exchange{{"SendMessage", 403, strings.Repeat("x", maxA2ABody+10)}}},
		{"HTTP 403", "", "A2A SendMessage: HTTP 403: the agent cannot be asked", false, []exchange{{"SendMessage", 403, ``}}},
		{"HTTP 500", "", "A2A SendMessage: HTTP 500", false, []exchange{{"SendMessage", 500, ``}}},
		{"not JSON-RPC", "", "A2A SendMessage: the answer is not JSON-RPC", false, []exchange{{"SendMessage", 200, `<html>`}}},
		{"an RPC error", "", "A2A SendMessage: error -32602: bad params", false,
			[]exchange{{"SendMessage", 200, `{"error":{"code":-32602,"message":"bad params"}}`}}},
		{"a null result", "", "A2A SendMessage: the answer has no result", false, []exchange{{"SendMessage", 200, `{"result":null}`}}},
		{"no result", "", "A2A SendMessage: the answer has no result", false, []exchange{{"SendMessage", 200, `{}`}}},
		{"too long", "", "A2A SendMessage: the answer is longer than 1048576 bytes", false,
			[]exchange{{"SendMessage", 200, `{"result":` + strings.Repeat(" ", maxA2ABody) + `{}}`}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, requests := fakeAgent(t, tc.script...)
			got, err := clientOf(srv).ask(context.Background(), "q")
			if sent := requests(); len(sent) == 2 { // CancelTask names the task that was asked
				if params, _ := json.Marshal(sent[1].body["params"]); string(params) != `{"id":"t1"}` {
					t.Errorf("CancelTask params %s, want {\"id\":\"t1\"}", params)
				}
			}
			if tc.err != "" {
				wantErr(t, err, tc.err)
				if errors.Is(err, errNoAnswer) != tc.noAnswer || errors.Is(err, errAbort) != strings.Contains(tc.err, ": HTTP 40") {
					t.Fatalf("errNoAnswer %v, want %v; errAbort %v", errors.Is(err, errNoAnswer), tc.noAnswer, errors.Is(err, errAbort))
				}
				return
			}
			if err != nil || string(got) != tc.want {
				t.Fatalf("got %s, %v; want %s", got, err, tc.want)
			}
		})
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	_, err := clientOf(srv).ask(context.Background(), "q")
	wantErr(t, err, "A2A SendMessage: Post")
	c := clientOf(srv)
	c.token = func() (string, error) { return "", errors.New("the token file is gone") }
	if _, err := c.ask(context.Background(), "q"); !errors.Is(err, errAbort) || !strings.HasSuffix(err.Error(), "the token file is gone") {
		t.Errorf("a token that cannot be read: %v, want errAbort before any request", err)
	}
}

// scripted answers each question with the next answer; an answer "error:x" is the error x and
// "abort:x" is x wrapping errAbort.
type scripted struct {
	answers   []string
	questions []string
}

func (s *scripted) ask(ctx context.Context, text string) (json.RawMessage, error) {
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("no deadline")
	}
	s.questions = append(s.questions, text)
	a := s.answers[0]
	s.answers = s.answers[1:]
	if msg, ok := strings.CutPrefix(a, "error:"); ok {
		return nil, errors.New(msg)
	}
	if msg, ok := strings.CutPrefix(a, "abort:"); ok {
		return nil, fmt.Errorf("%s: %w", msg, errAbort)
	}
	return json.RawMessage(a), nil
}

func testCase(t *testing.T, name string) loaded {
	return loaded{name: name, offer: offerOf(t, baseRequest()), accept: []string{"g1=attach/INC-A@2"}, reject: []string{"g1=new@3"}}
}

func TestAskOnce(t *testing.T) {
	tests := []struct {
		answer, label string
		ok            bool
	}{
		{accepted, "accepted", true},
		{rejected, "rejected answer 1 (g1=new@3)", false},
		{ans(dec("g1", attach, "INC-B", 3)), "no accepted answer (g1=attach/INC-B@3)", false},
		{ans(strings.Replace(dec("g1", attach, "INC-A", 2), "0.8", "0.3", 1)), "no accepted answer (g1=new@2)", false},
		{ans(), "invalid: invalid answer: 0 of 1 offered groups are decided", false},
		{`{`, "error: the answer is not JSON", false},
		{"error:boom", "error: boom", false},
	}
	c := testCase(t, "001-web.json")
	for _, tc := range tests {
		a := &scripted{answers: []string{tc.answer}}
		label, ok, err := askOnce(a, c, time.Minute)
		if label != tc.label || ok != tc.ok || err != nil || len(a.questions) != 1 || a.questions[0] != c.offer.question() {
			t.Errorf("%s: %q %v %v, want %q %v (asked %q)", tc.answer, label, ok, err, tc.label, tc.ok, a.questions)
		}
	}
	if label, ok, err := askOnce(&scripted{answers: []string{"abort:HTTP 401"}}, c, time.Minute); label != "" || ok ||
		err == nil || err.Error() != "HTTP 401: the agent cannot be asked" {
		t.Errorf("a refused token: %q %v %v", label, ok, err)
	}
}

func TestRunSet(t *testing.T) {
	cases := []loaded{testCase(t, "001-a.json"), testCase(t, "002-b.json")}
	answers := []string{accepted, rejected, accepted, accepted, "error:down", rejected}
	want := "PASS 001-a.json: 2 of 3 runs accepted: accepted; rejected answer 1 (g1=new@3); accepted\n" +
		"FAIL 002-b.json: 1 of 3 runs accepted: accepted; error: down; rejected answer 1 (g1=new@3)\n"
	for threshold, result := range map[float64]string{0.5: "PASS: 1 of 2 cases pass, the threshold is 0.5\n", 0.6: "FAIL: 1 of 2 cases pass, the threshold is 0.6\n"} {
		var out bytes.Buffer
		pass, err := runSet(cases, &scripted{answers: append([]string(nil), answers...)}, 3, threshold, time.Minute, &out)
		if out.String() != want+result || pass != strings.HasPrefix(result, "PASS") || err != nil {
			t.Errorf("threshold %v: %v %v\n%s", threshold, pass, err, out.String())
		}
	}
	var out bytes.Buffer
	if pass, err := runSet(cases[:1], &scripted{answers: []string{accepted, accepted, rejected, rejected}}, 4, 0.9, time.Minute, &out); pass ||
		err != nil || !strings.HasPrefix(out.String(), "FAIL 001-a.json: 2 of 4 runs accepted") {
		t.Errorf("half of the runs passed a case: %v\n%s", err, out.String())
	}
	out.Reset()
	if pass, err := runSet(nil, &scripted{}, 3, 0.9, time.Minute, &out); pass || err != nil ||
		out.String() != "FAIL: 0 of 0 cases pass, the threshold is 0.9\n" {
		t.Errorf("an empty set passed: %v %s", err, out.String())
	}
	out.Reset()
	a := &scripted{answers: []string{accepted, accepted, accepted, accepted, "abort:HTTP 403"}}
	pass, err := runSet(cases, a, 3, 0.5, time.Minute, &out)
	if pass || !errors.Is(err, errAbort) || err.Error() != "the run stops at 002-b.json: HTTP 403: the agent cannot be asked" ||
		len(a.answers) != 0 || out.String() != "PASS 001-a.json: 3 of 3 runs accepted: accepted; accepted; accepted\n" {
		t.Errorf("a refused token: %v %v, %d answers left\n%s", pass, err, len(a.answers), out.String())
	}
}

func TestRun(t *testing.T) {
	set := writeSet(t, "correlator", 20)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(" tok-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	answering := func(answer string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer tok-2" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"result":{"message":{"parts":[{"data":` + answer + `}]}}}`))
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	good, bad := answering(accepted), answering(rejected)
	runArgs := func(url string, more ...string) []string {
		return append([]string{"--run", set, "--url", url, "--token-file", token}, more...)
	}
	tests := []struct {
		name   string
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{"help", []string{"-h"}, 0, "", "Usage"},
		{"no mode", nil, 2, "", "give exactly one of --validate <dir> and --run <dir>"},
		{"both modes", []string{"--validate", set, "--run", set}, 2, "", "give exactly one of"},
		{"an argument", []string{"--validate", set, "extra"}, 2, "", `unexpected argument "extra"`},
		{"an unknown flag", []string{"--validte", set}, 2, "", "flag provided but not defined"},
		{"run flags with validate", []string{"--validate", set, "--runs", "3", "--user", "x"}, 2, "", "--runs, --user is for --run only"},
		{"no url", []string{"--run", set, "--token-file", token}, 2, "", `--url must be an http or https URL with a host, not ""`},
		{"an ftp url", runArgs("ftp://agent"), 2, "", "--url must be an http or https URL"},
		{"a url without host", runArgs("http:///a2a"), 2, "", "--url must be an http or https URL"},
		{"no token file", []string{"--run", set, "--url", good.URL}, 2, "", "--token-file is required with --run"},
		{"an empty user", runArgs(good.URL, "--user", " "), 2, "", "--user is empty"},
		{"runs 0", runArgs(good.URL, "--runs", "0"), 2, "", "--runs must be from 1 to 20, not 0"},
		{"runs 21", runArgs(good.URL, "--runs", "21"), 2, "", "--runs must be from 1 to 20, not 21"},
		{"threshold 0", runArgs(good.URL, "--threshold", "0"), 2, "", "--threshold must be more than 0 and at most 1, not 0"},
		{"threshold 1.5", runArgs(good.URL, "--threshold", "1.5"), 2, "", "not 1.5"},
		{"threshold NaN", runArgs(good.URL, "--threshold", "NaN"), 2, "", "not NaN"},
		{"timeout 0", runArgs(good.URL, "--timeout", "0s"), 2, "", "--timeout must be positive, not 0s"},
		{"validate", []string{"--validate", set}, 0, set + ": 20 valid cases; the rules alone pass 20 of them\n", ""},
		{"validate a short set", []string{"--validate", writeSet(t, "correlator", 3)}, 1, "", "3 cases, at least 20 are needed"},
		{"run a short set", []string{"--run", writeSet(t, "correlator", 3), "--url", good.URL, "--token-file", token}, 1, "", "3 cases"},
		{"a missing token file", runArgs(good.URL, "--token-file", token+"-missing"), 1, "", "the token file: open"},
		{"an empty token file", runArgs(good.URL, "--token-file", empty), 1, "", "the token file " + empty + " is empty"},
		{"run, the agent passes", runArgs(good.URL, "--runs", "1", "--threshold", "1"), 0, "PASS: 20 of 20 cases pass, the threshold is 1\n", ""},
		{"run, the agent fails", runArgs(bad.URL, "--runs", "1"), 1, "FAIL: 0 of 20 cases pass, the threshold is 0.9\n", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.args, &stdout, &stderr)
			if code != tc.code || !strings.HasSuffix(stdout.String(), tc.stdout) || !strings.Contains(stderr.String(), tc.stderr) {
				t.Fatalf("exit %d, want %d\nstdout %s\nstderr %s", code, tc.code, stdout.String(), stderr.String())
			}
			if tc.stdout == "" && stdout.Len() > 0 {
				t.Fatalf("stdout %s", stdout.String())
			}
		})
	}

	// The flags reach the requests: X-User-Id, the number of runs, the timeout, and a token read
	// again before every request.
	type call struct{ user, auth string }
	serve := func(h func(w http.ResponseWriter, r *http.Request, n int)) (string, func() []call) {
		var mu sync.Mutex
		var calls []call
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls = append(calls, call{r.Header.Get("X-User-Id"), r.Header.Get("Authorization")})
			n := len(calls)
			mu.Unlock()
			h(w, r, n)
		}))
		t.Cleanup(srv.Close)
		return srv.URL, func() []call { mu.Lock(); defer mu.Unlock(); return append([]call(nil), calls...) }
	}
	answer := func(w http.ResponseWriter, _ *http.Request, _ int) {
		_, _ = w.Write([]byte(`{"result":{"message":{"parts":[{"data":` + accepted + `}]}}}`))
	}
	rotating := filepath.Join(t.TempDir(), "rotating")
	if err := os.WriteFile(rotating, []byte("tok-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rotate := func(w http.ResponseWriter, r *http.Request, n int) {
		if r.Header.Get("Authorization") != fmt.Sprintf("Bearer tok-%d", n) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := os.WriteFile(rotating, fmt.Appendf(nil, "tok-%d\n", n+1), 0o600); err != nil {
			t.Error(err)
		}
		answer(w, r, n)
	}
	slow := func(_ http.ResponseWriter, r *http.Request, _ int) {
		_, _ = io.Copy(io.Discard, r.Body) // the server sees the client go only once the body is read
		<-r.Context().Done()
	}
	verdict := "PASS: 20 of 20 cases pass, the threshold is 1\n"
	wiring := []struct {
		name           string
		handler        func(w http.ResponseWriter, r *http.Request, n int)
		args           []string
		code, requests int
		stdout, stderr string
		call           func(i int) call
	}{
		{"--user and --runs", answer, []string{"--token-file", token, "--user", "eval-1", "--runs", "2", "--threshold", "1"}, 0, 40, verdict, "", func(int) call { return call{"eval-1", "Bearer tok-2"} }},
		{"--timeout", slow, []string{"--token-file", token, "--runs", "1", "--timeout", "100ms"}, 1, 20, "context deadline exceeded", "", func(int) call { return call{"ops-records", "Bearer tok-2"} }},
		{"a token that rotates", rotate, []string{"--token-file", rotating, "--runs", "1", "--threshold", "1"}, 0, 20, verdict, "", func(i int) call { return call{"ops-records", fmt.Sprintf("Bearer tok-%d", i+1)} }},
		{"a refused token", rotate, []string{"--token-file", token, "--runs", "3"}, 1, 1, "", "HTTP 401", func(int) call { return call{"ops-records", "Bearer tok-2"} }},
	}
	for _, tc := range wiring {
		t.Run(tc.name, func(t *testing.T) {
			url, calls := serve(tc.handler)
			var stdout, stderr bytes.Buffer
			code := run(append([]string{"--run", set, "--url", url}, tc.args...), &stdout, &stderr)
			if code != tc.code || !strings.Contains(stdout.String(), tc.stdout) || !strings.Contains(stderr.String(), tc.stderr) ||
				(tc.stdout == "" && stdout.Len() > 0) {
				t.Fatalf("exit %d, want %d\nstdout %s\nstderr %s", code, tc.code, stdout.String(), stderr.String())
			}
			got := calls()
			if len(got) != tc.requests {
				t.Fatalf("%d requests, want %d", len(got), tc.requests)
			}
			for i, c := range got {
				if c != tc.call(i) {
					t.Fatalf("request %d: %+v, want %+v", i+1, c, tc.call(i))
				}
			}
		})
	}
}
