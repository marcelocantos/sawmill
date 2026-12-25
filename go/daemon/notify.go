// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"log"
	"os/exec"
	"strings"
	"time"

	"github.com/marcelocantos/sawmill/fdusage"
)

// notifyTimeout bounds the hand-off to blurter, which only spools.
const notifyTimeout = 10 * time.Second

// checkDescriptors reports a process over its descriptor budget, or a tree
// left unwatched because of it, and reports the recovery once both clear.
// Repeating a problem is safe: blurter deduplicates and re-notifies.
func (s *Server) checkDescriptors(u fdusage.Usage, unwatched []string) {
	if !u.OverBudget() && len(unwatched) == 0 {
		if s.alerting {
			s.alerting = false
			s.notify("ok", "sawmill descriptor usage back within budget", u.String())
		}
		return
	}
	body := u.String()
	if len(unwatched) > 0 {
		body += "\nnot watched: " + strings.Join(unwatched, ", ")
	}
	log.Printf("sawmill: ERROR: descriptor budget: %s", strings.ReplaceAll(body, "\n", "; "))
	s.alerting = true
	s.notify("problem", "sawmill is over its descriptor budget", body)
}

// blurterNotify posts to blurter, the local notification daemon, where it is
// installed.
func blurterNotify(severity, subject, body string) {
	path, err := exec.LookPath("blurter")
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "send", "--app", "sawmill", "--key", "descriptors",
		"--severity", severity, "--subject", subject, "--body", body).CombinedOutput()
	if err != nil {
		log.Printf("sawmill: blurter send failed: %v: %s", err, out)
	}
}
