package huawei

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// noAddressAnswer is the answer measured for a project whose EIP quota is in
// use (SOV-750).
const noAddressAnswer = `{"code":"VPC.0521","message":"Quota exceeded for resources: ['floatingip']"}`

// recordPauses replaces the wait between two draws and returns the pauses.
func recordPauses(t *testing.T, end func() error) *[]time.Duration {
	t.Helper()
	orig := pauseFor
	t.Cleanup(func() { pauseFor = orig })
	var pauses []time.Duration
	pauseFor = func(_ context.Context, d time.Duration) error {
		pauses = append(pauses, d)
		return end()
	}
	return &pauses
}

func noEnd() error { return nil }

// preflightOn runs the whole pre-flight, the VPC quota apart, on the fake.
func preflightOn(t *testing.T, c *natCloud) (addresses []string, msgs []string, err error) {
	t.Helper()
	serveNAT(t, c)
	origQuota := vpcQuota
	t.Cleanup(func() { vpcQuota = origQuota })
	vpcQuota = func(*Provider, context.Context, hwCreds, string) (int, int, error) { return 0, 5, nil }
	in := preflightInput(nil, 0, func(m string) { msgs = append(msgs, m) })
	in.Spec = natSpec
	res, err := New().Preflight(context.Background(), in)
	for _, i := range res.Imports {
		addresses = append(addresses, i.Address+"="+i.Label)
	}
	return addresses, msgs, err
}

// CLD-605: the cloud refuses the fourth address three times and then gives it.
// The first three are asked for once and kept, the first of all is the first
// control plane's, and the page names the cloud's answer and the next try.
func TestPreflight_WaitsForTheFourthAddressAndKeepsTheFirstThree(t *testing.T) {
	c := newNATCloud(t, "203.0.113.24", "203.0.113.25", "203.0.113.26", "203.0.113.27")
	c.refuse = func(i int) (int, string) {
		if i >= 4 && i <= 6 {
			return http.StatusConflict, noAddressAnswer
		}
		return 0, ""
	}
	pauses := recordPauses(t, noEnd)
	got, msgs, err := preflightOn(t, c)
	a, b := natSpec.Regions[0].Code, natSpec.Regions[1].Code
	want := []string{
		eipTarget{code: a, kind: "cp"}.resource() + "=203.0.113.24",
		eipTarget{code: a, kind: "nat"}.resource() + "=203.0.113.25",
		eipTarget{code: b, kind: "cp"}.resource() + "=203.0.113.26",
		eipTarget{code: b, kind: "nat"}.resource() + "=203.0.113.27",
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("imports %q, %v; want %q (progress %q)", got, err, want, msgs)
	}
	last := natPrefix + "-" + b + "-nat-preflight-1"
	if want := []string{natPrefix + "-" + a + "-cp1-preflight-1", natPrefix + "-" + a + "-nat-preflight-1", natPrefix + "-" + b + "-cp1-preflight-1",
		last, last, last, last}; !reflect.DeepEqual(c.asked, want) {
		t.Errorf("asked for %q; want %q", c.asked, want)
	}
	if len(c.released) != 0 {
		t.Errorf("released %q; want nothing", c.released)
	}
	if want := []time.Duration{90 * time.Second, 3 * time.Minute, 6 * time.Minute}; !reflect.DeepEqual(*pauses, want) {
		t.Errorf("pauses %v; want %v", *pauses, want)
	}
	waits := 0
	for _, m := range msgs {
		if strings.Contains(m, "VPC.0521") && strings.Contains(m, "the 3 chosen so far are kept") && strings.Contains(m, "the next try is at ") {
			waits++
		}
	}
	if waits != 3 {
		t.Errorf("%d lines with the cloud's answer and the next try; want 3 (progress %q)", waits, msgs)
	}
}

