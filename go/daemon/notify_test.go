// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/marcelocantos/sawmill/fdusage"
)

func TestDescriptorNoticesReconcileStartupAndRecovery(t *testing.T) {
	type call struct{ key, op string }
	var got []call
	fail := false
	sink := func(key string, state noticeState) error {
		op := "clear"
		if state.title != "" {
			op = "raise"
		}
		got = append(got, call{key, op})
		if fail && key == coverageNotice {
			return errors.New("Jevons unavailable")
		}
		return nil
	}
	healthy := fdusage.Usage{Open: 10, Limit: 100, Fraction: 0.1}
	over := fdusage.Usage{Open: 90, Limit: 100, Fraction: 0.9}
	missing := []string{"/tree: adding watch: permission denied"}

	s := &Server{notify: sink}
	s.checkDescriptors(healthy, nil, nil)
	s.checkDescriptors(healthy, nil, nil)
	s.checkDescriptors(over, nil, missing)
	s.checkDescriptors(fdusage.Usage{}, errors.New("measurement failed"), missing)
	fail = true
	s.checkDescriptors(healthy, nil, nil)
	fail = false
	s.checkDescriptors(healthy, nil, nil)

	// A new process reasserts conditions that still hold and clears stale
	// keys even if this process never raised them.
	restarted := &Server{notify: sink}
	restarted.checkDescriptors(healthy, nil, missing)

	want := []call{
		{measurementNotice, "clear"}, {descriptorNotice, "clear"}, {coverageNotice, "clear"},
		{descriptorNotice, "raise"}, {coverageNotice, "raise"},
		{measurementNotice, "raise"},
		{measurementNotice, "clear"}, {descriptorNotice, "clear"}, {coverageNotice, "clear"},
		{coverageNotice, "clear"},
		{measurementNotice, "clear"}, {descriptorNotice, "clear"}, {coverageNotice, "raise"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("Jevons calls = %v, want %v", got, want)
	}
}

func TestFailedNoticeRaiseIsReconciledEvenIfConditionClears(t *testing.T) {
	s := &Server{notify: func(_ string, _ noticeState) error { return nil }}
	s.reconcileNotice(coverageNotice, noticeState{})
	var got []noticeState
	s.notify = func(_ string, state noticeState) error {
		got = append(got, state)
		if state.title != "" {
			return errors.New("reply lost")
		}
		return nil
	}
	raised := noticeState{title: "Coverage lost"}
	s.reconcileNotice(coverageNotice, raised)
	s.reconcileNotice(coverageNotice, noticeState{})
	if !slices.Equal(got, []noticeState{raised, {}}) {
		t.Errorf("wanted a clear after the unacknowledged raise, got %v", got)
	}
}

func TestCoverageNoticeFitsJevonsBodyLimit(t *testing.T) {
	s := &Server{notify: func(key string, state noticeState) error {
		if key == coverageNotice && (len(state.body) > noticeBodyLimit || !strings.Contains(state.body, "more project(s)")) {
			t.Errorf("coverage body is oversized or missing its overflow count: %d bytes", len(state.body))
		}
		return nil
	}}
	s.checkDescriptors(fdusage.Usage{}, nil, []string{"/tree: " + strings.Repeat("è", noticeBodyLimit)})
}
