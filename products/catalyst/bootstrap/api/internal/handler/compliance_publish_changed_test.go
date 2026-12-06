package handler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// A report that changes no score writes no score to NATS KV, and a changed one
// writes each changed score once; the stream sends change frames only, no
// score frame (CMP-053). Before, every report sent the resource score of its
// subject and every rollup of the cluster again: with the rows of the
// evaluator engine (CMP-111) the compliance stream of the pre-merge install
// read 33,000 to 45,000 frames in two minutes.
func TestCompliance_ScorePutOnlyForAChangedScore(t *testing.T) {
	_, c, nats, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(map[string]compliance.Source{"flux-managed": compliance.SourceEvaluator}, 1))
	ch, unsub := c.stream.Subscribe("acme")
	defer unsub()

	// send publishes one evaluator row of the Deployment ns1/billing, waits
	// for the change frame that names the workload and returns the KV puts,
	// by key, made since the last send: the scores of that row, all put
	// before its change was noted.
	send := func(result string) map[string]int {
		t.Helper()
		publishToFactory(f, k8scache.KindComplianceEvaluator, mkSyntheticReport("flux-managed", result, "Deployment", "ns1", "billing"))
		for deadline := time.After(3 * time.Second); ; {
			select {
			case fr := <-ch:
				if fr.Event != compliance.EventChange {
					t.Fatalf("the stream sent the %s frame %s; want change frames only", fr.Event, fr.Data)
				}
				if strings.Contains(string(fr.Data), `"id":"acme/ns1/Deployment/billing"`) {
					return nats.takePuts()
				}
			case <-deadline:
				t.Fatalf("no change frame named acme/ns1/Deployment/billing within 3s of the %s row", result)
			}
		}
	}

	first := send("fail")
	if first["resource.deployment/ns1/billing"] != 1 || first["sovereign.acme"] != 1 {
		t.Fatalf("the first judgement put the scores %v, want the resource deployment/ns1/billing and the sovereign acme once each", first)
	}
	for i := range 5 {
		if got := send("fail"); len(got) != 0 {
			t.Fatalf("the unchanged row %d put the scores %v, want none", i+1, got)
		}
	}
	changed := send("pass")
	for key, n := range changed {
		if n != 1 {
			t.Errorf("the changed row put %s %d times, want once", key, n)
		}
	}
	if len(changed) != len(first) {
		t.Fatalf("the changed row put the scores %v, want one of each score it moved: %v", changed, first)
	}
	for key := range first {
		if changed[key] != 1 {
			t.Fatalf("the changed row put the scores %v, want one of %s", changed, key)
		}
	}
}

// flakyNATS fails the first fail puts, then stores each put key.
type flakyNATS struct {
	mu   sync.Mutex
	fail int
	puts []string
}

func (f *flakyNATS) Put(_ context.Context, key string, _ []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail > 0 {
		f.fail--
		return errors.New("nats: timeout")
	}
	f.puts = append(f.puts, key)
	return nil
}

// A score whose KV put failed is not counted as sent: the next publish of
// the same score puts it again, and only then is it suppressed. Before, the
// score counted as sent before the put and KV kept the stale value until the
// score changed.
func TestCompliance_FailedPutIsSentAgain(t *testing.T) {
	pub := &flakyNATS{fail: 1}
	c := NewComplianceHandler(ComplianceConfig{}, quietComplianceLogger(), nil, pub)
	v := 80
	s := Score{Scope: "sovereign", ID: "acme", Total: &v, Score: &v}
	for range 3 {
		c.publishScore(context.Background(), "acme", s)
	}
	if strings.Join(pub.puts, ",") != "sovereign.acme" {
		t.Fatalf("a put that failed, then the same score twice: puts %v, want sovereign.acme once (the retry), then none", pub.puts)
	}
}
