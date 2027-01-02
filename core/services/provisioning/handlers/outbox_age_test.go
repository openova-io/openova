package handlers

// outbox_age_test.go: the age of the oldest waiting event, and the alert on it.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

const answerRules = "../../../../clusters/_template/sovereign-region/observability/provisioning-outbox.yaml"

// alertOnAge is the series and the age in seconds of the platform's alert.
func alertOnAge(t *testing.T) (series string, seconds float64) {
	t.Helper()
	data, err := os.ReadFile(answerRules)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`"alert": "ProvisioningAnswerStandsStill",\s*"expr": "max by \(namespace\) \((\w+)\) > ([0-9]+)"`).FindSubmatch(data)
	if m == nil {
		t.Fatalf("%s compares no age", answerRules)
	}
	seconds, err = strconv.ParseFloat(string(m[2]), 64)
	if err != nil {
		t.Fatal(err)
	}
	return string(m[1]), seconds
}

// toldAge is what the collector reads.
func toldAge(t *testing.T, h *Handler, series string) float64 {
	t.Helper()
	w := httptest.NewRecorder()
	h.Metrics(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("answered %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	if body := w.Body.String(); strings.Contains(body, "org-a") || strings.Contains(body, "{") {
		t.Errorf("the answer names more than the age: %s", body)
	}
	m := regexp.MustCompile(`(?m)^` + series + ` ([0-9.]+)$`).FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatalf("no series %s in %s", series, w.Body)
	}
	age, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		t.Fatal(err)
	}
	return age
}

// An event is held back until the alert stands, and leaves.
func TestAge_AnEventHeldBackRaisesTheAlert(t *testing.T) {
	series, threshold := alertOnAge(t)
	s, db := documentStore(t)
	b := &broker{refuse: all}
	h := &Handler{Store: s, Jobs: s, Provisions: s, Producer: b}
	if age := toldAge(t, h, series); age != 0 {
		t.Errorf("an empty outbox tells %v s", age)
	}
	ctx := context.Background()
	if err := h.publishEvent(ctx, "provision.app_ready", "org-a", map[string]string{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if age := toldAge(t, h, series); age <= 0 || age >= threshold {
		t.Errorf("just refused: %v s, want more than 0 and less than %v", age, threshold)
	}
	old := bson.D{{Key: "$set", Value: bson.D{{Key: "created_at", Value: time.Now().Add(-6 * time.Minute)}}}}
	if _, err := db.Collection("outgoing_events").UpdateMany(ctx, bson.D{}, old); err != nil {
		t.Fatal(err)
	}
	if err := h.publishEvent(ctx, "provision.app_removed", "org-b", map[string]string{}); err != nil { // a younger one
		t.Fatal(err)
	}
	if age := toldAge(t, h, series); age <= threshold {
		t.Errorf("after six minutes: %v s, want more than %v", age, threshold)
	}
	b.set(nil)
	h.sendWaiting(ctx)
	if age := toldAge(t, h, series); age != 0 {
		t.Errorf("after every event left: %v s, want 0", age)
	}
}

type blindStore struct {
	outboxStore
	blind bool
}

func (b *blindStore) OldestWaiting(ctx context.Context) (time.Time, error) {
	if b.blind {
		return time.Time{}, errors.New("the store does not answer")
	}
	return b.outboxStore.OldestWaiting(ctx)
}

// A store that does not answer lets nothing leave: the alert comes too.
func TestAge_GrowsWhileTheStoreDoesNotAnswer(t *testing.T) {
	series, threshold := alertOnAge(t)
	rows := &blindStore{outboxStore: &memOutbox{}, blind: true}
	h := &Handler{Outbox: rows}
	if age := toldAge(t, h, series); age >= threshold {
		t.Errorf("the first question tells %v s", age)
	}
	h.oldest.readAt = h.oldest.readAt.Add(-6 * time.Minute)
	if age := toldAge(t, h, series); age <= threshold {
		t.Errorf("after six minutes without an answer: %v s, want more than %v", age, threshold)
	}
	rows.blind = false
	if age := toldAge(t, h, series); age != 0 {
		t.Errorf("the store answers again: %v s, want 0", age)
	}
}
