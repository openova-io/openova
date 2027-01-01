package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"
)

// On a real store: a count has its end from its first request on, more requests
// do not prolong it, and a count that was left without an end gets one. The
// stand-in of the other tests keeps no time.
func TestACountHasItsEndFromTheFirstRequest(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR names no Valkey (with-valkey go test ./...)")
	}
	client, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{addr}, DisableCache: true, ForceSingleClient: true})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, key := context.Background(), fmt.Sprintf("rl:test:%d", time.Now().UnixNano())
	rl := NewRateLimiter(client, 1, 1, 1, nil)
	step := func(seconds int, wantCount int64, most time.Duration) {
		t.Helper()
		n, err := rl.count(ctx, key, seconds)
		if err != nil || n != wantCount {
			t.Fatalf("count %d, %v, want %d", n, err, wantCount)
		}
		ms, err := client.Do(ctx, client.B().Pttl().Key(key).Build()).AsInt64()
		if err != nil || ms <= 0 || time.Duration(ms)*time.Millisecond > most {
			t.Fatalf("the count lives %d ms, %v, want at most %v", ms, err, most)
		}
	}
	step(1, 1, time.Second)
	step(60, 2, time.Second)
	time.Sleep(1100 * time.Millisecond)
	step(60, 1, time.Minute)
	if err := client.Do(ctx, client.B().Persist().Key(key).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	step(60, 2, time.Minute)
}
