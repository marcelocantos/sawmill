// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package embed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestOllamaEmbedHTTPFailures(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"non-200", http.StatusInternalServerError, "nope"},
		{"short body", http.StatusOK, "{"},
		{"count mismatch", http.StatusOK, `{"embeddings":[]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			t.Cleanup(srv.Close)
			emb := NewOllama(srv.URL, "nomic-embed-text")
			_, err := emb.Embed(context.Background(), []string{"hello"})
			if err == nil {
				t.Fatal("Embed returned nil error")
			}
			if strings.Contains(err.Error(), "connection refused") {
				t.Fatalf("error looks like a live server dial: %v", err)
			}
		})
	}
}

func TestOllamaEmbedSuccess(t *testing.T) {
	want := [][]float32{{1, 2}, {3, 4}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ollamaEmbedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/api/embed" || r.Method != http.MethodPost || req.Model != "test-model" || !reflect.DeepEqual(req.Input, []string{"first", "second"}) {
			t.Errorf("unexpected request: %s %s %+v", r.Method, r.URL.Path, req)
		}
		_ = json.NewEncoder(w).Encode(ollamaEmbedResp{Embeddings: want})
	}))
	defer srv.Close()
	got, err := NewOllama(srv.URL, "test-model").Embed(context.Background(), []string{"first", "second"})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Embed = %v, %v; want %v", got, err, want)
	}
}
