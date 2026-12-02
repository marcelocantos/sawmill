// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package paths

import (
	"os"
	"testing"
)

func TestNewApplyDirIsUnique(t *testing.T) {
	orig := userHomeDir
	t.Cleanup(func() { userHomeDir = orig })
	home := t.TempDir()
	userHomeDir = func() (string, error) { return home, nil }

	a, err := NewApplyDir("/proj")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewApplyDir("/proj")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatalf("two applies share a backup dir: %s", a)
	}
	for _, dir := range []string{a, b} {
		st, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("apply dir %s: %v", dir, err)
		}
		if !st.IsDir() {
			t.Fatalf("apply dir %s is not a directory", dir)
		}
	}
}
