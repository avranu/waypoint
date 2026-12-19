package requestreview

import (
	"os"
	"testing"

	"git.jmann.me/claude/waypoint/internal/testnet"
)

func TestMain(m *testing.M) { os.Exit(testnet.Run(m)) }
