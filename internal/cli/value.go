package cli

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Value is the interface to the dynamic value stored in a flag.
type Value interface {
	String() string
	Set(string) error
	Type() string
}

// SliceValue is an optional interface implemented by repeatable/slice flag values.
type SliceValue interface {
	Append(string) error
	Replace([]string) error
	GetSlice() []string
}

// DetachedValue may be implemented by custom Value types to support detached
// cloning in CloneDetached without mutating live flag destinations.
type DetachedValue interface {
	CloneDetached() Value
}

type stringValue string

func newStringValue(val string, p *string) *stringValue {
	*p = val
	return (*stringValue)(p)
}

func (s *stringValue) Set(val string) error { *s = stringValue(val); return nil }
func (s *stringValue) String() string       { return string(*s) }
func (s *stringValue) Type() string         { return "string" }

type boolValue bool

func newBoolValue(val bool, p *bool) *boolValue {
	*p = val
	return (*boolValue)(p)
}

func (b *boolValue) Set(s string) error {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	*b = boolValue(v)
	return nil
}

func (b *boolValue) String() string { return strconv.FormatBool(bool(*b)) }
func (b *boolValue) Type() string   { return "bool" }

type intValue int

func newIntValue(val int, p *int) *intValue {
	*p = val
	return (*intValue)(p)
}

func (i *intValue) Set(s string) error {
	v, err := strconv.ParseInt(s, 0, strconv.IntSize)
	if err != nil {
		return err
	}
	*i = intValue(v)
	return nil
}

func (i *intValue) String() string { return strconv.Itoa(int(*i)) }
func (i *intValue) Type() string   { return "int" }

type int64Value int64

func newInt64Value(val int64, p *int64) *int64Value {
	*p = val
	return (*int64Value)(p)
}

func (i *int64Value) Set(s string) error {
	v, err := strconv.ParseInt(s, 0, 64)
	if err != nil {
		return err
	}
	*i = int64Value(v)
	return nil
}

func (i *int64Value) String() string { return strconv.FormatInt(int64(*i), 10) }
func (i *int64Value) Type() string   { return "int64" }

type float64Value float64

func newFloat64Value(val float64, p *float64) *float64Value {
	*p = val
	return (*float64Value)(p)
}

func (f *float64Value) Set(s string) error {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	*f = float64Value(v)
	return nil
}

func (f *float64Value) String() string { return strconv.FormatFloat(float64(*f), 'g', -1, 64) }
func (f *float64Value) Type() string   { return "float64" }

type float32Value float32

func newFloat32Value(val float32, p *float32) *float32Value {
	*p = val
	return (*float32Value)(p)
}

func (f *float32Value) Set(s string) error {
	v, err := strconv.ParseFloat(s, 32)
	if err != nil {
		return err
	}
	*f = float32Value(v)
	return nil
}

func (f *float32Value) String() string { return strconv.FormatFloat(float64(*f), 'g', -1, 32) }
func (f *float32Value) Type() string   { return "float32" }

type durationValue time.Duration

func newDurationValue(val time.Duration, p *time.Duration) *durationValue {
	*p = val
	return (*durationValue)(p)
}

func (d *durationValue) Set(s string) error {
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = durationValue(v)
	return nil
}

func (d *durationValue) String() string { return time.Duration(*d).String() }
func (d *durationValue) Type() string   { return "duration" }

type stringArrayValue struct {
	value   *[]string
	defVal  []string
	changed bool
}

func newStringArrayValue(val []string, p *[]string) *stringArrayValue {
	var def []string
	if val != nil {
		def = append([]string(nil), val...)
		*p = append([]string(nil), val...)
	} else {
		*p = nil
	}
	return &stringArrayValue{value: p, defVal: def}
}

func (s *stringArrayValue) Set(val string) error {
	if !s.changed {
		*s.value = []string{val}
		s.changed = true
	} else {
		*s.value = append(*s.value, val)
	}
	return nil
}

func (s *stringArrayValue) Append(val string) error {
	*s.value = append(*s.value, val)
	return nil
}

func (s *stringArrayValue) Replace(val []string) error {
	if val == nil {
		*s.value = nil
		s.changed = false
		return nil
	}
	*s.value = append([]string(nil), val...)
	return nil
}

func (s *stringArrayValue) GetSlice() []string {
	if s.value == nil || *s.value == nil {
		return nil
	}
	return append([]string(nil), (*s.value)...)
}

func (s *stringArrayValue) String() string {
	if s.value == nil {
		return "[]"
	}
	return "[" + strings.Join(*s.value, ",") + "]"
}

func (s *stringArrayValue) Type() string { return "stringArray" }

type stringSliceValue struct {
	value   *[]string
	defVal  []string
	changed bool
}

func newStringSliceValue(val []string, p *[]string) *stringSliceValue {
	var def []string
	if val != nil {
		def = append([]string(nil), val...)
		*p = append([]string(nil), val...)
	} else {
		*p = nil
	}
	return &stringSliceValue{value: p, defVal: def}
}

func readAsCSV(val string) ([]string, error) {
	if val == "" {
		return []string{}, nil
	}
	r := csv.NewReader(strings.NewReader(val))
	return r.Read()
}

func writeAsCSV(vals []string) string {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(vals)
	w.Flush()
	return strings.TrimSuffix(buf.String(), "\n")
}

