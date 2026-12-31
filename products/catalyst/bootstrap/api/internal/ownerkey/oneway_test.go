package ownerkey

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// That something else uses a key goes one way: the answer is recorded before
// the key is, and no later answer takes it back.

const (
	js        = "application/json"
	asShared  = `,"cloudCredentialShared":true}`
	notShared = `,"cloudCredentialShared":false}`
)

func withAnswer(answer string) string { return goodBody[:len(goodBody)-1] + answer }

// TestTheAnswerIsRecordedBeforeTheKey: a fault between the two writes leaves
// the key listed, never a key without its mark.
func TestTheAnswerIsRecordedBeforeTheKey(t *testing.T) {
	for name, tc := range map[string]struct{ body, fail, only string }{
		"the key is not written":             {withAnswer(asShared), nextKey, sharedList},
		"the key is not written, no answer":  {goodBody, nextKey, sharedList},
		"the mark is not written":            {withAnswer(asShared), sharedList, ""},
		"the mark is not written, no answer": {goodBody, sharedList, ""},
	} {
		r := noticeRig(t, "shared-key", "true")
		r.store.fail = tc.fail
		w := r.put(owner, js, tc.body)
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"store-failed"`) || r.job.starts != 0 {
			t.Errorf("%s: %d %s, starts %d", name, w.Code, w.Body, r.job.starts)
		}
		if tc.only == "" && len(r.store.writes) != 0 || tc.only != "" && (len(r.store.writes) != 1 || r.store.writes[0].path != tc.only) {
			t.Errorf("%s: written %+v", name, r.store.writes)
		}
		r.noKey(t, w)
	}
}

// TestAKeyOnceSharedStaysShared: the owner enters it again and says that nothing
// else uses it. It is stored as shared and he is told.
func TestAKeyOnceSharedStaysShared(t *testing.T) {
	r := noticeRig(t, "shared-key", "true")
	r.store.held = map[string]any{"fingerprints": []any{"a", ownPrint()}}
	w := r.put(owner, js, withAnswer(notShared))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"result":"stored","staysShared":true}` {
		t.Errorf("answer %d %s", w.Code, w.Body)
	}
	if len(r.store.writes) != 1 || r.store.writes[0].path != nextKey || r.store.writes[0].data["shared"] != true {
		t.Errorf("written %+v", r.store.writes)
	}
	r.noKey(t, w)

	r = noticeRig(t, "shared-key", "true")
	r.store.held = map[string]any{"fingerprints": "a"}
	if w := r.put(owner, js, withAnswer(notShared)); w.Code < 500 || len(r.store.writes) != 0 {
		t.Errorf("a list nobody can read: %d %s, %+v", w.Code, w.Body, r.store.writes)
	}
}

// TestTheKeyOfTheBringUpIsMarked: the key of the bring-up is refused at the form
// while the status names no key yet, because the pivot's first adoption failed.
// "Something else uses it" stays said, and so it does when the comparison with
// that key fails.
func TestTheKeyOfTheBringUpIsMarked(t *testing.T) {
	body := `{"credentials":{"access_key":"` + bootID + `","secret_key":"` + bootSecret + `"}`
	for answer, writes := range map[string]int{asShared: 1, notShared: 0, "}": 0} {
		r := newRig()
		w := r.put(owner, js, body+answer)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"bootstrap-key"`) || len(r.store.writes) != writes {
			t.Errorf("%s: %d %s, %+v", answer, w.Code, w.Body, r.store.writes)
		}
		if writes == 1 && len(r.store.writes) == 1 && r.store.writes[0].path != sharedList {
			t.Errorf("written to %s", r.store.writes[0].path)
		}
		r.noKey(t, w)
	}
	r := newRig()
	r.store.fail = sharedList
	if w := r.put(owner, js, body+asShared); !strings.Contains(w.Body.String(), `"store-failed"`) {
		t.Errorf("a mark that is not stored: %d %s", w.Code, w.Body)
	}
}

// TestAKeyThatIsNotTakenIsMarked: the key in use and the old one are refused at
// the form, and "something else uses it" stays said.
func TestAKeyThatIsNotTakenIsMarked(t *testing.T) {
	for code, prints := range map[string]string{
		"is-current-key": `{"current":"` + ownPrint() + `","old":"` + oldPrint + `"}`,
		"is-old-key":     `{"current":"` + currentPrint + `","old":"` + ownPrint() + `"}`,
	} {
		for answer, writes := range map[string]int{asShared: 1, notShared: 0, "}": 0} {
			r := noticeRig(t, "shared-key", "true")
			r.status[fingerprintsKey] = prints
			w := r.put(owner, js, withAnswer(answer))
			if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), code) || len(r.store.writes) != writes {
				t.Errorf("%s %s: %d %s, %+v", code, answer, w.Code, w.Body, r.store.writes)
			}
			if writes == 1 && len(r.store.writes) == 1 && r.store.writes[0].path != sharedList {
				t.Errorf("%s: written to %s", code, r.store.writes[0].path)
			}
		}
		r := noticeRig(t, "shared-key", "true")
		r.status[fingerprintsKey], r.store.err = prints, errors.New("sealed")
		if w := r.put(owner, js, withAnswer(asShared)); !strings.Contains(w.Body.String(), "store-failed") {
			t.Errorf("%s: a mark that is not stored: %d %s", code, w.Code, w.Body)
		}
	}
}
