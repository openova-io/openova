//go:build !long

package transition

// The tests of a pull request: a fixed part of the orders of long_test.go.
const (
	long         = false
	randomSeed   = 639
	randomOrders = 1000
)
