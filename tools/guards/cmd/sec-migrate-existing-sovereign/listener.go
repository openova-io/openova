package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"strings"
)

// The ports and the stage of the OpenBao listener (SEC-330). The kit's clients read the
// stage from OPENBAO_LISTENER_STAGE of flux-system/sovereign-variables: at
// both-clients-plain they dial the plain port; at any other value, or none, they dial the
// TLS port and check it against the listener CA
// (platform/secrets-lib/chart/templates/_openbao-listener.tpl). The migration dials what
// they dial.
const (
	plainPort     = 8200
	tlsPort       = 8202
	stagePlain    = "both-clients-plain"
	listenerCAMap = "openbao-listener-ca"
)

// reach forwards a local port to pod at the listener the kit's clients dial at the present
// stage and returns a client of it.
func (m *migration) reach(pod string) (*bao, func(), error) {
	stage, err := m.k.Out("-n", "flux-system", "get", "configmap", "sovereign-variables", "--ignore-not-found",
		"-o", "jsonpath={.data.OPENBAO_LISTENER_STAGE}")
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(string(stage)) == stagePlain {
		addr, stop, err := m.d.forward(m.k, m.cfg.ns, pod, plainPort)
		if err != nil {
			return nil, nil, err
		}
		return &bao{base: "http://" + addr, hc: m.d.hc}, stop, nil
	}
	ca, err := m.k.Out("-n", m.cfg.ns, "get", "configmap", listenerCAMap, "-o", `jsonpath={.data.ca\.crt}`)
	if err != nil {
		return nil, nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, nil, fmt.Errorf("ConfigMap %s/%s holds no listener CA certificate", m.cfg.ns, listenerCAMap)
	}
	addr, stop, err := m.d.forward(m.k, m.cfg.ns, pod, tlsPort)
	if err != nil {
		return nil, nil, err
	}
	hc := *m.d.hc
	hc.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	return &bao{base: "https://" + addr, hc: &hc}, stop, nil
}
