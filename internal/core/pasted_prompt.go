package core

import "git.jmann.me/claude/waypoint/internal/core/kernel"

// UnwrapPasted is the text a prompt that is one paste holds (shim to kernel).
func UnwrapPasted(prompt string) string { return kernel.UnwrapPasted(prompt) }

func pasteText(prompt string) string { return kernel.PasteText(prompt) }
