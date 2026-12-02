package intent

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/offer"
)

// OfferRepo is the fleet repository of contract C4, section 2.1: the
// repository whose clusters/<fqdn>/intent/ the Kustomization
// sovereign-intent applies. It is the value of lifecycle.FleetRepo and
// compliance.FleetRepo; a test keeps the three equal.
var OfferRepo = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions", Branch: "main"}

// OfferVersionTrailer is the commit trailer that carries the version of a
// published offer.
const OfferVersionTrailer = "Offer-Version"

// offerAdoptSummary is the first line of the commit that adopts the
// default offer.
const offerAdoptSummary = "Adopt default offer"

// ErrInvalidOffer is wrapped by the refusal of an offer document that fails
// offer.Parse, or whose version is not the published version. Nothing is
// committed. The consumer of the event logs the refusal, publishes one audit
// event and acknowledges the message: a new delivery cannot change it.
var ErrInvalidOffer = errors.New("intent: invalid offer")

// OfferPath returns the repository path of the carrier ConfigMap of the
// offer of one Sovereign: clusters/<fqdn>/intent/commerce/commerce-offer.yaml.
func OfferPath(sovereignFQDN string) string {
	return "clusters/" + sovereignFQDN + "/intent/commerce/" + offer.ConfigMapName + ".yaml"
}

// offerTarget is the carrier ConfigMap as a Target of an Outcome.
func offerTarget(sovereignFQDN string) Target {
	return Target{APIVersion: "v1", Kind: "ConfigMap", Namespace: offer.ConfigMapNamespace, Name: offer.ConfigMapName,
		Path: OfferPath(sovereignFQDN), Op: gitwrite.OpUpsert}
}

// offerDeps refuses Deps that cannot commit the offer: no commit library,
// or an FQDN that names no folder.
func offerDeps(d Deps) error {
	if d.Git == nil {
		return fmt.Errorf("%w: Deps needs Git", ErrInvalid)
	}
	if d.FQDN == "" || d.FQDN == "." || d.FQDN == ".." || strings.Contains(d.FQDN, "/") {
		return fmt.Errorf("%w: %q is not a Sovereign FQDN", ErrInvalid, d.FQDN)
	}
	return nil
}

// EnsureOffer commits the default offer (offer.Default(), version 0) as the
// carrier ConfigMap at OfferPath with the scope fleet-intent, IfMatch
// gitwrite.AbsentSHA and Via controller. A conflict means the file exists
// already and is success: an offer in the repository, the default or a
// published one, is never replaced by this call. Every other error of the
// commit is returned. It uses d.Git and d.FQDN only.
func EnsureOffer(ctx context.Context, d Deps) error {
	if err := offerDeps(d); err != nil {
		return err
	}
	changeID := gitwrite.NewChangeID()
	content, err := offer.ConfigMap(offer.Default(), changeID)
	if err != nil {
		return fmt.Errorf("intent: render the default offer: %w", err)
	}
	_, err = d.Git.Commit(ctx, gitwrite.Change{
		Scope:    gitwrite.FleetIntent(d.FQDN),
		Repo:     OfferRepo,
		Files:    []gitwrite.FileChange{{Path: OfferPath(d.FQDN), Op: gitwrite.OpUpsert, Content: content, IfMatch: gitwrite.AbsentSHA}},
		Summary:  offerAdoptSummary,
		ChangeID: changeID,
		Via:      gitwrite.ViaController,
	})
	if err == nil || gitwrite.IsConflict(err) {
		return nil
	}
	return fmt.Errorf("intent: commit %s: %w", OfferPath(d.FQDN), err)
}

// ApplyOffer commits a published offer: the body of the event
// catalyst.offer.published.v1 with its version. body must pass offer.Parse
// and carry this version, which is at least 1; otherwise the error wraps
// ErrInvalidOffer and nothing is committed. When the committed file holds
// this version or a later one, the outcome is Noop and nothing is committed:
// a delivery that arrives again or late changes nothing. Otherwise the
// carrier ConfigMap is committed with the scope fleet-intent, Via event, the
// summary "Publish offer version <n>" and the trailer Offer-Version: <n>,
// with IfMatch the blob that was read, so a file that moved in between is a
// conflict and never overwritten. A failure of the commit library is
// returned as it is; gitwrite.ErrUnavailable is one a new delivery can
// change. It does not wait for the cluster: the Outcome's State is
// StateCommitted.
func ApplyOffer(ctx context.Context, d Deps, version int64, body []byte) (Outcome, error) {
	if err := offerDeps(d); err != nil {
		return Outcome{}, err
	}
	doc, err := offer.Parse(body)
	if err != nil {
		return Outcome{}, fmt.Errorf("%w: version %d: %v", ErrInvalidOffer, version, err)
	}
	if version < 1 || doc.Version != version {
		return Outcome{}, fmt.Errorf("%w: the event names version %d and the document holds version %d; a published offer has one version of at least 1", ErrInvalidOffer, version, doc.Version)
	}
	scope, path, target := gitwrite.FleetIntent(d.FQDN), OfferPath(d.FQDN), offerTarget(d.FQDN)
	st, err := readState(ctx, d, scope, OfferRepo, path)
	if err != nil {
		return Outcome{}, err
	}
	ifMatch := gitwrite.AbsentSHA
	if st.exists {
		ifMatch = st.sha
		if have, ok := committedOfferVersion(st.content); ok && have >= version {
			return Outcome{Noop: true, Targets: []Target{target}, ETag: st.sha, State: StateCommitted}, nil
		}
	}
	changeID := gitwrite.NewChangeID()
	content, err := offer.ConfigMap(doc, changeID)
	if err != nil {
		return Outcome{}, fmt.Errorf("intent: render offer version %d: %w", version, err)
	}
	n := strconv.FormatInt(version, 10)
	res, err := d.Git.Commit(ctx, gitwrite.Change{
		Scope:    scope,
		Repo:     OfferRepo,
		Files:    []gitwrite.FileChange{{Path: path, Op: gitwrite.OpUpsert, Content: content, IfMatch: ifMatch}},
		Summary:  "Publish offer version " + n,
		ChangeID: changeID,
		Via:      gitwrite.ViaEvent,
		Trailers: map[string]string{OfferVersionTrailer: n},
	})
	if err != nil {
		return Outcome{}, err
	}
	out := Outcome{ChangeID: changeID, Commit: res.Commit, Noop: !res.Committed, Targets: []Target{target}, State: StateCommitted}
	if len(res.Files) > 0 {
		out.ETag = res.Files[0].BlobSHA
	}
	return out, nil
}

// committedOfferVersion reads the annotation commerce.openova.io/offer-version
// of a committed carrier file. false: the file holds no such annotation with
// an integer of 0 or more, and is then treated as older than any published
// offer.
func committedOfferVersion(content []byte) (int64, bool) {
	var cm struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal(content, &cm); err != nil {
		return 0, false
	}
	v, err := strconv.ParseInt(cm.Metadata.Annotations[offer.VersionAnnotation], 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}
