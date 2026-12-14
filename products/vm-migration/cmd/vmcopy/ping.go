package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
	"github.com/openova-io/openova/products/vm-migration/internal/vsphere"
)

// sourceOptions are the flags of a command that signs in to a vCenter or ESXi
// host and only reads from it.
type sourceOptions struct {
	providerURL  string
	thumbprint   string
	caBundleFile string
	usernameFile string
	passwordFile string
}

// declareSource adds the flags that say where the source is and how to sign in.
func declareSource(fs *flag.FlagSet, o *sourceOptions) {
	fs.StringVar(&o.providerURL, "provider-url", "", "the SDK address of the vCenter or ESXi host, https://host/sdk (required)")
	fs.StringVar(&o.thumbprint, "thumbprint", "", "the SHA-1 or SHA-256 thumbprint of the certificate of --provider-url, hexadecimal pairs separated by colons (required)")
	fs.StringVar(&o.caBundleFile, "ca-bundle-file", "", "a PEM file of the CAs that sign the certificate of --provider-url")
	fs.StringVar(&o.usernameFile, "username-file", "/var/run/secrets/openova/username", "the file that holds the user name for --provider-url, read at every sign-in")
	fs.StringVar(&o.passwordFile, "password-file", "/var/run/secrets/openova/password", "the file that holds the secret for --provider-url, read at every sign-in")
}

func (o sourceOptions) check() error {
	switch {
	case o.providerURL == "":
		return errors.New("--provider-url is required")
	case o.thumbprint == "":
		return errors.New("--thumbprint is required")
	case vsphere.ValidThumbprint(o.thumbprint) != nil:
		return fmt.Errorf("--thumbprint: %w", vsphere.ValidThumbprint(o.thumbprint))
	case o.usernameFile == "" || o.passwordFile == "":
		return errors.New("--username-file and --password-file cannot be empty")
	}
	return nil
}

// signIn opens a session with the source. The caller closes it with signOut.
func (o sourceOptions) signIn(ctx context.Context) (*vsphere.Client, *result.Error) {
	ca := ""
	if o.caBundleFile != "" {
		b, err := os.ReadFile(filepath.Clean(o.caBundleFile))
		if err != nil {
			return nil, failure(ctx, result.LoginFailed, fmt.Errorf("read the CA bundle: %w", err))
		}
		ca = string(b)
	}
	c, err := vsphere.New(ctx, o.providerURL, o.thumbprint, ca, o.usernameFile, o.passwordFile)
	if err != nil {
		return nil, failure(ctx, sourceReason(err), err)
	}
	return c, nil
}

// sourceReason names why talking to the source failed. A certificate without
// the pinned thumbprint, an account the source turned away and a login file
// that cannot be read stay failed until the provider's spec changes. Any other
// failure, a source that does not answer or answers with an error page, is a
// failed read, which the controller tries again.
func sourceReason(err error) result.Reason {
	var unreadable *fs.PathError
	switch {
	case errors.Is(err, vsphere.ErrThumbprintMismatch):
		return result.ThumbprintMismatch
	case fault.Is(err, &types.InvalidLogin{}), fault.Is(err, &types.NoPermission{}), errors.As(err, &unreadable):
		return result.LoginFailed
	}
	return result.ReadFailed
}

// signOut ends the session, also after the command was stopped.
func signOut(ctx context.Context, log io.Writer, c *vsphere.Client) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signOutTimeout)
	defer cancel()
	if err := c.Close(cctx); err != nil {
		say(log, "vmcopy: %v\n", err)
	}
}

// pingData is the data of a ping: what the source says it is.
type pingData struct {
	Product      string `json:"product"`
	InstanceUUID string `json:"instanceUUID"`
}

func (a *app) pingFlags(fs *flag.FlagSet) func() (command, error) {
	o := sourceOptions{}
	declareSource(fs, &o)
	return func() (command, error) {
		if err := o.check(); err != nil {
			return nil, err
		}
		return func(ctx context.Context, log io.Writer) result.Result { return ping(ctx, log, o) }, nil
	}
}

// ping signs in to the source and reports its product and instance identifier.
func ping(ctx context.Context, log io.Writer, o sourceOptions) result.Result {
	res := result.Result{}
	c, fail := o.signIn(ctx)
	if fail != nil {
		res.Error = fail
		return res
	}
	defer signOut(ctx, log, c)
	product, uuid, err := c.Ping(ctx)
	if err != nil {
		res.Error = failure(ctx, sourceReason(err), err)
		return res
	}
	data, err := json.Marshal(pingData{Product: product, InstanceUUID: uuid})
	if err != nil {
		res.Error = result.Fail(result.ReadFailed, err.Error())
		return res
	}
	res.Data = data
	res.OK = true
	return res
}
