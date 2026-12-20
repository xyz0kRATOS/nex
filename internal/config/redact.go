package config

import (
	"reflect"

	"go.yaml.in/yaml/v3"
)

const redactedValue = "<redacted>"

// Redacted returns a copy of c with every field tagged secret:"true" masked.
// Empty secrets stay empty so it is visible that they are unset.
func (c Config) Redacted() Config {
	redact(reflect.ValueOf(&c).Elem())
	return c
}

// YAML renders the redacted configuration.
func (c Config) YAML() ([]byte, error) {
	return yaml.Marshal(c.Redacted())
}

// RedactedValue replaces a set secret in redacted output.
const RedactedValue = redactedValue

func redact(v reflect.Value) {
	t := v.Type()
	for i := range t.NumField() {
		fv := v.Field(i)
		switch {
		case t.Field(i).Tag.Get("secret") == "true" && fv.Kind() == reflect.String:
			if fv.String() != "" {
				fv.SetString(redactedValue)
			}
		case fv.Kind() == reflect.Struct:
			redact(fv)
		case fv.Kind() == reflect.Map && fv.Type().Elem().Kind() == reflect.Struct && !fv.IsNil():
			// Map values aren't addressable, and the copy of Config shares
			// the map with the caller: build a redacted copy.
			out := reflect.MakeMapWithSize(fv.Type(), fv.Len())
			for it := fv.MapRange(); it.Next(); {
				ev := reflect.New(fv.Type().Elem()).Elem()
				ev.Set(it.Value())
				redact(ev)
				out.SetMapIndex(it.Key(), ev)
			}
			fv.Set(out)
		case fv.Kind() == reflect.Slice && fv.Type().Elem().Kind() == reflect.Struct && !fv.IsNil():
			// Copy first: the receiver's copy shares the backing array.
			out := reflect.MakeSlice(fv.Type(), fv.Len(), fv.Len())
			reflect.Copy(out, fv)
			for j := range out.Len() {
				redact(out.Index(j))
			}
			fv.Set(out)
		}
	}
}
