package rotation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func stage(name string, calls *[]string, err error) Func {
	return func(context.Context) (string, error) {
		*calls = append(*calls, name)
		return name + " ok", err
	}
}

func TestRevokeOnlyAfterVerifyNew(t *testing.T) {
	t.Run("revoke-old without verify-new is refused before it runs", func(t *testing.T) {
		var calls []string
		_, err := Run(context.Background(), map[Stage]Func{
			RevokeOld:     stage("revoke-old", &calls, nil),
			VerifyOldDead: stage("verify-old-dead", &calls, nil),
		})
		if !errors.Is(err, ErrNotVerified) {
			t.Fatalf("error = %v, want ErrNotVerified", err)
		}
		if len(calls) != 0 {
			t.Fatalf("stages that ran = %v, want none", calls)
		}
	})
	t.Run("a failed verify-new stops before revoke-old", func(t *testing.T) {
		var calls []string
		_, err := Run(context.Background(), map[Stage]Func{
			VerifyNew:     stage("verify-new", &calls, errors.New("the plan failed")),
			RevokeOld:     stage("revoke-old", &calls, nil),
			VerifyOldDead: stage("verify-old-dead", &calls, nil),
		})
		if err == nil || !strings.Contains(err.Error(), "verify-new: the plan failed") {
			t.Fatalf("error = %v, want the verify-new failure", err)
		}
		if strings.Join(calls, ",") != "verify-new" {
			t.Fatalf("stages that ran = %v, want only verify-new", calls)
		}
	})
	t.Run("a verified run revokes then checks the old key is dead, in order", func(t *testing.T) {
		var calls []string
		ev, err := Run(context.Background(), map[Stage]Func{
			VerifyOldDead: stage("verify-old-dead", &calls, nil),
			RevokeOld:     stage("revoke-old", &calls, nil),
			VerifyNew:     stage("verify-new", &calls, nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(calls, ","); got != "verify-new,revoke-old,verify-old-dead" {
			t.Fatalf("order = %s", got)
		}
		if len(ev) != 3 || !strings.HasPrefix(ev[1], "revoke-old: ") {
			t.Fatalf("evidence = %v", ev)
		}
	})
	t.Run("an old key still valid fails the run", func(t *testing.T) {
		var calls []string
		_, err := Run(context.Background(), map[Stage]Func{
			VerifyNew:     stage("verify-new", &calls, nil),
			RevokeOld:     stage("revoke-old", &calls, nil),
			VerifyOldDead: stage("verify-old-dead", &calls, ErrOldCredentialStillValid),
		})
		if !errors.Is(err, ErrOldCredentialStillValid) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("an unknown stage is refused", func(t *testing.T) {
		var calls []string
		if _, err := Run(context.Background(), map[Stage]Func{"rotate": stage("rotate", &calls, nil)}); err == nil {
			t.Fatal("an unknown stage was accepted")
		}
	})
}

type fakeClock struct {
	now    time.Time
	sleeps int
	tick   func(n int)
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.sleeps++
	c.now = c.now.Add(d)
	if c.tick != nil {
		c.tick(c.sleeps)
	}
	return nil
}

func TestPropagateWaitsForEveryConsumer(t *testing.T) {
	newKey, oldKey := "new-access-key", "old-access-key"
	fp := Fingerprint(newKey)
	api := oldKey
	consumers := []Consumer{
		MountedFile{Pod: "crossplane-provider", Path: "/creds/key", Read: func(context.Context) (string, error) { return newKey, nil }},
		MountedFile{Pod: "catalyst-api", Path: "/creds/key", Read: func(context.Context) (string, error) { return api, nil }},
		SyncedSecret{Namespace: "kube-system", Secret: "cloud-driver", Key: "key", Read: func(context.Context) (string, error) { return newKey + "\n", nil }},
	}
	t.Run("returns once the last consumer carries the key", func(t *testing.T) {
		api = oldKey
		clock := &fakeClock{now: time.Unix(0, 0), tick: func(n int) {
			if n == 3 {
				api = newKey
			}
		}}
		ev, err := Wait(context.Background(), consumers, fp, clock, 10*time.Second, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if clock.sleeps != 3 || !strings.Contains(ev, "all 3 consumers") {
			t.Fatalf("sleeps = %d, evidence = %q", clock.sleeps, ev)
		}
	})
	t.Run("names the lagging consumer at the deadline and never a value", func(t *testing.T) {
		api = oldKey
		clock := &fakeClock{now: time.Unix(0, 0)}
		_, err := Wait(context.Background(), consumers, fp, clock, 10*time.Second, time.Minute)
		if err == nil {
			t.Fatal("the wait passed with a consumer on the old key")
		}
		msg := err.Error()
		if !strings.Contains(msg, "file /creds/key of catalyst-api") || strings.Contains(msg, "crossplane-provider") {
			t.Fatalf("error = %q, want only the API's file named", msg)
		}
		if strings.Contains(msg, oldKey) || strings.Contains(msg, newKey) {
			t.Fatalf("error carries a key: %q", msg)
		}
	})
	t.Run("a read error keeps the consumer lagging", func(t *testing.T) {
		clock := &fakeClock{now: time.Unix(0, 0)}
		bad := []Consumer{SyncedSecret{Namespace: "ns", Secret: "s", Key: "k", Read: func(context.Context) (string, error) { return "", errors.New("forbidden") }}}
		_, err := Wait(context.Background(), bad, fp, clock, time.Second, 3*time.Second)
		if err == nil || !strings.Contains(err.Error(), "forbidden") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("a context that ends first still names the lagging consumer", func(t *testing.T) {
		api = oldKey
		ctx, cancel := context.WithCancel(context.Background())
		clock := &fakeClock{now: time.Unix(0, 0), tick: func(int) { cancel() }}
		_, err := Wait(ctx, consumers, fp, clock, 10*time.Second, time.Hour)
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "1 of 3 consumers do not carry the new key: file /creds/key of catalyst-api (holds another key)") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("a consumer that reports a refusal ends the wait at once", func(t *testing.T) {
		clock := &fakeClock{now: time.Unix(0, 0)}
		refused := []Consumer{SyncedSecret{Namespace: "ns", Secret: "s", Key: "k", Read: func(context.Context) (string, error) {
			return "", fmt.Errorf("%w: the driver says HTTP 401", ErrRefused)
		}}}
		_, err := Wait(context.Background(), refused, fp, clock, time.Second, time.Hour)
		if !errors.Is(err, ErrRefused) || clock.sleeps != 0 || !strings.Contains(err.Error(), "Secret ns/s key k: ") {
			t.Fatalf("error = %v after %d sleeps", err, clock.sleeps)
		}
	})
	t.Run("no consumer is a failure", func(t *testing.T) {
		if _, err := Wait(context.Background(), nil, fp, &fakeClock{}, time.Second, time.Second); err == nil {
			t.Fatal("a key no one reads passed propagate")
		}
	})
}
