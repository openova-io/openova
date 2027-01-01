package auth

import (
	"encoding/json"
	"regexp"
)

// projectName is the form of a project's name: a DNS label of small ASCII
// letters, digits and dashes. A name has exactly one spelling, so two names
// are the same project only when their bytes are equal.
var projectName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// IsProjectName reports whether name has the form of a project's name.
func IsProjectName(name string) bool { return projectName.MatchString(name) }

// ProjectLimit is the claim project of an agent token: the one project whose
// Applications the agent may create and change
// (docs/contracts/model-contract.md section 2.1). The zero value is a token
// without the claim, which is limited to no project.
//
// A claim that is there and names no project (empty, null, not a string, any
// spelling IsProjectName refuses) is still a limit: Set is true, Valid is
// false, and such a token changes nothing.
type ProjectLimit struct {
	Set  bool
	Name string
}

// Valid reports whether the limit names a project.
func (p ProjectLimit) Valid() bool { return p.Set && IsProjectName(p.Name) }

// UnmarshalJSON records that the claim is there, whatever it holds. It never
// fails: a claim that is no string is a limit without a name.
func (p *ProjectLimit) UnmarshalJSON(data []byte) error {
	*p = ProjectLimit{Set: true}
	var name string
	if json.Unmarshal(data, &name) == nil {
		p.Name = name
	}
	return nil
}

// MarshalJSON writes the name; a token without the claim has no field
// (omitzero on Claims.Project).
func (p ProjectLimit) MarshalJSON() ([]byte, error) { return json.Marshal(p.Name) }
