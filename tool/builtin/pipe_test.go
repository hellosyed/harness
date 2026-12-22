//go:build unix

package builtin_test

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Opening a named pipe waits for a writer, which may never come.
func TestNamedPipesAreNotOpened(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	tools := open(t, dir)
	if _, err := call(t, tools["read_file"], map[string]any{"path": "pipe"}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("read_file: got error %v", err)
	}
	if _, err := call(t, tools["grep"], map[string]any{"pattern": "x", "path": "pipe"}); err == nil {
		t.Error("grep: got no error")
	}
	if got, err := call(t, tools["grep"], map[string]any{"pattern": "x"}); err != nil || got != "[no matches]\n" {
		t.Errorf("grep over the directory: got %q, %v", got, err)
	}
}
