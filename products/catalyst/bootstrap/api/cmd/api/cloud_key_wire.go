package main

import (
	"context"
	"log/slog"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/ownerkey"
)

// newCloudKeyRoute builds the routes of the Sovereign's cloud key. The address
// of the access key page is the one of the variables document, for a cloud
// whose console belongs to the installation, else the one of the profile. None
// comes from a request, and a source that does not answer costs the link, not
// the notice.
func newCloudKeyRoute(log *slog.Logger, deps ownerkey.Deps, profile func(context.Context) (*cloudprofile.Profile, error)) *ownerkey.Route {
	deps.Pages = func(ctx context.Context, provider string) ownerkey.Pages {
		return cloudKeyPages(ctx, log, provider, sovvars.Value, profile)
	}
	deps.Cloud = func(ctx context.Context) (ownerkey.Cloud, error) { return cloudOfKey(ctx, sovvars.Value, profile) }
	return ownerkey.New(log, deps)
}

// cloudOfKey answers which cloud this Sovereign runs on, as its variables
// document says it, and the fields its profile asks of every key.
func cloudOfKey(ctx context.Context, variable func(string) (string, bool, error), profile func(context.Context) (*cloudprofile.Profile, error)) (ownerkey.Cloud, error) {
	provider, _, err := variable("PROVIDER")
	if err != nil {
		return ownerkey.Cloud{}, err
	}
	mode, _, err := variable("CLOUD_CREDENTIAL_MODE")
	if err != nil {
		return ownerkey.Cloud{}, err
	}
	c := ownerkey.Cloud{Provider: provider, Minted: mode == "minted"}
	if p, err := profile(ctx); err == nil && (p.Metadata.Name == provider || p.Spec.Extends == provider) {
		for _, f := range p.Spec.Credentials.Fields {
			if f.Required {
				c.Fields = append(c.Fields, f.Key)
			}
		}
	}
	return c, nil // without the profile the status may still record the fields
}

func cloudKeyPages(ctx context.Context, log *slog.Logger, provider string, variable func(string) (string, bool, error), profile func(context.Context) (*cloudprofile.Profile, error)) ownerkey.Pages {
	var pages ownerkey.Pages
	if p, err := profile(ctx); err != nil {
		log.Warn("cloud key: the notice has no steps, the profile is unreadable", "err", err)
	} else if (p.Metadata.Name == provider || p.Spec.Extends == provider) && p.Spec.Identity.Console != nil {
		pages.AccessKeys, pages.Steps = p.Spec.Identity.Console.AccessKeysURL, p.Spec.Identity.Console.Steps
	}
	for key, into := range map[string]*string{"CLOUD_ACCESS_KEYS_URL": &pages.AccessKeys, "CLOUD_CONSOLE_SIGN_IN_URL": &pages.SignIn} {
		if v, ok, err := variable(key); err != nil {
			log.Warn("cloud key: the variables document is unreadable", "key", key, "err", err)
		} else if ok && v != "" {
			*into = v
		}
	}
	return pages
}
