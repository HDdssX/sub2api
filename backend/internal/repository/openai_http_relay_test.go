package repository

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai/codexcatalog"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIRelayThroughGateway(t *testing.T) {
	for _, tc := range []struct {
		name, accountType, path string
		stream                  bool
		cliDials                int64
	}{
		{"buffered project SSE", service.AccountTypeAPIKey, "/v1/responses", false, 0},
		{"OAuth live SSE", service.AccountTypeOAuth, "/backend-api/codex/responses", true, 0},
		{"project live SSE", service.AccountTypeAPIKey, "/v1/responses", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var calls, cliDials atomic.Int64
			expectedUA := openai.CodexDefaultOriginator + "/" + codexcatalog.Version + openai.CodexUserAgentPlatform()
			finish := make(chan struct{})
			release := sync.OnceFunc(func() { close(finish) })
			const result = `{"id":"resp_fixture","object":"response","created_at":1796000000,"model":"gpt-5.4","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2}}`
			fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, tc.path, r.URL.Path)
				require.Equal(t, expectedUA, r.UserAgent())
				require.Equal(t, openai.CodexDefaultOriginator, r.Header.Get("Originator"))
				require.Equal(t, codexcatalog.Version, r.Header.Get("Version"))
				require.Equal(t, "Bearer fixture-key", r.Header.Get("Authorization"))
				require.Equal(t, "text/event-stream", r.Header.Get("Accept"))
				require.Empty(t, r.Header.Get("X-Sub2api-Fixture"))
				// This fixture stands in for the private transport. The native
				// process performs the ChatGPT wire compression after this hop.
				body := r.Body
				require.Empty(t, r.Header.Get("Content-Encoding"))
				var request struct{ Stream bool }
				require.NoError(t, json.NewDecoder(body).Decode(&request))
				require.True(t, request.Stream)
				w.Header().Set("Content-Type", "text/event-stream")
				if !tc.stream {
					_, _ = io.WriteString(w, "event: response.completed\ndata: "+`{"type":"response.completed","response":`+result+"}\n\n")
					return
				}
				_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: "+`{"type":"response.output_text.delta","delta":"first"}`+"\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-finish:
				case <-ctx.Done():
					return
				}
				_, _ = io.WriteString(w, "event: response.completed\ndata: "+`{"type":"response.completed","response":`+result+"}\n\n")
			}))
			defer fixture.Close()
			cfg := &config.Config{}
			cfg.Gateway.CodexRelaySocket = filepath.Join(t.TempDir(), "absent.sock")
			up := NewHTTPUpstream(cfg).(*httpUpstreamService)
			dial := up.codexRelay.DialContext
			up.codexRelay.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				cliDials.Add(1)
				return dial(ctx, network, addr)
			}
			a := &service.Account{ID: 93, Platform: service.PlatformOpenAI, Type: tc.accountType, Concurrency: 1,
				Credentials: map[string]any{"api_key": "fixture-key", "access_token": "fixture-key", "chatgpt_account_id": "fixture-account"}}
			entry, err := up.getClientEntry("", a.ID, a.Concurrency, service.HTTPUpstreamProfileOpenAI, false, false)
			require.NoError(t, err)
			entry.client.Transport = codexRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				return nil, errors.New("unexpected third-tier send")
			})
			// Keep the original request URI and headers. Only the TCP destination
			// and the authenticated TLS name point to this test's loopback fixture.
			entry.newAPIRelay.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, network, fixture.Listener.Addr().String())
			}
			entry.newAPIRelay.TLSClientConfig = fixture.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			entry.newAPIRelay.TLSClientConfig.ServerName = "example.com"
			// Stand in for the local native transport at this layer. Its real
			// TLS/SSE/WS connection is exercised in the codexcli package.
			entry.nativeCodex = entry.newAPIRelay

			gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, up, nil, nil, nil, nil, nil, nil, nil, nil)
			forwarded := make(chan *service.OpenAIForwardResult, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				c, _ := gin.CreateTestContext(w)
				c.Request = req
				service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
				body, _ := io.ReadAll(req.Body)
				res, err := gateway.Forward(req.Context(), c, a, body)
				if err != nil {
					t.Errorf("gateway forwarding failed: %v", err)
				}
				forwarded <- res
			}))
			defer server.Close()
			defer release()
			payload := `{"model":"gpt-5.4","input":[{"role":"user","content":"hello"}],"stream":` + strconv.FormatBool(tc.stream) + "}"
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/responses", strings.NewReader(payload))
			require.NoError(t, err)
			req.Header.Set("X-Sub2api-Fixture", "private")
			resp, err := server.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			reader := bufio.NewReader(resp.Body)
			if tc.stream {
				// The fixture cannot deliver usage or finish until the downstream
				// has received this first delta over a real HTTP connection.
				for {
					line, err := reader.ReadString('\n')
					require.NoError(t, err)
					if strings.Contains(line, `"delta":"first"`) {
						break
					}
				}
				release()
			}
			data, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.Contains(t, string(data), `"usage"`)
			if !tc.stream {
				require.True(t, json.Valid(data))
				require.Contains(t, resp.Header.Get("Content-Type"), "application/json")
			}
			select {
			case res := <-forwarded:
				require.NotNil(t, res)
				require.Equal(t, 5, res.Usage.InputTokens)
				require.Equal(t, 2, res.Usage.OutputTokens)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.Equal(t, int64(1), calls.Load())
			require.Equal(t, tc.cliDials, cliDials.Load())
			require.Zero(t, atomic.LoadInt64(&entry.inFlight))
		})
	}
}

