package main

import (
	"strings"
	"testing"
)

// SEC-330 — the controller reads the store's listener stage the catalyst
// chart gives it (OPENBAO_LISTENER_STAGE) into the Config every Application's
// release is rendered from.
func TestLoadConfigReadsTheListenerStage(t *testing.T) {
	t.Setenv("OPENBAO_LISTENER_STAGE", "both-clients-tls")
	if got := loadConfigFromEnv().OpenBaoListenerStage; got != "both-clients-tls" {
		t.Errorf("OpenBaoListenerStage = %q, want both-clients-tls", got)
	}
}

// SEC-330 — no silent default: a start without the stage fails and names the
// missing value, an unknown stage fails, and each known stage starts.
func TestStartRefusesWithoutAKnownListenerStage(t *testing.T) {
	t.Setenv("OPENBAO_LISTENER_STAGE", "")
	err := checkListenerStage(loadConfigFromEnv().OpenBaoListenerStage)
	if err == nil || !strings.Contains(err.Error(), "OPENBAO_LISTENER_STAGE") {
		t.Errorf("start without the stage: err = %v, want a refusal naming OPENBAO_LISTENER_STAGE", err)
	}
	if err := checkListenerStage("plain"); err == nil {
		t.Error("start with the unknown stage \"plain\": no error, want a refusal")
	}
	for _, stage := range []string{"both-clients-plain", "both-clients-tls", "tls"} {
		if err := checkListenerStage(stage); err != nil {
			t.Errorf("start with the stage %q: %v, want it to start", stage, err)
		}
	}
}
