package sqlite

import "testing"

// The full-text and LIKE translations of a parsed search (moved here from
// the query package's parser tests with the SQL they belong to).
func TestFTSExprAndLike(t *testing.T) {
	expr, ok := ftsExpr([]string{"payment declined", "timeout", "error: x"}, []string{"retry"})
	if !ok || expr != `"payment declined" AND "timeout" AND "error: x" NOT "retry"` {
		t.Fatalf("fts = %q", expr)
	}
	if globToLike(`50%_off*`) != `50\%\_off%` {
		t.Errorf("like = %q", globToLike(`50%_off*`))
	}
	if _, ok := ftsExpr(nil, []string{"x"}); ok {
		t.Error("negation-only filter cannot use FTS")
	}
}
