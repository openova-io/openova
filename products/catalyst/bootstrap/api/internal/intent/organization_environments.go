package intent

// The Environments in which a developer of an Organization changes
// Applications (ACC-671): the field environments of an entry of spec.owners.
// This file writes it; orgaccess judges by it at every change.

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
)

// roleDeveloper is the one role that Environments say more about.
const roleDeveloper = "developer"

// EnvironmentError refuses Environments that a person cannot be given. Nothing
// was committed.
type EnvironmentError struct{ Detail string }

func (e *EnvironmentError) Error() string { return "intent: " + e.Detail }

// checkEnvironments refuses environments that a person with role in
// Organization slug cannot be given: each has to be one of the Organization,
// and only a developer has any.
func checkEnvironments(ctx context.Context, d Deps, slug, tenantID, role string, environments *[]string) error {
	if environments == nil || len(*environments) == 0 {
		return nil
	}
	if role != roleDeveloper {
		return &EnvironmentError{Detail: "only a person of the role member is given Environments: an admin changes all of them, a viewer none"}
	}
	have, err := OrganizationEnvironments(ctx, d, slug, tenantID)
	if err != nil {
		return err
	}
	for _, name := range *environments {
		if !slices.Contains(have, name) {
			return &EnvironmentError{Detail: fmt.Sprintf("%q is not an Environment of this Organization", name)}
		}
	}
	return nil
}

// setEnvironments writes environments into an entry that has its role already;
// nil leaves those it has. With another role than developer the field goes, so
// that it gives nothing back when the person is a developer again.
func setEnvironments(entry map[string]interface{}, environments *[]string) {
	switch {
	case entry["role"] != roleDeveloper, environments != nil && len(*environments) == 0:
		delete(entry, orgroster.EnvironmentsField)
	case environments != nil:
		names := slices.Clone(*environments)
		slices.Sort(names)
		list := []interface{}{}
		for _, n := range slices.Compact(names) {
			list = append(list, n)
		}
		entry[orgroster.EnvironmentsField] = list
	}
}

// OrganizationEnvironments returns the names of the Environments of
// Organization slug in order, as their files say. The refusals are those of
// readRecord.
func OrganizationEnvironments(ctx context.Context, d Deps, slug, tenantID string) ([]string, error) {
	if _, err := readRecord(ctx, d, slug, tenantID); err != nil {
		return nil, err
	}
	targets, err := organizationEnvironmentTargets(ctx, d, slug)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return []string{}, nil // no Environment of any Organization has a file
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.Name)
	}
	slices.Sort(names)
	return names, nil
}
