package meter

// Tests of the three task routes: POST /v1/embeddings, /v1/rerank and /v1/audio/transcriptions
// (docs/contracts/model-contract.md, sections 1.6 and 4).

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// taskIdentity is the identity the gateway sets for a request to the alias.
func taskIdentity(alias string) http.Header {
	h := identityHeaders()
	h.Set(HeaderAlias, alias)
	return h
}

func TestTaskRoutesGiveOneEventWithTheirMeasures(t *testing.T) {
	cases := []struct {
		name, path, alias, contentType, body string
		want                                 []Measure
	}{
		{"embeddings: the prompt tokens", RouteEmbeddings, "embed-default", "application/json",
			`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"bge-m3","usage":{"prompt_tokens":5,"total_tokens":5}}`,
			[]Measure{{MeterInput, 5}, {MeterRequests, 1}}},
		{"embeddings: total tokens when the prompt tokens are absent", RouteEmbeddings, "embed-default", "application/json",
			`{"object":"list","data":[],"usage":{"total_tokens":7}}`,
			[]Measure{{MeterInput, 7}, {MeterRequests, 1}}},
		{"rerank: the total tokens vLLM reports", RouteRerank, "rerank-default", "application/json",
			`{"id":"rerank-1","model":"bge-reranker","results":[{"index":1,"relevance_score":0.9},{"index":0,"relevance_score":0.1}],"usage":{"total_tokens":12}}`,
			[]Measure{{MeterInput, 12}, {MeterRequests, 1}}},
		{"rerank: an answer without usage is one request", RouteRerank, "rerank-default", "application/json",
			`[{"index":0,"score":0.9}]`,
			[]Measure{{MeterRequests, 1}}},
		{"transcription: usage of type duration", RouteTranscriptions, "transcribe-default", "application/json",
			`{"text":"hello","usage":{"type":"duration","seconds":3}}`,
			[]Measure{{MeterAudio, 3}, {MeterRequests, 1}}},
		{"transcription: verbose_json duration, rounded up", RouteTranscriptions, "transcribe-default", "application/json",
			`{"task":"transcribe","language":"english","duration":8.47,"text":"hello","segments":[]}`,
			[]Measure{{MeterAudio, 9}, {MeterRequests, 1}}},
		{"transcription: usage of type tokens", RouteTranscriptions, "transcribe-default", "application/json",
			`{"text":"hello","usage":{"type":"tokens","input_tokens":14,"output_tokens":45,"total_tokens":59}}`,
			[]Measure{{MeterInput, 14}, {MeterOutput, 45}, {MeterRequests, 1}}},
		{"transcription: a text answer is one request", RouteTranscriptions, "transcribe-default", "text/plain",
			`hello`,
			[]Measure{{MeterRequests, 1}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rg := newRig(t, http.StatusOK, tc.contentType, tc.body)
			status, got := rg.do("meter-simulation", tc.path, taskIdentity(tc.alias))
			if status != http.StatusOK || string(got) != tc.body {
				t.Fatalf("the caller got %d %q, want the back end's 200 and its body", status, got)
			}
			evs := rg.pub.events()
			if len(evs) != 1 {
				t.Fatalf("%d events, want 1", len(evs))
			}
			if !reflect.DeepEqual(evs[0].Measures, tc.want) {
				t.Fatalf("measures = %v, want %v", evs[0].Measures, tc.want)
			}
			if evs[0].Organization != "acme" || evs[0].Alias != tc.alias || !ulidPattern.MatchString(evs[0].ID) {
				t.Fatalf("event = %+v, want organization acme, alias %s and a ULID", evs[0], tc.alias)
			}
			rec, ok := rg.handler.Ring().Get("req-0000001")
			if !ok || rec.Status != StatusOK || !rec.Published || rec.Event == nil {
				t.Fatalf("ring entry = %+v, want status ok, published, with the event", rec)
			}
		})
	}
}

func TestTaskRouteErrorGivesNoEvent(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusInternalServerError} {
		rg := newRig(t, status, "application/json", `{"error":{"message":"no","type":"api_error","code":"backend_error"},"usage":{"prompt_tokens":5}}`)
		if got, _ := rg.do("meter-simulation", RouteEmbeddings, taskIdentity("embed-default")); got != status {
			t.Fatalf("status = %d, want the back end's %d", got, status)
		}
		if n := len(rg.pub.events()); n != 0 {
			t.Fatalf("back end %d: %d events, want 0", status, n)
		}
		if rec, _ := rg.handler.Ring().Get("req-0000001"); rec.Status != StatusError || rec.Published {
			t.Fatalf("back end %d: ring entry = %+v, want status error, not published", status, rec)
		}
	}
}

