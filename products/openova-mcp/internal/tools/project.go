// project.go — what a caller whose agent token is limited to a project sees
// and may call (the claim `project`, docs/contracts/model-contract.md section
// 2.1), and the tools update_application and remove_staged_application, which
// only such a caller has.
//
// The limit is the catalyst-api's: it refuses a change outside the project
// whatever this server offers (internal/agentproject there). Here it decides
// which tools the model is shown and what their descriptions say, so that the
// model does not try what would be refused.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/openova-io/openova/products/openova-mcp/internal/catalystapi"
	"github.com/openova-io/openova/products/openova-mcp/internal/identity"
)

// ProjectUse says what a tool is to a caller that is limited to a project.
// The zero value keeps such a caller out, so a tool added without a thought
// for the limit is not offered to it.
type ProjectUse int

const (
	// NotLimited: only a caller without a limit.
	NotLimited ProjectUse = iota
	// Reads: the tool changes nothing, so the limit does not touch it.
	Reads
	// AlsoLimited: every caller; a limited one stays inside its project.
	AlsoLimited
	// OnlyLimited: only a caller that is limited to a project.
	OnlyLimited
)

// offeredTo reports whether the limit of id lets it use a tool of this use. A
// limit that names no project leaves the tools that read.
func (u ProjectUse) offeredTo(id *identity.Identity) bool {
	switch {
	case u == Reads:
		return true
	case !id.ProjectLimited:
		return u != OnlyLimited
	default:
		return id.Project != "" && u != NotLimited
	}
}

// describedFor is t with the limit of id in its description, for a tool that
// changes something.
func describedFor(t Tool, id *identity.Identity) Tool {
	if id.Project != "" && t.Name == removeStagedApplication {
		t.Description += fmt.Sprintf(" LIMIT OF THIS AGENT: it works for the project %q alone, and removes only what it staged in that project itself.", id.Project)
	} else if id.Project != "" && t.Project != Reads {
		t.Description += fmt.Sprintf(" LIMIT OF THIS AGENT: it works for the project %q alone. What it creates belongs to that project, and it can change no Application that does not; such a request is refused and changes nothing."+
			" Of the parameters it may set, change or remove the number of instances (an integer that the Blueprint's configSchema calls replicas or instances) and those that the configSchema marks x-catalyst-agent-settable, and never one called enabled. Every other parameter, also a number, a switch or a choice, is a person's to set: leave it out. A parameter that only a newer version marks is set after the Application has that version, in a change of its own. A refusal names the parameter and lists those the agent may set.", id.Project)
		if t.Name == "create_application" {
			t.Description += " It installs only a listed Blueprint that says an agent may install it (spec.agentInstallable), at the one version the catalog of the cluster has; a refusal names those, and a person installs any other. The name it gives is 1 to 40 small letters, digits and hyphens, a letter first. Neither it nor a name in use outside the project may begin with the other and a hyphen: beside \"wiki\" the names \"wiki-db\" and \"wiki-rtz-a\" are refused. A Blueprint that does not declare multiInstance runs once in an Organization: a second Application of it is refused under any name. The image of a staging, a Blueprint with spec.agentRemovable, is one of the Organization in the registry of this installation: <registry>/<Organization>/<path>@sha256:<digest>; a refusal names the registry."
		}
	}
	return t
}

// applicationNamePattern is the form of an Application's name.
var applicationNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// updateApplicationTool is the tool update_application.
func updateApplicationTool() Tool {
	return Tool{
		Name: "update_application",
		Description: "Change an Application of the agent's own project: its Blueprint version, its parameters, or both. Give only the parameters that change: every other one stays as it is, null removes one, and a list is replaced as a whole. " +
			"list_applications shows the project of each Application; one of another project, or of none, is refused and stays as it is. " +
			"The catalyst-api commits the change to the Organization's Git repository and Flux applies it; until it is applied the result is its change identifier and \"committed; not yet applied\". " +
			"The tool does not rename an Application, move it to other regions, hand it to another project or uninstall it: a person does that in the console. A staging that this agent made itself is removed with remove_staged_application. Requires an agent that acts for a person of tier admin and is limited to a project.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"name"},
			"properties": map[string]any{
				"name":       map[string]any{"type": "string", "description": "Name of the Application (metadata.name), as list_applications gives it."},
				"version":    map[string]any{"type": "string", "description": "The Blueprint version to move to, e.g. 1.2.4. Only the one that the catalog of the cluster has now, which list_blueprints shows as version; a refusal names it. Optional: left out, the version stays."},
				"parameters": map[string]any{"type": "object", "description": "The Blueprint parameters to change, merged into the Application's own; the result is validated against the Blueprint's configSchema by the catalyst-api. Optional: left out, the parameters stay.", "additionalProperties": true},
			},
		},
		RequiredContext: identity.ContextOrganization,
		MinTier:         identity.TierAdmin,
		Project:         OnlyLimited,
		Handler:         handleUpdateApplication,
	}
}

