//go:build unix

package codexcli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestReadRateLimitsIsolatedCLI(t *testing.T) {
	// This helper is executed by the real process-launch code. Do not touch a
	// developer's login or contact an external service in CI.
	if len(os.Args) > 1 && os.Args[len(os.Args)-1] == "quota-rpc-fixture" {
		serveQuotaFixture(t)
		return
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(testExe, filepath.Join(dir, "fixture")); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec \"$(dirname \"$0\")/fixture\" -test.run=^TestReadRateLimitsIsolatedCLI$ -- quota-rpc-fixture\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_API_KEY", "must-not-be-inherited")
	got, err := ReadRateLimits(t.Context(), binary, "fixture-token", "fixture-account", "http://fixture-proxy.invalid:80")
	if err != nil {
		t.Fatal(err)
	}
	if got.Primary == nil || got.Primary.UsedPercent == nil || *got.Primary.UsedPercent != 31 || got.Secondary != nil {
		t.Fatalf("unexpected rate limits: %+v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadRateLimits(ctx, binary, "fixture-token", "fixture-account", ""); err == nil {
		t.Fatal("cancelled request succeeded")
	}
}

func serveQuotaFixture(t *testing.T) {
	if os.Getenv("OPENAI_API_KEY") != "" || os.Getenv("HTTPS_PROXY") != "http://fixture-proxy.invalid:80" {
		t.Fatal("unexpected child environment")
	}
	dec := json.NewDecoder(os.Stdin)
	for _, method := range []string{"initialize", "initialized", "account/login/start", "account/rateLimits/read"} {
		var msg struct {
			ID     int
			Method string
			Params map[string]any
		}
		if err := dec.Decode(&msg); err != nil || msg.Method != method {
			t.Fatalf("unexpected RPC; wanted %s", method)
		}
		switch method {
		case "initialize":
			client, ok := msg.Params["clientInfo"].(map[string]any)
			if !ok || client["name"] != "sub2api" {
				t.Fatal("unexpected app-server caller identity")
			}
		case "initialized":
			continue
		case "account/login/start":
			if msg.Params["accessToken"] != "fixture-token" || msg.Params["chatgptAccountId"] != "fixture-account" {
				t.Fatal("wrong account")
			}
		case "account/rateLimits/read":
			fmt.Fprintln(os.Stdout, `{"id":3,"result":{"accountId":"fixture-account","rateLimits":{"primary":{"usedPercent":99}},"rateLimitsByLimitId":{"codex":{"primary":{"usedPercent":31,"windowDurationMins":300}}}}}`)
			return
		}
		fmt.Fprintf(os.Stdout, "{\"id\":%d,\"result\":{}}\n", msg.ID)
	}
}

func TestReadRateLimitsWithInstalledCLI(t *testing.T) {
	cli, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("Codex CLI not installed")
	}
	const account = "acct-local-fixture"
	// Unsigned fixture accepted only by the loopback server.
	token := "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"email":"fixture@example.invalid","exp":4102444800}`)) + ".fixture"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("ChatGPT-Account-Id") != account {
			t.Error("unexpected fixture authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"plan_type":"plus","account_id":"acct-local-fixture","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":19,"limit_window_seconds":18000,"reset_after_seconds":60,"reset_at":1880000000},"secondary_window":null}}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.Symlink(cli, filepath.Join(dir, "official-codex")); err != nil {
		t.Fatal(err)
	}
	runner := filepath.Join(dir, "codex")
	script := "#!/bin/sh\nexport HTTPS_PROXY=http://127.0.0.1:1 HTTP_PROXY=http://127.0.0.1:1 NO_PROXY=127.0.0.1\nexec \"$(dirname \"$0\")/official-codex\" \"$@\" -c 'chatgpt_base_url=\"" + server.URL + "/backend-api\"'\n"
	if err := os.WriteFile(runner, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	got, err := ReadRateLimits(t.Context(), runner, token, account, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Primary == nil || got.Primary.UsedPercent == nil || *got.Primary.UsedPercent != 19 {
		t.Fatalf("unexpected native window: %+v", got.Primary)
	}
}
