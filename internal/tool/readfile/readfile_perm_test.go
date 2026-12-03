//go:build unix

package readfile_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestExecutePermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; permission checks are bypassed")
	}

	root := t.TempDir()
	path := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(path, []byte("inside"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	tr := newTestToolAt(t, root, 1024)
	result, err := tr.execute(context.Background(), `{"path":"secret.txt"}`)
	if err != nil {
		t.Fatalf("Execute error = %v, want nil", err)
	}
	if result.Success || result.Error != "open file: permission denied" {
		t.Fatalf("result = %+v, want permission denied", result)
	}
}
