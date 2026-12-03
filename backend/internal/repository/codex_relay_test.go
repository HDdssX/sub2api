package repository

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexcli"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type codexRoundTripFunc func(*http.Request) (*http.Response, error)

func (f codexRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCodexRelayResponsesThroughGateway(t *testing.T) {
	// Unix socket addresses have a short platform-dependent length limit.
	dir, err := os.MkdirTemp("", "codex-ipc-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := &config.Config{}
	cfg.Gateway.CodexRelaySocket = filepath.Join(dir, "relay.sock")
	ln, err := net.Listen("unix", cfg.Gateway.CodexRelaySocket)
	require.NoError(t, err)
	replies := map[string]string{
		"/v1/responses":              `{"id":"resp_fixture","object":"response","created_at":1796000000,"status":"completed","model":"gpt-5.4","output":[],"usage":{"input_tokens":5,"output_tokens":2}}`,
		"/v1/responses/compact":      `{"id":"resp_compact","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"fixture-opaque","extra":{"keep":true}}],"usage":{"input_tokens":5,"output_tokens":2}}`,
		"/v1/responses/input_tokens": `{"object":"response.input_tokens","input_tokens":17}`,
		"/v1/chat/completions":       `{"id":"chatcmpl_fixture","object":"chat.completion","model":"gpt-5.4","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
	}
	worker := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply, ok := replies[r.URL.Path]
		if !ok {
			t.Errorf("unexpected worker path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodOptions {
			if r.Header.Get("Authorization") != "" || r.ContentLength > 0 {
				t.Error("worker capability check included account or request data")
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("unexpected request or credential at the private worker")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	})}
	go func() { _ = worker.Serve(ln) }()
	t.Cleanup(func() { _ = worker.Close() })

	account := &service.Account{ID: 123, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Concurrency: 1,
		Credentials: map[string]any{"api_key": "fixture-key"}, Extra: map[string]any{"use_responses_api": true}}
	upstream := NewHTTPUpstream(cfg).(*httpUpstreamService)
	upstream.codexBinary = "" // Exercise the standalone CLI worker even when the Rust helper is installed.
	entry, err := upstream.getClientEntry("", account.ID, account.Concurrency, service.HTTPUpstreamProfileOpenAI, false, false)
	require.NoError(t, err)
	entry.client.Transport = codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected direct send")
	})
	gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
	for path, reply := range replies {
		t.Run(path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, path, nil)
			service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
			body := []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":"hello"}]}`)
			if path == "/v1/responses/input_tokens" {
				require.NoError(t, gateway.ForwardResponsesInputTokens(t.Context(), c, account, body))
			} else {
				var result *service.OpenAIForwardResult
				var err error
				if path == "/v1/chat/completions" {
					chatAccount := *account
					chatAccount.Extra = map[string]any{"openai_responses_supported": false}
					body = []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}]}`)
					result, err = gateway.ForwardAsChatCompletions(t.Context(), c, &chatAccount, body, "", "")
				} else {
					result, err = gateway.Forward(t.Context(), c, account, body)
				}
				require.NoError(t, err)
				require.Equal(t, 5, result.Usage.InputTokens)
				require.Equal(t, 2, result.Usage.OutputTokens)
			}
			require.Equal(t, http.StatusOK, recorder.Code)
			require.JSONEq(t, reply, recorder.Body.String())
		})
	}
	t.Run("Anthropic token count", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", nil)
		body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}]}`)
		require.NoError(t, gateway.ForwardCountTokensAsAnthropic(t.Context(), c, account, body, ""))
		require.Equal(t, http.StatusOK, recorder.Code)
		require.JSONEq(t, `{"input_tokens":17}`, recorder.Body.String())
	})
}

