package syncer

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatch(t *testing.T) {
	root := t.TempDir()
	ch, err := Watch(t.Context(), root, 20*time.Millisecond, t.Logf, "other")
	if err != nil {
		t.Fatal(err)
	}
	expect := func(why string, want bool) {
		t.Helper()
		select {
		case <-ch:
			if !want {
				t.Fatalf("%s: unexpected signal", why)
			}
		case <-time.After(300 * time.Millisecond):
			if want {
				t.Fatalf("%s: no signal", why)
			}
		}
	}
	os.MkdirAll(filepath.Join(root, "a/b"), 0o755)
	expect("new folders", true)
	os.WriteFile(filepath.Join(root, "a/b/f"), []byte("x"), 0o644)
	expect("file in a new folder", true)
	os.MkdirAll(filepath.Join(root, tmpDir), 0o755)
	os.WriteFile(filepath.Join(root, tmpDir, "f"), []byte("x"), 0o644)
	expect("our own temporary files", false)
	os.MkdirAll(filepath.Join(root, "other/x"), 0o755)
	expect("a skipped folder", false)
}
