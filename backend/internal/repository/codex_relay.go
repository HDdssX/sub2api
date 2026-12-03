package repository

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexcli"
)

// Keep the CLI in a separate network namespace. It binds an unauthenticated
// localhost port while it holds a key; the gateway only uses this Unix socket.
func newCodexRelayTransport(cfg *config.Config) *http.Transport {
	if cfg == nil || cfg.Gateway.CodexRelaySocket == "" {
		return nil
	}
	socket := cfg.Gateway.CodexRelaySocket
	settings := defaultPoolSettings(cfg)
	if cfg.Gateway.OpenAIResponseHeaderTimeout > 0 {
		settings.responseHeaderTimeout = time.Duration(cfg.Gateway.OpenAIResponseHeaderTimeout) * time.Second
	}
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socket)
		},
		DisableCompression: true, DisableKeepAlives: true,
		MaxConnsPerHost: settings.maxConnsPerHost, ResponseHeaderTimeout: settings.responseHeaderTimeout,
	}
}

type codexRelaySender struct {
	local, fallback http.RoundTripper
}

type relayDeliveryError struct {
	sender string
	cause  error
}

func (e *relayDeliveryError) Error() string {
	return e.sender + " lost the upstream response: " + e.cause.Error()
}
func (e *relayDeliveryError) Unwrap() error                { return e.cause }
func (e *relayDeliveryError) MayHaveReachedUpstream() bool { return true }

func (s codexRelaySender) RoundTrip(req *http.Request) (*http.Response, error) {
	// net/http reuses this RoundTripper across redirects. Follow those with
	// the account's own transport and keep their URL, method and credentials.
	if req.Response != nil || req.Method != http.MethodPost || req.GetBody == nil ||
		!codexcli.IsProjectRelayURL(req.URL) {
		return s.fallback.RoundTrip(req)
	}
	local := req.Clone(req.Context())
	local.URL = &url.URL{Scheme: "http", Host: "codex-relay", Path: req.URL.Path}
	local.Host = local.URL.Host
	if local.URL.Path != codexcli.ResponsesPath {
		// A previous worker version only accepts /v1/responses. Probe its
		// local route without credentials before committing the real POST.
		probe := &http.Request{Method: http.MethodOptions, URL: local.URL, Header: make(http.Header)}
		answer, probeErr := s.local.RoundTrip(probe.WithContext(req.Context()))
		if probeErr != nil {
			if err := req.Context().Err(); err != nil {
				_ = req.Body.Close()
				return nil, err
			}
			return s.fallback.RoundTrip(req)
		}
		_ = answer.Body.Close()
		if answer.StatusCode != http.StatusNoContent {
			return s.fallback.RoundTrip(req)
		}
	}
	body, err := req.GetBody()
	if err != nil {
		_ = req.Body.Close()
		return nil, err
	}
	local.Body, local.GetBody = body, nil
	resp, err := s.local.RoundTrip(local)
	if err != nil {
		var op *net.OpError
		if req.Context().Err() == nil && errors.As(err, &op) && op.Op == "dial" && op.Net == "unix" {
			// A failed local dial delivered nothing. Use the original, unread body.
			return s.fallback.RoundTrip(req)
		}
		_ = req.Body.Close()
		return nil, &relayDeliveryError{sender: "Codex relay", cause: err}
	}
	if resp.Header.Get(codexcli.RelayUnavailableHeader) == "1" {
		_ = resp.Body.Close()
		return s.fallback.RoundTrip(req)
	}
	_ = req.Body.Close()
	resp.Request = req
	slog.DebugContext(req.Context(), "Codex CLI forwarded Responses request", "upstream_status", resp.StatusCode)
	return resp, nil
}
