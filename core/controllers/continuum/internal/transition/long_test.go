//go:build long

package transition

// go test -tags long: every order of every grid, and many more random ones. The
// workflow continuum-long-tests runs it when a person starts it.
const (
	long         = true
	randomSeed   = 640
	randomOrders = 10000
	delaySeed    = 700000
	delayOrders  = 10000 // of two regions, twice as many of three
)
