package dom

import (
	"testing"

	"schemachain/internal/core/ai"
)

func llmSchemas(t *testing.T) map[string]map[string]any {
	return map[string]map[string]any{
		"listed": listedSchema,
		"shared": ai.SharedListed,
	}
}
