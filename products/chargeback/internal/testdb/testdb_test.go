package testdb

import "testing"

// TestTheDatabaseIsThereInCI fails the module's run in CI when the job gives
// no database: also the tests that skip on EnvVar by themselves then cannot
// pass as skipped.
func TestTheDatabaseIsThereInCI(t *testing.T) { Require(t) }
