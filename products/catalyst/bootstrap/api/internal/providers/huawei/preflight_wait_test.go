package huawei

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// noAddressAnswer is the answer measured for a project whose EIP quota is in
// use (SOV-750).
const noAddressAnswer = `{"code":"VPC.0521","message":"Quota exceeded for resources: ['floatingip']"}`

// soldOutAnswer is the cloud's answer when its address pool is empty.
const soldOutAnswer = `{"code":"VPC.0532","message":"The EIP pool has been sold out and no more ip addresses can be allocated."}`

// unknownAnswer reads like the two above and is neither.
const unknownAnswer = `{"code":"VPC.0599","message":"no public address is left"}`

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
	return preflightAgain(t, context.Background())
}

// preflightAgain runs the pre-flight under ctx on the fake already served: a
// second try of the same installation, with the same learned blocklist.
func preflightAgain(t *testing.T, ctx context.Context) (addresses []string, msgs []string, err error) {
	t.Helper()
	origQuota := vpcQuota
	t.Cleanup(func() { vpcQuota = origQuota })
	vpcQuota = func(*Provider, context.Context, hwCreds, string) (int, int, error) { return 0, 5, nil }
	roomForAll(t)
	in := preflightInput(nil, 0, func(m string) { msgs = append(msgs, m) })
	in.Spec = natSpec
	res, err := New().Preflight(ctx, in)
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
// number of tries with the cloud's own words. CLD-608: the three it has stay
// with it, and a second try goes on with them.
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
	if len(c.eips) != 4 || len(c.released) != 0 {
		t.Errorf("%d EIPs left, released %q; want the bastion's and the three chosen", len(c.eips), c.released)
	}
	c.refuse, c.pool = nil, []string{"203.0.113.27"}
	got, msgs, err = preflightAgain(t, context.Background())
	if err != nil || len(got) != 4 || len(c.eips) != 5 || len(c.released) != 0 {
		t.Errorf("second try: imports %q, %v, %d EIPs, released %q; want the three and one new (progress %q)", got, err, len(c.eips), c.released, msgs)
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

// CLD-605: the cloud's sold-out answer is waited for whatever status carries
// it: the same address is asked for again and none of the chosen is released.
func TestPreflight_WaitsWhileThePoolIsSoldOut(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			c := newNATCloud(t, "203.0.113.24", "203.0.113.25", "203.0.113.26", "203.0.113.27")
			c.refuse = func(i int) (int, string) {
				if i >= 4 && i <= 6 {
					return status, soldOutAnswer
				}
				return 0, ""
			}
			pauses := recordPauses(t, noEnd)
			got, msgs, err := preflightOn(t, c)
			if err != nil || len(got) != 4 || len(c.asked) != 7 || len(*pauses) != 3 || len(c.released) != 0 {
				t.Errorf("%d imports, %v, %d requests, pauses %v, released %q; want 4, nil, 7, three, none (progress %q)",
					len(got), err, len(c.asked), *pauses, c.released, msgs)
			}
			if text := strings.Join(msgs, "\n"); strings.Count(text, "VPC.0532") != 3 {
				t.Errorf("the progress names the cloud's answer other than three times: %q", msgs)
			}
		})
	}
}

// An answer that is neither of the two known ones is not waited for, however it
// reads: the choice ends at once and the page shows the cloud's own words.
func TestPreflight_AnUnknownAnswerIsShownAndNotWaitedFor(t *testing.T) {
	c := newNATCloud(t, "203.0.113.24")
	c.refuse = func(i int) (int, string) { return http.StatusConflict, unknownAnswer }
	pauses := recordPauses(t, noEnd)
	got, msgs, err := preflightOn(t, c)
	if err != nil || len(got) != 0 || len(c.asked) != 1 || len(*pauses) != 0 {
		t.Fatalf("imports %q, %v, %d requests, pauses %v; want one request and no wait", got, err, len(c.asked), *pauses)
	}
	if m := msgs[len(msgs)-1]; !strings.HasPrefix(m, "NAT EIP pre-flight failed (non-fatal") || !strings.Contains(m, unknownAnswer) {
		t.Errorf("last line %q; want the failure with the cloud's words", m)
	}
}

