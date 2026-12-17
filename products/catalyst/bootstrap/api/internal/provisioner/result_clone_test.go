package provisioner

import (
	"reflect"
	"testing"
)

// TestResultClone_SharesNoMemory fills every field of Result, then checks that the clone
// holds equal values and that no map, slice or pointer field of the clone points at the
// original's memory. A field added to Result later that Clone does not copy fails here,
// before a record saved outside dep.mu can share it with the Phase-1 watch.
func TestResultClone_SharesNoMemory(t *testing.T) {
	if (*Result)(nil).Clone() != nil {
		t.Fatal("Clone of a nil Result is not nil")
	}
	orig := &Result{}
	v := reflect.ValueOf(orig).Elem()
	for i := 0; i < v.NumField(); i++ {
		fillResultField(t, v.Type().Field(i).Name, v.Field(i))
	}

	c := orig.Clone()
	if !reflect.DeepEqual(c, orig) {
		t.Fatalf("the clone differs from the original:\n%+v\n%+v", *c, *orig)
	}
	cv := reflect.ValueOf(c).Elem()
	for i := 0; i < v.NumField(); i++ {
		switch f := v.Field(i); f.Kind() {
		case reflect.Map, reflect.Slice, reflect.Pointer:
			if f.Pointer() == cv.Field(i).Pointer() {
				t.Errorf("Result.%s: the clone shares the original's %s", v.Type().Field(i).Name, f.Kind())
			}
		}
	}
}

// fillResultField gives f a non-zero value: one entry in a map, one element in a slice, a
// new value behind a pointer, and a non-zero value in a string, bool or number.
func fillResultField(t *testing.T, name string, f reflect.Value) {
	t.Helper()
	switch f.Kind() {
	case reflect.String:
		f.SetString(name)
	case reflect.Bool:
		f.SetBool(true)
	case reflect.Int, reflect.Int64:
		f.SetInt(7)
	case reflect.Map:
		m := reflect.MakeMap(f.Type())
		m.SetMapIndex(reflect.New(f.Type().Key()).Elem(), reflect.New(f.Type().Elem()).Elem())
		f.Set(m)
	case reflect.Slice:
		f.Set(reflect.MakeSlice(f.Type(), 1, 1))
	case reflect.Pointer:
		f.Set(reflect.New(f.Type().Elem()))
	default:
		t.Fatalf("Result.%s is a %s: teach fillResultField and Clone about it", name, f.Kind())
	}
}
