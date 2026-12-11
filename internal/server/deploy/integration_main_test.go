//go:build integration

package deploy

import (
	"os"
	"testing"

	"github.com/heyblueteam/cobalt/pkg/testutil/integration"
)

func TestMain(m *testing.M) {
	os.Exit(integration.Run(m))
}
