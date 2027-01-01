//go:build !long

package transition

// The tests of a pull request: a fixed part of the orders of long_test.go.
const (
	long         = false
	randomSeed   = 639
	randomOrders = 1000
	delaySeed    = 700000
	delayOrders  = 150 // of two regions, twice as many of three
)
