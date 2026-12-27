package iacbootstrap

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestRegistrarStore_RoundTrip(t *testing.T) {
	bao, srv := newFakeBao(t)
	store := &RegistrarStore{bao: newTestStore(t, srv.URL, Role)}
	ctx := context.Background()

	if v, err := store.Version(ctx, "acme"); err != nil || v != "" {
		t.Fatalf("Version of an empty store: %q %v, want none", v, err)
	}
	for _, want := range []string{"1", "2"} {
		v, err := store.Put(ctx, "acme", "application-registrar", "value-"+want)
		if err != nil || v != want {
			t.Fatalf("Put: version %q %v, want %s", v, err, want)
		}
		if got, err := store.Version(ctx, "acme"); err != nil || got != want {
			t.Fatalf("Version after Put: %q %v, want %s", got, err, want)
		}
	}
	if _, stored := bao.values["sso-bridge/sa/sso-bridge-reconciler/realm-registrar-acme/e1"]; !stored {
		t.Errorf("the sign-in lies at another path: %v", bao.values)
	}
	if want := map[string]string{"client_id": "application-registrar", "client_secret": "value-2", "realm": "acme"}; !reflect.DeepEqual(bao.last, want) {
		t.Errorf("stored keys %v, want %v", bao.last, want)
	}
	for range 2 { // the second finds nothing and is no error
		if err := store.Delete(ctx, "acme"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if v, err := store.Version(ctx, "acme"); err != nil || v != "" {
		t.Fatalf("Version after Delete: %q %v, want none", v, err)
	}
}

func TestRegistrarStore_ADeletedVersionIsNotStored(t *testing.T) {
	bao, srv := newFakeBao(t)
	store := &RegistrarStore{bao: newTestStore(t, srv.URL, Role)}
	if _, err := store.Put(context.Background(), "acme", "application-registrar", "v"); err != nil {
		t.Fatal(err)
	}
	bao.deleted[RegistrarPath("acme")] = "2026-12-01T00:00:00Z"
	if v, err := store.Version(context.Background(), "acme"); err != nil || v != "" {
		t.Fatalf("Version of a deleted version: %q %v, want none", v, err)
	}
}

func TestRegistrarStore_Refusals(t *testing.T) {
	ctx := context.Background()
	bao, srv := newFakeBao(t)
	store := &RegistrarStore{bao: newTestStore(t, srv.URL, Role)}
	for _, slug := range []string{"", "../x", "a/b", "Acme"} {
		if _, err := store.Put(ctx, slug, "application-registrar", "v"); err == nil {
			t.Errorf("Put accepted the name %q", slug)
		}
		if err := store.Delete(ctx, slug); err == nil {
			t.Errorf("Delete accepted the name %q", slug)
		}
	}
	if _, err := store.Put(ctx, "acme", "application-registrar", ""); err == nil {
		t.Error("Put accepted an empty secret")
	}
	if len(bao.requests) != 0 {
		t.Errorf("a refused input reached OpenBao: %v", bao.requests)
	}

	refused := &RegistrarStore{bao: newTestStore(t, srv.URL, "workload")}
	if err := refused.Delete(ctx, "acme"); !errors.Is(err, ErrLoginRefused) {
		t.Errorf("Delete after a refused sign-in: %v, want ErrLoginRefused", err)
	}

	bao.fail = true
	if _, err := store.Version(ctx, "acme"); err == nil {
		t.Error("Version hid a failing OpenBao")
	}
	if _, err := store.Put(ctx, "acme", "application-registrar", "hidden-value"); err == nil || strings.Contains(err.Error(), "hidden-value") {
		t.Errorf("Put against a failing OpenBao: %v", err)
	}
}
