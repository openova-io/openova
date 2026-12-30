package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/model-meter/meter"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestVersionPrintsTheVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"version"}, &out, &errOut); code != 0 || out.String() != version+"\n" || errOut.Len() != 0 {
		t.Fatalf("version: code %d, out %q, err %q", code, out.String(), errOut.String())
	}
}

func TestUnknownSubcommandExits2(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"proxy"}, &out, &errOut); code != 2 || out.Len() != 0 || !strings.Contains(errOut.String(), "use serve, stub, upstream-key or version") {
		t.Fatalf("unknown: code %d, out %q, err %q", code, out.String(), errOut.String())
	}
}

func TestServeWithoutEventSourceExits1(t *testing.T) {
	t.Setenv("EVENT_SOURCE", "")
	var out, errOut bytes.Buffer
	for _, args := range [][]string{nil, {"serve"}} {
		if code := run(args, &out, &errOut); code != 1 {
			t.Fatalf("%v: code %d, want 1", args, code)
		}
	}
}

func TestStubSubcommandExits1WhenItsAddressIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	old := stubAddr
	stubAddr = ln.Addr().String()
	t.Cleanup(func() { stubAddr = old })
	var out, errOut bytes.Buffer
	if code := run([]string{"stub"}, &out, &errOut); code != 1 {
		t.Fatalf("stub on a taken address: code %d, want 1", code)
	}
}

func TestStubSubcommandAnswersAndStops(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan os.Signal, 1)
	done := make(chan int, 1)
	go func() { done <- serveStub(ln, stop) }()
	resp, err := http.Post("http://"+ln.Addr().String()+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"conformance-echo","messages":[{"role":"user","content":"up"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"content":"echo:up"`) || !strings.Contains(string(body), `"usage":`) {
		t.Fatalf("stub answered %d %s", resp.StatusCode, body)
	}
	stop <- syscall.SIGTERM
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("stub exited %d after SIGTERM, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stub did not stop after SIGTERM")
	}
}

// freeAddr returns a loopback address no listener holds.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

// get returns the status of GET url, 0 while nothing listens there.
func get(url string) int {
	resp, err := http.Get(url) //nolint:gosec,noctx // a loopback address of this test
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// On a fresh Sovereign the definition of the Organization objects arrives after the meter. Until
// then the meter runs, is alive and not ready, and its proxy is closed; it never exits, and it
// serves once the definition exists.
func TestServeWaitsForTheOrganizationDefinition(t *testing.T) {
	for name, arrives := range map[string]bool{"the definition arrives": true, "stopped while it waits": false} {
		t.Run(name, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{meter.OrganizationsResource: "OrganizationList"})
			var defined atomic.Bool
			var lists atomic.Int32
			client.PrependReactor("list", "organizations", func(k8stesting.Action) (bool, runtime.Object, error) {
				lists.Add(1)
				if defined.Load() {
					return false, nil, nil
				}
				return true, nil, errors.New("the server could not find the requested resource")
			})
			proxy, admin := freeAddr(t), freeAddr(t)
			pub := &meter.SpoolPublisher{Source: "model-gateway/t1.example.org/a", PublishTimeout: time.Second, SpoolDir: t.TempDir()}
			cfg := meter.Config{Backends: map[string]meter.Backend{"meter-stub": {Name: "stub", URL: "http://127.0.0.1:1"}}, Publisher: pub, Source: pub.Source}
			stop, done := make(chan os.Signal, 1), make(chan int, 1)
			go func() { done <- serveMeter(proxy, admin, cfg, pub, client, stop) }()

			until := func(what string, cond func() bool) {
				t.Helper()
				for end := time.Now().Add(30 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
					select {
					case code := <-done:
						t.Fatalf("the meter exited %d while the test waited: %s", code, what)
					default:
					}
					if time.Now().After(end) {
						t.Fatalf("after 30s: %s", what)
					}
				}
			}
			until("the failed list is not tried again", func() bool { return lists.Load() >= 2 })
			until("the admin listener is closed", func() bool { return get("http://"+admin+"/healthz") == http.StatusOK })
			if ready, open := get("http://"+admin+"/readyz"), get("http://"+proxy+"/"); ready != http.StatusServiceUnavailable || open != 0 {
				t.Fatalf("before the definition: readyz %d, proxy %d; want 503 and a closed proxy", ready, open)
			}
			if arrives {
				defined.Store(true)
				until("the meter is not ready", func() bool { return get("http://"+admin+"/readyz") == http.StatusOK })
				until("the proxy is closed", func() bool { return get("http://"+proxy+"/") != 0 })
			}
			stop <- syscall.SIGTERM
			select {
			case code := <-done:
				if code != 0 {
					t.Fatalf("exit code %d after SIGTERM, want 0", code)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the meter did not stop after SIGTERM")
			}
		})
	}
}
