//go:build unix

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexcli"
)

func TestCodexRelayOnlyAcceptsKnownOperations(t *testing.T) {
	for _, path := range []string{"/v1/responses/unlisted", "/v1/responses/compact?extra=1", "/v1/responses/%63ompact"} {
		for _, method := range []string{http.MethodOptions, http.MethodPost} {
			rec := httptest.NewRecorder()
			relay{}.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s: got %d, want 404", method, path, rec.Code)
			}
		}
	}
}

func TestCodexRelayWithInstalledCLI(t *testing.T) {
	cli, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("Codex CLI is not installed")
	}
	const limitedReply = `{"error":{"code":"fixture_limit"}}`
	const successReply = `{"id":"resp_fixture","status":"completed","usage":{"input_tokens":5,"output_tokens":2}}`
	const compactReply = `{"id":"resp_compact","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"opaque-fixture","extra":{"retained":true}}],"usage":{"input_tokens":5,"output_tokens":2}}`
	const countReply = `{"object":"response.input_tokens","input_tokens":17}`
	const chatReply = `{"id":"chatcmpl_fixture","choices":[{"message":{"role":"assistant","content":"fixture"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`
	requestBody := func(account string) string {
		if account == "chat" {
			return `{"model":"fixture","messages":[{"role":"user","content":"hello"}]}`
		}
		return `{"model":"fixture","input":[{"role":"user","content":"` + account + `"}]}`
	}
	fakeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != requestBody(account) || r.UserAgent() != "fixture-client/1" ||
			r.Header.Get("Originator") != "fixture-client" || r.Header.Get("Version") != "1" ||
			r.Header.Get("Thread-Id") != "fixture-thread" || r.Header.Get("X-Sub2api-Fixture") != "" {
			t.Error("upstream received a different request")
		}
		w.Header().Set(codexcli.RelayUnavailableHeader, "1") // must not trigger a replay
		switch r.URL.Path + " " + account {
		case "/v1/responses limited":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, limitedReply)
		case "/v1/responses available":
			_, _ = io.WriteString(w, successReply)
		case "/v1/responses/compact compaction":
			_, _ = io.WriteString(w, compactReply)
		case "/v1/chat/completions chat":
			_, _ = io.WriteString(w, chatReply)
		case "/v1/responses/input_tokens count":
			_, _ = io.WriteString(w, countReply)
		default:
			t.Error("unexpected upstream operation or account")
		}
	}))
	t.Cleanup(fakeUpstream.Close)
	dir := t.TempDir()
	if err := os.Symlink(cli, filepath.Join(dir, "official-codex")); err != nil {
		t.Fatal(err)
	}
	runner := filepath.Join(dir, "codex")
	// Translate the production allowlist to loopback while preserving the exact
	// chosen path. Unexpected CLI invocations fail without an external request.
	script := `#!/bin/sh
set -eu
[ "$#" -eq 5 ] && [ "$1" = responses-api-proxy ] && [ "$2" = --server-info ] && [ "$4" = --upstream-url ] || exit 2
case "$5" in
  https://api.openai.com/v1/chat/completions) path=/v1/chat/completions ;;
  https://api.openai.com/v1/responses) path=/v1/responses ;;
  https://api.openai.com/v1/responses/compact) path=/v1/responses/compact ;;
  https://api.openai.com/v1/responses/input_tokens) path=/v1/responses/input_tokens ;;
  *) exit 2 ;;
esac
exec "$(dirname "$0")/official-codex" "$1" "$2" "$3" "$4" '` + fakeUpstream.URL + `'"$path"
`
	if err := os.WriteFile(runner, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	handler := relay{binary: runner, slots: make(chan struct{}, 2)}
	for _, tc := range []struct {
		account, path, reply, retryAfter string
		status                           int
	}{
		{"limited", "/v1/responses", limitedReply, "60", http.StatusTooManyRequests},
		{"available", "/v1/responses", successReply, "", http.StatusOK},
		{"compaction", "/v1/responses/compact", compactReply, "", http.StatusOK},
		{"count", "/v1/responses/input_tokens", countReply, "", http.StatusOK},
		{"chat", "/v1/chat/completions", chatReply, "", http.StatusOK},
	} {
		t.Run(tc.account, func(t *testing.T) {
			t.Parallel()
			r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(requestBody(tc.account)))
			r.Header.Set("Authorization", "Bearer "+tc.account)
			r.Header.Set("Originator", "fixture-client")
			r.Header.Set("User-Agent", "fixture-client/1")
			r.Header.Set("Version", "1")
			r.Header.Set("Thread-Id", "fixture-thread")
			r.Header.Set("X-Sub2api-Fixture", "private")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			if rec.Code != tc.status || rec.Body.String() != tc.reply || rec.Header().Get("Retry-After") != tc.retryAfter || rec.Header().Get(codexcli.RelayUnavailableHeader) != "" {
				t.Fatalf("unexpected native response: %v %q", rec.Code, rec.Body.String())
			}
		})
	}
}
