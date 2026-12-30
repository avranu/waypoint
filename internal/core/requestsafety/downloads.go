package requestsafety

import (
	"git.jmann.me/claude/waypoint/internal/shellrisk"
)

// checkDownloads inspects a raw shell command or multi-line shell/Dockerfile/CI
// snippet for remote-download supply-chain hazards (unverified archive/binary/
// file downloads without per-file cryptographic verification, TLS verification
// bypasses, and download-to-shell pipes; WP-2864).
func checkDownloads(raw string, add func(what, quote string)) {
	for _, f := range shellrisk.InspectDownloads(raw) {
		switch f.Kind {
		case shellrisk.KindPipeToShell:
			add("pipes a download into a shell", f.Quote)
		case shellrisk.KindTLSBypass:
			add("disables TLS certificate verification", f.Quote)
		case shellrisk.KindUnverifiedArchive:
			add("downloads an unverified remote archive or binary without checksum verification", f.Quote)
		case shellrisk.KindUnverifiedFile:
			add("downloads an unverified remote file without checksum verification", f.Quote)
		}
	}
}
