package identity

import (
	"encoding/json"
	"regexp"
)

// projectNamePattern is the form of a project's name, the same as in
// catalyst-api (internal/auth, IsProjectName).
var projectNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// projectClaim is the claim `project` of an agent token: the one project
// whose Applications the agent may create and change
// (docs/contracts/model-contract.md section 2.1). The zero value is a token
// without the claim. A claim that is there and names no project is still a
// limit: the caller then changes nothing.
type projectClaim struct {
	set  bool
	name string
}

// UnmarshalJSON records that the claim is there, whatever it holds; it never
// fails, and keeps only a name of the right form.
func (p *projectClaim) UnmarshalJSON(data []byte) error {
	*p = projectClaim{set: true}
	var name string
	if json.Unmarshal(data, &name) == nil && projectNamePattern.MatchString(name) {
		p.name = name
	}
	return nil
}
