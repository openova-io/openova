// Package engine is the suite's client of the billing engine's API, with the
// calls spike BSS-S1 measured (docs/ledger/plan/spikes/BSS-S1.md). The gate in
// front of the engine takes no session of the suite, so a check reaches the
// engine through a port forward and names the caller as the gate does, in
// X-Forwarded-Email: an address of OPERATOR_EMAILS has the scope sovereign.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Client calls one engine.
type Client struct {
	Base  string // http://127.0.0.1:<port> of the forward
	Email string // a sovereign-admin's address (OPERATOR_EMAILS)
	HTTP  *http.Client
}

// Do sends one request as Email and decodes a 2xx answer into out (nil: none).
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Forwarded-Email", c.Email)
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		return &StatusError{Method: method, Path: path, Status: resp.StatusCode, Body: string(raw)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// StatusError is the error of an answer that is not 2xx.
type StatusError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s answered %d: %.300s", e.Method, e.Path, e.Status, e.Body)
}

// Me is the answer of GET /api/v1/me.
type Me struct {
	Email  string   `json:"email"`
	Scopes []string `json:"scopes"`
}

// Me reads who the engine takes the caller for.
func (c *Client) Me(ctx context.Context) (Me, error) {
	var me Me
	return me, c.Do(ctx, http.MethodGet, "/api/v1/me", nil, &me)
}

// Offer is what a check reads of GET /api/v1/public/packages.
type Offer struct {
	ContentHash      string    `json:"content_hash"`
	PriceBook        string    `json:"price_book"`
	CurrencyDecimals int       `json:"currency_decimals"`
	Packages         []Package `json:"packages"`
}

// Package is one package of an offer.
type Package struct {
	SKU        string `json:"sku"`
	PriceMonth string `json:"price_month"`
}

// Price is the price_month of the package sku, "" when there is none.
func (o Offer) Price(sku string) string {
	for _, p := range o.Packages {
		if p.SKU == sku {
			return p.PriceMonth
		}
	}
	return ""
}

// PublicPackages reads the document the engine publishes.
func (c *Client) PublicPackages(ctx context.Context) (Offer, error) {
	var o Offer
	return o, c.Do(ctx, http.MethodGet, "/api/v1/public/packages", nil, &o)
}

// Book is a price book with its items.
type Book struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	AnnualDivisor int    `json:"annual_divisor"`
	Items         []Item `json:"items"`
}

// Item is one price of a book.
type Item struct {
	SKU         string  `json:"sku"`
	UnitPrice   string  `json:"unit_price"`
	AnnualPrice *string `json:"annual_price,omitempty"`
}

// BookByName reads the book of that name with its items.
func (c *Client) BookByName(ctx context.Context, name string) (Book, error) {
	var list struct {
		PriceBooks []Book `json:"pricebooks"`
	}
	if err := c.Do(ctx, http.MethodGet, "/api/v1/pricebooks", nil, &list); err != nil {
		return Book{}, err
	}
	for _, b := range list.PriceBooks {
		if b.Name == name {
			var full Book
			return full, c.Do(ctx, http.MethodGet, "/api/v1/pricebooks/"+url.PathEscape(b.ID), nil, &full)
		}
	}
	return Book{}, fmt.Errorf("the engine has no price book named %q", name)
}

// SetPrice sets an item's annual price, or its unit price when annual is "".
func (c *Client) SetPrice(ctx context.Context, bookID, sku, annual, unit string) error {
	body := map[string]string{"unit_price": unit}
	if annual != "" {
		body = map[string]string{"annual_price": annual}
	}
	return c.Do(ctx, http.MethodPatch, "/api/v1/pricebooks/"+url.PathEscape(bookID)+"/items/"+url.PathEscape(sku), body, nil)
}

// UsageEvent is one model usage event as the engine stored it, with how each
// measure was booked or why it is held.
type UsageEvent struct {
	Source       string      `json:"source"`
	ID           string      `json:"id"`
	Organization string      `json:"organization"`
	Model        string      `json:"model"`
	OccurredAt   *time.Time  `json:"occurred_at"`
	State        string      `json:"state"` // booked, partly-held or held
	Reason       string      `json:"reason"`
	ReasonText   string      `json:"reason_text"` // what clears the hold
	SourceID     string      `json:"source_id"`
	CustomerID   string      `json:"customer_id"`
	Lines        []UsageLine `json:"measures"`
	// Unpriced are the booked SKUs the source's book has no item for; nil
	// when the event has no source or no booked line.
	Unpriced *[]string `json:"unpriced_skus"`
}

// UsageLine is one measure of an event.
type UsageLine struct {
	Meter    string      `json:"meter"`
	Quantity int64       `json:"quantity"`
	State    string      `json:"state"` // booked or held
	SKU      string      `json:"sku"`
	Booked   json.Number `json:"booked_quantity"` // in the SKU's unit
	Unit     string      `json:"unit"`
	Hour     *time.Time  `json:"hour"`
	Reason   string      `json:"reason"`
}

// UsageEvent reads the event with the CloudEvents id id of the source
// source. A *StatusError of 404 says the engine has not stored it.
func (c *Client) UsageEvent(ctx context.Context, id, source string) (UsageEvent, error) {
	var e UsageEvent
	return e, c.Do(ctx, http.MethodGet, "/api/v1/usage-events/"+url.PathEscape(id)+"?source="+url.QueryEscape(source), nil, &e)
}

// Source is what a check reads of a cost source.
type Source struct {
	ID          string  `json:"id"`
	PriceBookID *string `json:"price_book_id"`
}

// Source reads one cost source.
func (c *Client) Source(ctx context.Context, id string) (Source, error) {
	var s Source
	return s, c.Do(ctx, http.MethodGet, "/api/v1/sources/"+url.PathEscape(id), nil, &s)
}

// PricedSKUs reads the SKUs the price book id has an item for. It reads the
// SKUs only: the engine answers each price as a JSON number.
func (c *Client) PricedSKUs(ctx context.Context, id string) ([]string, error) {
	var b struct {
		Items []struct {
			SKU string `json:"sku"`
		} `json:"items"`
	}
	if err := c.Do(ctx, http.MethodGet, "/api/v1/pricebooks/"+url.PathEscape(id), nil, &b); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(b.Items))
	for _, it := range b.Items {
		out = append(out, it.SKU)
	}
	return out, nil
}

// UsageRow is one row of a customer's usage, summed over the window.
type UsageRow struct {
	Key      string      `json:"key"` // the resource, with group_by resource
	SKU      string      `json:"sku"`
	Unit     string      `json:"unit"`
	Quantity json.Number `json:"quantity"`
}

// CustomerUsage reads the usage of a customer whose window starts in
// [from, to), summed by resource and SKU.
func (c *Client) CustomerUsage(ctx context.Context, customerID string, from, to time.Time) ([]UsageRow, error) {
	var out struct {
		Rows []UsageRow `json:"rows"`
	}
	q := url.Values{"from": {from.UTC().Format(time.RFC3339)}, "to": {to.UTC().Format(time.RFC3339)}, "group_by": {"resource"}}
	return out.Rows, c.Do(ctx, http.MethodGet, "/api/v1/customers/"+url.PathEscape(customerID)+"/usage?"+q.Encode(), nil, &out)
}
