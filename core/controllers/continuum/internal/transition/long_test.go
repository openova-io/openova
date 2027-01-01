//go:build long

package transition

// go test -tags long -timeout 40m: every order of every grid, and many more random
// ones. No workflow runs it: it is run by hand before a change of the move.
const (
	long         = true
	randomSeed   = 640
	randomOrders = 10000
	delaySeed    = 700000
	delayOrders  = 10000 // of two regions, twice as many of three
)
