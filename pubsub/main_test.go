package pubsub_test

import (
	"testing"

	"github.com/tengen-io/server/test"
)

// TestMain provisions a real, migrated Postgres database (tengen_pubsub) for
// the package; the tests themselves require the actual NOTIFY/LISTEN broker,
// not an in-memory stand-in.
func TestMain(m *testing.M) {
	test.TestMain(m, "pubsub")
}
