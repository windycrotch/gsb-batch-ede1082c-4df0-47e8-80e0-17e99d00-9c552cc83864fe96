package matchmake

import (
	"testing"

	"github.com/tengen-io/server/test"
)

// TestMain provisions a real, migrated Postgres database (tengen_matchmake)
// for the package. The integration tests require genuine transactions and
// LISTEN/NOTIFY, not in-memory doubles.
func TestMain(m *testing.M) {
	test.TestMain(m, "matchmake")
}
