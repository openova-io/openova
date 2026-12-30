package dispatch

import (
	"crypto/rand"
	"math/big"
	"time"
)

// backoff is the wait before the next attempt: it doubles with each attempt up
// to the limit, and half of it is random, so that rows that failed together do
// not come back together. random returns a number from 0 up to n, without n.
func backoff(base, limit time.Duration, attempt int, random func(n int64) int64) time.Duration {
	d := base
	for i := 1; i < attempt && d < limit; i++ {
		d *= 2
	}
	d = min(d, limit)
	half := d / 2
	return half + time.Duration(random(int64(d-half)+1))
}

func randomBelow(n int64) int64 {
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		return n / 2 // without a random source the wait is still a good one
	}
	return v.Int64()
}