func TestNewAPIRelayDelivery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		fallback  bool
		uncertain bool
	}{
		{"quota", 429, false, false}, {"unauthorized", 401, false, false},
		{"upstream error", 502, false, false}, {"redirect", 307, false, false},
		{"dial failed", 0, true, false}, {"lost response", 0, false, true},
		{"dial after connection", 0, false, true}, {"canceled", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.invalid/v1/responses", strings.NewReader("payload"))
			require.NoError(t, err)
			req.Header.Set("Originator", "fixture-client")
			req.Header["user-agent"] = []string{"fixture-client/1"}
			req.Header.Set("Version", "1")
			req.Header["x-Sub2Api-private"] = []string{"private"}
			req.Header.Set("Authorization", "Bearer fixture")
			req.Header.Set("Idempotency-Key", "request-id")
			var fallback bool
			assertRequest := func(r *http.Request) {
				defer r.Body.Close()
				require.Equal(t, "fixture-client/1", r.UserAgent())
				require.Equal(t, "fixture-client", r.Header.Get("Originator"))
				require.Equal(t, "1", r.Header.Get("Version"))
				require.NotContains(t, r.Header, "x-Sub2Api-private")
				require.Equal(t, "Bearer fixture", r.Header.Get("Authorization"))
				require.Equal(t, "request-id", r.Header.Get("Idempotency-Key"))
				require.Nil(t, r.GetBody)
				data, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, "payload", string(data))
			}
			sender := newAPIRelaySender{
				name: "fixture",
				primary: codexRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					assertRequest(r)
					if tc.status != 0 {
						return &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": {"17"}}, Body: http.NoBody}, nil
					}
					if tc.name == "lost response" {
						return nil, io.ErrUnexpectedEOF
					}
					if tc.name == "canceled" {
						cancel()
					}
					if tc.name == "dial after connection" {
						httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{})
					}
					return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("unreachable")}
				}),
				fallback: codexRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					fallback = true
					assertRequest(r)
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				}),
			}
			resp, err := sender.RoundTrip(req)
			require.Equal(t, tc.fallback, fallback)
			require.Contains(t, req.Header, "user-agent")
			require.Contains(t, req.Header, "x-Sub2Api-private")
			if tc.uncertain {
				var delivery interface{ MayHaveReachedUpstream() bool }
				require.ErrorAs(t, err, &delivery)
				require.True(t, delivery.MayHaveReachedUpstream())
			} else if tc.name == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				defer resp.Body.Close()
				if tc.status != 0 {
					require.Equal(t, tc.status, resp.StatusCode)
					require.Equal(t, "17", resp.Header.Get("Retry-After"))
				}
			}
		})
	}
}

