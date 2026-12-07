package suite

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// prdSpeechSampleFile is the sample the chart bp-speech ships in its ConfigMap: five seconds.
const prdSpeechSampleFile = "../../../../../platform/speech/chart/files/function-test-sample.ogg"

// prdOggPage is one Ogg page of granule position g whose data is one packet.
func prdOggPage(g int64, data []byte) []byte {
	segs := []byte{}
	for n := len(data); ; n -= 255 {
		if n < 255 {
			segs = append(segs, byte(n))
			break
		}
		segs = append(segs, 255)
	}
	p := binary.LittleEndian.AppendUint64([]byte("OggS\x00\x00"), uint64(g)) //nolint:gosec // G115: -1 is the granule position of a page that ends no packet
	p = append(p, make([]byte, 12)...)                                       // serial number, sequence number, checksum
	return append(append(append(p, byte(len(segs))), segs...), data...)
}

// prdOpusHead is the OpusHead packet of a mono recording with pre-skip pre (RFC 7845).
func prdOpusHead(pre uint16) []byte {
	h := binary.LittleEndian.AppendUint16([]byte("OpusHead\x01\x01"), pre)
	return append(binary.LittleEndian.AppendUint32(h, 16000), 0, 0, 0)
}

func prdOgg(pages ...[]byte) []byte { return bytes.Join(pages, nil) }

func TestPrdOggSeconds(t *testing.T) {
	sample, err := os.ReadFile(prdSpeechSampleFile)
	if err != nil {
		t.Fatal(err)
	}
	head, tags := prdOggPage(0, prdOpusHead(312)), prdOggPage(0, []byte("OpusTags"))
	audio := prdOggPage(312+120000, bytes.Repeat([]byte{1}, 600)) // two and a half seconds, in three segments
	for name, c := range map[string]struct {
		in   []byte
		want float64
		err  string
	}{
		"the chart's sample":          {sample, 5, ""},
		"head, tags and sound":        {prdOgg(head, tags, audio), 2.5, ""},
		"the granule of the last":     {prdOgg(head, tags, prdOggPage(312+48000, []byte{1}), audio), 2.5, ""},
		"a last page ending none":     {prdOgg(head, tags, audio, prdOggPage(-1, []byte{1})), 2.5, ""},
		"another pre-skip":            {prdOgg(prdOggPage(0, prdOpusHead(3840)), prdOggPage(3840+96000, []byte{1})), 2, ""},
		"empty":                       {nil, 0, "the sample is empty"},
		"not Ogg":                     {[]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00"), 0, "page 1 has no Ogg page header"},
		"a header cut short":          {prdOgg(head, audio[:27]), 0, "cut short in the header of page 2"},
		"data cut short":              {prdOgg(head, audio[:len(audio)-1]), 0, "cut short in the data of page 2"},
		"bytes after the last page":   {prdOgg(head, audio, []byte("trailer")), 0, "page 3 has no Ogg page header"},
		"no OpusHead":                 {prdOgg(tags, audio), 0, "holds no OpusHead"},
		"a Vorbis head":               {prdOgg(prdOggPage(0, append([]byte("\x01vorbis"), make([]byte, 23)...)), audio), 0, "holds no OpusHead"},
		"an OpusHead cut short":       {prdOgg(prdOggPage(0, prdOpusHead(312)[:18]), audio), 0, "holds no OpusHead"},
		"no sound":                    {prdOgg(head, prdOggPage(312, []byte{1})), 0, "last granule position 312 is not above its pre-skip 312"},
		"no page with a granule":      {prdOgg(prdOggPage(-1, prdOpusHead(312))), 0, "last granule position -1 is not above its pre-skip 312"},
		"a page of only the OpusHead": {prdOgg(head), 0, "last granule position 0 is not above its pre-skip 312"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := prdOggSeconds(c.in)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("got %v, %v; want an error holding %q", got, err, c.err)
				}
				return
			}
			if err != nil || math.Abs(got-c.want) > 1e-9 {
				t.Fatalf("got %v, %v; want %v", got, err, c.want)
			}
		})
	}
}

