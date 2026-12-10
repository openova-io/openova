package handler

import (
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// newTestTenantIndex returns an empty console index for a test. The argument
// is the directory the deleted flat-file registry used to take; the index
// keeps nothing on disk, so it is ignored.
func newTestTenantIndex(string) (*TenantIndex, error) {
	return NewTenantIndex(), nil
}

// seedIndex adds one registration, as a test stands in for the Organization
// object or the pipeline record the index derives it from in production.
func seedIndex(x *TenantIndex, t store.TenantRegistration) error {
	x.Replace(append(x.List(), t))
	return nil
}
