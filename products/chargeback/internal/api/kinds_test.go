package api

import (
	"context"
	"sync"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/collector/huawei"
)

// The handler reaches a source's kind only through the collector registry,
// so the tests register the cloud kind the way the main program does: its
// own purge and rules, with its credential check answered by the test's
// fakeVerifier (the one setupAPI hands back) instead of the cloud.
type testCloudKind struct{ huawei.Plugin }

func (k *testCloudKind) Verify(ctx context.Context, src collector.Source, cred map[string]string) error {
	verifierMu.Lock()
	v := activeVerifier
	verifierMu.Unlock()
	return v.VerifyProject(ctx, src.Region, src.ProjectID, cred["accessKey"], cred["secretKey"])
}

var (
	verifierMu     sync.Mutex
	activeVerifier = &fakeVerifier{}
)

// useVerifier makes v the one the cloud kind's credential check calls.
func useVerifier(v *fakeVerifier) {
	verifierMu.Lock()
	activeVerifier = v
	verifierMu.Unlock()
}

func init() { collector.Register(&testCloudKind{}) }
