// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !dragonfly && !freebsd && !netbsd && !openbsd

package watcher

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fsnotify/fsnotify"
)

func startBackend(w *Watcher) (*watchBackend, error) {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}

	dirs := make(map[string]bool)
	addTree := func(root string, growing bool) error {
		return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) && growing {
				return nil // a newly created entry can disappear during enrollment
			}
			if err != nil {
				return err
			}
			if !d.IsDir() {
				return nil
			}

			if !w.shouldWatchDir(path) || !w.contains(path) {
				return filepath.SkipDir
			}
			if err := fw.Add(path); errors.Is(err, os.ErrNotExist) && growing {
				return filepath.SkipDir
			} else if err != nil {
				return fmt.Errorf("adding watch for %s: %w", path, err)
			}
			dirs[path] = true
			return nil
		})
	}
	if err := addTree(w.root, false); err != nil {
		return nil, errors.Join(err, fw.Close())
	}

	return &watchBackend{
		events: fw.Events, errors: fw.Errors, close: fw.Close,
		update: func(ev fsnotify.Event) (bool, error) {
			if (ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename)) && dirs[ev.Name] {
				if ev.Name == w.root {
					return true, fmt.Errorf("watch root moved or removed: %s", w.root)
				}
				prefix := ev.Name + string(filepath.Separator)
				for watched := range dirs {
					if watched == ev.Name || strings.HasPrefix(watched, prefix) {
						delete(dirs, watched)
						if err := fw.Remove(watched); err != nil && !errors.Is(err, fsnotify.ErrNonExistentWatch) {
							return true, err
						}
					}
				}
			}
			if ev.Has(fsnotify.Create) {
				info, err := os.Lstat(ev.Name)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return true, err
				}
				if err == nil && info.IsDir() {
					return true, addTree(ev.Name, true)
				}
			}
			return false, nil
		},
	}, nil
}
