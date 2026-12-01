package otlpx

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// idFields are bytes fields that OTLP/JSON encodes as hex rather than the
// base64 that protojson expects.
var idFields = map[string]bool{
	"traceId": true, "spanId": true, "parentSpanId": true,
	"trace_id": true, "span_id": true, "parent_span_id": true,
}

// UnmarshalJSON decodes an OTLP/JSON request body into m, translating the
// hex-encoded trace and span IDs the OTLP spec mandates.
func UnmarshalJSON(data []byte, m proto.Message) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if err := fixIDs(v); err != nil {
		return err
	}
	fixed, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(fixed, m)
}

func fixIDs(v any) error {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if s, ok := val.(string); ok && idFields[k] {
				if s == "" {
					continue
				}
				b, err := hex.DecodeString(s)
				if err != nil {
					return fmt.Errorf("%s: invalid hex id %q", k, s)
				}
				t[k] = base64.StdEncoding.EncodeToString(b)
				continue
			}
			if err := fixIDs(val); err != nil {
				return err
			}
		}
	case []any:
		for _, e := range t {
			if err := fixIDs(e); err != nil {
				return err
			}
		}
	}
	return nil
}
