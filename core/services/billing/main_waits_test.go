package main

import (
	"testing"

	"github.com/openova-io/openova/core/services/shared/boot/boottest"
)

// The service comes up before its stores, and waits for them not Ready.
func TestMainWaitsForItsStores(t *testing.T) {
	boottest.MainWaits(t, main,
		"DATABASE_URL=postgres://u:p@"+boottest.Away+"/billing?sslmode=disable",
		"NATS_URL=nats://"+boottest.Away)
}
