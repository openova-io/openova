package pivot

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
)

// The settings of a cloud call that provider-identity takes beside the key.
// The names are those of the engine (catalyst-api, CloudCallKeys and region).
const (
	settingRegion      = "region"
	settingAPIDomain   = "cloud_api_domain"
	settingInsecureTLS = "cloud_api_insecure_tls"
)

// ProbeInput is the standard input of provider-identity probe for the key
// creds. vars are the variables of the bootstrap run of that key's cloud. A
// cloud whose API address belongs to one installation has it there, and its
// pack cannot ask without it, so the call gets the address, the TLS setting and
// the region the module itself uses, that of the first entry of regions. The
// variables of every other cloud name no API address, and its call gets nothing
// but the key. creds is left as it is: a setting is no part of a stored key.
func ProbeInput(vars []byte, creds map[string]string) ([]byte, error) {
	in, err := callCredentials(vars, creds)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]interface{}{"credentials": in})
}

// callCredentials are creds with the settings of a call to their cloud.
func callCredentials(vars []byte, creds map[string]string) (map[string]string, error) {
	var run map[string]json.RawMessage
	if json.Unmarshal(vars, &run) != nil {
		return nil, errors.New("the variables of the bootstrap run are not a JSON object")
	}
	var domain string
	if json.Unmarshal(run[settingAPIDomain], &domain) != nil || domain == "" {
		return creds, nil
	}
	in := maps.Clone(creds)
	in[settingAPIDomain] = domain
	var tls interface{}
	if json.Unmarshal(run[settingInsecureTLS], &tls) == nil && tls != nil {
		in[settingInsecureTLS] = fmt.Sprint(tls)
	}
	var regions []struct {
		CloudRegion string `json:"cloud_region"`
	}
	if json.Unmarshal(run["regions"], &regions) == nil && len(regions) > 0 {
		in[settingRegion] = regions[0].CloudRegion
	}
	return in, nil
}
