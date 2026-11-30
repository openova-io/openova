package meter

import (
	"encoding/json"
	"math"
	"net/http"
)

// Usage is the quantity block of one response.
type Usage struct {
	PromptTokens, CachedTokens, CacheWriteTokens, CompletionTokens, ReasoningTokens int64
	AudioSeconds                                                                    int64 // the length of a transcribed recording
	ToolCalls                                                                       int
	ResponseModel                                                                   string
	Complete                                                                        bool // false when no usage block was seen
}

// The three task routes (docs/contracts/model-contract.md, section 1.6). The gateway sends each
// to the meter Service of its alias's back end with the path unchanged.
const (
	RouteEmbeddings     = "/v1/embeddings"
	RouteRerank         = "/v1/rerank"
	RouteTranscriptions = "/v1/audio/transcriptions"
)

// taskRoute returns the task route of a request, or "" when it is not a POST to one of the three.
func taskRoute(r *http.Request) string {
	if r.Method != http.MethodPost {
		return ""
	}
	switch r.URL.Path {
	case RouteEmbeddings, RouteRerank, RouteTranscriptions:
		return r.URL.Path
	}
	return ""
}

// maxAudioSeconds is the longest recording a transcription answer is read as reporting.
const maxAudioSeconds = 1<<31 - 1

// wholeSeconds is s rounded up to a whole second: a part of a second counts as one. It is 0 for
// a length of 0 or less, and for one above maxAudioSeconds.
func wholeSeconds(s float64) int64 {
	if !(s > 0) || s > maxAudioSeconds {
		return 0
	}
	return int64(math.Ceil(s))
}

// ParseTask reads usage from an unstreamed answer of the task route route.
//
//   - Embeddings and rerank: the input tokens are usage.prompt_tokens, or usage.total_tokens
//     when prompt_tokens is absent or 0 (the rerank answer of vLLM reports total_tokens only).
//   - Transcription: a usage block of type "tokens" gives input_tokens and output_tokens; the
//     length of the recording is usage.seconds of a usage block of type "duration", else the
//     field duration of a verbose_json answer, rounded up to whole seconds.
//
// Complete is true when one of these was read. A body that is not a JSON object (a rerank
// answer that is a bare list, a transcription of response_format text) gives a Usage whose
// Complete is false; the request is still counted (Handler.forward).
func ParseTask(route string, body []byte) Usage {
	var doc struct {
		Model    string   `json:"model"`
		Duration *float64 `json:"duration"`
		Usage    *struct {
			Type         string  `json:"type"`
			PromptTokens int64   `json:"prompt_tokens"`
			TotalTokens  int64   `json:"total_tokens"`
			InputTokens  int64   `json:"input_tokens"`
			OutputTokens int64   `json:"output_tokens"`
			Seconds      float64 `json:"seconds"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return Usage{}
	}
	u := Usage{ResponseModel: doc.Model}
	b := doc.Usage
	if route != RouteTranscriptions {
		if b != nil {
			u.PromptTokens, u.Complete = b.PromptTokens, true
			if u.PromptTokens == 0 {
				u.PromptTokens = b.TotalTokens
			}
		}
		return u
	}
	if b != nil && b.Type == "tokens" {
		u.PromptTokens, u.CompletionTokens, u.Complete = b.InputTokens, b.OutputTokens, true
	}
	switch {
	case b != nil && b.Type == "duration":
		u.AudioSeconds, u.Complete = wholeSeconds(b.Seconds), true
	case doc.Duration != nil:
		u.AudioSeconds, u.Complete = wholeSeconds(*doc.Duration), true
	}
	return u
}

// usageBlock is the "usage" object of an OpenAI chat.completion body.
type usageBlock struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// ParseJSON reads usage from an unstreamed chat.completion body. A body that is not JSON, or
// that has no "usage" object, gives a Usage whose Complete is false.
func ParseJSON(body []byte) Usage {
	var doc struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage *usageBlock `json:"usage"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Usage == nil {
		return Usage{}
	}
	u := Usage{
		PromptTokens:     doc.Usage.PromptTokens,
		CachedTokens:     doc.Usage.PromptTokensDetails.CachedTokens,
		CacheWriteTokens: doc.Usage.PromptTokensDetails.CacheWriteTokens,
		CompletionTokens: doc.Usage.CompletionTokens,
		ReasoningTokens:  doc.Usage.CompletionTokensDetails.ReasoningTokens,
		ResponseModel:    doc.Model,
		Complete:         true,
	}
	for _, c := range doc.Choices {
		u.ToolCalls += len(c.Message.ToolCalls)
	}
	return u
}
