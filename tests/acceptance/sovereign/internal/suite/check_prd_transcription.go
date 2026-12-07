package suite

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Checks PRD-G08, Transcription behind the alias. On the session of the model checks
// (check_aip_model.go: the gateway, every meter pod and the agent token of Organization
// conformance):
//
//   - GET /v1/models lists transcribe-default. Its owned_by is recorded, not judged: a model of
//     back end transcription is of the gateway's OpenAI provider, which has no setting for it.
//   - The recording is the one the release of bp-speech ships for its own function test: binaryData
//     function-test-sample of the one ConfigMap of namespace model-serving in the primary region
//     that holds it. Its length is read from its Ogg pages (RFC 7845: the granule position of the
//     last page less the pre-skip of OpusHead, at 48 kHz).
//   - POST /v1/audio/transcriptions on transcribe-default with that recording and response_format
//     verbose_json answers 200, echoes the x-request-id and returns a text holding the word the
//     recording says, americans, and a length of the recording (usage.seconds of a usage of type
//     duration, else duration) within half a second of the length of its pages.
//   - Exactly one meter pod has the entry of that request, which names the id the request was sent
//     with, and the published event of it for the token's Organization with resource.id
//     transcribe-default, and its measures are those the meter derives from the answer:
//     llm.audio.seconds the reported length rounded up to whole seconds, the tokens of a usage of
//     type tokens, and llm.requests 1.
//
// The alias is served only where the kit key MODEL_PLANE_TRANSCRIPTION is true in the primary
// region: elsewhere the gateway does not list it and the check fails.
const (
	prdG08ID         = "PRD-G08"
	prdSpeechAlias   = "transcribe-default"
	prdSampleKey     = "function-test-sample"
	prdSpeechWord    = "americans"
	prdSpeechSlack   = 0.5 // seconds between the reported length and that of the pages
	prdSpeechTimeout = 150 * time.Second
	prdOpusRate      = 48000 // the granule positions of Ogg Opus count samples at 48 kHz
)

func init() {
	RegisterCheck(modelCheck{id: prdG08ID, steps: prdTranscription{kubectl: kube.Region.Run}.steps})
}

// prdTranscription holds the steps of PRD-G08 and the kubectl that reads the sample's ConfigMap.
type prdTranscription struct{ kubectl kubectlFunc }

// prdTranscript is what an answer of POST /v1/audio/transcriptions reports.
type prdTranscript struct {
	id, text                  string
	seconds                   float64 // the length of the recording the answer reports
	inputTokens, outputTokens int64   // the tokens of a usage of type tokens
}

