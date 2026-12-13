// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package buildmeta

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestBullseyeTestLineFailsWhenSuiteFails runs the bullseye recipe's test
// line with the suite replaced by a failing command. Make runs each recipe
// line under /bin/sh without pipefail, so `go test | tail` reports tail's
// status and a failing suite still prints the success line.
func TestBullseyeTestLineFailsWhenSuiteFails(t *testing.T) {
	root := repoRoot(t)
	line := bullseyeTestLine(t, filepath.Join(root, "Makefile"))
	substituted := strings.Replace(line, "go test ./... -count=1 -race", "false", 1)
	if substituted == line {
		t.Fatalf("bullseye test line has no suite command to replace:\n%s", line)
	}
	cmd := exec.Command("/bin/sh", "-c", substituted)
	cmd.Dir = root
	if err := cmd.Run(); err == nil {
		t.Fatal("bullseye test recipe exited 0 when the test command failed")
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		makefile := filepath.Join(dir, "Makefile")
		gomod := filepath.Join(dir, "go", "go.mod")
		if _, err := os.Stat(makefile); err == nil {
			if _, err := os.Stat(gomod); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("repo root not found from " + dir)
		}
		dir = parent
	}
}

func bullseyeTestLine(t *testing.T, makefile string) string {
	t.Helper()
	data, err := os.ReadFile(makefile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	in := false
	for _, line := range lines {
		if strings.TrimSpace(line) == "bullseye:" {
			in = true
			continue
		}
		if !in {
			continue
		}
		if line == "" || !strings.HasPrefix(line, "\t") {
			break
		}
		if strings.Contains(line, "go test") {
			return strings.TrimPrefix(strings.TrimPrefix(line, "\t"), "@")
		}
	}
	t.Fatal("Makefile bullseye recipe has no go test line")
	return ""
}
