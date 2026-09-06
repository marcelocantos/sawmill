// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package perf holds the benchmark harness for sawmill's hot paths: parsing,
// index build, git history indexing, find_references and rename.
//
// Every benchmark runs against one corpus — a git checkout on disk — so the
// numbers describe a real repository rather than a synthetic fixture. The
// corpus is the sawmill repository itself unless SAWMILL_BENCH_CORPUS names
// another checkout (a read-only clone of a mid-sized Go repo is the intended
// use). The corpus is never written to: models load into temporary stores and
// rename previews are never applied.
//
// Run with:
//
//	make bench            # every benchmark, one run each
//	make perf-gate        # compare against docs/perf/baseline.txt
package perf

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// CorpusEnv names a git checkout to benchmark against, overriding the default
// (the sawmill repository that contains the running test binary).
const CorpusEnv = "SAWMILL_BENCH_CORPUS"

// ErrNoCorpus is returned when neither CorpusEnv nor the enclosing repository
// yields a usable corpus.
var ErrNoCorpus = errors.New("perf: no benchmark corpus")

// CorpusRoot resolves the benchmark corpus: CorpusEnv if set, otherwise the
// root of the git repository enclosing the working directory. The result is an
// absolute path whose directory contains a .git entry (a directory, or the
// file that git writes into a linked worktree).
func CorpusRoot() (string, error) {
	if env := os.Getenv(CorpusEnv); env != "" {
		abs, err := filepath.Abs(env)
		if err != nil {
			return "", fmt.Errorf("%w: %s=%q: %v", ErrNoCorpus, CorpusEnv, env, err)
		}
		if _, err := os.Stat(filepath.Join(abs, ".git")); err != nil {
			return "", fmt.Errorf("%w: %s=%q is not a git checkout", ErrNoCorpus, CorpusEnv, env)
		}
		return abs, nil
	}

	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoCorpus, err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("%w: no .git above %s and %s unset", ErrNoCorpus, dir, CorpusEnv)
		}
		dir = parent
	}
}
