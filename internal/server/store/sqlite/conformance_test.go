package sqlite_test

import (
	"context"
	"testing"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
	"github.com/xyz0kRATOS/nex/internal/server/store/storetest"
)

// TestConformance runs the backend conformance suite against SQLite.
func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.TelemetryStore {
		s, err := sqlite.Open(context.Background(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}