func (s *stringSliceValue) Set(val string) error {
	v, err := readAsCSV(val)
	if err != nil {
		return err
	}
	if !s.changed {
		*s.value = v
		s.changed = true
	} else {
		*s.value = append(*s.value, v...)
	}
	return nil
}

func (s *stringSliceValue) Append(val string) error {
	*s.value = append(*s.value, val)
	return nil
}

func (s *stringSliceValue) Replace(val []string) error {
	if val == nil {
		*s.value = nil
		s.changed = false
		return nil
	}
	*s.value = append([]string(nil), val...)
	return nil
}

func (s *stringSliceValue) GetSlice() []string {
	if s.value == nil || *s.value == nil {
		return nil
	}
	return append([]string(nil), (*s.value)...)
}

func (s *stringSliceValue) String() string {
	if s.value == nil || len(*s.value) == 0 {
		return "[]"
	}
	return "[" + writeAsCSV(*s.value) + "]"
}

func (s *stringSliceValue) Type() string { return "stringSlice" }

// valueDestKey returns a comparable key identifying the underlying backing
// storage of a built-in Value so aliased flags sharing one destination pointer
// stay linked when cloned via CloneDetached.
func valueDestKey(v Value) (any, bool) {
	switch tv := v.(type) {
	case *stringValue:
		return (*string)(tv), true
	case *boolValue:
		return (*bool)(tv), true
	case *intValue:
		return (*int)(tv), true
	case *int64Value:
		return (*int64)(tv), true
	case *float64Value:
		return (*float64)(tv), true
	case *float32Value:
		return (*float32)(tv), true
	case *durationValue:
		return (*time.Duration)(tv), true
	case *stringArrayValue:
		return tv.value, true
	case *stringSliceValue:
		return tv.value, true
	default:
		return nil, false
	}
}

// cloneDetachedValue allocates an independent Value of the same built-in or
// DetachedValue type initialized to its default. shared caches cloned values
// per destination pointer so aliased flags continue sharing storage.
func cloneDetachedValue(v Value, defValue string, shared map[any]Value) (Value, bool) {
	if key, ok := valueDestKey(v); ok {
		if existing, found := shared[key]; found {
			return existing, true
		}
		var cloned Value
		switch tv := v.(type) {
		case *stringValue:
			var s string
			cloned = newStringValue(defValue, &s)
		case *boolValue:
			b, _ := strconv.ParseBool(defValue)
			cloned = newBoolValue(b, &b)
		case *intValue:
			n, _ := strconv.ParseInt(defValue, 0, strconv.IntSize)
			iv := int(n)
			cloned = newIntValue(iv, &iv)
		case *int64Value:
			n, _ := strconv.ParseInt(defValue, 0, 64)
			cloned = newInt64Value(n, &n)
		case *float64Value:
			f, _ := strconv.ParseFloat(defValue, 64)
			cloned = newFloat64Value(f, &f)
		case *float32Value:
			f, _ := strconv.ParseFloat(defValue, 32)
			fv := float32(f)
			cloned = newFloat32Value(fv, &fv)
		case *durationValue:
			d, _ := time.ParseDuration(defValue)
			cloned = newDurationValue(d, &d)
		case *stringArrayValue:
			var arr []string
			cloned = newStringArrayValue(tv.defVal, &arr)
		case *stringSliceValue:
			var sl []string
			cloned = newStringSliceValue(tv.defVal, &sl)
		}
		shared[key] = cloned
		return cloned, true
	}
	if dv, ok := v.(DetachedValue); ok {
		return dv.CloneDetached(), true
	}
	return nil, false
}

// snapshotValue returns a closure that restores v's exact state (including
// slice contents and first-set markers for built-in slice values).
func snapshotValue(v Value) func() {
	switch tv := v.(type) {
	case *stringValue:
		old := *tv
		return func() { *tv = old }
	case *boolValue:
		old := *tv
		return func() { *tv = old }
	case *intValue:
		old := *tv
		return func() { *tv = old }
	case *int64Value:
		old := *tv
		return func() { *tv = old }
	case *float64Value:
		old := *tv
		return func() { *tv = old }
	case *float32Value:
		old := *tv
		return func() { *tv = old }
	case *durationValue:
		old := *tv
		return func() { *tv = old }
	case *stringArrayValue:
		var old []string
		if tv.value != nil && *tv.value != nil {
			old = append([]string(nil), (*tv.value)...)
		}
		oldChanged := tv.changed
		return func() {
			if tv.value != nil {
				*tv.value = old
			}
			tv.changed = oldChanged
		}
	case *stringSliceValue:
		var old []string
		if tv.value != nil && *tv.value != nil {
			old = append([]string(nil), (*tv.value)...)
		}
		oldChanged := tv.changed
		return func() {
			if tv.value != nil {
				*tv.value = old
			}
			tv.changed = oldChanged
		}
	default:
		if sv, ok := v.(SliceValue); ok {
			old := sv.GetSlice()
			return func() { _ = sv.Replace(old) }
		}
		prior := v.String()
		return func() { _ = v.Set(prior) }
	}
}

// isRepeatableValue reports whether a flag value accepts multiple occurrences.
func isRepeatableValue(v Value) bool {
	if _, ok := v.(SliceValue); ok {
		return true
	}
	t := v.Type()
	return strings.Contains(t, "Slice") || strings.Contains(t, "Array")
}

func formatDefaultError(name, val string, err error) error {
	return fmt.Errorf("invalid argument %q for \"--%s\" flag: %w", val, name, err)
}
