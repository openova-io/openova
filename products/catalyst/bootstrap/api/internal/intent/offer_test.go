package intent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

const offerFQDN = "t01.omani.works"

// defaultOfferFile is the embedded default offer, read from the file itself
// so that no expected value comes from the code under test.
const defaultOfferFile = "../../../../../../core/controllers/pkg/offer/default-offer.json"

// carrier is the part of a committed carrier file the tests read.
type carrier struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Data map[string]string `json:"data"`
}

func readCarrier(t *testing.T, w gitwrite.Writer) (carrier, string) {
	t.Helper()
	content, sha, err := w.Read(context.Background(), gitwrite.FleetIntent(offerFQDN), OfferRepo, "clusters/"+offerFQDN+"/intent/commerce/commerce-offer.yaml")
	if err != nil {
		t.Fatalf("read the carrier file: %v", err)
	}
	var c carrier
	if err := yaml.Unmarshal(content, &c); err != nil {
		t.Fatalf("the carrier file is not YAML: %v\n%s", err, content)
	}
	return c, sha
}

// publishedOffer is the default offer as version n of seller offerFQDN with
// the list price of plan.s set to price, its content_hash recomputed.
func publishedOffer(t *testing.T, n int64, price string) []byte {
	t.Helper()
	raw, err := os.ReadFile(defaultOfferFile)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["version"], m["seller"], m["published_at"] = n, offerFQDN, "2026-12-01T08:00:00Z"
	m["packages"].([]any)[0].(map[string]any)["price_month"] = price
	m["content_hash"] = "sha256:" + strings.Repeat("0", 64)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	h, err := offer.Hash(b)
	if err != nil {
		t.Fatal(err)
	}
	m["content_hash"] = h
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	return b
}