func (p prdTranscription) steps(ctx context.Context, cc *CheckContext, s *modelSession, step modelStep) {
	step("GET /v1/models lists "+prdSpeechAlias, func(ev Evidence) error {
		owner, err := s.client.ModelOwner(ctx, prdSpeechAlias)
		ev["owned_by"] = owner
		return err
	})
	var sample []byte
	var length float64
	if !step("the release of bp-speech ships its sample "+prdSampleKey+" in a ConfigMap of namespace model-serving, an Ogg Opus recording of a known length", func(ev Evidence) error {
		var name string
		var err error
		name, sample, err = prdSpeechSample(ctx, prdServingCheck(p), cc.Regions[0])
		ev["region"], ev["configmap"], ev["bytes"] = cc.Regions[0].ID, name, len(sample)
		if err != nil {
			return err
		}
		length, err = prdOggSeconds(sample)
		ev["seconds"] = length
		return err
	}) {
		return
	}
	var t prdTranscript
	if !step("POST /v1/audio/transcriptions on "+prdSpeechAlias+" returns the word the sample says and its length", func(ev Evidence) error {
		var err error
		t, err = prdTranscribe(ctx, s.client, sample)
		ev["request_id"], ev["text"], ev["seconds"] = t.id, prdClip(t.text, 200), t.seconds
		switch {
		case err != nil:
			return err
		case !strings.Contains(strings.ToLower(t.text), prdSpeechWord):
			return fmt.Errorf("the text %q does not hold the word the sample says, %s", prdClip(t.text, 200), prdSpeechWord)
		case math.Abs(t.seconds-length) > prdSpeechSlack:
			return fmt.Errorf("the answer reports a recording of %.3f seconds, the sample's pages %.3f; want them within %.1f", t.seconds, length, prdSpeechSlack)
		}
		return nil
	}) {
		return
	}
	step("one meter pod has the entry of the request and published its event for the token's Organization with resource.id "+prdSpeechAlias+" and the measures of the answer", func(ev Evidence) error {
		e, err := s.entry(ctx, t.id)
		if err != nil {
			return err
		}
		d, want := e.Event.Data, prdTranscriptMeasures(t)
		ev["entry_request_id"], ev["status"], ev["published"], ev["organization"], ev["subject"], ev["resource_id"], ev["measures"] = e.RequestID, e.Status, e.Published, d.Organization, e.Event.Subject, d.Resource.ID, d.Measures
		switch {
		case e.RequestID != t.id:
			return fmt.Errorf("the entry names request %q, the request %s", e.RequestID, t.id)
		case e.Status != "ok" || !e.Published:
			return fmt.Errorf("the entry has status %q and published %v; want ok and true", e.Status, e.Published)
		case e.Organization != aipG07Org || d.Organization != aipG07Org || e.Event.Subject != aipG07Org:
			return fmt.Errorf("the entry names Organization %q, the event %q, its subject %q; the token's is %s", e.Organization, d.Organization, e.Event.Subject, aipG07Org)
		case e.Alias != prdSpeechAlias || d.Resource.ID != prdSpeechAlias:
			return fmt.Errorf("the entry names alias %q, the event resource.id %q; want %s", e.Alias, d.Resource.ID, prdSpeechAlias)
		case !slices.Equal(d.Measures, want):
			return fmt.Errorf("the event measures %v, the answer gives %v", d.Measures, want)
		}
		return nil
	})
}

// prdSpeechSample returns the name of the one ConfigMap of model-serving that holds binaryData
// function-test-sample, and the decoded sample.
func prdSpeechSample(ctx context.Context, c prdServingCheck, region kube.Region) (string, []byte, error) {
	items, err := c.list(ctx, region, "configmaps", "-n", prdServingNS)
	if err != nil {
		return "", nil, err
	}
	found := []kube.Object{}
	for _, o := range items {
		if o.Get("binaryData", prdSampleKey) != nil {
			found = append(found, o)
		}
	}
	if len(found) != 1 {
		return "", nil, fmt.Errorf("[%s] %d ConfigMaps of %s hold binaryData %s, want exactly 1", region.ID, len(found), prdServingNS, prdSampleKey)
	}
	name := found[0].Name()
	b, err := base64.StdEncoding.DecodeString(found[0].Str("binaryData", prdSampleKey))
	if err != nil || len(b) == 0 {
		return name, nil, fmt.Errorf("binaryData %s of the ConfigMap %s/%s is no sample: %d bytes (%v)", prdSampleKey, prdServingNS, name, len(b), err)
	}
	return name, b, nil
}

// prdOggSeconds returns the length of an Ogg Opus recording in seconds: the granule position of
// its last page that has one, less the pre-skip of the OpusHead that is the first page's packet,
// at 48 kHz (RFC 7845). A byte that is not part of a whole page is an error.
func prdOggSeconds(b []byte) (float64, error) {
	var head []byte
	granule, pages := int64(-1), 0
	for len(b) > 0 {
		pages++
		if len(b) < 27 || string(b[:4]) != "OggS" {
			return 0, fmt.Errorf("the sample is not Ogg: page %d has no Ogg page header", pages)
		}
		n := 27 + int(b[26])
		if len(b) < n {
			return 0, fmt.Errorf("the sample is cut short in the header of page %d", pages)
		}
		for _, l := range b[27:n] {
			n += int(l)
		}
		if len(b) < n {
			return 0, fmt.Errorf("the sample is cut short in the data of page %d", pages)
		}
		if pages == 1 {
			head = b[27+int(b[26]) : n]
		}
		if g := int64(binary.LittleEndian.Uint64(b[6:14])); g != -1 { //nolint:gosec // G115: the granule position is a signed 64-bit number (RFC 3533)
			granule = g
		}
		b = b[n:]
	}
	if pages == 0 {
		return 0, errors.New("the sample is empty")
	}
	if len(head) < 19 || string(head[:8]) != "OpusHead" {
		return 0, errors.New("the first page of the sample holds no OpusHead: it is not Opus")
	}
	pre := int64(binary.LittleEndian.Uint16(head[10:12]))
	if granule <= pre {
		return 0, fmt.Errorf("the sample's last granule position %d is not above its pre-skip %d: it holds no sound", granule, pre)
	}
	return float64(granule-pre) / prdOpusRate, nil
}

