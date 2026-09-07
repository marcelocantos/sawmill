package forest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrEscapesRoot is returned for a path that resolves outside the bound
// project root. Callers should surface it rather than fall back to a
// re-rooted guess: a path that tried to leave the tree is a bug or an
// attack, and quietly relocating it hides both.
var ErrEscapesRoot = errors.New("path escapes the project root")

// ConfinePath resolves p against root and rejects anything that lands
// outside it. It is the single confinement rule for every path sawmill
// writes; do not reimplement it at a call site.
//
// Why this exists. Codegen programs call ctx.addFile(path, content) with
// a path of their choosing, and that path travelled unchecked from the
// JavaScript VM into os.Rename. A relative path resolved against the
// *process* working directory rather than the bound root — so a
// daemon-launched server wrote outside the project it was pointed at —
// and "../../../etc/cron.d/x" or an absolute path escaped the tree
// entirely. Creating a new file at an arbitrary path is enough to run
// code on the next login or the next git operation, so this is a code
// execution primitive, not merely a stray write.
//
// Rules:
//
//   - A relative p is joined to root.
//   - An absolute p is taken as absolute and must already be inside root.
//     It is NOT silently re-rooted; a caller that meant a project-relative
//     path should pass one.
//   - Symlinks are followed for the decision but not for the result, so
//     a planted symlink cannot tunnel out of the tree while the path the
//     caller gets back is still the one they can recognise.
//
// The returned path is absolute and cleaned, spelled the way root is
// spelled. Returning the symlink-resolved form instead would change
// every path sawmill reports on a machine whose project lives under a
// symlinked prefix (/var, /home, a worktree) for no security benefit —
// the check has already been made by then.
func ConfinePath(root, p string) (string, error) {
	if root == "" {
		return "", fmt.Errorf("confine %q: no project root bound", p)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("confine %q: resolving root: %w", p, err)
	}

	target := p
	if !filepath.IsAbs(target) {
		target = filepath.Join(absRoot, target)
	}
	target = filepath.Clean(target)

	if err := checkWithinRoot(absRoot, target); err != nil {
		return "", fmt.Errorf("confine %q: %w", p, err)
	}
	return target, nil
}

// checkWithinRoot decides containment, textually and then again through
// symlinks. Both passes are needed: the textual one catches "..", and the
// resolved one catches a symlink inside the tree pointing out of it.
func checkWithinRoot(absRoot, target string) error {
	if !contains(absRoot, target) {
		return ErrEscapesRoot
	}
	// Resolve the root and the target's deepest existing ancestor. The
	// target itself usually does not exist yet — it is about to be
	// created — so the walk stops at whatever does.
	resolvedRoot := absRoot
	if r, err := filepath.EvalSymlinks(absRoot); err == nil {
		resolvedRoot = r
	}
	resolvedTarget, ok := resolveExistingAncestor(target)
	if !ok {
		return nil // nothing along the path exists; the textual check stands
	}
	if !contains(resolvedRoot, resolvedTarget) {
		return ErrEscapesRoot
	}
	return nil
}

// contains reports whether target is root itself or lies beneath it.
func contains(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// resolveExistingAncestor rewrites target so that its longest existing
// prefix is symlink-resolved, leaving the not-yet-existing tail attached.
// Reports false when nothing along the path exists.
func resolveExistingAncestor(target string) (string, bool) {
	var tail []string
	dir := target
	for {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return target, false
		}
		tail = append(tail, filepath.Base(dir))
		dir = parent
	}
}

// ConfineChanges checks every change's path against root, returning the
// first violation. Applied before any staging file is written, so an
// escaping path aborts the whole apply rather than being caught halfway
// through — apply is documented as atomic and must stay that way.
func ConfineChanges(root string, changes []FileChange) error {
	for _, change := range changes {
		if _, err := ConfinePath(root, change.Path); err != nil {
			return err
		}
	}
	return nil
}
