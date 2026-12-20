package kernel

import "encoding/json"

// Opt is a JSON field that distinguishes "absent" from "null": Set is true
// when the field was present, and Value is nil when it was null.
type Opt[T any] struct {
	Set   bool
	Value *T
}

func (o *Opt[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

// Some returns a set Opt holding v.
func Some[T any](v T) Opt[T] { return Opt[T]{Set: true, Value: &v} }

// Null returns a set Opt holding null.
func Null[T any]() Opt[T] { return Opt[T]{Set: true} }