// CLD-605: an address of anyone else is neither chosen nor released, also when
// its name begins as this installation's does up to the id or the region.
func TestPreflight_AForeignAddressIsLeftAlone(t *testing.T) {
	region := natSpec.Regions[0].Code
	foreign := map[string]string{
		"f1": "someone-elses-bw",
		"f2": natPrefix[:len(natPrefix)-8] + "deadbeef-" + region + "-cp1-preflight-1", // another installation of the platform
		"f3": natPrefix + "-" + region + "x-cp1-preflight-1",                           // a region whose code goes on
		"f4": "x" + natPrefix + "-" + region + "-cp1-preflight-1",
	}
	for _, never := range []bool{false, true} { // the fourth address comes, or never
		c := newNATCloud(t, "203.0.113.24", "203.0.113.25", "203.0.113.26", "203.0.113.27")
		for id, name := range foreign {
			c.eips[id] = rawPublicIP{ID: id, Address: "198.51.100." + id[1:], Status: "DOWN", BandwidthName: name}
			c.order = append(c.order, id)
		}
		c.refuse = func(i int) (int, string) {
			if i >= 4 && (never || i < 6) {
				return http.StatusBadRequest, soldOutAnswer
			}
			return 0, ""
		}
		recordPauses(t, noEnd)
		got, _, err := preflightOn(t, c)
		if (err != nil) != never {
			t.Fatalf("never=%v: imports %q, %v", never, got, err)
		}
		if text := strings.Join(got, "\n"); strings.Contains(text, "198.51.100.") {
			t.Errorf("never=%v: a foreign address was chosen: %q", never, got)
		}
		for id := range foreign {
			if _, ok := c.eips[id]; !ok {
				t.Errorf("never=%v: %s (%s) was released", never, id, foreign[id])
			}
		}
		if _, ok := c.eips["eip-bastion"]; !ok {
			t.Errorf("never=%v: the bastion's address was released", never)
		}
	}
}

// CLD-605: a run that ends during the wait asks for nothing more, releases what
// it chose and does not go on to OpenTofu, also when the pause itself ended in
// time.
func TestPreflight_ARunThatEndedAsksForNothingMore(t *testing.T) {
	c := newNATCloud(t, "203.0.113.24", "203.0.113.25", "203.0.113.26", "203.0.113.27")
	c.refuse = func(i int) (int, string) {
		if i == 4 {
			return http.StatusBadRequest, soldOutAnswer
		}
		return 0, ""
	}
	serveNAT(t, c)
	origQuota := vpcQuota
	t.Cleanup(func() { vpcQuota = origQuota })
	vpcQuota = func(*Provider, context.Context, hwCreds, string) (int, int, error) { return 0, 5, nil }
	roomForAll(t)
	run, end := context.WithCancel(context.Background())
	defer end()
	recordPauses(t, func() error { end(); return nil })
	in := preflightInput(nil, 0, func(string) {})
	in.Spec = natSpec
	res, err := New().Preflight(run, in)
	if !errors.Is(err, context.Canceled) || len(res.Imports) != 0 {
		t.Fatalf("imports %v, %v; want the ended run", res.Imports, err)
	}
	if len(c.asked) != 4 || len(c.released) != 3 || len(c.eips) != 1 {
		t.Errorf("%d requests, released %q, %d EIPs left; want 4, the three chosen and the bastion's", len(c.asked), c.released, len(c.eips))
	}
}

// soldOutFrom refuses every request from number i on with the sold-out answer.
func soldOutFrom(i int) func(int) (int, string) {
	return func(n int) (int, string) {
		if n >= i {
			return http.StatusConflict, soldOutAnswer
		}
		return 0, ""
	}
}

// CLD-608: while the cloud's pool is empty a refused address stays with the
// installation, through the wait and through a wait that ends without one. The
// second try holds it from the start, imports it nowhere, gives the next EIP a
// number of its own, and releases it once every EIP has a better one.
func TestPreflight_AnEmptyPoolKeepsTheRefusedAddressForTheSecondTry(t *testing.T) {
	const bad = "203.0.113.48"
	c := newNATCloud(t, bad, "203.0.113.24")
	c.refuse = soldOutFrom(3)
	serveNAT(t, c)
	t.Setenv("CATALYST_HUAWEI_NAT_EIP_BLOCKLIST", bad)
	recordPauses(t, func() error {
		if len(c.released) != 0 {
			t.Errorf("released %q during the wait; want nothing", c.released)
		}
		return nil
	})
	got, msgs, err := preflightAgain(t, context.Background())
	if err == nil || len(got) != 0 || len(c.released) != 0 || len(c.eips) != 3 {
		t.Fatalf("imports %q, %v, released %q, %d EIPs; want the cloud's answer and both addresses kept", got, err, c.released, len(c.eips))
	}
	if last := msgs[len(msgs)-1]; !strings.Contains(last, "the 2 public addresses this installation holds stay with it") {
		t.Errorf("last line %q does not say what stays", last)
	}

	// The list knows the address by what the first try learned.
	t.Setenv("CATALYST_HUAWEI_NAT_EIP_BLOCKLIST", "")
	c.refuse, c.asked = nil, nil
	c.pool = []string{"203.0.113.25", "203.0.113.26", "203.0.113.27"}
	got, msgs, err = preflightAgain(t, context.Background())
	if err != nil || len(got) != 4 || strings.Contains(strings.Join(got, " "), bad) {
		t.Fatalf("second try: imports %q, %v; want four and not %s (progress %q)", got, err, bad, msgs)
	}
	if !reflect.DeepEqual(c.released, []string{bad}) || len(c.eips) != 5 {
		t.Errorf("second try: released %q, %d EIPs left; want the refused one alone released", c.released, len(c.eips))
	}
	for _, name := range c.asked {
		if name == natPrefix+"-"+natSpec.Regions[0].Code+"-cp1-preflight-1" {
			t.Errorf("a new EIP was asked for under the name of the one held: %q", c.asked)
		}
	}
}