func TestPrdG08(t *testing.T) {
	sample, err := os.ReadFile(prdSpeechSampleFile)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString
	cm := func(name, binary string) string {
		return `{"metadata": {"name": "` + name + `", "namespace": "model-serving"}, "binaryData": ` + binary + `}`
	}
	// The ConfigMap of bp-speech, one of bp-bge with no binaryData and one with another binary key.
	speech := cm("speech-bp-speech", `{"function-test-sample": "`+b64(sample)+`"}`)
	cms := func(items ...string) string {
		items = append([]string{`{"metadata": {"name": "bge-bp-bge", "namespace": "model-serving"}, "data": {"x": "y"}}`, cm("other", `{"blob": "AAAA"}`)}, items...)
		return `{"items": [` + strings.Join(items, ", ") + `]}`
	}
	m := func(pairs ...any) []modelcontract.Measure {
		out := []modelcontract.Measure{}
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, modelcontract.Measure{Meter: pairs[i].(string), Quantity: int64(pairs[i+1].(int))})
		}
		return out
	}
	five := m("llm.audio.seconds", 5, "llm.requests", 1)
	// The meter's entry of the request; a field left empty is that of an ok, published entry of the
	// request for the token's Organization for transcribe-default with the measures five.
	type meterEntry struct {
		requestID, org, eventOrg, subject, status, alias, resource string
		unpublished                                                bool
		measures                                                   []modelcontract.Measure
	}
	// The gateway's answer to POST /v1/audio/transcriptions: a body of 200 that echoes the
	// x-request-id, a refusal of code, or no answer at all (the connection closed).
	type answer struct {
		code   int
		noEcho bool
		hangUp bool
		body   string
	}
	// kubectlFails, as the ConfigMaps, makes the kubectl that reads them fail.
	const kubectlFails = "<kubectl fails>"
	said := `{"task": "transcribe", "language": "english", "duration": 5.0, "text": " And so, my fellow Americans, ask not."}`
	or := func(v, d string) string { // v, or d when v is empty
		if v == "" {
			return d
		}
		return v
	}
	// Each case names the steps that run (an early return after a failed step 2 or 3 stops the
	// check there) and the one failure, empty where none fails.
	for name, c := range map[string]struct {
		models string
		cms    string
		answer answer
		entry  meterEntry
		steps  int
		want   string
	}{
		"served":                 {"", cms(speech), answer{}, meterEntry{}, 4, ""},
		"not listed":             {`{"data": [{"id": "embed-default", "owned_by": "embedding"}]}`, cms(speech), answer{}, meterEntry{}, 4, "does not list transcribe-default"},
		"no sample":              {"", cms(), answer{}, meterEntry{}, 2, "0 ConfigMaps of model-serving hold binaryData function-test-sample, want exactly 1"},
		"two samples":            {"", cms(speech, cm("speech-2", `{"function-test-sample": "`+b64(sample)+`"}`)), answer{}, meterEntry{}, 2, "2 ConfigMaps of model-serving hold"},
		"a sample not base64":    {"", cms(cm("speech-bp-speech", `{"function-test-sample": "%%"}`)), answer{}, meterEntry{}, 2, "is no sample: 0 bytes"},
		"an empty sample":        {"", cms(cm("speech-bp-speech", `{"function-test-sample": ""}`)), answer{}, meterEntry{}, 2, "is no sample: 0 bytes"},
		"a sample not Ogg":       {"", cms(cm("speech-bp-speech", `{"function-test-sample": "`+b64([]byte("RIFF....WAVEfmt ......................"))+`"}`)), answer{}, meterEntry{}, 2, "the sample is not Ogg"},
		"kubectl fails":          {"", kubectlFails, answer{}, meterEntry{}, 2, "the server refused the connection"},
		"kubectl not JSON":       {"", "error: the server doesn't have a resource type", answer{}, meterEntry{}, 2, "[region-a] kubectl get configmaps is not JSON"},
		"no answer":              {"", cms(speech), answer{hangUp: true}, meterEntry{}, 3, "POST /v1/audio/transcriptions got no answer"},
		"refused":                {"", cms(speech), answer{code: http.StatusServiceUnavailable}, meterEntry{}, 3, `POST /v1/audio/transcriptions answered 503 "backend-unavailable", want 200`},
		"no request id":          {"", cms(speech), answer{noEcho: true}, meterEntry{}, 3, `the answer carries x-request-id "", the request prd-g08-`},
		"a text answer":          {"", cms(speech), answer{body: "And so, my fellow Americans"}, meterEntry{}, 3, "the answer is no transcription with a text"},
		"no text":                {"", cms(speech), answer{body: `{"duration": 5.0}`}, meterEntry{}, 3, "the answer is no transcription with a text"},
		"another word":           {"", cms(speech), answer{body: `{"duration": 5.0, "text": "Hello world."}`}, meterEntry{}, 3, `does not hold the word the sample says, americans`},
		"no length":              {"", cms(speech), answer{body: `{"text": "Americans"}`}, meterEntry{}, 3, "the answer reports no length of the recording"},
		"a usage of tokens only": {"", cms(speech), answer{body: `{"text": "Americans", "usage": {"type": "tokens", "input_tokens": 12, "output_tokens": 9}}`}, meterEntry{}, 3, "the answer reports no length of the recording"},
		"too long":               {"", cms(speech), answer{body: `{"duration": 5.6, "text": "Americans"}`}, meterEntry{}, 3, "the answer reports a recording of 5.600 seconds, the sample's pages 5.000; want them within 0.5"},
		"too short":              {"", cms(speech), answer{body: `{"duration": 4.4, "text": "Americans"}`}, meterEntry{}, 3, "the answer reports a recording of 4.400 seconds"},
		"just within":            {"", cms(speech), answer{body: `{"duration": 5.5, "text": "Americans"}`}, meterEntry{measures: m("llm.audio.seconds", 6, "llm.requests", 1)}, 4, ""},
		"usage before duration":  {"", cms(speech), answer{body: `{"duration": 9.0, "text": "Americans", "usage": {"type": "duration", "seconds": 5.2}}`}, meterEntry{measures: m("llm.audio.seconds", 6, "llm.requests", 1)}, 4, ""},
		"tokens and duration":    {"", cms(speech), answer{body: `{"duration": 5.0, "text": "Americans", "usage": {"type": "tokens", "input_tokens": 12, "output_tokens": 9}}`}, meterEntry{measures: m("llm.tokens.input", 12, "llm.tokens.output", 9, "llm.audio.seconds", 5, "llm.requests", 1)}, 4, ""},
		"tokens not measured":    {"", cms(speech), answer{body: `{"duration": 5.0, "text": "Americans", "usage": {"type": "tokens", "input_tokens": 12, "output_tokens": 9}}`}, meterEntry{}, 4, "the event measures [{llm.audio.seconds 5} {llm.requests 1}], the answer gives [{llm.tokens.input 12} {llm.tokens.output 9} {llm.audio.seconds 5} {llm.requests 1}]"},
		"seconds rounded down":   {"", cms(speech), answer{body: `{"duration": 5.2, "text": "Americans"}`}, meterEntry{}, 4, "the answer gives [{llm.audio.seconds 6} {llm.requests 1}]"},
		"no seconds measured":    {"", cms(speech), answer{}, meterEntry{measures: m("llm.requests", 1)}, 4, "the event measures [{llm.requests 1}], the answer gives [{llm.audio.seconds 5} {llm.requests 1}]"},
		"no request counted":     {"", cms(speech), answer{}, meterEntry{measures: m("llm.audio.seconds", 5)}, 4, "the event measures [{llm.audio.seconds 5}]"},
		"failed":                 {"", cms(speech), answer{}, meterEntry{status: "error"}, 4, `the entry has status "error" and published true`},
		"unpublished":            {"", cms(speech), answer{}, meterEntry{unpublished: true}, 4, `the entry has status "ok" and published false`},
		"another payer":          {"", cms(speech), answer{}, meterEntry{org: "acme"}, 4, `the entry names Organization "acme", the event "conformance"`},
		"another event payer":    {"", cms(speech), answer{}, meterEntry{eventOrg: "acme"}, 4, `the entry names Organization "conformance", the event "acme"`},
		"another subject":        {"", cms(speech), answer{}, meterEntry{subject: "acme"}, 4, `the event "conformance", its subject "acme"`},
		"another alias":          {"", cms(speech), answer{}, meterEntry{alias: "embed-default"}, 4, `the entry names alias "embed-default", the event resource.id "transcribe-default"`},
		"another resource":       {"", cms(speech), answer{}, meterEntry{resource: "embed-default"}, 4, `the entry names alias "transcribe-default", the event resource.id "embed-default"`},
		"another request":        {"", cms(speech), answer{}, meterEntry{requestID: "prd-g08-other"}, 4, `the entry names request "prd-g08-other", the request prd-g08-`},
	} {
		t.Run(name, func(t *testing.T) {
			// sent is the x-request-id the gateway received with the transcription: the meter has
			// the entry of that id alone.
			var sent atomic.Value
			sent.Store("")
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !c.answer.noEcho || req.URL.Path != "/v1/audio/transcriptions" { // only the transcription leaves the id out
					w.Header().Set("X-Request-Id", req.Header.Get("X-Request-Id"))
				}
				if req.Header.Get("Authorization") != "Bearer token" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch req.URL.Path {
				case "/v1/models":
					_, _ = io.WriteString(w, or(c.models, `{"data": [{"id": "embed-default", "owned_by": "embedding"}, {"id": "transcribe-default", "owned_by": "openai"}]}`))
				case "/v1/audio/transcriptions":
					// The form the meter passes on as it came: the sample as the file, of type audio/ogg,
					// the alias, English and verbose_json.
					got := []byte{}
					if req.ParseMultipartForm(1<<20) == nil && len(req.MultipartForm.File["file"]) == 1 {
						fh := req.MultipartForm.File["file"][0]
						if f, err := fh.Open(); err == nil && fh.Header.Get("Content-Type") == "audio/ogg" {
							got, _ = io.ReadAll(f)
						}
					}
					if !bytes.Equal(got, sample) || req.FormValue("model") != prdSpeechAlias || req.FormValue("language") != "en" || req.FormValue("response_format") != "verbose_json" {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"error": {"code": "bad-form"}}`)
						return
					}
					sent.Store(req.Header.Get("X-Request-Id"))
					if c.answer.hangUp {
						if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
							_ = conn.Close()
						}
						return
					}
					if c.answer.code != 0 {
						w.WriteHeader(c.answer.code)
						_, _ = io.WriteString(w, `{"error": {"code": "backend-unavailable"}}`)
						return
					}
					_, _ = io.WriteString(w, or(c.answer.body, said))
				default:
					http.NotFound(w, req)
				}
			}))
			defer gw.Close()
			meter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				id, e := strings.TrimPrefix(req.URL.Path, "/internal/events/"), c.entry
				if id == "" || id != sent.Load() {
					// Asked for another request than the one sent: an answer that is no entry, at
					// once (a 404 would keep the check waiting for its entry).
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				measures := e.measures
				if measures == nil {
					measures = five
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"requestId": or(e.requestID, id), "organization": or(e.org, aipG07Org), "alias": or(e.alias, prdSpeechAlias), "status": or(e.status, "ok"),
					"published": !e.unpublished, "event": map[string]any{"subject": or(e.subject, aipG07Org),
						"data": map[string]any{"organization": or(e.eventOrg, aipG07Org), "resource": map[string]any{"id": or(e.resource, prdSpeechAlias)}, "measures": measures}}})
			}))
			defer meter.Close()
			s := &modelSession{client: modelcontract.Client{BaseURL: gw.URL + "/v1", Token: "token"}, meters: []string{meter.URL}}
			kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
				if a := strings.Join(args, " "); a != "get configmaps -n model-serving -o json" {
					return nil, errors.New("unexpected kubectl " + a)
				}
				if c.cms == kubectlFails {
					return nil, errors.New("the server refused the connection")
				}
				return []byte(c.cms), nil
			}
			got, n := []string{}, 0
			step := func(name string, fn func(ev Evidence) error) bool {
				n++
				err := fn(Evidence{})
				if err != nil {
					got = append(got, err.Error())
				}
				return err == nil
			}
			prdTranscription{kubectl: kubectl}.steps(context.Background(), &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}, s, step)
			failures := 0
			if c.want != "" {
				failures = 1
			}
			if all := strings.Join(got, "; "); n != c.steps || len(got) != failures || !strings.Contains(all, c.want) {
				t.Errorf("%d steps, failures %q; want %d steps and %d failure that holds %q", n, all, c.steps, failures, c.want)
			}
		})
	}
}
