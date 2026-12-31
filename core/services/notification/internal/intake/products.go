package intake

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/product"
	"github.com/openova-io/openova/core/services/notification/internal/quota"
)

// Products is the registry of what products say about themselves. Every method
// works on the entries of the caller it is given and on no other.
type Products interface {
	Rename(ctx context.Context, c caller.Caller, name string) error
	Put(ctx context.Context, c caller.Caller, name string, definition []byte) error
	Remove(ctx context.Context, c caller.Caller, name string) error
	Get(ctx context.Context, c caller.Caller, name string) (product.Type, error)
	List(ctx context.Context, c caller.Caller) ([]product.Type, error)
}

type noticeType struct {
	Name            string                         `json:"name"`
	Credential      bool                           `json:"credential"`
	Channels        []string                       `json:"channels"`
	DefaultLanguage string                         `json:"defaultLanguage"`
	Languages       []string                       `json:"languages"`
	Values          map[string]catalogue.ValueRule `json:"values"`
}

type noticeTypes struct {
	Types []noticeType `json:"types"`
}

func describe(t catalogue.Type, values map[string]catalogue.ValueRule) noticeType {
	if values == nil {
		values = map[string]catalogue.ValueRule{}
	}
	return noticeType{Name: t.Name, Credential: t.Credential, Channels: t.Channels,
		DefaultLanguage: t.DefaultLanguage, Languages: t.Languages, Values: values}
}

// types lists what this caller may send: a product its own types, every other
// caller the catalogue of the image.
func (h handler) types(_ http.ResponseWriter, r *http.Request, who caller.Caller) (noticeTypes, error) {
	out := noticeTypes{Types: []noticeType{}}
	if who.Kind != caller.Organization {
		for _, t := range h.Catalogue.List() {
			out.Types = append(out.Types, describe(t, h.Catalogue.Schema(t.Name)))
		}
		return out, nil
	}
	own, err := h.Products.List(r.Context(), who)
	for _, t := range own {
		out.Types = append(out.Types, describe(t.Type, t.Schema()))
	}
	return out, err
}

type bucket struct {
	Channel       string  `json:"channel"`
	Class         string  `json:"class"`
	Limit         int     `json:"limit"`
	Remaining     int     `json:"remaining"`
	RefillSeconds float64 `json:"refillSeconds"`
}

type quotaAnswer struct {
	Caller  string   `json:"caller"`
	Buckets []bucket `json:"buckets"`
}

// quota says what this caller may still send. Asking costs nothing.
func (h handler) quota(_ http.ResponseWriter, r *http.Request, who caller.Caller) (quotaAnswer, error) {
	out := quotaAnswer{Caller: who.ID, Buckets: []bucket{}}
	for _, c := range h.Channels {
		if who.Kind == caller.Organization && c.Name() == catalogue.Parent {
			continue
		}
		for _, class := range []string{quota.ClassNotice, quota.ClassCredential} {
			use, err := h.Quota.Use(r.Context(), who.ID, c.Name(), class == quota.ClassCredential)
			if err != nil {
				return out, err
			}
			out.Buckets = append(out.Buckets, bucket{Channel: c.Name(), Class: class,
				Limit: use.Burst, Remaining: use.Remaining, RefillSeconds: use.Every.Seconds()})
		}
	}
	return out, nil
}

// putType registers one type of this product, or its next version.
func (h handler) putType(w http.ResponseWriter, r *http.Request, who caller.Caller) (struct{}, error) {
	var d catalogue.Definition
	if err := registration(w, r, who, &d); err != nil {
		return struct{}{}, err
	}
	if _, err := h.Catalogue.Lookup(r.PathValue("name")); err == nil {
		return struct{}{}, invalid("invalid-registration", "The platform has a notice type of this name.")
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return struct{}{}, err
	}
	return struct{}{}, refused(h.Products.Put(r.Context(), who, r.PathValue("name"), raw))
}

func (h handler) removeType(_ http.ResponseWriter, r *http.Request, who caller.Caller) (struct{}, error) {
	if who.Kind != caller.Organization {
		return struct{}{}, refused(caller.ErrForbidden)
	}
	return struct{}{}, refused(h.Products.Remove(r.Context(), who, r.PathValue("name")))
}

// rename sets the name that the recipients of this product read.
func (h handler) rename(w http.ResponseWriter, r *http.Request, who caller.Caller) (struct{}, error) {
	var body struct {
		DisplayName string `json:"displayName"`
	}
	if err := registration(w, r, who, &body); err != nil {
		return struct{}{}, err
	}
	return struct{}{}, refused(h.Products.Rename(r.Context(), who, body.DisplayName))
}

// registration reads the body of a product. An unknown field is refused: a
// misspelt one must not pass unseen.
func registration(w http.ResponseWriter, r *http.Request, who caller.Caller, into any) error {
	if who.Kind != caller.Organization {
		return refused(caller.ErrForbidden)
	}
	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	body.DisallowUnknownFields()
	if body.Decode(into) != nil {
		return invalid("invalid-registration", "The body is not a registration.")
	}
	if _, err := body.Token(); !errors.Is(err, io.EOF) {
		return invalid("invalid-registration", "The body holds more than one registration.")
	}
	return nil
}

// refused gives each refusal of the registry its answer.
func refused(err error) error {
	switch {
	case errors.Is(err, caller.ErrForbidden):
		return &failure{status: http.StatusForbidden, code: "forbidden", text: "Only a product of an Organization may use this route."}
	case errors.Is(err, product.ErrNotFound):
		return &failure{status: http.StatusNotFound, code: "not-found", text: "This caller has no such notice type."}
	case errors.Is(err, product.ErrTooMany):
		return &failure{status: http.StatusConflict, code: "too-many-registrations", text: "This product or its Organization holds as many registrations as it may."}
	case errors.Is(err, product.ErrInvalidName):
		return invalid("invalid-registration", "displayName must be one line of at most 200 bytes without @, < or >.")
	case errors.Is(err, catalogue.ErrInvalidDefinition):
		// Names a field, never what stands in it.
		return invalid("invalid-registration", "Not valid: "+strings.TrimPrefix(err.Error(), catalogue.ErrInvalidDefinition.Error()+": ")+".")
	}
	return err
}
