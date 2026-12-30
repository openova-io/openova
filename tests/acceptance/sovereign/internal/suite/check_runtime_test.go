package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// runtimeAPI answers the routes CMP-G16 reads from its fields: R1 (the
// cluster; the axis runtime of another cluster), R13 and the stream.
type runtimeAPI struct {
	sync.Mutex
	rows         []map[string]any
	notDelivered []string
	axis         map[string]any // the value of the axis runtime of the posture of another cluster; a cluster not listed answers 404
	reason       string         // the reason of that axis
	known        bool           // R13 knows the findings
	pushed       chan string
	frames       int // frames sent on the stream, the snapshot included
	reads        int // reads of R13
}

func (a *runtimeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	if route == "stream" {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": connected\n\nevent: snapshot\ndata: {\"type\":\"snapshot\"}\n\n")
		a.Lock()
		a.frames++
		a.Unlock()
		for {
			w.(http.Flusher).Flush()
			select {
			case text := <-a.pushed:
				a.Lock()
				a.frames++
				a.Unlock()
				_, _ = fmt.Fprintf(w, "event: change\ndata: %s\n\n", text)
			case <-r.Context().Done():
				return
			}
		}
	}
	a.Lock()
	defer a.Unlock()
	var body any
	switch route {
	case "posture":
		id := r.URL.Query().Get("region") // /api/v1/sovereigns/dep/compliance/posture?region=<cluster>
		switch {
		case id == "" && strings.Split(r.URL.Path, "/")[4] == "dep":
			body = map[string]any{"cluster": "c1", "axes": []any{}}
		case id == "": // the Sovereign through the id of any region sums every region (CMP-150): the detections of c1 count
			body = map[string]any{"cluster": "c1", "axes": []any{map[string]any{"id": "runtime", "value": 100, "reason": ""}}}
		}
		if body != nil {
			break
		}
		v, ok := a.axis[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			body = map[string]string{"error": "scope-not-found"}
			break
		}
		body = map[string]any{"cluster": id, "axes": []any{map[string]any{"id": "runtime", "value": v, "reason": a.reason}}}
	case "runtime":
		a.reads++
		body = map[string]any{"items": a.rows, "known": a.known, "reason": map[bool]string{false: "the cluster cache has not synced"}[a.known], "sensor": map[string]any{"reporting": true, "lastEvent": "2026-12-01T00:00:00Z"}, "notDelivered": a.notDelivered}
	default:
		w.WriteHeader(http.StatusNotFound)
		body = map[string]string{"error": "no route"}
	}
	_ = json.NewEncoder(w).Encode(body)
}

// runtimeRowOf is a row of R13 as the API writes it.
func runtimeRowOf(rule, state, ns string) map[string]any {
	return map[string]any{"rule": rule, "priority": "warning", "organization": "", "runsAs": "root", "events": 1,
		"firstSeen": "2026-12-01T00:00:00Z", "lastSeen": "2026-12-01T00:00:00Z", "state": state, "unattributed": false,
		"subject": map[string]any{"cluster": "c1", "namespace": ns, "kind": "Pod", "name": runtimeTrigger},
		"last":    []any{map[string]any{"time": "2026-12-01T00:00:00Z", "procName": "cat", "evtType": "openat", "fdName": "/etc/shadow"}}}
}