func TestCodexRelayOlderWorkerCanFallbackBeforePost(t *testing.T) {
	const payload = `{"model":"fixture","input":"hello"}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.openai.com/v1/responses/compact", strings.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer fixture")
	sender := codexRelaySender{
		local: codexRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			require.Equal(t, http.MethodOptions, r.Method)
			require.Empty(t, r.Header.Get("Authorization"))
			require.Nil(t, r.Body)
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		}),
		fallback: codexRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			require.Same(t, req, r)
			data, err := io.ReadAll(r.Body)
			r.Body.Close()
			require.NoError(t, err)
			require.Equal(t, payload, string(data))
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
	}
	resp, err := sender.RoundTrip(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()
}

func TestCodexRelayCompactUpstreamNotFoundIsNotReplayed(t *testing.T) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.openai.com/v1/responses/compact", strings.NewReader("{}"))
	require.NoError(t, err)
	var methods []string
	sender := codexRelaySender{
		local: codexRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			methods = append(methods, r.Method)
			if r.Method == http.MethodOptions {
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			}
			r.Body.Close()
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		}),
		fallback: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("replayed an upstream 404")
			return nil, nil
		}),
	}
	resp, err := sender.RoundTrip(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, []string{http.MethodOptions, http.MethodPost}, methods)
	resp.Body.Close()
}

func TestCodexRelayRedirectUsesOriginalTransport(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		r, err := http.NewRequestWithContext(t.Context(), method, "https://example.invalid/redirected", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Response = &http.Response{StatusCode: http.StatusTemporaryRedirect}
		sender := codexRelaySender{
			local: codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("redirect reached the native worker")
				return nil, nil
			}),
			fallback: codexRoundTripFunc(func(got *http.Request) (*http.Response, error) {
				if got != r {
					t.Fatal("redirect request was modified")
				}
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			}),
		}
		resp, err := sender.RoundTrip(r)
		if err != nil || resp.StatusCode != http.StatusNoContent {
			t.Fatalf("unexpected redirect result: %v %v", resp, err)
		}
		resp.Body.Close()
	}
}

func TestCodexRelayDelivery(t *testing.T) {
	for _, check := range []struct {
		name      string
		fallback  bool
		uncertain bool
	}{
		{"success", false, false},
		{"worker_absent", true, false},
		{"cli_unavailable", true, false},
		{"lost_after_send", false, true},
	} {
		t.Run(check.name, func(t *testing.T) {
			const data = `{"model":"fixture","input":"hello"}`
			req, err := http.NewRequestWithContext(t.Context(), "POST", "https://api.openai.com/v1/responses", strings.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			checkBody := func(r *http.Request) {
				defer r.Body.Close()
				got, err := io.ReadAll(r.Body)
				if err != nil || string(got) != data {
					t.Fatalf("bad request body: %v", err)
				}
			}
			fallback := false
			tr := codexRelaySender{
				local: codexRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					checkBody(r)
					if r.URL.Host != "codex-relay" || r.URL.Path != "/v1/responses" || r.GetBody != nil {
						t.Fatal("unexpected local request")
					}
					switch check.name {
					case "worker_absent":
						return nil, &net.OpError{Op: "dial", Net: "unix", Err: errors.New("no listener")}
					case "cli_unavailable":
						return &http.Response{StatusCode: 503, Header: http.Header{codexcli.RelayUnavailableHeader: {"1"}}, Body: http.NoBody}, nil
					case "lost_after_send":
						return nil, io.ErrUnexpectedEOF
					}
					return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"42"}}, Body: http.NoBody}, nil
				}),
				fallback: codexRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					fallback = true
					checkBody(r)
					if r.URL.Host != "api.openai.com" {
						t.Fatal("fallback used local URL")
					}
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				}),
			}
			response, err := tr.RoundTrip(req)
			if fallback != check.fallback {
				t.Fatalf("unexpected replay: %v", fallback)
			}
			if check.uncertain {
				var delivery interface{ MayHaveReachedUpstream() bool }
				if !errors.As(err, &delivery) || !delivery.MayHaveReachedUpstream() {
					t.Fatal("missing uncertain delivery error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if !fallback && (response.StatusCode != 429 || response.Header.Get("Retry-After") != "42" || response.Request != req) {
				t.Fatal("lost upstream status or headers")
			}
		})
	}
}
