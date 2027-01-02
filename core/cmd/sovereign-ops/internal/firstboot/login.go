package firstboot

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// seedName is the staged file the kit's seed Secret is made from (the seed
// step reads its placed copy).
const seedName = "bootstrap-seed.env"

// loginVariable is the seed's variable that carries the release registry's
// login, a whole registry configuration in standard base64.
const loginVariable = "GHCR_PULL_DOCKERCONFIGJSON"

// releaseRegistry is the host the release registry's login is for.
const releaseRegistry = "ghcr.io"

// hostedImages is the name the platform's own images carry. The kubelet picks
// a login by an image's name, and the nodes of a Sovereign that consumes its
// own registry send those pulls there, so the own login stands under this name
// too, as the registry's chart keeps it (platform/harbor, pull-robot-job.yaml).
const hostedImages = releaseRegistry + "/openova-io/openova"

// consumesOwn tells whether the machine takes everything from the Sovereign's
// own registry: SOVEREIGN_CONSUME is local, in a region or on a node that is
// added after the hand-over.
func (v Values) consumesOwn() bool { return v.Vars()["SOVEREIGN_CONSUME"] == "local" }

// ownLogin is the login of the Sovereign's own registry. Its user stands in the
// variables (REGISTRY_PULL_USER) only while the password beside it is the own
// registry's, so without it there is no such login: the password may then be
// the parent's, and it is offered to nobody.
func (v Values) ownLogin() (user, password string, ok bool) {
	user, password = v.Vars()["REGISTRY_PULL_USER"], v.Str("registry_pull_password")
	return user, password, v.consumesOwn() && user != "" && password != ""
}

// ownHost is the host of the Sovereign's own registry.
func (v Values) ownHost() string {
	return coalesce(v.Str("registry_host"), v.Vars()["LOCAL_REGISTRY_HOST"])
}

// checkOwnLogin refuses values that name the own registry without its login:
// the machine could pull nothing, and no other registry is ever asked. The
// message names keys, never a value.
func checkOwnLogin(v Values) error {
	if _, _, ok := v.ownLogin(); !v.consumesOwn() || ok {
		return nil
	}
	return errors.New("values: SOVEREIGN_CONSUME is local and the login of the Sovereign's own registry is not there " +
		"(variables.REGISTRY_PULL_USER and registry_pull_password): the CronJob cloud-key-replacement writes it into the base inputs")
}

// registryLogin returns the seed line of the release registry's login for
// the account user and its secret token: loginVariable, "=", then the
// standard base64 of the registry configuration, the bytes today's template
// writes with base64encode(jsonencode(...)): keys sorted, no spaces, "<", ">"
// and "&" escaped. The line holds the token: it goes only into the seed file.
// The login stands under each of names.
func registryLogin(user, token string, names ...string) ([]byte, error) {
	auths := map[string]any{}
	for _, n := range names {
		auths[n] = map[string]string{
			"auth":     base64.StdEncoding.EncodeToString([]byte(user + ":" + token)),
			"password": token,
			"username": user,
		}
	}
	doc, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		return nil, fmt.Errorf("the release registry's login: %w", err)
	}
	return []byte(loginVariable + "=" + base64.StdEncoding.EncodeToString(doc)), nil
}

// withLogin returns the seed to place: seed itself when one of its lines
// already sets loginVariable (the template wrote the login), else seed with
// the login composed from the values' account name (ghcr_pull_user, from user
// data or the image's defaults) and token (ghcr_pull_token) appended as one
// line, and whether it composed. A missing part refuses, naming only the
// missing keys, never a value.
func withLogin(seed []byte, v Values) ([]byte, bool, error) {
	for _, line := range bytes.Split(seed, []byte("\n")) {
		if bytes.HasPrefix(line, []byte(loginVariable+"=")) {
			return seed, false, nil
		}
	}
	user, token, names := v.Str("ghcr_pull_user"), v.Str("ghcr_pull_token"), []string{releaseRegistry}
	if u, password, own := v.ownLogin(); own {
		user, token, names = u, password, []string{v.ownHost(), hostedImages}
	}
	var missing []string
	if user == "" {
		missing = append(missing, "ghcr_pull_user")
	}
	if token == "" {
		missing = append(missing, "ghcr_pull_token")
	}
	if len(missing) > 0 {
		return nil, false, fmt.Errorf("%s has no %s line and the values lack: %s", seedName, loginVariable, strings.Join(missing, ", "))
	}
	line, err := registryLogin(user, token, names...)
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, 0, len(seed)+len(line)+2)
	out = append(out, seed...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, line...)
	return append(out, '\n'), true, nil
}