func TestNewAPIRelayUsesSelectedProxyAndStopsRedirects(t *testing.T) {
	var calls atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Host != "upstream.invalid" || r.URL.Path != "/v1/responses" || r.UserAgent() != "fixture-provider/1" {
			t.Error("unexpected target, relay identity or redirect through proxy")
		}
		w.Header().Set("Location", "http://redirect.invalid/next")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer proxy.Close()
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	up := NewHTTPUpstream(cfg).(*httpUpstreamService)
	address, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(address.Port())
	require.NoError(t, err)
	p := &service.Proxy{ID: 3, Protocol: "http", Host: address.Hostname(), Port: port}
	a := &service.Account{ID: 6, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Concurrency: 1,
		ProxyID: &p.ID, Proxy: p, Credentials: map[string]any{"api_key": "fixture", "base_url": "http://upstream.invalid"}}
	gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, up, nil, nil, nil, nil, nil, nil, nil, nil)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("User-Agent", "fixture-provider/1")
	service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
	result, err := gateway.Forward(t.Context(), c, a, []byte(`{"model":"gpt-5.4","input":"hello"}`))
	require.Error(t, err)
	require.Nil(t, result)
	require.Equal(t, int64(1), calls.Load())
}

func TestNewAPIRelayTransportProtocols(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	for _, tc := range []struct {
		mode string
		want int
	}{{upstreamProtocolModeOpenAIH2, 2}, {upstreamProtocolModeOpenAIH1, 1}, {upstreamProtocolModeOpenAIH1Fallback, 1}} {
		t.Run(tc.mode, func(t *testing.T) {
			tr := newAPIRelayTransport(poolSettings{maxConnsPerHost: 3, responseHeaderTimeout: time.Second}, nil, tc.mode)
			require.NotNil(t, tr)
			require.Nil(t, tr.Proxy)
			require.Equal(t, 3, tr.MaxConnsPerHost)
			require.Equal(t, time.Second, tr.ResponseHeaderTimeout)
			defer tr.CloseIdleConnections()
			tr.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, nil)
			require.NoError(t, err)
			resp, err := tr.RoundTrip(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, tc.want, resp.ProtoMajor)
		})
	}
}

func TestOfficialResponsesRequiresNativeTransport(t *testing.T) {
	cfg := &config.Config{}
	up := NewHTTPUpstream(cfg).(*httpUpstreamService)
	up.codexBinary = ""
	account := &service.Account{ID: 7, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Concurrency: 1,
		Credentials: map[string]any{"api_key": "fixture"}}
	entry, err := up.getClientEntry("", account.ID, 1, service.HTTPUpstreamProfileOpenAI, false, false)
	require.NoError(t, err)
	entry.client.Transport = codexRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an unavailable native client dispatched a public request")
		return nil, errors.New("unexpected transport")
	})
	entry.newAPIRelay.DialContext = func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("an unavailable native client used the custom-provider transport")
		return nil, errors.New("unexpected transport")
	}
	gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, up, nil, nil, nil, nil, nil, nil, nil, nil)
	for _, stream := range []bool{true, false} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
		_, err = gateway.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5.4","input":"hello","stream":`+strconv.FormatBool(stream)+`}`))
		var failed *service.UpstreamFailoverError
		require.ErrorAs(t, err, &failed)
		require.Equal(t, http.StatusBadGateway, failed.StatusCode)
		require.Contains(t, c.GetString(service.OpsUpstreamErrorMessageKey), "sub2api-codex-transport")
	}
}
