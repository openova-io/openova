package storetls

import (
	"errors"
	"fmt"
	"net/url"
)

// The stages of the store's listener (SEC-330), the one value
// global.openbaoListenerStage of the kit, which the chart of each controller
// passes as OPENBAO_LISTENER_STAGE beside the address OPENBAO_ADDR it derives
// from the same value (platform/secrets-lib/chart/templates/_openbao-listener.tpl).
const (
	// StageBothClientsPlain: the server serves both ports, clients dial the
	// plain one. The kit's default.
	StageBothClientsPlain = "both-clients-plain"
	// StageBothClientsTLS: the server serves both ports, clients dial TLS.
	StageBothClientsTLS = "both-clients-tls"
	// StageTLS: the server serves the TLS port alone.
	StageTLS = "tls"
)

// The ports of the store's two listeners.
const (
	PlainPort = 8200
	TLSPort   = 8202
)

// Host is this region's store, the host of the chart helper
// openova.openbao.address.
const Host = "openbao.openbao.svc.cluster.local"

// ErrNoListener is the refusal of a controller given neither the listener
// stage nor the store address: it takes no default for the two.
var ErrNoListener = errors.New("storetls: neither the listener stage (OPENBAO_LISTENER_STAGE) nor the store address (OPENBAO_ADDR) is given")

// ServedPorts is the ports the store serves at stage: both at the two
// transitional stages, where a chart published before the stage still dials
// the plain port, and the TLS port alone at tls. It is the egress a client's
// namespace needs to the store, the same table as portsByListenerStage of
// platform/plane-isolation/chart/values.yaml. An unknown or empty stage is an
// error.
func ServedPorts(stage string) ([]int, error) {
	switch stage {
	case StageTLS:
		return []int{TLSPort}, nil
	case StageBothClientsPlain, StageBothClientsTLS:
		return []int{PlainPort, TLSPort}, nil
	}
	return nil, fmt.Errorf("storetls: unknown listener stage %q (want %s, %s or %s)",
		stage, StageBothClientsPlain, StageBothClientsTLS, StageTLS)
}

// AddressOf is the store address a client dials at stage, the chart helper
// openova.openbao.address: plain http on the plain port at
// both-clients-plain, https on the TLS port at the other two stages.
func AddressOf(stage string) (string, error) {
	if _, err := ServedPorts(stage); err != nil {
		return "", err
	}
	if stage == StageBothClientsPlain {
		return fmt.Sprintf("http://%s:%d", Host, PlainPort), nil
	}
	return fmt.Sprintf("https://%s:%d", Host, TLSPort), nil
}

// StageOf is the listener stage of a controller that was given stage and the
// store address addr derived from it. Both empty is ErrNoListener: there is
// no default. A stage alone is checked and kept. An address alone gives the
// stage, for a controller whose chart, pinned to a version before the stage,
// passes the address only: plain http is both-clients-plain and any other
// address is tls. Given both, they must agree: plain http is the address of
// both-clients-plain alone.
func StageOf(stage, addr string) (string, error) {
	if stage == "" && addr == "" {
		return "", ErrNoListener
	}
	if addr == "" {
		if _, err := ServedPorts(stage); err != nil {
			return "", err
		}
		return stage, nil
	}
	u, err := url.Parse(addr)
	if err != nil {
		return "", fmt.Errorf("storetls: the store address %q: %w", addr, err)
	}
	plain := u.Scheme == "http"
	if stage == "" {
		if plain {
			return StageBothClientsPlain, nil
		}
		return StageTLS, nil
	}
	if _, err := ServedPorts(stage); err != nil {
		return "", err
	}
	if plain != (stage == StageBothClientsPlain) {
		return "", fmt.Errorf("storetls: the store address %s is not the address of the listener stage %s", addr, stage)
	}
	return stage, nil
}

// Listener is the stage and the address of a controller given stage and
// addr (StageOf): an address left empty is the one of the stage
// (AddressOf).
func Listener(stage, addr string) (string, string, error) {
	stage, err := StageOf(stage, addr)
	if err != nil {
		return "", "", err
	}
	if addr == "" {
		if addr, err = AddressOf(stage); err != nil {
			return "", "", err
		}
	}
	return stage, addr, nil
}
