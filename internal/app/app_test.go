package app_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"simpleagent/internal/app"
	"simpleagent/internal/config"
)

func TestBuildAgent(t *testing.T) {
	root := t.TempDir()
	runner, err := app.BuildAgent(config.Default(), []string{root})
	if err != nil {
		t.Fatalf("BuildAgent() error = %v", err)
	}
	if runner == nil {
		t.Fatal("BuildAgent() = nil")
	}
}

func TestBuildAgentRejects(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	tests := []struct {
		name  string
		cfg   *config.Config
		roots []string
		want  string
	}{
		{"nil config", nil, []string{root}, "config is nil"},
		{"no roots", config.Default(), nil, "at least one allowed root"},
		{"missing root", config.Default(), []string{filepath.Join(root, "missing")}, "allowed root"},
		{"root is a file", config.Default(), []string{file}, "allowed root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner, err := app.BuildAgent(tt.cfg, tt.roots)
			if err == nil || runner != nil {
				t.Fatalf("BuildAgent() = (%v, %v), want error", runner, err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}
}
