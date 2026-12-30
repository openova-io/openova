package main

import (
	"log"
	"os"
	"strings"
)

// keySetFileVar names the file that holds the published signer key set
// (`signers.jwks`). The stdio server reads it at every call: a set replaced in
// it, when the Sovereign renews its session key, counts from the next call on
// with no restart. The Service deployment reads OPENOVA_MCP_RS256_PUBKEY_SET
// at start, and the renewal restarts it.
const keySetFileVar = "OPENOVA_MCP_RS256_PUBKEY_SET_FILE"

// keySetFile is the content of the key-set file; empty when there is none.
func keySetFile() string {
	path := strings.TrimSpace(os.Getenv(keySetFileVar))
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path) // #nosec G304 G703 -- the path is configuration
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// publishedKeySet is the key set a starting server uses: the content of the
// file, else the set in the environment.
func publishedKeySet() string {
	if set := keySetFile(); set != "" {
		return set
	}
	return strings.TrimSpace(os.Getenv("OPENOVA_MCP_RS256_PUBKEY_SET"))
}

// followKeySet takes the key set of the file into use when it changed. A file
// that is missing or empty for a moment changes nothing: the set in the
// environment is the one from the start, and may hold a replaced key.
func (s *server) followKeySet() {
	set := keySetFile()
	if set == "" || set == s.keySet || verifyMode() != "rs256" {
		return
	}
	r, err := resolverFor(set)
	if err != nil {
		log.Printf("the changed signer key set is not used: %v", err)
		return
	}
	s.resolver, s.keySet = r, set
}
