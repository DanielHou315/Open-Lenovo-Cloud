package syncer

import (
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Watch signals when something under root has changed and then stayed quiet for a
// moment, except in the top-level folders named in skip. It is only a hint to sync sooner: periodic scans find what it misses.
func Watch(ctx context.Context, root string, quiet time.Duration, logf func(string, ...any), skip ...string) (<-chan struct{}, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	unwanted := func(rel string) bool {
		rel = filepath.ToSlash(rel)
		top, _, _ := strings.Cut(rel, "/")
		return rel == "." || ignored(rel) || slices.Contains(skip, top)
	}
	add := func(dir string) {
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			if rel, err := filepath.Rel(root, p); err == nil && rel != "." && unwanted(rel) {
				return filepath.SkipDir
			}
			if err := w.Add(p); err != nil {
				logf("cannot watch %s (periodic scans still cover it): %v", p, err)
				return filepath.SkipAll
			}
			return nil
		})
	}
	add(root)
	out := make(chan struct{}, 1)
	go func() {
		defer w.Close()
		timer := time.NewTimer(time.Hour)
		timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				rel, err := filepath.Rel(root, ev.Name)
				if err != nil || unwanted(rel) || ev.Op == fsnotify.Chmod {
					continue
				}
				if ev.Has(fsnotify.Create) {
					add(ev.Name)
				}
				timer.Reset(quiet)
			case err, ok := <-w.Errors:
				if !ok {
					return
				}
				logf("file watcher: %v", err)
				timer.Reset(quiet) // events may have been lost
			case <-timer.C:
				select {
				case out <- struct{}{}:
				default:
				}
			}
		}
	}()
	return out, nil
}
