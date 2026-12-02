package compliance

import (
	"reflect"
	"sync"
	"time"
)

// DefaultSentMaxAge is how long Sent counts a recorded value as delivered
// when Sent.MaxAge is zero.
const DefaultSentMaxAge = 10 * time.Minute

// Sent remembers, per cluster, the last value published under each key, so
// that a publisher sends a value again only when it changed: the aggregator
// sends one score frame per changed score, not one per event that touched a
// subject. Two values are equal when reflect.DeepEqual holds after every
// time.Time field of a struct value is zeroed: the instant a value was
// computed is not a change of it. A value counts as delivered for MaxAge
// only: an equal value recorded longer ago is a change again, so a
// destination that lost a value or let it expire (the KV bucket
// policy-rollup keeps a key 168h) receives it again, and the values recorded
// longer ago are dropped, so the keys of a removed cluster, or of a subject
// whose removal was never seen, do not stay. The zero Sent is ready; it is
// safe for concurrent use.
type Sent struct {
	MaxAge time.Duration    // zero is DefaultSentMaxAge
	Now    func() time.Time // the clock; nil is time.Now

	mu    sync.Mutex
	last  map[string]map[string]sentValue
	swept time.Time // when the values older than MaxAge were last dropped
}

// sentValue is a recorded value and the instant it was recorded.
type sentValue struct {
	v  any
	at time.Time
}

// Changed records v as the last value of the key in the cluster and reports
// whether it differs from the value recorded before, or that value was
// recorded MaxAge ago or longer. The first value of a key is a change.
func (s *Sent) Changed(cluster, key string, v any) bool {
	v = unstamped(v)
	s.mu.Lock()
	defer s.mu.Unlock()
	now, maxAge := time.Now(), s.MaxAge
	if s.Now != nil {
		now = s.Now()
	}
	if maxAge <= 0 {
		maxAge = DefaultSentMaxAge
	}
	if now.Sub(s.swept) >= maxAge {
		s.swept = now
		for c, byKey := range s.last {
			for k, prev := range byKey {
				if now.Sub(prev.at) >= maxAge {
					delete(byKey, k)
				}
			}
			if len(byKey) == 0 {
				delete(s.last, c)
			}
		}
	}
	if s.last == nil {
		s.last = map[string]map[string]sentValue{}
	}
	byKey := s.last[cluster]
	if byKey == nil {
		byKey = map[string]sentValue{}
		s.last[cluster] = byKey
	}
	if prev, ok := byKey[key]; ok && now.Sub(prev.at) < maxAge && reflect.DeepEqual(prev.v, v) {
		return false
	}
	byKey[key] = sentValue{v, now}
	return true
}

// Forget drops the value of the key in the cluster: its subject is gone, so
// the memory does not grow with the subjects that come and go, or the value
// did not reach a destination; a value of the key that comes next is a change.
func (s *Sent) Forget(cluster, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.last[cluster], key)
}

var timeType = reflect.TypeFor[time.Time]()

// unstamped returns v with every exported time.Time field zeroed when v is a
// struct, else v.
func unstamped(v any) any {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Struct {
		return v
	}
	cp := reflect.New(rv.Type()).Elem()
	cp.Set(rv)
	for i := range cp.NumField() {
		if f := cp.Field(i); f.Type() == timeType && f.CanSet() {
			f.SetZero()
		}
	}
	return cp.Interface()
}