// CLD-605: an address that never comes ends the installation after the stated
// number of tries with the cloud's own words, and leaves no address behind.
func TestPreflight_AnAddressThatNeverComesEndsWithTheCloudsWords(t *testing.T) {
	c := newNATCloud(t, "203.0.113.24", "203.0.113.25", "203.0.113.26")
	c.refuse = func(i int) (int, string) {
		if i >= 4 {
			return http.StatusConflict, noAddressAnswer
		}
		return 0, ""
	}
	pauses := recordPauses(t, noEnd)
	got, msgs, err := preflightOn(t, c)
	if err == nil || len(got) != 0 || !strings.Contains(err.Error(), noAddressAnswer) {
		t.Fatalf("imports %q, %v; want an error with the cloud's answer (progress %q)", got, err, msgs)
	}
	if len(c.asked) != 3+provisioner.MaxTries || len(*pauses) != provisioner.MaxTries-1 {
		t.Errorf("%d requests, %d pauses; want %d and %d", len(c.asked), len(*pauses), 3+provisioner.MaxTries, provisioner.MaxTries-1)
	}
	if len(c.eips) != 1 {
		t.Errorf("%d EIPs left; want only the bastion's", len(c.eips))
	}
}

// Any other refusal ends the choice at once and, as before, not the prov.
func TestPreflight_AnotherRefusalIsNotWaitedFor(t *testing.T) {
	c := newNATCloud(t, "203.0.113.24")
	c.refuse = func(i int) (int, string) {
		return http.StatusForbidden, `{"code":"VPC.0010","message":"rules forbid this action"}`
	}
	pauses := recordPauses(t, noEnd)
	got, msgs, err := preflightOn(t, c)
	if err != nil || len(got) != 0 || len(c.asked) != 1 || len(*pauses) != 0 {
		t.Fatalf("imports %q, %v, %d requests, pauses %v; want one request and no wait", got, err, len(c.asked), *pauses)
	}
	if m := msgs[len(msgs)-1]; !strings.HasPrefix(m, "NAT EIP pre-flight failed (non-fatal") {
		t.Errorf("last line %q; want the non-fatal failure", m)
	}
}

// A refused address that the choice holds is released before the wait: it may
// be the one that fills the quota.
func TestChooseNATAddresses_ReleasesTheHeldBeforeItWaits(t *testing.T) {
	c := newNATCloud(t, "203.0.113.48", "203.0.113.24", "203.0.113.25", "203.0.113.26", "203.0.113.27")
	c.refuse = func(i int) (int, string) {
		if i == 3 {
			return http.StatusConflict, noAddressAnswer
		}
		return 0, ""
	}
	serveNAT(t, c)
	t.Setenv("CATALYST_HUAWEI_NAT_EIP_BLOCKLIST", "203.0.113.48")
	releasedAtPause := -1
	recordPauses(t, func() error {
		releasedAtPause = len(c.released)
		c.pool = c.pool[1:] // someone else takes the released address
		return nil
	})
	imports, err := chooseNATAddresses(context.Background(), natSpec, nil, nil)
	if err != nil || len(imports) != 4 || releasedAtPause != 1 {
		t.Fatalf("%d imports, %v, %d released before the wait; want 4, nil, 1", len(imports), err, releasedAtPause)
	}
	if !reflect.DeepEqual(c.released, []string{"203.0.113.48"}) || !loadPersistedBlocklist(time.Now())["203.0.113.48"] {
		t.Errorf("released %q; want only the refused address, and it recorded", c.released)
	}
}

// An installation that ends during the wait leaves no address behind.
func TestChooseNATAddresses_AnEndedWaitReleasesTheChosen(t *testing.T) {
	c := newNATCloud(t, "203.0.113.24")
	c.refuse = func(i int) (int, string) {
		if i > 1 {
			return http.StatusConflict, noAddressAnswer
		}
		return 0, ""
	}
	serveNAT(t, c)
	recordPauses(t, func() error { return context.Canceled })
	_, err := chooseNATAddresses(context.Background(), natSpec, nil, nil)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "VPC.0521") {
		t.Fatalf("error %v; want the ended wait and the cloud's answer", err)
	}
	if len(c.eips) != 1 {
		t.Errorf("%d EIPs left; want only the bastion's", len(c.eips))
	}
}
