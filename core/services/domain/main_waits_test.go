package main

import (
	"testing"

	"github.com/openova-io/openova/core/services/shared/boot/boottest"
)

// The service comes up before its stores, and waits for them not Ready.
func TestMainWaitsForItsStores(t *testing.T) {
	boottest.MainWaits(t, main,
		"MONGODB_URI=mongodb://"+boottest.Away,
		"NATS_URL=nats://"+boottest.Away)
}
