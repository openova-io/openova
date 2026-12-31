package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/core/services/shared/sessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sessionkey"
)

const (
	publishRetryFirst = 2 * time.Second
	publishRetryMax   = time.Minute
)

// publishSessionCheck states this API's session check for the services that
// take a session themselves (the catalog service): its public key, the realm's
// key set, issuers and client, as the entry sessions.DocumentKey of the Secret
// of public keys. It tries until the entry is written: a service without the
// document refuses every session.
//
// The entry stands beside public.jwk and signers.jwks and changes neither.
// signers.jwks also names keys this API takes no session from, so it cannot
// stand in for the document.
//
// The session key can be renewed while this runs (internal/sessionkey, which
// writes the entry too). So check is asked at every try, and once more after
// the write: the entry never stays with a replaced key.
func publishSessionCheck(ctx context.Context, log *slog.Logger, check func() sessions.Verifier, client func() (kubernetes.Interface, error)) {
	for wait := publishRetryFirst; ; wait = min(2*wait, publishRetryMax) {
		id := check().KeyID
		err := writeSessionCheck(ctx, check(), client)
		if err == nil && check().KeyID != id {
			err = errors.New("the session key was renewed meanwhile")
		}
		if err == nil {
			log.Info("session check: published for the services that take a session")
			return
		}
		log.Warn("session check: not published yet; the catalog service refuses sessions until it is", "err", err, "retry", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// writeSessionCheck writes the entry when it differs from what is published.
func writeSessionCheck(ctx context.Context, check sessions.Verifier, client func() (kubernetes.Interface, error)) error {
	document, err := json.Marshal(check.Document())
	if err != nil {
		return err
	}
	cs, err := client()
	if err != nil {
		return err
	}
	ns, name, _ := sessionkey.Target()
	published, err := cs.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if bytes.Equal(published.Data[sessions.DocumentKey], document) {
		return nil
	}
	return patchPublicKeys(ctx, cs, map[string][]byte{sessions.DocumentKey: document})
}
