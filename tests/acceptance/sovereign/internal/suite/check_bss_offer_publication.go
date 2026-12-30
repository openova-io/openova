package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check BSS-G06, Offer publication reaches Git (BSS-106), on the first region:
//  1. Behind the gate, through a port forward to chargeback/chargeback with the
//     first address of the engine's OPERATOR_EMAILS in X-Forwarded-Email
//     (internal/engine): /api/v1/me shows the scope sovereign, and the book of
//     the public document holds the cheapest package's item.
//  2. Its price one minor unit higher (PATCH of the item's annual price): within
//     five minutes the engine's document shows it, the fleet repository's carrier
//     file holds the engine's content hash, the file's newest commit carries
//     Offer-Version, and <console>/api/v1/commerce/offer serves the price.
//  3. The price put back (also after a failed step 2) is published the same way
//     with a later Offer-Version. Package settings are not written: their PUT
//     replaces them whole.
const offerPublicationID = "BSS-G06"

// offerPublicationLog prints, through catalyst-api, the newest commit of file
// $1 of branch main of the fleet repository as the Git service's JSON.
const offerPublicationLog = `curl -sS -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/commits?sha=main&path=$1&limit=1&stat=false"`

var offerVersionTrailer = regexp.MustCompile(`(?m)^Offer-Version:\s*([0-9]+)\s*$`)

type offerPublicationCheck struct {
	kubectl     kubectlFunc
	forward     forwardFunc
	http        *http.Client
	wait, every time.Duration
}

func init() {
	RegisterCheck(offerPublicationCheck{kubectl: kube.Region.Run, forward: portForward, http: &http.Client{Timeout: 30 * time.Second}, wait: 5 * time.Minute, every: 10 * time.Second})
}

func (offerPublicationCheck) ID() string { return offerPublicationID }

func (c offerPublicationCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	fqdn := sovereignFQDN(cc.Prior)
	if fqdn == "" || len(cc.Regions) == 0 {
		return errors.New("the run did not learn the name of the Sovereign (step D0.1) or has no region")
	}
	region, console := cc.Regions[0], "https://console."+fqdn
	if cc.API != nil && cc.API.Base != "" {
		console = cc.API.Base
	}
	var eng *engine.Client
	var book engine.Book
	var item engine.Item
	var sku, price string
	var decimals int
	stop := func() {}
	defer func() { stop() }()
	if !checkStep(rec, offerPublicationID, 1, "the engine answers a sovereign-admin behind the gate, through a port forward", func(ev Evidence) error {
		out, err := c.kubectl(region, ctx, nil, "-n", "chargeback", "get", "deploy", "chargeback", "-o", `jsonpath={.spec.template.spec.containers[0].env[?(@.name=="OPERATOR_EMAILS")].value}`)
		email := strings.TrimSpace(strings.Split(string(out), ",")[0])
		if err != nil || email == "" {
			return fmt.Errorf("OPERATOR_EMAILS of deploy/chargeback names no sovereign-admin (%v)", err)
		}
		addr, end, err := c.forward(ctx, region, "chargeback", "chargeback", 8080)
		if err != nil {
			return err
		}
		stop, eng = end, &engine.Client{Base: "http://" + addr, Email: email, HTTP: c.http}
		me, err := eng.Me(ctx)
		if err != nil || !slices.Contains(me.Scopes, "sovereign") {
			return fmt.Errorf("GET /api/v1/me as %s: scopes %v (%v); want sovereign", email, me.Scopes, err)
		}
		doc, err := eng.PublicPackages(ctx)
		if err != nil || len(doc.Packages) == 0 {
			return fmt.Errorf("the engine's document lists no package (%v)", err)
		}
		sku, price, decimals = doc.Packages[0].SKU, doc.Packages[0].PriceMonth, doc.CurrencyDecimals
		if book, err = eng.BookByName(ctx, doc.PriceBook); err != nil {
			return err
		}
		i := slices.IndexFunc(book.Items, func(it engine.Item) bool { return it.SKU == sku })
		if i < 0 {
			return fmt.Errorf("the book %q has no item %s", book.Name, sku)
		}
		item = book.Items[i]
		ev["package"], ev["price_month"], ev["book"] = sku, price, book.ID
		return nil
	}) {
		return nil
	}
	month, ok := new(big.Rat).SetString(price)
	if !ok || book.AnnualDivisor <= 0 {
		return fmt.Errorf("the price %q of %s or the divisor %d of the book is not a number", price, sku, book.AnnualDivisor)
	}
	month.Add(month, new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)))
	raised := month.FloatString(decimals)
	annual := new(big.Rat).Quo(new(big.Rat).Mul(month, big.NewRat(int64(book.AnnualDivisor), 1)), big.NewRat(730, 1)).FloatString(8)
	path := "clusters/" + fqdn + "/intent/commerce/" + offerServedName + ".yaml"
	version, changed := 0, false
	checkStep(rec, offerPublicationID, 2, "a price one minor unit higher is committed with Offer-Version and served within "+c.wait.String(), func(ev Evidence) error {
		changed = true // the engine may apply the PATCH and still answer an error
		if err := eng.SetPrice(ctx, book.ID, sku, annual, ""); err != nil {
			return err
		}
		var err error
		version, err = c.until(ctx, eng, region, console, path, sku, raised, 0, ev)
		return err
	})
	if changed {
		checkStep(rec, offerPublicationID, 3, "the price is put back and published again as a later version", func(ev Evidence) error {
			annual := ""
			if item.AnnualPrice != nil {
				annual = *item.AnnualPrice
			}
			restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute) // also when the run is interrupted
			defer cancel()
			if err := eng.SetPrice(restore, book.ID, sku, annual, item.UnitPrice); err != nil {
				return err
			}
			_, err := c.until(ctx, eng, region, console, path, sku, price, version, ev)
			return err
		})
	}
	return nil
}

