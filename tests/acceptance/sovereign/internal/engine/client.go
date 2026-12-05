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
		return fmt.Errorf("%s %s answered %d: %.300s", method, path, resp.StatusCode, raw)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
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
