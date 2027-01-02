package orgaccess

import (
	"context"
	"net/http"
	"strings"
)

// A developer changes the Applications of the Environments that the
// Organization's record names for the person, and nothing else (ACC-671). The
// guard lets such a person through to the routes of changesAnApplication alone
// and hands on the Environments; package envgate, which wraps those routes,
// holds the change to them. Every other route refuses a developer, also one
// that is added later.

// roleDeveloper is the one role to which Environments give anything.
const roleDeveloper = "developer"

// ApplicationsPath is the route that installs into the caller's own
// Organization; one Application is below it.
const ApplicationsPath = "/api/v1/org/applications"

// InstancesPath is the route of the console's dialog "New instance", which
// installs into the caller's own Organization too.
const InstancesPath = "/catalyst/v1/apps/instances"

type limitKey struct{}

func withLimit(ctx context.Context, environments []string) context.Context {
	return context.WithValue(ctx, limitKey{}, environments)
}

// LimitOf returns the only Environments in which the request of ctx may change
// an Application. Without limited the role sets no such bound.
func LimitOf(ctx context.Context) (environments []string, limited bool) {
	environments, limited = ctx.Value(limitKey{}).([]string)
	return environments, limited
}

// developerLimit returns the Environments in which p may make the change, or
// nothing when it is not a developer's to make.
func developerLimit(p person, method, path string) []string {
	if strings.ToLower(strings.TrimSpace(p.role)) != roleDeveloper || !changesAnApplication(method, path) {
		return nil
	}
	return p.entry.Environments
}

// changesAnApplication reports whether the request installs, changes or removes
// one Application.
func changesAnApplication(method, path string) bool {
	if method == http.MethodPost {
		return path == ApplicationsPath || path == InstancesPath
	}
	name, below := strings.CutPrefix(path, ApplicationsPath+"/")
	return below && name != "" && !strings.Contains(name, "/") && (method == http.MethodPut || method == http.MethodDelete)
}

// isPreview reports whether the request asks what an upgrade or another
// placement of one Application would do.
func isPreview(method, path string) bool {
	name, below := strings.CutPrefix(path, ApplicationsPath+"/")
	if method != http.MethodPost || !below {
		return false
	}
	name, what, _ := strings.Cut(name, "/")
	return name != "" && (what == "upgrade/preview" || what == "topology/preview")
}

// ApplicationsRight is where a person may install, change and remove
// Applications: everywhere in the Organization, or in Environments alone.
// The console offers its buttons by it; the guard decides.
type ApplicationsRight struct {
	All          bool     `json:"all"`
	Environments []string `json:"environments"`
}

// ApplicationsOf returns that right of the person with email, and nil when the
// record cannot be read.
func (a Records) ApplicationsOf(ctx context.Context, scope Scope, email string) *ApplicationsRight {
	p, err := a.personOf(ctx, scope, email)
	if err != nil && p.role == "" {
		return nil
	}
	return &ApplicationsRight{
		All:          rightOf(p.role) >= rightChange,
		Environments: append([]string{}, developerLimit(p, http.MethodPost, ApplicationsPath)...),
	}
}
