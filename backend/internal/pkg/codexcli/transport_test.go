package codexcli

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/testutil/codextest"
	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// Exercise the shipped process, its real TLS connector, proxy, SSE flushing,
// model revalidation and WebSocket handshake without using a live account.
func TestNativeTransportAgainstTLSUpstream(t *testing.T) {
	binary := NativeTransportBinary()
	if binary == "" {
		t.Skip("build sub2api-codex-transport to run the wire integration test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 24*time.Second)
	defer cancel()
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	pingSeen, allowPong := make(chan struct{}), make(chan struct{})
	releasePong := sync.OnceFunc(func() { close(allowPong) })
	defer releasePong()
	proxyURL, _ := codextest.TLSUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Sub2api-Fixture") != "" || r.Header.Get("Authorization") != "Bearer local-fixture" || r.UserAgent() != "native-fixture/1" {
			t.Error("unexpected upstream headers")
		}
		switch {
		case r.Method == http.MethodPost && (r.URL.Path == "/backend-api/codex/alpha/search" || r.URL.Path == "/backend-api/codex/realtime/calls" || r.URL.Path == "/v1/images/generations" || r.URL.Path == "/v1/images/edits" || r.URL.Path == "/v1/responses/compact" || r.URL.Path == "/v1/responses/input_tokens"):
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != `{"fixture":true}` || r.Header.Get("Content-Encoding") != "" {
				t.Error("unary request changed")
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"fixture":true}`)
		case r.URL.Path == "/backend-api/codex/rtc_fixture" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
			if r.Header.Get("Sec-WebSocket-Extensions") != "" {
				t.Error("realtime must use the native default WebSocket config")
			}
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.CloseNow()
			kind, msg, err := ws.Read(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			if err := ws.Write(ctx, kind, msg); err != nil {
				t.Error(err)
			}
			_, _, _ = ws.Read(ctx)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models" && r.URL.Query().Has("status"):
			status, _ := strconv.Atoi(r.URL.Query().Get("status"))
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "7")
			if status == http.StatusTemporaryRedirect {
				w.Header().Set("Location", "https://invalid.example/never")
			}
			w.WriteHeader(status)
			io.WriteString(w, `{"error":{"message":"fixture"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			if r.URL.Query().Get("client_version") != "0.173.0" || r.Header.Get("If-None-Match") != `"catalog"` {
				t.Error("lost model negotiation")
			}
			w.Header().Set("ETag", `"catalog"`)
			w.WriteHeader(http.StatusNotModified)
		case r.Method == http.MethodPost && r.URL.Path == "/backend-api/codex/responses":
			require.Equal(t, "zstd", r.Header.Get("Content-Encoding"))
			z, err := zstd.NewReader(r.Body)
			require.NoError(t, err)
			defer z.Close()
			data, err := io.ReadAll(z)
			if err != nil || string(data) != `{"stream":true}` {
				t.Errorf("unexpected request body %q (%v)", data, err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-finish:
			case <-ctx.Done():
				return
			}
			io.WriteString(w, "data: last\n\n")
		case r.URL.Path == "/v1/responses" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
			if r.Header.Get("Sec-WebSocket-Extensions") != "permessage-deflate; client_max_window_bits" {
				t.Errorf("unexpected native WebSocket negotiation %q", r.Header.Get("Sec-WebSocket-Extensions"))
			}
			if r.Header.Get("OpenAI-Beta") != "responses_websockets=2026-02-06" {
				t.Error("missing WebSocket beta")
			}
			w.Header().Set("X-Codex-Turn-State", "upstream-state")
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionContextTakeover,
				OnPingReceived: func(context.Context, []byte) bool {
					close(pingSeen)
					select {
					case <-allowPong:
						return true
					case <-ctx.Done():
						return false
					}
				},
			})
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.CloseNow()
			kind, msg, err := conn.Read(ctx)
			if err != nil || kind != websocket.MessageText || string(msg) != `{"type":"response.create"}` {
				t.Errorf("unexpected frame %q (%v)", msg, err)
				return
			}
			if err = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed"}`)); err != nil {
				t.Error(err)
			}
			// Wait for the peer so this connection cannot disappear before its reply is read.
			_, _, _ = conn.Read(ctx)
		default:
			t.Errorf("unexpected native request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer release()
	tr := NewNativeTransport(binary, proxyURL, &http.Transport{IdleConnTimeout: time.Second})
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	h := http.Header{"Authorization": {"Bearer local-fixture"}, "User-Agent": {"native-fixture/1"}, "X-Sub2api-Fixture": {"private"}}
	for _, target := range []string{
		"https://chatgpt.com/backend-api/codex/alpha/search", "https://chatgpt.com/backend-api/codex/realtime/calls",
		"https://api.openai.com/v1/images/generations", "https://api.openai.com/v1/images/edits",
		"https://api.openai.com/v1/responses/compact", "https://api.openai.com/v1/responses/input_tokens",
	} {
		t.Run(strings.TrimPrefix(target, "https://"), func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(`{"fixture":true}`))
			require.NoError(t, err)
			req.Header = h.Clone()
			req.Header.Set("Content-Type", "application/json")
			require.True(t, NativeEndpoint(req.URL, req.Method))
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			data, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, `{"fixture":true}`, string(data))
		})
	}
	t.Run("Live sideband", func(t *testing.T) {
		target := "wss://chatgpt.com/backend-api/codex/rtc_fixture"
		u, err := url.Parse(target)
		require.NoError(t, err)
		require.True(t, NativeEndpoint(u, http.MethodGet))
		ws, _, err := websocket.Dial(ctx, target, &websocket.DialOptions{HTTPClient: client, HTTPHeader: h})
		require.NoError(t, err)
		defer ws.CloseNow()
		payload := []byte{0, 0xff, 1}
		require.NoError(t, ws.Write(ctx, websocket.MessageBinary, payload))
		kind, msg, err := ws.Read(ctx)
		require.NoError(t, err)
		require.Equal(t, websocket.MessageBinary, kind)
		require.Equal(t, payload, msg)
	})
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusTemporaryRedirect} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.openai.com/v1/models?status="+strconv.Itoa(status), nil)
			require.NoError(t, err)
			req.Header = h.Clone()
			res, err := tr.RoundTrip(req)
			require.NoError(t, err)
			defer res.Body.Close()
			require.Equal(t, status, res.StatusCode)
			require.Equal(t, "7", res.Header.Get("Retry-After"))
			if status == http.StatusTemporaryRedirect {
				require.Equal(t, "https://invalid.example/never", res.Header.Get("Location"))
			}
			data, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.Equal(t, `{"error":{"message":"fixture"}}`, string(data))
		})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.openai.com/v1/models?client_version=0.173.0", nil)
	require.NoError(t, err)
	req.Header = h.Clone()
	req.Header.Set("If-None-Match", `"catalog"`)
	res, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, 304, res.StatusCode)
	require.Equal(t, `"catalog"`, res.Header.Get("ETag"))
	res.Body.Close()
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{"stream":true}`))
	require.NoError(t, err)
	req.Header = h.Clone()
	req.Header.Set("Accept", "text/event-stream")
	res, err = client.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	reader := bufio.NewReader(res.Body)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: first\n", line)
	release()
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(rest), "data: last")
	h.Set("OpenAI-Beta", "responses_websockets=2026-02-06")
	ws, hs, err := websocket.Dial(ctx, "wss://api.openai.com/v1/responses", &websocket.DialOptions{HTTPClient: client, HTTPHeader: h})
	require.NoError(t, err)
	defer ws.CloseNow()
	require.Equal(t, "upstream-state", hs.Header.Get("X-Codex-Turn-State"))
	require.NoError(t, ws.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create"}`)))
	_, msg, err := ws.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, `{"type":"response.completed"}`, string(msg))
	go func() { _, _, _ = ws.Read(ctx) }()
	pong := make(chan error, 1)
	go func() { pong <- ws.Ping(ctx) }()
	select {
	case <-pingSeen:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-pong:
		t.Fatal("private hop acknowledged the ping before the upstream")
	default:
	}
	releasePong()
	require.NoError(t, <-pong)
}

func TestNativeLiveEndpointBoundaries(t *testing.T) {
	for _, path := range []string{"/backend-api/codex/rtc_fixture/nested", "/backend-api/codex/call_..", "/backend-api/codex/rtc_a%2Fb", "/backend-api/codex/other", "/v1/live/call_fixture"} {
		u, err := url.Parse("wss://chatgpt.com" + path)
		require.NoError(t, err)
		require.False(t, NativeEndpoint(u, http.MethodGet), path)
	}
}
