package suite

import (
	"context"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// svcNoticeWorld is a notification service, a mailbox and an Organization. The
// service knows a type for the Pod that registered it, unless shared is set:
// the fault the gate looks for.
type svcNoticeWorld struct {
	types   map[string]bool // Pod that registered the type
	names   map[string]string
	sent    []string // display names the mails left with
	shared  bool
	noName  bool // the mail leaves without the display name
	fail    string
	removed []string
	calls   []string
	keys    []string
}

// svcNoticeKey is what the service takes as Idempotency-Key: a ULID.
var svcNoticeKey = regexp.MustCompile(`'Idempotency-Key: ([0-7][0-9A-HJKMNP-TV-Z]{25})'`)

func (w *svcNoticeWorld) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	if w.fail != "" && strings.HasPrefix(line, w.fail) {
		return nil, errors.New("refused")
	}
	switch args[0] {
	case "get": // the namespace lives in the second region
		if r.ID == "r-b" {
			return []byte("namespace/" + args[2]), nil
		}
		return nil, nil
	case "exec":
		b, _ := io.ReadAll(stdin)
		return []byte(w.answer(args[4], string(b))), nil
	}
	return nil, nil
}

func (w *svcNoticeWorld) answer(pod, script string) string {
	_, request, _ := strings.Cut(script, `'%s\r\n' '`)
	request, _, _ = strings.Cut(request, " HTTP/1.0'")
	w.calls = append(w.calls, pod+" "+request)
	switch {
	case strings.HasPrefix(request, "PUT /v1/caller"):
		_, name, _ := strings.Cut(script, `{"displayName":"`)
		w.names[pod], _, _ = strings.Cut(name, `"`)
	case strings.HasPrefix(request, "PUT /v1/notice-types/"):
		w.types[pod] = true
	case strings.HasPrefix(request, "DELETE /v1/notice-types/"):
		delete(w.types, pod)
		return "HTTP/1.0 204 No Content\r\n\r\n"
	case request == "POST /v1/notices":
		key := svcNoticeKey.FindStringSubmatch(script)
		if key == nil || slices.Contains(w.keys, key[1]) {
			return "HTTP/1.0 422 Unprocessable Entity\r\nX: y\r\n\r\n" + `{"error":"invalid-values","message":"The header Idempotency-Key must be a ULID."}`
		}
		w.keys = append(w.keys, key[1])
		if !w.types[pod] && !w.shared {
			return "HTTP/1.0 422 Unprocessable Entity\r\nX: y\r\n\r\n" + `{"error":"unknown-notice","message":"no such notice"}`
		}
		w.sent = append(w.sent, w.names[pod])
		return "HTTP/1.0 202 Accepted\r\n\r\n" + `{"id":"n1"}`
	}
	return "HTTP/1.0 200 OK\r\n\r\n{}"
}

func (w *svcNoticeWorld) Code(context.Context, string) (string, error) { return "", nil }

func (w *svcNoticeWorld) Holds(_ context.Context, address, from, subject string) (bool, error) {
	if address != "gate+t1@mail.test" || subject != "Notice of "+from {
		return false, errors.New("searched for another mail: " + address + ", " + subject)
	}
	return !w.noName && slices.Contains(w.sent, from), nil
}

func TestSVCNoticeCheck(t *testing.T) {
	cases := []struct {
		name  string
		world svcNoticeWorld
		mail  error
		want  string // status of steps 1 to 6: P, F or S
	}{
		{name: "the notice arrives and the other account is refused", want: "PPPPPP"},
		{name: "the other account may send the product's type", world: svcNoticeWorld{shared: true}, want: "PPPPFP"},
		{name: "the mail does not carry the name", world: svcNoticeWorld{noName: true}, want: "PPPFPP"},
		{name: "the Pods do not run", world: svcNoticeWorld{fail: "wait"}, want: "PFSSSP"},
		{name: "the service cannot be reached", world: svcNoticeWorld{fail: "exec"}, want: "PPFSSP"},
		{name: "the run has no mailbox", mail: errors.New("none"), want: "FSSSSS"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := tc.world
			w.types, w.names = map[string]bool{}, map[string]string{}
			c := svcNoticeCheck{kubectl: w.kubectl, wait: 5 * time.Millisecond, interval: time.Millisecond,
				tag:    func() string { return "T1" },
				ensure: func(context.Context, *CheckContext, string) error { return nil },
				remove: func(_ context.Context, _ *CheckContext, slug string) error {
					w.removed = append(w.removed, slug)
					return nil
				},
				mailbox: func(context.Context, *CheckContext, Evidence) (codeReader, string, error) {
					return &w, "gate+{tag}@mail.test", tc.mail
				}}
			cc := &CheckContext{API: api.New("http://console.test", "s"), Regions: []kube.Region{{ID: "r-a"}, {ID: "r-b"}}}
			r := &runner{out: io.Discard, run: &Run{}}
			if err := c.Run(context.Background(), cc, checkRecorder{r: r, id: svcNoticeID}); err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, s := range r.run.Steps {
				got[s.ID] = string(s.Status)[:1]
			}
			line := ""
			for _, n := range "123456" {
				line += got[svcNoticeID+"."+string(n)]
			}
			if line != tc.want {
				t.Errorf("steps %s, want %s: %q", line, tc.want, failedSteps(r))
			}
			if tc.mail == nil && !slices.Equal(w.removed, []string{"gate-notice-t1"}) {
				t.Errorf("removed %v, want the test Organization", w.removed)
			}
			if tc.world.fail == "" && len(w.types) > 0 {
				t.Errorf("the notice type stays registered: %v", w.calls)
			}
		})
	}
}

func TestSVCNoticeRequestShowsNoToken(t *testing.T) {
	s, err := svcNoticeRequest("POST", "/v1/notices", "k1", `{"a":"b"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"'POST /v1/notices HTTP/1.0'", "'Content-Length: 9'", "'Idempotency-Key: k1'", `"$(cat /var/run/notification/token)"`, "| nc -w 15 "} {
		if !strings.Contains(s, want) {
			t.Errorf("the script lacks %s:\n%s", want, s)
		}
	}
	if _, err := svcNoticeRequest("POST", "/v1/notices", "", "it's"); err == nil {
		t.Error("a body with a quote would leave the script's string")
	}
	if _, _, err := svcNoticeReply("nc: timed out"); err == nil {
		t.Error("no answer is not a refusal")
	}
}
