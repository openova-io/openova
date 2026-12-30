package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/core/services/shared/sessions"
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
func publishSessionCheck(ctx context.Context, log *slog.Logger, check sessions.Verifier, client func() (kubernetes.Interface, error)) {
	document, err := json.Marshal(check.Document())
	if err != nil {
		log.Error("session check: not published; the catalog service refuses sessions", "err", err)
		return
	}
	for wait := publishRetryFirst; ; wait = min(2*wait, publishRetryMax) {
		err := writeSessionCheck(ctx, document, client)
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
func writeSessionCheck(ctx context.Context, document []byte, client func() (kubernetes.Interface, error)) error {
	cs, err := client()
	if err != nil {
		return err
	}
	secrets := cs.CoreV1().Secrets(handoverPubkeyNamespace())
	name := env("CATALYST_HANDOVER_PUBKEY_SECRET_NAME", "catalyst-handover-jwt-public")
	published, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if bytes.Equal(published.Data[sessions.DocumentKey], document) {
		return nil
	}
	patch, err := json.Marshal(map[string]any{"data": map[string][]byte{sessions.DocumentKey: document}})
	if err != nil {
		return err
	}
	_, err = secrets.Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	return err
}

// handoverPubkeyNamespace is the namespace of the Secret of public keys: the
// configured one, else this Pod's own.
func handoverPubkeyNamespace() string {
	if ns := env("CATALYST_HANDOVER_PUBKEY_SECRET_NAMESPACE", ""); ns != "" {
		return ns
	}
	if b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		if ns := strings.TrimSpace(string(b)); ns != "" {
			return ns
		}
	}
	return "catalyst-system"
}