// The second try finds the pool still empty: the leftover that must not be used
// again is neither used nor released.
func TestPreflight_ALeftoverOnTheListIsKeptWhileThePoolIsEmpty(t *testing.T) {
	const bad = "203.0.113.48"
	c := newNATCloud(t)
	name := natPrefix + "-" + natSpec.Regions[0].Code + "-cp1-preflight-1"
	c.eips["left"] = rawPublicIP{ID: "left", Address: bad, Status: "DOWN", BandwidthName: name}
	c.order = append(c.order, "left")
	c.refuse = soldOutFrom(1)
	recordPauses(t, noEnd)
	serveNAT(t, c)
	t.Setenv("CATALYST_HUAWEI_NAT_EIP_BLOCKLIST", bad)
	got, _, err := preflightAgain(t, context.Background())
	if err == nil || len(got) != 0 || len(c.released) != 0 || len(c.eips) != 2 {
		t.Errorf("imports %q, %v, released %q, %d EIPs; want the leftover kept and unused", got, err, c.released, len(c.eips))
	}
	// A failure that is no want of an address leaves it where it was too.
	c.asked, c.pool = nil, []string{"203.0.113.24"}
	c.refuse = func(i int) (int, string) {
		if i >= 2 {
			return http.StatusForbidden, `{"code":"VPC.0010"}`
		}
		return 0, ""
	}
	got, _, err = preflightAgain(t, context.Background())
	if err != nil || len(got) != 0 || !reflect.DeepEqual(c.released, []string{"203.0.113.24"}) {
		t.Errorf("imports %q, %v, released %q; want what this try drew released and the leftover kept", got, err, c.released)
	}
}

// Another failure after the pool was empty gives nothing back to the pool:
// OpenTofu goes on with the chosen ones.
func TestPreflight_AFailureAfterAnEmptyPoolKeepsTheChosen(t *testing.T) {
	c := newNATCloud(t, "203.0.113.24")
	c.refuse = func(i int) (int, string) {
		switch i {
		case 1:
			return 0, ""
		case 2:
			return http.StatusConflict, soldOutAnswer
		}
		return http.StatusForbidden, `{"code":"VPC.0010"}`
	}
	recordPauses(t, noEnd)
	got, msgs, err := preflightOn(t, c)
	if err != nil || len(got) != 1 || len(c.released) != 0 {
		t.Errorf("imports %q, %v, released %q; want the one chosen (progress %q)", got, err, c.released, msgs)
	}
}

// A run with a budget of nothing asks once and keeps what it has; a run whose
// time ends during the wait keeps it too, where a wipe's end releases it
// (TestPreflight_ARunThatEndedAsksForNothingMore).
func TestPreflight_ARunOutOfTimeKeepsItsAddresses(t *testing.T) {
	now := time.Now()
	short, cancel := context.WithDeadline(context.Background(), now.Add(2*time.Minute))
	defer cancel()
	c := newNATCloud(t, "203.0.113.24")
	c.refuse = soldOutFrom(2)
	pauses := recordPauses(t, noEnd)
	serveNAT(t, c)
	got, _, err := preflightAgain(t, provisioner.WithWaitBudget(short, now))
	if err == nil || !strings.Contains(err.Error(), "VPC.0532") || len(got) != 0 || len(*pauses) != 0 || len(c.asked) != 2 || len(c.eips) != 2 || len(c.released) != 0 {
		t.Errorf("no budget: imports %q, %v, pauses %v, %d requests, %d EIPs, released %q; want the cloud's words at once and the one kept", got, err, *pauses, len(c.asked), len(c.eips), c.released)
	}

	c = newNATCloud(t, "203.0.113.24")
	c.refuse = soldOutFrom(2)
	serveNAT(t, c)
	recordPauses(t, func() error { return context.DeadlineExceeded })
	_, _, err = preflightAgain(t, context.Background())
	if !errors.Is(err, context.DeadlineExceeded) || len(c.eips) != 2 || len(c.released) != 0 {
		t.Errorf("the time ended: %v, %d EIPs, released %q; want the one kept", err, len(c.eips), c.released)
	}
}