func TestOnlyAPostIsATaskRoute(t *testing.T) {
	rg := newRig(t, http.StatusOK, "application/json", `{"object":"list","data":[]}`)
	req := httptest.NewRequest(http.MethodGet, "http://meter-simulation"+RouteEmbeddings, nil)
	for k, vs := range taskIdentity("embed-default") {
		req.Header[k] = vs
	}
	w := httptest.NewRecorder()
	rg.handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || rg.calls() != 1 {
		t.Fatalf("status = %d after %d back-end calls, want 200 after 1", w.Code, rg.calls())
	}
	if n := len(rg.pub.events()); n != 0 {
		t.Fatalf("GET %s without usage: %d events, want 0", RouteEmbeddings, n)
	}
}

func TestTranscriptionRequestIsForwardedAsItCame(t *testing.T) {
	var mu sync.Mutex
	var gotMethod, gotPath, gotType string
	var gotBody []byte
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotMethod, gotPath, gotType, gotBody = r.Method, r.URL.Path, r.Header.Get("Content-Type"), b
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"hello","usage":{"type":"duration","seconds":1.2}}`)
	}))
	t.Cleanup(backend.Close)
	pub := &fakePublisher{}
	h, err := NewHandler(Config{Backends: map[string]Backend{"meter-transcription": {Name: "transcription", URL: backend.URL}},
		Publisher: pub, Source: testSource, Orgs: noOrgs(), Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	const boundary = "b0undary"
	body := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\ntranscribe-default\r\n" +
		"--" + boundary + "\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.wav\"\r\nContent-Type: audio/wav\r\n\r\n" +
		"RIFF\x00\x01\x02\xff WAVE\r\n--" + boundary + "--\r\n"
	contentType := "multipart/form-data; boundary=" + boundary
	req := httptest.NewRequest(http.MethodPost, "http://meter-transcription:8080"+RouteTranscriptions, strings.NewReader(body))
	for k, vs := range taskIdentity("transcribe-default") {
		req.Header[k] = vs
	}
	req.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotMethod != http.MethodPost || gotPath != RouteTranscriptions || gotType != contentType || !bytes.Equal(gotBody, []byte(body)) {
		t.Fatalf("the back end got %s %s %q with %d bytes, want POST %s %q with the caller's %d bytes",
			gotMethod, gotPath, gotType, len(gotBody), RouteTranscriptions, contentType, len(body))
	}
	evs := pub.events()
	if want := []Measure{{MeterAudio, 2}, {MeterRequests, 1}}; len(evs) != 1 || !reflect.DeepEqual(evs[0].Measures, want) || evs[0].Alias != "transcribe-default" {
		t.Fatalf("events = %+v, want one for transcribe-default with %v", evs, want)
	}
}

func TestStreamedTaskAnswerGivesOneEventWhenTheBackEndEndsIt(t *testing.T) {
	// A streamed transcription (form field stream=true) sends data events and no
	// "data: [DONE]". It is answered when the back end ends its body, and counted by
	// llm.requests alone; one that the back end breaks off is aborted and publishes nothing.
	const events = "data: {\"text\":\"hel\"}\n\ndata: {\"text\":\"hello\",\"usage\":{\"type\":\"duration\",\"seconds\":3}}\n\n"
	for _, tc := range []struct {
		name, answer string
		breakOff     bool
		events       int
		status       string
	}{
		{"ended by the back end without done", events, false, 1, StatusOK},
		{"ended by the back end after done", events + "data: [DONE]\n\n", false, 1, StatusOK},
		{"broken off by the back end", events, true, 0, StatusAborted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.answer)
				if tc.breakOff {
					_ = http.NewResponseController(w).Flush()
					panic(http.ErrAbortHandler) // the connection closes before the body's end
				}
			}))
			t.Cleanup(backend.Close)
			pub := &fakePublisher{}
			h, err := NewHandler(Config{Backends: map[string]Backend{"meter-transcription": {Name: "transcription", URL: backend.URL}},
				Publisher: pub, Source: testSource, Orgs: noOrgs(), Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "http://meter-transcription:8080"+RouteTranscriptions, strings.NewReader("multipart body"))
			for k, vs := range taskIdentity("transcribe-default") {
				req.Header[k] = vs
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusOK || w.Body.String() != tc.answer {
				t.Fatalf("the caller got %d %q, want 200 and the back end's events as they came", w.Code, w.Body.String())
			}
			evs := pub.events()
			if want := []Measure{{MeterRequests, 1}}; len(evs) != tc.events || (tc.events == 1 && !reflect.DeepEqual(evs[0].Measures, want)) {
				t.Fatalf("events = %+v, want %d with %v", evs, tc.events, want)
			}
			if rec, _ := h.Ring().Get("req-0000001"); !rec.Stream || rec.Status != tc.status || rec.Published != (tc.events == 1) {
				t.Fatalf("ring entry = %+v, want a stream with status %s", rec, tc.status)
			}
		})
	}
}

func TestTaskAnswerAboveMaxBodyBytesCountsTheRequestOnly(t *testing.T) {
	// The usage block comes after the vectors, past what the meter reads: the answer reaches
	// the caller whole and the event carries llm.requests alone.
	body := `{"object":"list","data":[{"embedding":"` + strings.Repeat("A", MaxBodyBytes) + `"}],"usage":{"prompt_tokens":5,"total_tokens":5}}`
	rg := newRig(t, http.StatusOK, "application/json", body)
	status, got := rg.do("meter-simulation", RouteEmbeddings, taskIdentity("embed-default"))
	if status != http.StatusOK || len(got) != len(body) {
		t.Fatalf("the caller got %d with %d bytes, want 200 with %d", status, len(got), len(body))
	}
	evs := rg.pub.events()
	if want := []Measure{{MeterRequests, 1}}; len(evs) != 1 || !reflect.DeepEqual(evs[0].Measures, want) {
		t.Fatalf("events = %+v, want one with %v", evs, want)
	}
}

func TestParseTask(t *testing.T) {
	cases := []struct {
		name, route, body string
		want              Usage
	}{
		{"embeddings", RouteEmbeddings, `{"model":"bge-m3","usage":{"prompt_tokens":5,"total_tokens":6}}`,
			Usage{PromptTokens: 5, ResponseModel: "bge-m3", Complete: true}},
		{"embeddings, total only", RouteEmbeddings, `{"usage":{"total_tokens":7}}`, Usage{PromptTokens: 7, Complete: true}},
		{"rerank, total only", RouteRerank, `{"model":"r","usage":{"total_tokens":12}}`, Usage{PromptTokens: 12, ResponseModel: "r", Complete: true}},
		{"rerank, no usage", RouteRerank, `{"results":[]}`, Usage{}},
		{"rerank, a bare list", RouteRerank, `[{"index":0,"score":0.9}]`, Usage{}},
		{"rerank, a duration is not read", RouteRerank, `{"duration":4}`, Usage{}},
		{"transcription, duration usage", RouteTranscriptions, `{"text":"x","usage":{"type":"duration","seconds":3}}`, Usage{AudioSeconds: 3, Complete: true}},
		{"transcription, a part of a second counts as one", RouteTranscriptions, `{"usage":{"type":"duration","seconds":0.2}}`, Usage{AudioSeconds: 1, Complete: true}},
		{"transcription, verbose_json duration", RouteTranscriptions, `{"duration":8.47,"text":"x"}`, Usage{AudioSeconds: 9, Complete: true}},
		{"transcription, usage seconds win over duration", RouteTranscriptions, `{"duration":8.47,"usage":{"type":"duration","seconds":3}}`, Usage{AudioSeconds: 3, Complete: true}},
		{"transcription, token usage", RouteTranscriptions, `{"usage":{"type":"tokens","input_tokens":14,"output_tokens":45}}`,
			Usage{PromptTokens: 14, CompletionTokens: 45, Complete: true}},
		{"transcription, tokens of another type are not read", RouteTranscriptions, `{"usage":{"type":"other","input_tokens":14,"seconds":3}}`, Usage{}},
		{"transcription, a negative length", RouteTranscriptions, `{"usage":{"type":"duration","seconds":-3}}`, Usage{Complete: true}},
		{"transcription, a length beyond any recording", RouteTranscriptions, `{"duration":1e12}`, Usage{Complete: true}},
		{"transcription, not JSON", RouteTranscriptions, `hello`, Usage{}},
	}
	for _, tc := range cases {
		if got := ParseTask(tc.route, []byte(tc.body)); got != tc.want {
			t.Errorf("%s: usage = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestMeasuresFromCarriesTheAudioSeconds(t *testing.T) {
	got := MeasuresFrom(Usage{PromptTokens: 14, CompletionTokens: 45, AudioSeconds: 9})
	want := []Measure{{MeterInput, 14}, {MeterOutput, 45}, {MeterAudio, 9}, {MeterRequests, 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("measures = %v, want %v", got, want)
	}
	if MeterAudio != "llm.audio.seconds" {
		t.Fatalf("the audio measure is named %q, want llm.audio.seconds (docs/contracts/model-contract.md, section 4)", MeterAudio)
	}
}
