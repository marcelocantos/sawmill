// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/marcelocantos/sawmill/fdusage"
)

const (
	descriptorNotice  = "descriptor-budget"
	measurementNotice = "descriptor-measurement"
	coverageNotice    = "watch-coverage"
	noticeTimeout     = 5 * time.Second
	noticeBodyLimit   = 4096 // Jevons rejects larger bodies
)

type noticeState struct {
	title string
	body  string
}

// checkDescriptors reconciles independent facts. A failed reading cannot
// establish that a descriptor-budget problem has recovered.
func (s *Server) checkDescriptors(u fdusage.Usage, measurementErr error, unwatched []string) {
	if measurementErr != nil {
		s.reconcileNotice(measurementNotice, noticeState{
			title: "Sawmill cannot measure descriptor usage",
			body:  measurementErr.Error(),
		})
	} else {
		s.reconcileNotice(measurementNotice, noticeState{})
		var state noticeState
		if u.OverBudget() {
			state = noticeState{"Sawmill has reached its descriptor budget", u.String()}
		}
		s.reconcileNotice(descriptorNotice, state)
	}

	var state noticeState
	if len(unwatched) > 0 {
		state.title = "Sawmill has projects without live file watching"
		var body strings.Builder
		body.WriteString("Queries refresh these projects from disk.\n\n")
		for i, line := range unwatched {
			line = strings.ToValidUTF8(line, "\uFFFD")
			const summarySpace = 80
			if body.Len()+len(line)+1 > noticeBodyLimit-summarySpace {
				fmt.Fprintf(&body, "See the Sawmill log for %d more project(s).", len(unwatched)-i)
				break
			}
			body.WriteString(line)
			body.WriteByte('\n')
		}
		state.body = body.String()
	}
	s.reconcileNotice(coverageNotice, state)
}

// The reaper owns the cache of successful sends. An unknown key is sent
// even when clear, to reconcile any notice left by the last process.
func (s *Server) reconcileNotice(key string, desired noticeState) {
	if previous, ok := s.notices[key]; ok && previous == desired {
		return
	}
	err := s.notify(key, desired)
	pathMissing := errors.Is(err, exec.ErrNotFound)
	previousMissing, alreadyMissing := s.missingNoticeExecutable[key]
	if !pathMissing || !alreadyMissing || previousMissing != desired {
		if desired.title != "" {
			log.Printf("sawmill: WARNING: %s: %s", desired.title, desired.body)
		}
		if err != nil {
			log.Printf("sawmill: ERROR: Jevons notice %q: %v", key, err)
		}
	}
	if pathMissing {
		if s.missingNoticeExecutable == nil {
			s.missingNoticeExecutable = make(map[string]noticeState)
		}
		s.missingNoticeExecutable[key] = desired
	} else {
		delete(s.missingNoticeExecutable, key)
	}
	if err != nil {
		// A failure may have happened after Jevons acted. Reconcile again
		// even if the next observation matches the last acknowledged one.
		delete(s.notices, key)
		return
	}
	if s.notices == nil {
		s.notices = make(map[string]noticeState)
	}
	s.notices[key] = desired
}

func jevonsNotify(key string, state noticeState) error {
	path, err := exec.LookPath("jevons-standalone")
	if err != nil {
		path, err = exec.LookPath("jevons")
		if err != nil {
			return fmt.Errorf("no Jevons notification executable on PATH: %w", err)
		}
	}

	op := "clear"
	if state.title != "" {
		op = "raise"
	}
	args := []string{"notify", op, "--source", "sawmill", "--key", key}
	if op == "raise" {
		args = append(args, "--title", state.title, "--body", state.body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), noticeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	if os.Getenv("JEVONS_HOME") == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("locating the Jevons service home: %w", err)
		}
		cmd.Env = append(os.Environ(), "JEVONS_HOME="+filepath.Join(home, ".local", "share", "jevons-standalone"))
	}
	out, err := cmd.CombinedOutput()
	message := strings.TrimSpace(string(out))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("%s: %w: %s", op, err, message)
	}
	if message != "" {
		log.Printf("sawmill: Jevons notice %q: %s", key, message)
	}
	return nil
}
