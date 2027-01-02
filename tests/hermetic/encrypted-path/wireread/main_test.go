package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

var podA, podB, node = [4]byte{10, 42, 1, 7}, [4]byte{10, 42, 2, 9}, [4]byte{172, 31, 121, 11}

// frame is an Ethernet frame with an IPv4 packet.
func frame(proto byte, src, dst [4]byte, payload string) []byte {
	f := make([]byte, 34)
	f[12], f[14], f[23] = 0x08, 0x45, proto
	copy(f[26:], src[:])
	copy(f[30:], dst[:])
	return append(f, payload...)
}

func TestEveryFrameIsCountedForWhatItShows(t *testing.T) {
	arp := make([]byte, 42)
	arp[12], arp[13] = 0x08, 0x06
	for name, c := range map[string]struct {
		frame []byte
		want  counts
	}{
		"ESP between the machines":               {frame(50, node, podB, "\x00\x01sealed"), counts{esp: 1}},
		"TCP of the Pods with the text":          {frame(6, podA, podB, "xx"+text+"yy"), counts{readable: 1}},
		"the text inside another packet":         {frame(17, node, node, "outer header"+text), counts{readable: 1}},
		"the text in a packet that says ESP":     {frame(50, node, node, text), counts{readable: 1}},
		"a bare TCP answer between the Pods":     {frame(6, podB, podA, ""), counts{inner: 1}},
		"ESP with the Pods' addresses outside":   {frame(50, podA, podB, "sealed"), counts{inner: 1}},
		"traffic of the machines":                {frame(6, node, node, "tls"), counts{other: 1}},
		"traffic of one of the Pods with a node": {frame(6, node, podA, "probe"), counts{other: 1}},
		"ARP":                                    {arp, counts{other: 1}},
		"a cut frame":                            {[]byte{1, 2, 3}, counts{other: 1}},
	} {
		var got counts
		got.count(c.frame, podA, podB)
		if got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
	if got, want := (counts{1, 2, 3, 4}).line(5), "capture readable=1 inner=2 esp=3 other=4 lost=5"; got != want {
		t.Errorf("the line is %q, want %q", got, want)
	}
}

func TestFetchWantsTheWholeBody(t *testing.T) {
	answer := body
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(answer) }))
	defer srv.Close()
	if err := fetch(srv.URL); err != nil {
		t.Errorf("the whole body: %v", err)
	}
	answer = slices.Clone(body[:bodySize-1])
	if fetch(srv.URL) == nil {
		t.Error("a short body counts as an answer")
	}
	srv.Close()
	if fetch(srv.URL) == nil {
		t.Error("no server counts as an answer")
	}
}

func TestWrongArgumentsAreRefused(t *testing.T) {
	for _, args := range [][]string{nil, {"capture", "lo", "1"}, {"capture", "lo", "0", "10.0.0.1", "10.0.0.2"}, {"capture", "lo", "1", "x", "10.0.0.2"}, {"capture", "no-such-device", "1", "10.0.0.1", "10.0.0.2"}} {
		if run(args) == nil {
			t.Errorf("%q is taken", args)
		}
	}
}
