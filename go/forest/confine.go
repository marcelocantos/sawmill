// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package forest

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// ErrOutsideRoot is returned by ConfinePath when a path resolves outside the
// project root it was checked against.
var ErrOutsideRoot = errors.New("path escapes the project root")

// ConfinePath resolves p against root and refuses anything that lands outside
// it. It is the single confinement rule for every sawmill writer: codegen's
// generated files, the apply pipeline, and rename_file all go through it, so a
// path that reaches disk has been checked exactly once and in one way.
//
// A relative p is joined onto root — sawmill's tool surface takes
// root-relative paths, and resolving them against the *process* CWD instead
// puts a daemon-launched server's writes wherever launchd started it. An
// absolute p is taken as given and then checked.
//
// Symlinks are resolved as far as the path exists (the leaf normally does not,
// since the caller is about to create it), and the check is made on the
// resolved form: a symlinked directory inside the tree cannot tunnel out of
// it, and a root that is itself reached through a symlink — /var/folders on
// macOS, say — still matches its own contents.
//
// The returned path is absolute and cleaned, but not symlink-resolved, so it
// stays the path the caller and the user recognise.
func ConfinePath(root, p string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolving project root %q: %w", root, err)
	}

	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(absRoot, abs)
	}
	abs = filepath.Clean(abs)

	rel, err := filepath.Rel(resolveExisting(absRoot), resolveExisting(abs))
	if err != nil {
		return "", fmt.Errorf("%q: %w: %v", p, ErrOutsideRoot, err)
	}
	if rel == ".." || rel == "." || filepath.IsAbs(rel) ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%q: %w", p, ErrOutsideRoot)
	}

	return abs, nil
}

// resolveExisting resolves p through symlinks as far as it exists, leaving the
// not-yet-existing tail unchanged. filepath.EvalSymlinks fails outright on a
// path whose leaf is absent, which is the ordinary case for a file about to be
// created, so walking up to the nearest existing ancestor is what makes the
// symlink check usable for new files.
func resolveExisting(p string) string {
	cur, tail := p, ""
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(resolved, tail)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = filepath.Join(filepath.Base(cur), tail)
		cur = parent
	}
}
