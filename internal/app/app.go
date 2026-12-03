// Package app wires configuration into the components shared by the CLI and
// the HTTP server.
package app

import (
	"errors"
	"fmt"

	"simpleagent/internal/agent"
	"simpleagent/internal/config"
	"simpleagent/internal/llm"
	"simpleagent/internal/tool"
	"simpleagent/internal/tool/readfile"
)

// BuildAgent validates every allowed root and builds an Agent from cfg.
//
// Roots are supplied per run through run.Spec.AllowedRoots; validating them
// here makes a bad configuration fail at startup instead of on the first tool
// call. The CLI passes tools.allowed_root, the server passes every tenant root.
func BuildAgent(cfg *config.Config, roots []string, opts ...agent.Option) (*agent.Agent, error) {
	if cfg == nil {
		return nil, errors.New("app: config is nil")
	}
	if len(roots) == 0 {
		return nil, errors.New("app: at least one allowed root is required")
	}
	for _, root := range roots {
		if err := readfile.ValidateRoot(root); err != nil {
			return nil, fmt.Errorf("app: allowed root %q: %w", root, err)
		}
	}

	reader, err := readfile.New(cfg.Tools.MaxFileBytes)
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	client, err := llm.New(cfg.LLM)
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	registry, err := tool.NewRegistry(reader)
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	return agent.New(cfg.Agent, client, registry, opts...)
}
