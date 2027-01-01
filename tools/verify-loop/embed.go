// Package verifyloop embeds the Node.js verify-loop runtime so `wp ci investigate`
// works from any repository or installed `wp` binary without needing a local
// Waypoint source checkout (WP-3121).
package verifyloop

import "embed"

// Runtime holds the non-test ESM modules required to execute tools/verify-loop/cli.mjs.
//
//go:embed cli.mjs pr-fleet.mjs lib/*.mjs adapters/*.mjs
var Runtime embed.FS
