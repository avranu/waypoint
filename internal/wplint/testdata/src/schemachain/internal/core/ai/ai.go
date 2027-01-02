// Package ai models an extracted internal/core/ai package for cross-package
// schemachain testing (WP-2042).
package ai

var SharedListed = map[string]any{"type": "object"}

var SharedMissing = map[string]any{"type": "object"}

type Runner interface {
	RunChain(prompt string, schema map[string]any, out any) error
}

type Client struct{}

func (c *Client) RunChain(prompt string, schema map[string]any, out any) error { return nil }

func (c *Client) RunChainAt(prompt string, schema map[string]any, out any) error { return nil }

// Ask forwards schema to RunChain, testing cross-package schemaSinkFact propagation.
func (c *Client) Ask(schema map[string]any) error { return c.RunChain("p", schema, nil) }
