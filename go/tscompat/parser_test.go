// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tscompat

import "testing"

func TestSetLanguageRejectsNil(t *testing.T) {
	p := NewParser()
	defer p.Close()
	if err := p.SetLanguage(nil); err == nil {
		t.Fatal("SetLanguage(nil) returned nil, want an error")
	}
}