// prdTranscribe posts sample to /audio/transcriptions on transcribe-default with response_format
// verbose_json and returns what the answer reports. The answer is 200, echoes the x-request-id and
// reports the length of the recording.
func prdTranscribe(ctx context.Context, c modelcontract.Client, sample []byte) (prdTranscript, error) {
	t := prdTranscript{id: "prd-g08-" + strings.ToLower(NewRunID(time.Now()))}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="file"; filename="sample.ogg"`}, "Content-Type": {"audio/ogg"}})
	if err == nil {
		_, err = part.Write(sample)
	}
	for _, f := range [][2]string{{"model", prdSpeechAlias}, {"language", "en"}, {"response_format", "verbose_json"}} {
		if err == nil {
			err = form.WriteField(f[0], f[1])
		}
	}
	if err == nil {
		err = form.Close()
	}
	var req *http.Request
	if err == nil {
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/audio/transcriptions", &body)
	}
	if err != nil {
		return t, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("X-Request-Id", t.id)
	res, err := (&http.Client{Timeout: prdSpeechTimeout}).Do(req)
	if err != nil {
		return t, fmt.Errorf("POST /v1/audio/transcriptions got no answer: %v", errors.Unwrap(err))
	}
	defer func() { _ = res.Body.Close() }()
	var doc struct {
		Text     *string  `json:"text"`
		Duration *float64 `json:"duration"`
		Usage    *struct {
			Type         string  `json:"type"`
			Seconds      float64 `json:"seconds"`
			InputTokens  int64   `json:"input_tokens"`
			OutputTokens int64   `json:"output_tokens"`
		} `json:"usage"`
		Error struct{ Code string } `json:"error"`
	}
	derr := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&doc)
	switch {
	case res.StatusCode != http.StatusOK:
		return t, fmt.Errorf("POST /v1/audio/transcriptions answered %d %q, want 200", res.StatusCode, doc.Error.Code)
	case res.Header.Get("X-Request-Id") != t.id:
		return t, fmt.Errorf("the answer carries x-request-id %q, the request %s", res.Header.Get("X-Request-Id"), t.id)
	case derr != nil || doc.Text == nil:
		return t, fmt.Errorf("the answer is no transcription with a text (%v)", derr)
	}
	t.text = *doc.Text
	if u := doc.Usage; u != nil && u.Type == "tokens" {
		t.inputTokens, t.outputTokens = u.InputTokens, u.OutputTokens
	}
	switch {
	case doc.Usage != nil && doc.Usage.Type == "duration":
		t.seconds = doc.Usage.Seconds
	case doc.Duration != nil:
		t.seconds = *doc.Duration
	default:
		return t, errors.New("the answer reports no length of the recording (no usage of type duration, no duration), so the meter counts the request alone")
	}
	return t, nil
}

// prdTranscriptMeasures returns the measures the meter publishes for an answer that reports t, in
// the meter's order: the tokens, the length of the recording rounded up
// to whole seconds, each left out when 0, and llm.requests 1.
func prdTranscriptMeasures(t prdTranscript) []modelcontract.Measure {
	audio := int64(0)
	if t.seconds > 0 && t.seconds <= math.MaxInt32 {
		audio = int64(math.Ceil(t.seconds))
	}
	out := []modelcontract.Measure{}
	for _, m := range []modelcontract.Measure{{Meter: "llm.tokens.input", Quantity: t.inputTokens}, {Meter: "llm.tokens.output", Quantity: t.outputTokens}, {Meter: "llm.audio.seconds", Quantity: audio}} {
		if m.Quantity > 0 {
			out = append(out, m)
		}
	}
	return append(out, modelcontract.Measure{Meter: "llm.requests", Quantity: 1})
}

// prdClip returns s cut to at most n characters.
func prdClip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
