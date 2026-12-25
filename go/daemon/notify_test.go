// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"slices"
	"testing"

	"github.com/marcelocantos/sawmill/fdusage"
)

func TestDescriptorProblemIsNotifiedAndRecovers(t *testing.T) {
	var got []string
	s := &Server{notify: func(severity, _, _ string) { got = append(got, severity) }}
	healthy := fdusage.Usage{Open: 10, Limit: 100, Fraction: 0.1}
	over := fdusage.Usage{Open: 90, Limit: 100, Fraction: 0.9}

	s.checkDescriptors(healthy, nil)
	s.checkDescriptors(over, nil)
	s.checkDescriptors(healthy, []string{"/tree"})
	s.checkDescriptors(healthy, nil)
	s.checkDescriptors(healthy, nil)

	if want := []string{"problem", "problem", "ok"}; !slices.Equal(got, want) {
		t.Errorf("notifications = %v, want %v", got, want)
	}
}
