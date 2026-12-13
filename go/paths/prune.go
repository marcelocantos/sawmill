//go:build darwin || linux

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package paths

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

const retention = 30 * 24 * time.Hour

// HoldStore keeps the directory alive through both SQLite handles' lifetimes.
// If a sweep won the race, reopen the new directory, never the unlinked one.
func HoldStore(dir string) (*os.File, error) {
	for range 3 {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, err
		}
		f, err := os.Open(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
			f.Close()
			return nil, err
		}
		held, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		current, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) || (err == nil && current.IsDir() && !os.SameFile(held, current)) {
			f.Close()
			continue
		}
		if err == nil && !current.IsDir() {
			err = fmt.Errorf("%s is not a store directory", dir)
		}
		if err == nil {
			now := time.Now()
			err = os.Chtimes(dir, now, now)
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		return f, nil
	}
	return nil, fmt.Errorf("store directory repeatedly replaced: %s", dir)
}

// PruneStores only recognizes closed, derived indexes under the user's home.
func PruneStores(dry bool) error {
	home, err := userHomeDir()
	if err != nil {
		return err
	}
	base := filepath.Join(home, ".sawmill", "stores")
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-retention)
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() || len(entry.Name()) != 16 {
			continue
		}
		if _, err := hex.DecodeString(entry.Name()); err != nil {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		if err := pruneOne(dir, cutoff, dry); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", dir, err))
		}
	}
	return errors.Join(failures...)
}

func pruneOne(dir string, cutoff time.Time, dry bool) error {
	f, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil
		}
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.ModTime().Before(cutoff) {
		return nil
	}
	current, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) {
		return nil
	}
	entries, err := f.ReadDir(-1)
	if err != nil {
		return err
	}
	var store, git, gitSidecar bool
	for _, e := range entries {
		switch e.Name() {
		case "store.db":
			store = true
		case "gitindex.db":
			git = true
		case "store.db-wal", "store.db-shm":
		case "gitindex.db-wal", "gitindex.db-shm":
			gitSidecar = true
		default:
			return nil
		}
		st, err := e.Info()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || !st.ModTime().Before(cutoff) {
			return nil
		}
	}
	if !store || (gitSidecar && !git) {
		return nil
	}
	path := filepath.Join(dir, "store.db")
	// A read-only WAL connection can still write shared memory. Recover
	// copies for previews so even the original sidecars remain untouched.
	inspect := dir
	if dry {
		tmp, err := os.MkdirTemp("", "sawmill-prune-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		inspect = tmp
		for _, e := range entries {
			name := e.Name()
			if name == "store.db-shm" || name == "gitindex.db-shm" {
				continue
			}
			if err := copyForPreview(filepath.Join(dir, name), filepath.Join(tmp, name)); err != nil {
				return err
			}
		}
	}
	saved, err := recoverIndex(filepath.Join(inspect, "store.db"), true)
	if err != nil || saved {
		return err
	}
	if git {
		if busy, err := recoverIndex(filepath.Join(inspect, "gitindex.db"), false); err != nil || busy {
			return err
		}
	}
	// Another SQLite client may still own the WAL. Never unlink sidecars.
	remaining, err := os.ReadDir(inspect)
	if err != nil {
		return err
	}
	for _, e := range remaining {
		if e.Name() != "store.db" && e.Name() != "gitindex.db" {
			return nil
		}
	}
	if dry {
		log.Printf("sawmill: would prune %s", dir)
		return nil
	}
	if git {
		if err := os.Remove(filepath.Join(dir, "gitindex.db")); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if err := os.Remove(dir); err != nil {
		return err
	}
	log.Printf("sawmill: pruned %s (unused for %s)", dir, retention)
	return nil
}

func copyForPreview(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// Open normally so committed WAL frames are visible, including paid work.
// On the last close SQLite checkpoints and removes its own sidecars.
func recoverIndex(path string, checkSaved bool) (saved bool, err error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if checkSaved {
		err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM recipes)
  OR EXISTS(SELECT 1 FROM conventions)
  OR EXISTS(SELECT 1 FROM invariants)
  OR EXISTS(SELECT 1 FROM equivalences)
  OR EXISTS(SELECT 1 FROM fixes)
  OR EXISTS(SELECT 1 FROM concepts)
  OR EXISTS(SELECT 1 FROM symbol_summaries)`).Scan(&saved)
		if err != nil || saved {
			return saved, err
		}
	}
	var busy, frames, done int
	err = db.QueryRow("PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &done)
	return busy != 0 || frames != done, err
}
