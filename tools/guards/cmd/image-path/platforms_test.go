package main

import (
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// TestEveryPlatform: a first-party index whose arm64 half has a layer its amd64
// half does not have. What only the arm64 half lacks is found and named by the
// probe, by origin-has and by origin-copy.
func TestEveryPlatform(t *testing.T) {
	const user, pw, name = "robot$openova-warmup", "pw", "openova-io/openova/"
	both := map[string]bool{name + "whole": true, name + "no-arm": true, name + "arm-layer": true}
	ghcr := httptest.NewServer(newStub(stubOptions{indexed: both}))
	t.Cleanup(ghcr.Close)
	st, base, mirrors := originStub(t, stubOptions{user: user, password: pw, indexed: both, fillAfter: time.Millisecond,
		noArm: map[string]bool{name + "no-arm": true}, noArmLayer: map[string]bool{name + "arm-layer": true}})
	layer := stubArm[:19]

	walk := func(image string) (int, string) {
		return runWith(t, probeEnv(mirrors, user, pw), "ghcr.io/"+name+image+":1\n", "probe", "-fill-wait", "100ms", "-fill-every", "10ms")
	}
	rc, out := walk("whole")
	want(t, "probe: both halves are there", rc, 0, out, `(?m)^PASS .* child=sha256:[0-9a-f]{12} blobs=2 linux/arm64 child=sha256:[0-9a-f]{12} blobs=3$`)
	rc, out = walk("no-arm")
	want(t, "probe: the arm64 half is absent", rc, 1, out, `(?m)^FAIL .* MISSING AT THE ORIGIN .* its linux/arm64 child sha256:[0-9a-f]{12} is absent: publish it again\]$`)
	rc, out = walk("arm-layer")
	want(t, "probe: a layer only arm64 has is absent", rc, 1, out, `(?m)^FAIL .* MISSING AT THE ORIGIN .* \(linux/arm64\) \[1 of 3 blobs of the hosted project are absent, first `+layer+`: publish it again\]$`)

	env := map[string]string{"ORIGIN_USER": user, "ORIGIN_TOKEN": pw, "GHCR_USER": "", "GHCR_TOKEN": ""}
	has := func(image string) (int, string) {
		return runWith(t, env, "ghcr.io/"+name+image+":1\n", "origin-has", "-origin", base, "-ghcr", ghcr.URL)
	}
	rc, out = has("whole")
	want(t, "origin-has: both halves are there", rc, 0, out, `(?m)^ORIGIN-HAS PASS 1 `)
	if _, log := st.record(); !slices.Contains(log, "GET /v2/"+name+"whole/blobs/"+stubArm) {
		t.Error("origin-has did not read the layer only arm64 has")
	}
	rc, out = has("no-arm")
	want(t, "origin-has: the arm64 half is absent", rc, 1, out, `(?m)^MISSING AT THE ORIGIN .* is an index whose linux/arm64 child sha256:[0-9a-f]+ is absent: publish it again$`)
	rc, out = has("arm-layer")
	want(t, "origin-has: a layer only arm64 has is absent", rc, 1, out, `(?m)^MISSING AT THE ORIGIN .* but not 1 of its 3 blobs, first layer `+layer+` of its linux/arm64 image: copy it again$`)

	fakeSkopeo(t, "exit 0")
	rc, out = runWith(t, env, "ghcr.io/"+name+"arm-layer:1\n", "origin-copy", "-origin", base, "-ghcr", ghcr.URL)
	want(t, "origin-copy: the layer only arm64 has is sent", rc, 0, out, `(?m)^COPIED .* \(1 blob\(s\) sent again\)$`)
	rc, out = has("arm-layer")
	want(t, "  and then it is there", rc, 0, out, `(?m)^ORIGIN-HAS PASS 1 `)
}
