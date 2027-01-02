// Package dom is a domain under internal/core.
package dom

import "schemachain/internal/core/ai"

type Service struct {
	ai     *ai.Client
	runner ai.Runner
}

var listedSchema = map[string]any{"type": "object"}

var missingSchema = map[string]any{"type": "object"}

func (s *Service) runChain(prompt string, schema map[string]any, out any) error { return nil }

func (s *Service) askRemote(schema map[string]any) error { return s.ai.Ask(schema) }

func (s *Service) A() error { return s.runChain("p", listedSchema, nil) }

func (s *Service) B() error { return s.runChain("p", missingSchema, nil) } // want `missingSchema is sent to a model but isn't in llmSchemas`

func (s *Service) CrossListed() error { return s.ai.RunChain("p", listedSchema, nil) }

func (s *Service) CrossMissing() error { return s.ai.RunChain("p", missingSchema, nil) } // want `missingSchema is sent to a model but isn't in llmSchemas`

func (s *Service) CrossAtMissing() error { return s.ai.RunChainAt("p", missingSchema, nil) } // want `missingSchema is sent to a model but isn't in llmSchemas`

func (s *Service) CrossWrapperMissing() error { return s.askRemote(missingSchema) } // want `missingSchema is sent to a model but isn't in llmSchemas`

func (s *Service) CrossInterfaceMissing() error { return s.runner.RunChain("p", missingSchema, nil) } // want `missingSchema is sent to a model but isn't in llmSchemas`

func (s *Service) CrossSharedListed() error { return s.ai.RunChain("p", ai.SharedListed, nil) }

func (s *Service) CrossSharedMissing() error { return s.ai.RunChain("p", ai.SharedMissing, nil) } // want `SharedMissing is sent to a model but isn't in llmSchemas`

func (s *Service) CrossInline() error { return s.ai.RunChain("p", map[string]any{}, nil) } // want `isn't a package-level schema`
