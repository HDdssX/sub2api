// Package codexcli runs the installed Codex client without sharing its login,
// configuration or conversation history with the gateway.
package codexcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var ErrUnavailable = errors.New("Codex CLI method unavailable")

type RateWindow struct {
	UsedPercent        *float64 `json:"usedPercent"`
	WindowDurationMins *int     `json:"windowDurationMins"`
	ResetsAt           *int64   `json:"resetsAt"`
}

type RateLimits struct {
	LimitID   string      `json:"limitId"`
	Primary   *RateWindow `json:"primary"`
	Secondary *RateWindow `json:"secondary"`
}

// ReadRateLimits uses only account management RPCs. In particular, refreshing
// the quota card does not start a turn or consume tokens on the account.
func ReadRateLimits(ctx context.Context, binary, accessToken, accountID, proxyURL string) (RateLimits, error) {
	var empty RateLimits
	dir, err := os.MkdirTemp("", "sub2api-codex-")
	if err != nil {
		return empty, err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "app-server", "--listen", "stdio://", "-c", `cli_auth_credentials_store="ephemeral"`, "-c", "analytics.enabled=false")
	cmd.Dir = dir
	cmd.Env = []string{"CODEX_HOME=" + dir, "HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "PATH=" + os.Getenv("PATH")}
	for _, name := range []string{"SystemRoot", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value := os.Getenv(name); value != "" {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	if proxyURL != "" {
		cmd.Env = append(cmd.Env, "HTTPS_PROXY="+proxyURL, "HTTP_PROXY="+proxyURL, "ALL_PROXY="+proxyURL)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return empty, err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return empty, err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return empty, ctx.Err()
		}
		return empty, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	enc := json.NewEncoder(in)
	dec := json.NewDecoder(io.LimitReader(out, 2<<20))
	call := func(id int, method string, params any, result any) error {
		if err := enc.Encode(map[string]any{"id": id, "method": method, "params": params}); err != nil {
			return fmt.Errorf("write Codex %s: %w", method, err)
		}
		for {
			var msg struct {
				ID     json.RawMessage
				Method string
				Result json.RawMessage
				Error  json.RawMessage
			}
			if err := dec.Decode(&msg); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if method == "initialize" && errors.Is(err, io.EOF) {
					return ErrUnavailable
				}
				return fmt.Errorf("read Codex %s: %w", method, err)
			}
			if msg.Method != "" {
				if len(msg.ID) != 0 {
					// In external-token mode the gateway owns refresh. Never
					// service an unexpected server request with another login.
					return fmt.Errorf("Codex requested additional input during %s", method)
				}
				continue
			}
			var gotID int
			if json.Unmarshal(msg.ID, &gotID) != nil || gotID != id {
				return errors.New("unexpected Codex RPC response ID")
			}
			if len(msg.Error) != 0 && string(msg.Error) != "null" {
				var rpcErr struct{ Code int }
				if json.Unmarshal(msg.Error, &rpcErr) == nil && rpcErr.Code == -32601 {
					return fmt.Errorf("%w: %s", ErrUnavailable, method)
				}
				// The upstream's free-form error can include credentials.
				return fmt.Errorf("Codex %s failed", method)
			}
			if result == nil {
				return nil
			}
			return json.Unmarshal(msg.Result, result)
		}
	}
	if err := call(1, "initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "sub2api", "version": "1"},
		"capabilities": map[string]bool{"experimentalApi": true},
	}, nil); err != nil {
		return empty, err
	}
	if err := enc.Encode(map[string]string{"method": "initialized"}); err != nil {
		return empty, err
	}
	if err := call(2, "account/login/start", map[string]string{
		"type": "chatgptAuthTokens", "accessToken": accessToken, "chatgptAccountId": accountID,
	}, nil); err != nil {
		return empty, err
	}
	var result struct {
		AccountID           string
		RateLimits          RateLimits
		RateLimitsByLimitID map[string]RateLimits
	}
	if err := call(3, "account/rateLimits/read", nil, &result); err != nil {
		return empty, err
	}
	if result.AccountID != "" && result.AccountID != accountID {
		return empty, errors.New("Codex returned limits for a different account")
	}
	if limits, ok := result.RateLimitsByLimitID["codex"]; ok {
		return limits, nil
	}
	if result.RateLimits.LimitID != "" && result.RateLimits.LimitID != "codex" {
		return empty, nil
	}
	return result.RateLimits, nil
}

// FindBinary resolves the CLI once at service startup. An explicit path lets
// service managers run it without inheriting an interactive user's PATH.
func FindBinary() string {
	name := strings.TrimSpace(os.Getenv("SUB2API_CODEX_BIN"))
	if name == "" {
		name = "codex"
	}
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) {
		return ""
	}
	return path
}
