package firstboot

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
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

// registryLogin returns the seed line of the release registry's login for
// the account user and its secret token: loginVariable, "=", then the
// standard base64 of the registry configuration, the bytes today's template
// writes with base64encode(jsonencode(...)): keys sorted, no spaces, "<", ">"
// and "&" escaped. The line holds the token: it goes only into the seed file.
func registryLogin(user, token string) ([]byte, error) {
	doc, err := json.Marshal(map[string]any{"auths": map[string]any{releaseRegistry: map[string]string{
		"auth":     base64.StdEncoding.EncodeToString([]byte(user + ":" + token)),
		"password": token,
		"username": user,
	}}})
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
	user, token := v.Str("ghcr_pull_user"), v.Str("ghcr_pull_token")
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
	line, err := registryLogin(user, token)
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
