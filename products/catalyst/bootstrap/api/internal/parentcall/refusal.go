package parentcall

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// Refusal is what a Sovereign says about a call it refused: the field error of
// its JSON answer, or the first 4 KiB of any other answer. Never nil.
func Refusal(body io.Reader) error {
	raw, _ := io.ReadAll(io.LimitReader(body, 4<<10))
	var answer struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &answer) == nil && answer.Error != "" {
		return errors.New(answer.Error)
	}
	if text := strings.TrimSpace(string(raw)); text != "" {
		return errors.New(text)
	}
	return errors.New("the receiver gave no reason")
}
