// Package heavy — shared test infrastructure.
//
// TestMain starts a single RabbitMQ container shared by all heavy tests.
// This keeps Docker overhead to 1 container for the entire heavy suite.
//
// All test functions receive the shared AMQP URL via sharedRabbitURL and pass it
// to their harness with harness.WithRabbitURL(sharedRabbitURL).
package heavy

import (
	"os"
	"testing"

	"hooklet/test/e2e/internal/harness"
)

// sharedRabbitURL is set once by TestMain and consumed by every test via
// harness.WithRabbitURL. It is package-level so all test files can read it.
var sharedRabbitURL string

func TestMain(m *testing.M) {
	url, cleanup := harness.StartSharedRabbit()
	sharedRabbitURL = url
	code := m.Run()
	cleanup()
	os.Exit(code)
}
