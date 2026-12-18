package store_test

import (
	"os/exec"
	"syscall"
	"testing"

	"github.com/openova-io/openova/products/fingate/internal/pgtest"
)

// TestMain gives the PostgreSQL tests a throwaway server when FINGATE_TEST_POSTGRES=local asks for one;
// a non-nil cred runs the server programs as that user, because PostgreSQL refuses root.
func TestMain(m *testing.M) {
	pgtest.Main(m, func(cred *syscall.Credential, name string, args ...string) ([]byte, error) {
		c := exec.Command(name, args...)
		if cred != nil {
			c.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
		}
		return c.CombinedOutput()
	})
}