// handleUpdateApplication changes one Application through
// PUT /api/v1/org/applications/{name} with the caller's own bearer. That route
// takes the whole tree of parameters, so the ones given are first merged into
// those the Application's file in Git holds, and the change is sent on
// condition that the file has not moved since: a change made in between is
// never overwritten.
func handleUpdateApplication(ctx context.Context, id *identity.Identity, api *catalystapi.Client, args json.RawMessage) (any, error) {
	if api == nil {
		return nil, fmt.Errorf("catalyst-api client not configured")
	}
	var in struct {
		Name       string         `json:"name"`
		Version    string         `json:"version"`
		Parameters map[string]any `json:"parameters"`
	}
	if len(args) > 0 {
		if err := decodeNumbers(args, &in, true); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}
	if in.Name == "" {
		return nil, fmt.Errorf("missing required argument: name")
	}
	if !applicationNamePattern.MatchString(in.Name) {
		return nil, fmt.Errorf("%q is not the name of an Application: 1 to 63 small letters, digits and hyphens", in.Name)
	}
	req := catalystapi.UpdateApplicationRequest{Version: strings.TrimSpace(in.Version)}
	if req.Version == "" && len(in.Parameters) == 0 {
		return nil, fmt.Errorf("nothing to change: give a version, parameters, or both")
	}
	revision := ""
	if len(in.Parameters) > 0 {
		committed, rev, err := api.CommittedParameters(ctx, in.Name, bearerOf(id))
		if err != nil {
			return nil, err
		}
		stands := map[string]any{}
		if len(committed) > 0 {
			if err := decodeNumbers(committed, &stands, false); err != nil {
				return nil, fmt.Errorf("catalyst-api: the parameters of %s: %w", in.Name, err)
			}
		}
		if rev == "" {
			return nil, fmt.Errorf("catalyst-api: the parameters of %s came without a revision, so they are not changed", in.Name)
		}
		if req.Parameters, err = json.Marshal(merged(stands, in.Parameters)); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
		revision = rev
	}
	out, err := api.UpdateApplicationOrg(ctx, in.Name, req, revision, bearerOf(id))
	if err != nil {
		return nil, err
	}
	return createApplicationResult(out), nil
}

// removeStagedApplication is the name of the tool that removes a staging.
const removeStagedApplication = "remove_staged_application"

func removeStagedApplicationTool() Tool {
	return Tool{
		Name: removeStagedApplication,
		Description: "Remove a staging: an Application of a Blueprint with spec.agentRemovable that this same agent installed in its own project with create_application. Its host stops answering and its objects are deleted; the image stays where it is, so create_application brings the staging back. " +
			"Any other Application is refused and stays as it is: one that a person or another agent installed, one of another project or Organization, and one of any other Blueprint. A person uninstalls those in the console. " +
			"The catalyst-api commits the removal to the Organization's Git repository and Flux applies it; until it is applied the result says so, and the same call again is harmless. Requires an agent that acts for a person of tier admin and is limited to a project.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"name"},
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "Name of the staging (metadata.name), as create_application was given it."},
			},
		},
		RequiredContext: identity.ContextOrganization,
		MinTier:         identity.TierAdmin,
		Project:         OnlyLimited,
		Handler:         handleRemoveStagedApplication,
	}
}

// handleRemoveStagedApplication sends DELETE /api/v1/org/applications/{name}
// with the caller's own bearer. Whether the Application is a staging of this
// agent is the catalyst-api's to say: this server asks and decides nothing.
func handleRemoveStagedApplication(ctx context.Context, id *identity.Identity, api *catalystapi.Client, args json.RawMessage) (any, error) {
	if api == nil {
		return nil, fmt.Errorf("catalyst-api client not configured")
	}
	var in struct {
		Name string `json:"name"`
	}
	if len(args) > 0 {
		if err := decodeNumbers(args, &in, true); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}
	if !applicationNamePattern.MatchString(in.Name) {
		return nil, fmt.Errorf("%q is not the name of an Application: 1 to 63 small letters, digits and hyphens", in.Name)
	}
	out, err := api.RemoveApplicationOrg(ctx, in.Name, bearerOf(id))
	if err != nil {
		return nil, err
	}
	return createApplicationResult(out), nil
}

// merged is base with patch laid over it as JSON Merge Patch does (RFC 7386):
// an object is merged member by member, null removes a member, anything else
// replaces what stood there. The result is never nil.
func merged(base, patch map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(patch))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range patch {
		switch p := v.(type) {
		case nil:
			delete(out, k)
		case map[string]any:
			b, _ := out[k].(map[string]any)
			out[k] = merged(b, p)
		default:
			out[k] = v
		}
	}
	return out
}

// decodeNumbers reads one JSON value into v and keeps each number as it is
// written; strict refuses a field v does not have.
func decodeNumbers(raw []byte, v any, strict bool) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one JSON value")
	}
	return nil
}
