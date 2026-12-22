// Package mailsignon holds the test of one contract: where the mail Application
// of an Organization takes its sign-on client secret from.
//
// The mail chart reads the Secret the per-Organization Keycloak writes by
// name, exactly as bp-wordpress-tenant reads wordpress-oidc-client-secret. It
// renders no ExternalSecret (no component writes an OpenBao key for this
// client, so one would stay not ready and fail the install on the wait) and no
// copy of its own (a second Helm owner of a Secret bp-keycloak owns, holding a
// secret the realm does not know). The values that say so are in the mail
// template of internal/handler/organization_gitops.go; the test is here because
// new code does not go into the handler package.
package mailsignon
