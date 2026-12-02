package compliance

import (
	"reflect"
	"sync"
	"time"
)

// Sent remembers, per cluster, the last value published under each key, so
// that a publisher sends a value again only when it changed: the aggregator
// sends one score frame per changed score, not one per event that touched a
// subject. Two values are equal when reflect.DeepEqual holds after every
// time.Time field of a struct value is zeroed: the instant a value was
// computed is not a change of it. The zero Sent is ready; it is safe for
// concurrent use.
type Sent struct {
	mu   sync.Mutex
	last map[string]map[string]any
}

// Changed records v as the last value of the key in the cluster and reports
// whether it differs from the value recorded before. The first value of a
// key is a change.
func (s *Sent) Changed(cluster, key string, v any) bool {
	v = unstamped(v)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		s.last = map[string]map[string]any{}
	}
	byKey := s.last[cluster]
	if byKey == nil {
		byKey = map[string]any{}
		s.last[cluster] = byKey
	}
	if prev, ok := byKey[key]; ok && reflect.DeepEqual(prev, v) {
		return false
	}
	byKey[key] = v
	return true
}

// Forget drops the value of the key in the cluster: its subject is gone, so
// the memory does not grow with the subjects that come and go, and a value
// of the key that comes back is a change.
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
