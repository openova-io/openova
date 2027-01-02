package main

import (
	"testing"

	"github.com/openova-io/openova/core/services/shared/boot/boottest"
)

// The service comes up before its stores, and waits for them not Ready.
func TestMainWaitsForItsStores(t *testing.T) {
	boottest.MainWaits(t, main,
		"NATS_URL=nats://"+boottest.Away,
		"VALKEY_ADDR="+boottest.Away)
}
