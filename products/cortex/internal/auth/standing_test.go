package auth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// TestTwoPersonsAtOnce: calls for two persons that overlap get each its own answer; the one who
// lost the role never gets the other's.
func TestTwoPersonsAtOnce(t *testing.T) {
	const calls = 20
	var here sync.WaitGroup
	here.Add(calls)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		here.Done()
		here.Wait() // no answer before every call has asked
		if r.Header.Get("Authorization") != "Bearer admin" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, `{"stands":true}`)
	}))
	defer api.Close()
	standing, err := URLStanding(api.Client(), api.URL+"/jwks.json")
	if err != nil {
		t.Fatal(err)
	}
	var done sync.WaitGroup
	for i := range calls {
		token := "admin"
		if i%2 == 1 {
			token = "lowered"
		}
		done.Go(func() {
			if err := standing(context.Background(), token); (err == nil) != (token == "admin") {
				t.Errorf("%s: %v", token, err)
			}
		})
	}
	done.Wait()
}
