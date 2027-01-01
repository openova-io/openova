//go:build long

package transition

// go test -tags long: every order of every grid, and many more random ones. The
// workflow continuum-long-tests runs it each night.
const (
	long         = true
	randomSeed   = 640
	randomOrders = 10000
)
