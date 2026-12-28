package broker

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// TestReaders_AfterTheKeepingTime: from the end of the keeping time on, while
// the recording is removed and after it, every reader of a recording, the
// person's player and the review agent's text and frame tools, refuses with
// the same true sentence, and nobody is told that it does not verify. One
// second before, each still reads it.
func TestReaders_AfterTheKeepingTime(t *testing.T) {
	const says = "the recording is no longer kept for replay: its keeping time ended on 2027-11-20T15:00:00Z"
	readers := map[string]func(*testing.T, func(*rig, *watched)) (string, string){
		"the player": func(t *testing.T, edit func(*rig, *watched)) (string, string) {
			g, w := replayRig(t)
			edit(g, w)
			status, code, body, _ := g.read(t, "/api/v1/recordings/"+recUID, omar, admins, "")
			if status != http.StatusOK && status != http.StatusGone {
				t.Errorf("the status is %d", status)
			}
			return code, body
		},
		"the text tool": func(t *testing.T, edit func(*rig, *watched)) (string, string) {
			g, w, rv, _ := textRig(t, scriptA, timingA)
			edit(g, w)
			return toolCall(t, rv, "access_session_text", window(0, 600))
		},
		"the frame tool": func(t *testing.T, edit func(*rig, *watched)) (string, string) {
			g, w, rv, f := frameRig(t)
			edit(g, w)
			r := frameOf(t, rv, frameArgs("screen-0", 1))
			if !r.IsError {
				return "", ""
			}
			if len(f.asked) != 0 {
				t.Errorf("the renderer was asked for a frame: %q", f.asked)
			}
			code, _ := refusalOf(t, r)
			return code, r.Content[0].Text
		},
	}
	removed := func(g *rig, w *watched) {
		for _, k := range w.Keys() {
			w.Remove(k)
		}
		if err := recording.PutJSON(context.Background(), w.Store, recording.RemovedKey(recPrefix), recording.Removal{
			Reminder:    recording.Reminder{Prefix: recPrefix, SessionUID: recUID, ReviewerGroups: []string{admins}},
			RetainUntil: "2027-11-20T15:00:00Z", RemovedAt: "2027-11-21T14:00:30Z",
		}, keepingEnded); err != nil {
			panic(err)
		}
		g.at(keepingEnded.Add(48 * time.Hour))
	}
	unsealed := func(g *rig, w *watched) {
		w.Remove(recPrefix + recording.ManifestKey)
		w.Remove(recPrefix + recording.SignatureKey)
		if err := recording.PutJSON(context.Background(), w.Store, recording.IntentKey(recPrefix), recording.Removal{
			Reminder:    recording.Reminder{Prefix: recPrefix, SessionUID: recUID, ReviewerGroups: []string{admins}},
			RetainUntil: "2027-11-20T15:00:00Z",
		}, keepingEnded); err != nil {
			panic(err)
		}
		g.at(keepingEnded.Add(time.Minute))
	}
	for reader, read := range readers {
		for name, c := range map[string]struct {
			edit  func(*rig, *watched)
			ended bool
		}{
			"one second before the end":             {func(g *rig, _ *watched) { g.at(keepingEnded.Add(-time.Second)) }, false},
			"at the end":                            {func(g *rig, _ *watched) { g.at(keepingEnded) }, true},
			"never sealed, before the first delete": {unsealed, true},
			"after the removal":                     {removed, true},
		} {
			t.Run(reader+", "+name, func(t *testing.T) {
				code, text := read(t, c.edit)
				if c.ended && (code != "retention-ended" || !strings.Contains(text, says)) || !c.ended && code != "" {
					t.Errorf("%q: %s", code, text)
				}
			})
		}
	}
}