// until reads every c.every, for at most c.wait, until the engine's document
// shows price for sku, the carrier file holds the engine's content hash, the
// newest commit of that file carries an Offer-Version above after, and the
// console serves price for sku. It returns that version.
func (c offerPublicationCheck) until(ctx context.Context, eng *engine.Client, region kube.Region, console, path, sku, price string, after int, ev Evidence) (int, error) {
	deadline := time.Now().Add(c.wait)
	for {
		version, err := c.once(ctx, eng, region, console, path, sku, price, after, ev)
		if err == nil {
			return version, nil
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("not within %s: %w", c.wait, err)
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(c.every):
		}
	}
}

func (c offerPublicationCheck) once(ctx context.Context, eng *engine.Client, region kube.Region, console, path, sku, price string, after int, ev Evidence) (int, error) {
	doc, err := eng.PublicPackages(ctx)
	if err != nil || doc.Price(sku) != price {
		return 0, fmt.Errorf("the engine's document shows %q for %s, want %s (%v)", doc.Price(sku), sku, price, err)
	}
	hash, err := offerServedCheck{kubectl: c.kubectl}.file(ctx, region, path, ev)
	if err != nil || hash != doc.ContentHash {
		return 0, fmt.Errorf("the fleet repository holds the offer %s, the engine %s (%v)", hash, doc.ContentHash, err)
	}
	out, err := c.kubectl(region, ctx, nil, "-n", offerServedNS, "exec", "deploy/catalyst-api", "--", "sh", "-c", offerPublicationLog, "sh", path)
	var commits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	if err == nil {
		err = json.Unmarshal(out, &commits)
	}
	if err != nil || len(commits) == 0 {
		return 0, fmt.Errorf("the newest commit of %s: %v", path, err)
	}
	m := offerVersionTrailer.FindStringSubmatch(commits[0].Commit.Message)
	version := 0
	if m != nil {
		version, _ = strconv.Atoi(m[1])
	}
	if version <= after {
		return 0, fmt.Errorf("the newest commit %s of %s carries Offer-Version %d, want above %d", commits[0].SHA, path, version, after)
	}
	status, body, _, err := offerServedGet(ctx, c.http, console+"/api/v1/commerce/offer", "")
	var served engine.Offer
	if err == nil {
		err = json.Unmarshal(body, &served)
	}
	if err != nil || status != http.StatusOK || served.Price(sku) != price {
		return 0, fmt.Errorf("GET %s/api/v1/commerce/offer answers %d with %q for %s, want %s (%v)", console, status, served.Price(sku), sku, price, err)
	}
	ev["offer_version"], ev["content_hash"], ev["commit"] = version, doc.ContentHash, commits[0].SHA
	return version, nil
}