func TestRuntimeCheck(t *testing.T) {
	const image = "harbor.example/proxy-dockerhub/falcosecurity/falco:0.43.1"
	for fault, want := range map[string]string{
		"":                "",
		"refused":         "admission webhook denied the request",
		"no sensor":       "has no container falco",
		"silent":          "a change frame of kind runtime arrived: false; R13 lists the finding: true",
		"other rule":      "a change frame of kind runtime arrived: true; R13 lists the finding: false",
		"expected":        "R13 lists the finding: false",
		"stray key":       `row 0 has the keys [events firstSeen last lastSeen organization output priority rule runsAs state subject unattributed]`,
		"stray event key": `event 0 of row 0 has the keys [cmdline evtType fdName procName time]`,
		"multi":           "",
		"multi numbered":  "the posture of c2 gives the axis runtime the number 100",
		"multi refused":   "GET /api/v1/sovereigns/dep/compliance/posture?region=c2: HTTP 404",
		"multi naText":    `the posture of c2 gives the axis runtime no number with the reason "The runtime sensor has not reported."`,
		"not known":       "the findings are known: false the cluster cache has not synced",
		"unattributed":    "a change frame of kind runtime arrived: true; R13 lists the finding: false",
		"left behind":     "R13 lists 1 findings of the deleted namespace cmp-gate-",
		"multi own":       "R13 lists the API's own cluster c1 as not delivered",
		"multi missing":   "R13 lists 0 clusters as not delivered ([]) on a run of 2 regions",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &runtimeAPI{rows: []map[string]any{}, notDelivered: []string{}, axis: map[string]any{}, reason: runtimeNotDelivered, known: fault != "not known", pushed: make(chan string, 8)}
			multi := strings.HasPrefix(fault, "multi")
			if multi {
				a.notDelivered, a.axis["c2"] = []string{"c2"}, nil
				switch fault {
				case "multi numbered":
					a.axis["c2"] = 100
				case "multi refused":
					delete(a.axis, "c2")
				case "multi naText":
					a.reason = "The runtime sensor has not reported."
				case "multi own":
					a.notDelivered = []string{"c1", "c2"}
				case "multi missing":
					a.notDelivered = []string{}
				}
			}
			var calls []string
			kubectl := func(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
				a.Lock()
				defer a.Unlock()
				calls = append(calls, strings.Join(args, " "))
				switch {
				case len(args) > 3 && args[2] == "get":
					if fault == "no sensor" {
						return []byte("\n"), nil
					}
					return []byte(image + "\n"), nil
				case args[0] == "create":
					return nil, nil
				case args[0] == "delete" && fault != "left behind": // the API closes the findings of the deleted namespace, and sends a frame
					kept := []map[string]any{}
					for _, r := range a.rows {
						if r["subject"].(map[string]any)["namespace"] != args[2] {
							kept = append(kept, r)
						}
					}
					a.rows = kept
					a.pushed <- `{"seq":2,"cluster":"c1","scopes":[{"scope":"namespace","id":"c1/` + args[2] + `"}],"kinds":["runtime"]}`
					return nil, nil
				case args[0] == "delete":
					a.pushed <- `{"seq":2,"cluster":"c1","scopes":[{"scope":"sovereign","id":""}],"kinds":["runtime"]}`
					return nil, nil
				case args[2] == "apply":
					ns := args[1]
					b, _ := io.ReadAll(stdin)
					var pod kube.Object
					_ = json.Unmarshal(b, &pod)
					cs := pod.Objects("spec", "containers")
					if pod.Get("kind") != "Pod" || pod.Namespace() != ns || !strings.HasPrefix(ns, "cmp-gate-") || pod.Get("spec", "restartPolicy") != "Never" ||
						len(cs) != 1 || cs[0].Str("image") != image || fmt.Sprint(cs[0].Get("command")) != "[cat /etc/shadow]" ||
						cs[0].Get("resources", "requests", "cpu") == nil || cs[0].Get("resources", "requests", "memory") == nil {
						t.Errorf("the trigger is not a bare Pod of its namespace cmp-gate-... that runs cat /etc/shadow with the image %s, requests and restartPolicy Never: %s", image, b)
					}
					if fault == "refused" {
						return nil, errors.New("admission webhook denied the request")
					}
					time.AfterFunc(50*time.Millisecond, func() { // the API takes the detection in, then sends its frame
						a.Lock()
						rule, state := runtimeRule, "open"
						switch fault {
						case "other rule":
							rule = "Drop and execute new binary in container"
						case "expected":
							state = "expected"
						}
						row := runtimeRowOf(rule, state, ns)
						row["unattributed"] = fault == "unattributed"
						switch fault {
						case "stray key":
							row["output"] = "Warning Sensitive file opened for reading command=cat /etc/shadow"
						case "stray event key":
							row["last"].([]any)[0].(map[string]any)["cmdline"] = "cat /etc/shadow"
						}
						a.rows = []map[string]any{runtimeRowOf("Terminal shell in container", "open", "other"), row}
						if fault == "stray key" || fault == "stray event key" {
							a.rows = a.rows[1:]
						}
						a.Unlock()
						kinds := `["runtime"]`
						if fault == "silent" {
							kinds = `["finding"]`
						}
						a.pushed <- `{"seq":1,"cluster":"c1","scopes":[{"scope":"sovereign","id":""}],"kinds":` + kinds + `}`
					})
				}
				return nil, nil
			}
			srv := httptest.NewServer(a)
			defer srv.Close()
			regions := []kube.Region{{ID: "region-a"}}
			caps := map[string]bool{}
			if multi {
				regions, caps = append(regions, kube.Region{ID: "region-b"}), map[string]bool{"multi-region": true}
			}
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: regions, Caps: caps}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			c := runtimeCheck{kubectl: kubectl, wait: 2 * time.Second}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
			res := r.run.Checks[0]
			if (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			a.Lock() // the handler of the stream may still run: the check ended the request, not the handler
			reads, frames := a.reads, a.frames
			a.Unlock()
			if reads > frames {
				t.Errorf("R13 was read %d times for %d frames: the check reads on a timer", reads, frames)
			}
			if fault != "no sensor" && (len(calls) < 2 || calls[len(calls)-1] != "delete namespace "+strings.Fields(calls[1])[2]+" --ignore-not-found --timeout=90s") {
				t.Errorf("the namespace the Pod was applied in is not deleted last: %v", calls)
			}
			step5 := false
			for _, s := range r.run.Steps {
				step5 = step5 || s.ID == runtimeID+".5"
			}
			if want == "" && step5 != multi {
				t.Errorf("step 5 recorded: %t; want it on a run of two regions with multi-region only (%t)", step5, multi)
			}
		})
	}
}

func TestRuntimeCheckMatchesTheRuleOnThePod(t *testing.T) {
	a := runtimeAnswer{Items: []map[string]any{runtimeRowOf(runtimeRule, "open", "cmp-gate-x")}}
	if triggerRow(a, "c1", "cmp-gate-x") == nil {
		t.Fatal("the open finding of the rule on the Pod is not matched")
	}
	for name, mutate := range map[string]func(map[string]any){
		"another cluster":   func(r map[string]any) { r["subject"].(map[string]any)["cluster"] = "c2" },
		"another namespace": func(r map[string]any) { r["subject"].(map[string]any)["namespace"] = "cmp-gate-y" },
		"another kind":      func(r map[string]any) { r["subject"].(map[string]any)["kind"] = "Deployment" },
		"another rule":      func(r map[string]any) { r["rule"] = "Terminal shell in container" },
		"unattributed":      func(r map[string]any) { r["unattributed"] = true },
	} {
		row := runtimeRowOf(runtimeRule, "open", "cmp-gate-x")
		mutate(row)
		if triggerRow(runtimeAnswer{Items: []map[string]any{row}}, "c1", "cmp-gate-x") != nil {
			t.Errorf("%s: matched", name)
		}
	}
}
