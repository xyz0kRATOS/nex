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
		case fv.Kind() == reflect.Slice && fv.Type().Elem().Kind() == reflect.Struct && fv.Len() > 0:
			// Copy first: the receiver's copy shares the backing array.
			cp := reflect.MakeSlice(fv.Type(), fv.Len(), fv.Len())
			reflect.Copy(cp, fv)
			for j := range cp.Len() {
				redact(cp.Index(j))
			}
			fv.Set(cp)
		}
	}
}
