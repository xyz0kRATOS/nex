package query

import (
	"encoding/json"
	"testing"
)

func TestErrorMessageFallsBackToException(t *testing.T) {
	if m := errorMessage(Span{StatusMsg: "card declined"}); m != "card declined" {
		t.Fatalf("status message: %q", m)
	}
	ev := json.RawMessage(`[{"name":"retry","attrs":{}},{"name":"exception","attrs":{"exception.type":"*errors.errorString","exception.message":"gateway timeout"}}]`)
	if m := errorMessage(Span{Events: ev}); m != "gateway timeout" {
		t.Fatalf("exception message: %q", m)
	}
	if m := errorMessage(Span{Events: json.RawMessage(`not json`)}); m != "" {
		t.Fatalf("bad events: %q", m)
	}
}

func TestSpanError(t *testing.T) {
	cases := []struct {
		s    Span
		want bool
	}{
		{Span{Status: "error"}, true},
		{Span{Kind: "server", HTTPStatus: 503}, true},
		{Span{Kind: "client", HTTPStatus: 500}, true},
		{Span{Kind: "internal", HTTPStatus: 500}, false},
		{Span{Kind: "server", HTTPStatus: 404}, false},
	}
	for _, c := range cases {
		if SpanError(c.s) != c.want {
			t.Errorf("SpanError(%+v) = %v", c.s, !c.want)
		}
	}
}