func hashOf(t *testing.T, body []byte) string {
	t.Helper()
	var doc struct {
		ContentHash string `json:"content_hash"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.ContentHash == "" {
		t.Fatalf("no content_hash in the document: %v", err)
	}
	return doc.ContentHash
}

func TestOfferRepoIsTheFleetRepository(t *testing.T) {
	if OfferRepo != lifecycle.FleetRepo {
		t.Fatalf("OfferRepo %+v, the fleet repository is %+v", OfferRepo, lifecycle.FleetRepo)
	}
	if got := OfferPath(offerFQDN); got != "clusters/t01.omani.works/intent/commerce/commerce-offer.yaml" {
		t.Fatalf("OfferPath = %q", got)
	}
}

func TestEnsureOfferCommitsTheDefaultOffer(t *testing.T) {
	w := fake.New()
	defer w.Close()
	if err := EnsureOffer(context.Background(), Deps{Git: w, FQDN: offerFQDN}); err != nil {
		t.Fatalf("EnsureOffer: %v", err)
	}
	file, err := os.ReadFile(defaultOfferFile)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := readCarrier(t, w)
	if c.APIVersion != "v1" || c.Kind != "ConfigMap" || c.Metadata.Name != "commerce-offer" || c.Metadata.Namespace != "catalyst-system" {
		t.Fatalf("the carrier is %s/%s %s/%s; want v1/ConfigMap catalyst-system/commerce-offer", c.APIVersion, c.Kind, c.Metadata.Namespace, c.Metadata.Name)
	}
	if c.Metadata.Labels["app.kubernetes.io/managed-by"] != "flux" {
		t.Fatalf("labels %v; want app.kubernetes.io/managed-by: flux", c.Metadata.Labels)
	}
	if got, want := c.Metadata.Annotations["commerce.openova.io/offer-hash"], hashOf(t, file); got != want {
		t.Fatalf("offer-hash %q; the default offer's content_hash is %q", got, want)
	}
	if got := c.Metadata.Annotations["commerce.openova.io/offer-version"]; got != "0" {
		t.Fatalf("offer-version %q; want \"0\"", got)
	}
	if c.Metadata.Annotations["catalyst.openova.io/change-id"] == "" {
		t.Fatal("no change-id annotation")
	}
	if len(c.Data) != 1 || c.Data["offer.json"] != string(file) {
		t.Fatalf("data holds %d keys; offer.json must be the default offer byte for byte", len(c.Data))
	}
	commits := w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits; want 1", len(commits))
	}
	msg := commits[0].Message
	if !strings.HasPrefix(msg, "Adopt default offer\n") || !strings.Contains(msg, "\nRequested-Via: controller") {
		t.Fatalf("commit message:\n%s", msg)
	}
	if strings.Contains(msg, "Offer-Version:") {
		t.Fatalf("the adoption carries no Offer-Version trailer:\n%s", msg)
	}
}

func TestEnsureOfferKeepsAnExistingFile(t *testing.T) {
	w := fake.New()
	defer w.Close()
	existing := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: commerce-offer\n  namespace: catalyst-system\n")
	w.Put(OfferRepo, OfferPath(offerFQDN), existing)
	if err := EnsureOffer(context.Background(), Deps{Git: w, FQDN: offerFQDN}); err != nil {
		t.Fatalf("EnsureOffer over an existing file: %v; a conflict is success", err)
	}
	content, _, err := w.Read(context.Background(), gitwrite.FleetIntent(offerFQDN), OfferRepo, OfferPath(offerFQDN))
	if err != nil || string(content) != string(existing) {
		t.Fatalf("the existing file was changed (err %v):\n%s", err, content)
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}

// stubWriter answers Read with a fixed file and Commit with a fixed error,
// and records the Change it was given.
type stubWriter struct {
	content   []byte
	sha       string
	readErr   error
	commitErr error
	changes   []gitwrite.Change
}

func (s *stubWriter) Commit(_ context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	s.changes = append(s.changes, c)
	if s.commitErr != nil {
		return gitwrite.Result{}, s.commitErr
	}
	return gitwrite.Result{Commit: "c0ffee", Committed: true, Files: []gitwrite.FileResult{{Path: c.Files[0].Path, BlobSHA: "b10b"}}}, nil
}

func (s *stubWriter) Read(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]byte, string, error) {
	if s.readErr != nil {
		return nil, "", s.readErr
	}
	if s.content == nil {
		return nil, "", gitwrite.ErrNotFound
	}
	return s.content, s.sha, nil
}

func (s *stubWriter) List(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]gitwrite.Entry, error) {
	return nil, nil
}

func TestEnsureOfferReturnsOtherErrors(t *testing.T) {
	s := &stubWriter{commitErr: gitwrite.ErrUnavailable}
	if err := EnsureOffer(context.Background(), Deps{Git: s, FQDN: offerFQDN}); !errors.Is(err, gitwrite.ErrUnavailable) {
		t.Fatalf("EnsureOffer with Git unavailable: %v; want gitwrite.ErrUnavailable", err)
	}
	for _, d := range []Deps{{FQDN: offerFQDN}, {Git: s}, {Git: s, FQDN: "a/b"}, {Git: s, FQDN: ".."}} {
		s.changes = nil
		if err := EnsureOffer(context.Background(), d); !errors.Is(err, ErrInvalid) || len(s.changes) != 0 {
			t.Fatalf("EnsureOffer(%+v): %v after %d commit calls; want ErrInvalid and none", d, err, len(s.changes))
		}
	}
}

func TestApplyOfferCommitsANewerVersion(t *testing.T) {
	w := fake.New()
	defer w.Close()
	ctx := context.Background()
	d := Deps{Git: w, FQDN: offerFQDN}
	if err := EnsureOffer(ctx, d); err != nil {
		t.Fatal(err)
	}
	v7 := publishedOffer(t, 7, "2.590")
	out, err := ApplyOffer(ctx, d, 7, v7)
	if err != nil {
		t.Fatalf("ApplyOffer 7 over the default: %v", err)
	}
	commits := w.Commits()
	if out.Noop || len(commits) != 2 || out.Commit != commits[1].SHA || out.State != StateCommitted {
		t.Fatalf("outcome %+v after %d commits; want commit 2 of 2, not a no-op, state committed", out, len(commits))
	}
	c, sha := readCarrier(t, w)
	if out.ETag != sha {
		t.Fatalf("ETag %q; the file's blob is %q", out.ETag, sha)
	}
	if c.Data["offer.json"] != string(v7) {
		t.Fatal("offer.json is not the published body byte for byte")
	}
	if got, want := c.Metadata.Annotations["commerce.openova.io/offer-hash"], hashOf(t, v7); got != want {
		t.Fatalf("offer-hash %q; want %q", got, want)
	}
	if got := c.Metadata.Annotations["commerce.openova.io/offer-version"]; got != "7" {
		t.Fatalf("offer-version %q; want \"7\"", got)
	}
	msg := commits[1].Message
	for _, line := range []string{"Publish offer version 7\n", "\nRequested-Via: event", "\nOffer-Version: 7"} {
		if !strings.Contains(msg, line) {
			t.Fatalf("commit message lacks %q:\n%s", line, msg)
		}
	}

	// The same version again, and an older one: no commit.
	for _, again := range []struct {
		n    int64
		body []byte
	}{{7, v7}, {5, publishedOffer(t, 5, "2.390")}} {
		out, err := ApplyOffer(ctx, d, again.n, again.body)
		if err != nil || !out.Noop || out.ETag != sha {
			t.Fatalf("ApplyOffer %d over 7: %+v, %v; want a no-op with the file's blob", again.n, out, err)
		}
	}
	if n := len(w.Commits()); n != 2 {
		t.Fatalf("%d commits after the no-ops; want 2", n)
	}

	// A later version replaces it.
	v8 := publishedOffer(t, 8, "2.690")
	if out, err := ApplyOffer(ctx, d, 8, v8); err != nil || out.Noop {
		t.Fatalf("ApplyOffer 8 over 7: %+v, %v", out, err)
	}
	if c, _ := readCarrier(t, w); c.Metadata.Annotations["commerce.openova.io/offer-version"] != "8" || c.Data["offer.json"] != string(v8) {
		t.Fatalf("the file holds version %q after version 8", c.Metadata.Annotations["commerce.openova.io/offer-version"])
	}
}

func TestApplyOfferIntoAnEmptyRepository(t *testing.T) {
	w := fake.New()
	defer w.Close()
	v1 := publishedOffer(t, 1, "2.490")
	if out, err := ApplyOffer(context.Background(), Deps{Git: w, FQDN: offerFQDN}, 1, v1); err != nil || out.Noop {
		t.Fatalf("ApplyOffer 1 with no file: %+v, %v", out, err)
	}
	if c, _ := readCarrier(t, w); c.Metadata.Annotations["commerce.openova.io/offer-version"] != "1" {
		t.Fatalf("offer-version %q; want \"1\"", c.Metadata.Annotations["commerce.openova.io/offer-version"])
	}
}

func TestApplyOfferRefusesAnInvalidOffer(t *testing.T) {
	w := fake.New()
	defer w.Close()
	d := Deps{Git: w, FQDN: offerFQDN}
	v3 := publishedOffer(t, 3, "2.490")
	tampered := []byte(strings.Replace(string(v3), `"2.490"`, `"1.000"`, 1))
	def, err := os.ReadFile(defaultOfferFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name    string
		version int64
		body    []byte
	}{
		{"not JSON", 3, []byte("{")},
		{"a content_hash that is not the document's", 3, tampered},
		{"an event version that is not the document's", 4, v3},
		{"version 0, the default offer", 0, def},
	} {
		if _, err := ApplyOffer(context.Background(), d, c.version, c.body); !errors.Is(err, ErrInvalidOffer) {
			t.Errorf("%s: %v; want ErrInvalidOffer", c.name, err)
		}
	}
	if n := len(w.Commits()); n != 0 {
		t.Fatalf("%d commits for invalid offers; want none", n)
	}
}

func TestApplyOfferUsesTheBlobItRead(t *testing.T) {
	old, err := offer.ConfigMap(offer.Default(), gitwrite.NewChangeID())
	if err != nil {
		t.Fatal(err)
	}
	s := &stubWriter{content: old, sha: "5ha0"}
	if _, err := ApplyOffer(context.Background(), Deps{Git: s, FQDN: offerFQDN}, 2, publishedOffer(t, 2, "2.490")); err != nil {
		t.Fatal(err)
	}
	if len(s.changes) != 1 || s.changes[0].Files[0].IfMatch != "5ha0" {
		t.Fatalf("commit calls %+v; want one with IfMatch 5ha0, the blob that was read", s.changes)
	}
	s = &stubWriter{content: old, sha: "5ha0", commitErr: gitwrite.ErrUnavailable}
	if _, err := ApplyOffer(context.Background(), Deps{Git: s, FQDN: offerFQDN}, 2, publishedOffer(t, 2, "2.490")); !errors.Is(err, gitwrite.ErrUnavailable) {
		t.Fatalf("ApplyOffer with Git unavailable: %v; want gitwrite.ErrUnavailable", err)
	}
	s = &stubWriter{readErr: gitwrite.ErrUnavailable}
	if _, err := ApplyOffer(context.Background(), Deps{Git: s, FQDN: offerFQDN}, 2, publishedOffer(t, 2, "2.490")); !errors.Is(err, gitwrite.ErrUnavailable) || len(s.changes) != 0 {
		t.Fatalf("ApplyOffer with the read unavailable: %v after %d commit calls; want gitwrite.ErrUnavailable and none", err, len(s.changes))
	}
}
