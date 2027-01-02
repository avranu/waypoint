package qwenclient

import (
	"os"
	"testing"

	"git.jmann.me/claude/waypoint/internal/testnet"
)

func TestMain(m *testing.M) {
	if os.Getenv("WP_QWEN_LIVE_TEST") == "1" {
		os.Exit(m.Run())
	}
	os.Exit(testnet.Run(m))
}
