//go:build codex_integration

package repository

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexcli"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai/codexcatalog"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/testutil/codextest"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type codexObservation struct {
	kind                              string
	method, host, uri, protocol, alpn string
	tlsVersion, cipherSuite           uint16
	headers                           http.Header
	length                            int64
	body                              []byte
}

func (s codexObservation) jsonBody() ([]byte, error) {
	if s.headers.Get("Content-Encoding") != "zstd" {
		return s.body, nil
	}
	z, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer z.Close()
	return z.DecodeAll(s.body, nil)
}

type codexObservations struct {
	sync.Mutex
	requests []codexObservation
}

func (o *codexObservations) add(kind string, sample codexObservation) {
	o.Lock()
	defer o.Unlock()
	sample.kind = kind
	o.requests = append(o.requests, sample)
}

func (o *codexObservations) get(kind string) []codexObservation {
	o.Lock()
	defer o.Unlock()
	var matches []codexObservation
	for _, observation := range o.requests {
		if observation.kind == kind {
			matches = append(matches, observation)
		}
	}
	return matches
}

// Record the order of Responses requests across both transports during one CLI run.
// A duplicate generation, reconnect or fallback must be visible even when the CLI exits successfully.
func (o *codexObservations) responseSequence(t *testing.T, run func() string) (string, []string) {
	t.Helper()
	o.Lock()
	start := len(o.requests)
	o.Unlock()
	out := run()
	o.Lock()
	observed := slices.Clone(o.requests[start:])
	o.Unlock()
	var steps []string
	for _, request := range observed {
		switch request.kind {
		case "upgrade":
			steps = append(steps, "WebSocket upgrade")
		case "http", "ws":
			require.Equal(t, "Bearer "+fixtureAPIKey, request.headers.Get("Authorization"))
			body, err := request.jsonBody()
			require.NoError(t, err)
			step := "generate"
			if gjson.GetBytes(body, "generate").Type == gjson.False {
				step = "prewarm"
			} else if gjson.GetBytes(body, `input.#(type=="function_call_output")`).Exists() {
				step = "tool output"
			}
			steps = append(steps, request.kind+" "+step)
		}
	}
	return out, steps
}

const fixtureAPIKey = "sk-proj-local-codex-integration-only"
const baselineCodexModel = "gpt-5.6-sol"

func codexFixtureEvents(model string) []string {
	modelJSON, _ := json.Marshal(model)
	return []string{
		`{"type":"response.created","response":{"id":"resp_local","created_at":1700000000,"model":` + string(modelJSON) + `,"status":"in_progress"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant","id":"msg_local","content":[]}}`,
		`{"type":"response.output_text.delta","item_id":"msg_local","output_index":0,"content_index":0,"delta":"wire-ok"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","id":"msg_local","content":[{"type":"output_text","text":"wire-ok"}]}}`,
		`{"type":"response.completed","response":{"object":"response","id":"resp_local","created_at":1700000000,"model":` + string(modelJSON) + `,"status":"completed","output":[{"type":"message","role":"assistant","id":"msg_local","content":[{"type":"output_text","text":"wire-ok"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`,
	}
}

// Obtain the reference from the installed, version-checked CLI. Replay its exact
// input through the production gateway entry points, using the same account,
// upstream, proxy and response events. No saved administrator credentials or
// shipping OpenAI traffic are involved.
func TestCodexCLITrafficParity(t *testing.T) {
	for _, kind := range []string{service.AccountTypeAPIKey, service.AccountTypeOAuth} {
		t.Run(kind, func(t *testing.T) { testCodexCLIAccountTraffic(t, kind, baselineCodexModel, false) })
	}
}

// The CLI itself runs its local, in-memory update_plan tool, then sends the
// result back to the upstream. No files, network services or shell tools are
// needed for this continuation.
func TestCodexCLIToolTrafficParity(t *testing.T) {
	for _, kind := range []string{service.AccountTypeAPIKey, service.AccountTypeOAuth} {
		t.Run(kind, func(t *testing.T) { testCodexCLIAccountTraffic(t, kind, baselineCodexModel, true) })
	}
}

// Cover model-dependent request shaping, including models hidden from the
// interactive selector but present in the native catalog.
func TestCodexCLIModelTrafficParity(t *testing.T) {
	catalog, err := os.ReadFile("../pkg/openai/codexcatalog/models.json")
	require.NoError(t, err)
	for _, slug := range gjson.GetBytes(catalog, "models.#.slug").Array() {
		model := slug.Str
		if model == baselineCodexModel {
			continue // TestCodexCLITrafficParity exercises this model.
		}
		t.Run(model, func(t *testing.T) {
			for _, kind := range []string{service.AccountTypeAPIKey, service.AccountTypeOAuth} {
				t.Run(kind, func(t *testing.T) { testCodexCLIAccountTraffic(t, kind, model, false) })
			}
		})
	}
}

func testCodexCLIAccountTraffic(t *testing.T, kind, model string, withTool bool) {
	cli, err := exec.LookPath("codex")
	require.NoError(t, err, "install the pinned Codex CLI to run the parity suite")
	require.NotEmpty(t, codexcli.NativeTransportBinary(), "build the native gateway transport first")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	version, err := exec.CommandContext(ctx, cli, "--version").Output()
	require.NoError(t, err)
	require.Equal(t, "codex-cli "+codexcatalog.Version, strings.TrimSpace(string(version)))
	catalog, err := os.ReadFile("../pkg/openai/codexcatalog/models.json")
	require.NoError(t, err)
	// A remote-only name makes a silent fallback to the bundled catalog observable.
	const remoteDisplayName = "Local upstream catalog fixture"
	remoteCatalog, err := sjson.SetBytes(catalog, "models.0.display_name", remoteDisplayName)
	require.NoError(t, err)
	type catalogFixture struct {
		etag string
		body []byte
	}
	fullCatalog := &catalogFixture{etag: `"fixture-catalog"`, body: remoteCatalog}
	var liveCatalog atomic.Pointer[catalogFixture]
	liveCatalog.Store(fullCatalog)
	fixtureEvents := codexFixtureEvents(model)
	const failureMessage = "Local fixture rejected the prompt."
	failedEvents := []string{
		fixtureEvents[0], fixtureEvents[1], fixtureEvents[2],
		`{"type":"response.failed","response":{"id":"resp_local","status":"failed","error":{"type":"invalid_request_error","code":"invalid_prompt","message":"` + failureMessage + `"}}}`,
	}
	var failAfterDelta atomic.Bool
	const planItem = `{"type":"function_call","id":"fc_plan","call_id":"call_plan","name":"update_plan","arguments":"{\"plan\":[{\"step\":\"Local fixture\",\"status\":\"completed\"}]}"}`
	const planOutput = `input.#(type=="function_call_output")`
	checkPlanOutput := func(t *testing.T, body []byte) {
		t.Helper()
		result := gjson.GetBytes(body, planOutput)
		require.Equal(t, "call_plan", result.Get("call_id").Str)
		require.Equal(t, "Plan updated", result.Get("output").Str)
	}
	planCompleted, err := sjson.SetRaw(fixtureEvents[len(fixtureEvents)-1], "response.output", "["+planItem+"]")
	require.NoError(t, err)
	planCompleted, err = sjson.Set(planCompleted, "response.id", "resp_plan")
	require.NoError(t, err)
	planCreated, err := sjson.Set(fixtureEvents[0], "response.id", "resp_plan")
	require.NoError(t, err)
	planEvents := []string{planCreated, `{"type":"response.output_item.done","output_index":0,"item":` + planItem + `}`, planCompleted}
	eventsFor := func(body []byte) []string {
		if gjson.GetBytes(body, "generate").Type == gjson.False {
			return fixtureEvents[len(fixtureEvents)-1:]
		}
		if failAfterDelta.Load() {
			return failedEvents
		}
		if withTool && !gjson.GetBytes(body, planOutput).Exists() {
			return planEvents
		}
		return fixtureEvents
	}

	samples := &codexObservations{}
	var allowWS atomic.Bool
	var releaseAfterDelta atomic.Pointer[chan struct{}]
	waitForReader := func(ctx context.Context, event string) bool {
		gate := releaseAfterDelta.Load()
		if gate == nil || event != fixtureEvents[2] {
			return true
		}
		select {
		case <-*gate:
			return true
		case <-ctx.Done():
			return false
		}
	}
	proxy, ca := codextest.TLSUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := codexObservation{method: r.Method, host: r.Host, uri: r.URL.RequestURI(), protocol: r.Proto, alpn: r.TLS.NegotiatedProtocol, tlsVersion: r.TLS.Version, cipherSuite: r.TLS.CipherSuite, headers: r.Header.Clone(), length: r.ContentLength}
		switch {
		case r.URL.Path == "/backend-api/wham/accounts/check":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"accounts":[{"id":"local-account","plan_type":"plus","workspace_backend_origin":"https://chatgpt.com","account_routing_override":"NO_CONSTRAINT"}],"account_ordering":["local-account"]}`)
		case r.URL.Path == "/backend-api/ps/plugins/installed" || r.URL.Path == "/backend-api/ps/plugins/suggested/codex":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"plugins":[],"pagination":{"next_page_token":null}}`)
		case strings.HasSuffix(r.URL.Path, "/models"):
			samples.add("models", s)
			current := liveCatalog.Load()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", current.etag)
			_, _ = w.Write(current.body)
		case (r.URL.Path == "/v1/responses" || r.URL.Path == "/backend-api/codex/responses") && strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
			samples.add("upgrade", s)
			if !allowWS.Load() {
				w.WriteHeader(http.StatusUpgradeRequired)
				return
			}
			ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionContextTakeover})
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.CloseNow()
			ws.SetReadLimit(16 << 20)
			for {
				kind, msg, err := ws.Read(ctx)
				if err != nil {
					return
				}
				if kind != websocket.MessageText {
					t.Error("expected a text frame")
					return
				}
				s.body = msg
				samples.add("ws", s)
				for _, event := range eventsFor(msg) {
					if err = ws.Write(ctx, websocket.MessageText, []byte(event)); err != nil {
						return
					}
					if !waitForReader(ctx, event) {
						return
					}
				}
			}
		case (r.URL.Path == "/v1/responses" || r.URL.Path == "/backend-api/codex/responses") && r.Method == http.MethodPost:
			data, err := io.ReadAll(r.Body)
			s.body = data
			if err != nil {
				t.Error(err)
				return
			}
			samples.add("http", s)
			body, err := s.jsonBody()
			if err != nil {
				t.Error(err)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, event := range eventsFor(body) {
				fmt.Fprintf(w, "data: %s\n\n", event)
				w.(http.Flusher).Flush()
				if !waitForReader(r.Context(), event) {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	// Both the native CLI and the gateway choose the confined HTTP CONNECT proxy.
	parsed, err := url.Parse(proxy)
	require.NoError(t, err)
	addr, err := netip.ParseAddrPort(parsed.Host)
	require.NoError(t, err)
	p := &service.Proxy{ID: 1, Protocol: "http", Host: addr.Addr().String(), Port: int(addr.Port())}
	account := &service.Account{ID: 93, Platform: service.PlatformOpenAI, Type: kind, Concurrency: 1,
		Credentials: map[string]any{"api_key": fixtureAPIKey, "access_token": fixtureAPIKey, "chatgpt_account_id": "local-account"}, ProxyID: &p.ID, Proxy: p}
	var ids *codexVariableIDs
	if kind == service.AccountTypeOAuth {
		ids = &codexVariableIDs{toCLI: map[string]string{}, fromCLI: map[string]string{}}
	}
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = service.OpenAIWSIngressModePassthrough
	up := NewHTTPUpstream(cfg)
	gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, up, nil, nil, nil, nil, nil, nil, nil, nil)

	execCLI := func(t *testing.T, args ...string) ([]byte, string, error) {
		t.Helper()
		dir := t.TempDir()
		auth := `{"OPENAI_API_KEY":"` + fixtureAPIKey + `"}`
		if kind == service.AccountTypeOAuth {
			// Both the token and the empty local ID-token payload are test fixtures.
			auth = `{"auth_mode":"chatgpt","tokens":{"id_token":"e30.e30.fixture","access_token":"` + fixtureAPIKey + `","refresh_token":"local-only","account_id":"local-account"},"last_refresh":"` + time.Now().UTC().Format(time.RFC3339) + `"}`
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, "auth.json"), []byte(auth), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("check_for_update_on_startup = false\n[analytics]\nenabled = false\n"), 0600))
		cmd := exec.CommandContext(ctx, cli, args...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "CODEX_HOME=" + dir, "PATH=" + os.Getenv("PATH"), "SSL_CERT_FILE=" + ca,
			"CODEX_CA_CERTIFICATE=" + ca, "HTTPS_PROXY=" + proxy, "HTTP_PROXY=" + proxy, "ALL_PROXY=" + proxy, "NO_PROXY=127.0.0.1,localhost"}
		// Compare clients on the same terminal while keeping the child free
		// of workstation credentials, proxy overrides and CLI configuration.
		for _, key := range []string{"TERM", "TERM_PROGRAM", "TERM_PROGRAM_VERSION", "GHOSTTY_RESOURCES_DIR", "WEZTERM_VERSION",
			"ITERM_SESSION_ID", "ITERM_PROFILE", "ITERM_PROFILE_NAME", "KITTY_WINDOW_ID", "ALACRITTY_SOCKET",
			"KONSOLE_VERSION", "GNOME_TERMINAL_SCREEN", "VTE_VERSION", "WT_SESSION"} {
			if value, ok := os.LookupEnv(key); ok {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
		}
		if kind == service.AccountTypeAPIKey {
			cmd.Env = append(cmd.Env, "OPENAI_API_KEY="+fixtureAPIKey, "CODEX_API_KEY="+fixtureAPIKey)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		output, err := cmd.Output()
		return output, stderr.String(), err
	}
	runCLI := func(t *testing.T, args ...string) []byte {
		t.Helper()
		output, stderr, err := execCLI(t, args...)
		require.NoError(t, err, stderr)
		return output
	}
	execArgs := []string{"exec", "--ephemeral", "--skip-git-repo-check", "-s", "read-only", "-m", model, "Say wire-ok."}
	generations := 1
	if withTool {
		generations = 2
		execArgs = append([]string{"-c", "tools.update_plan.enabled=true"}, execArgs...)
	}
	t.Run("bundled_models", func(t *testing.T) {
		// Hash of codex-rs/models-manager/models.json at the pinned revision.
		require.Equal(t, "d50b6749506d97e5f334dbabcb666eb1689f423cf3e88cfabdcf3c536b873068", fmt.Sprintf("%x", sha256.Sum256(catalog)))
		native := runCLI(t, "debug", "models", "--bundled")
		ours := gjson.GetBytes(catalog, "models.#.slug")
		require.Len(t, ours.Array(), 14)
		require.JSONEq(t, gjson.GetBytes(native, "models.#.slug").Raw, ours.Raw)
	})
	t.Run("models", func(t *testing.T) {
		out := runCLI(t, "debug", "models")
		require.Equal(t, remoteDisplayName, gjson.GetBytes(out, "models.0.display_name").String())
		before := samples.get("models")
		require.NotEmpty(t, before, "the upstream must have seen a real CLI catalog refresh")
		ref := before[len(before)-1]
		manifest, err := gateway.RefreshCodexModelsManifest(ctx, account, codexcatalog.Version)
		require.NoError(t, err)
		require.NoError(t, gateway.CompleteAPIKeyCodexModelsManifestForClient(manifest, account))
		require.True(t, bytes.Equal(remoteCatalog, manifest.Body), "the complete upstream catalog changed")
		require.Equal(t, `"fixture-catalog"`, manifest.ETag)
		after := samples.get("models")
		require.Len(t, after, len(before)+1)
		compareCodexObservation(t, ref, after[len(before)], nil)
	})
	t.Run("SSE", func(t *testing.T) {
		output := runCLI(t, execArgs...)
		require.Contains(t, string(output), "wire-ok")
		before := samples.get("http")
		require.Len(t, before, generations)
		check := func(t *testing.T, ref codexObservation) {
			body, err := ref.jsonBody()
			require.NoError(t, err)
			start := len(samples.get("http"))
			require.Equal(t, model, gjson.GetBytes(body, "model").Str, "the native CLI must request the selected model")
			t.Run("native_transport", func(t *testing.T) {
				tr := codexcli.NewNativeTransport(codexcli.NativeTransportBinary(), proxy, &http.Transport{})
				defer tr.CloseIdleConnections()
				req, err := http.NewRequestWithContext(ctx, ref.method, "https://"+ref.host+ref.uri, bytes.NewReader(body))
				require.NoError(t, err)
				req.Header = ref.headers.Clone()
				req.Header.Del("Content-Length")
				req.Header.Del("Content-Encoding")
				resp, err := (&http.Client{Transport: tr}).Do(req)
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, resp.Body)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				got := samples.get("http")
				require.Len(t, got, start+1)
				compareCodexObservation(t, ref, got[start], nil)
			})
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)
			c.Request.Header = ref.headers.Clone()
			service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
			result, err := gateway.Forward(ctx, c, account, body)
			require.NoError(t, err)
			require.Equal(t, 5, result.Usage.InputTokens)
			require.Equal(t, 2, result.Usage.OutputTokens)
			var received []string
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					received = append(received, data)
				}
			}
			require.Equal(t, eventsFor(body), received)
			after := samples.get("http")
			require.Len(t, after, start+2)
			compareCodexObservation(t, ref, after[start+1], ids)
		}
		if withTool {
			last, err := before[len(before)-1].jsonBody()
			require.NoError(t, err)
			checkPlanOutput(t, last)
			for i, ref := range before {
				t.Run("request"+strconv.Itoa(i), func(t *testing.T) { check(t, ref) })
			}
		} else {
			check(t, before[0])
		}
	})
	t.Run("WebSocket", func(t *testing.T) {
		allowWS.Store(true)
		output := runCLI(t, execArgs...)
		require.Contains(t, string(output), "wire-ok")
		before := samples.get("ws")
		require.Len(t, before, 1+generations, "one prewarm followed by the inference frames")
		for _, sample := range before {
			require.Equal(t, "response.create", gjson.GetBytes(sample.body, "type").Str)
		}
		require.Equal(t, gjson.False, gjson.GetBytes(before[0].body, "generate").Type)
		require.NotEqual(t, gjson.False, gjson.GetBytes(before[1].body, "generate").Type)
		require.Equal(t, model, gjson.GetBytes(before[1].body, "model").Str, "the native CLI must send the selected model")
		if withTool {
			checkPlanOutput(t, before[len(before)-1].body)
		}
		serviceErr := make(chan error, 1)
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				serviceErr <- err
				return
			}
			defer ws.CloseNow()
			ws.SetReadLimit(16 << 20)
			_, first, err := ws.Read(ctx)
			if err != nil {
				serviceErr <- err
				return
			}
			c, _ := gin.CreateTestContext(w)
			c.Request = r
			service.SetOpenAIClientTransport(c, service.OpenAIClientTransportWS)
			serviceErr <- gateway.ProxyResponsesWebSocketFromClient(ctx, c, ws, account, fixtureAPIKey, first, nil)
		}))
		defer front.Close()
		h := before[0].headers.Clone()
		for name := range h {
			if strings.HasPrefix(strings.ToLower(name), "sec-websocket-") {
				h.Del(name)
			}
		}
		h.Del("Upgrade")
		h.Del("Connection")
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(front.URL, "http")+before[0].uri, &websocket.DialOptions{HTTPHeader: h})
		require.NoError(t, err)
		defer ws.CloseNow()
		ws.SetReadLimit(16 << 20)
		for _, ref := range before {
			require.NoError(t, ws.Write(ctx, websocket.MessageText, ref.body))
			var received []string
			for {
				_, msg, err := ws.Read(ctx)
				if err != nil {
					select {
					case e := <-serviceErr:
						t.Fatalf("ingress: %v; downstream: %v", e, err)
					default:
						t.Fatal(err)
					}
				}
				received = append(received, string(msg))
				if gjson.GetBytes(msg, "type").Str == "response.completed" {
					break
				}
			}
			require.Equal(t, eventsFor(ref.body), received)
		}
		require.NoError(t, ws.Close(websocket.StatusNormalClosure, ""))
		select {
		case err := <-serviceErr:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		after := samples.get("ws")
		require.Len(t, after, 2*len(before))
		for i, ref := range before {
			t.Run("frame"+strconv.Itoa(i), func(t *testing.T) {
				compareCodexObservation(t, ref, after[len(before)+i], ids)
			})
		}
	})
	// Also run a live CLI pointed at the gateway. The client uses its own
	// gateway credential; the gateway uses the selected upstream credential.
	t.Run("CLI_via_gateway", func(t *testing.T) {
		const clientToken = "local-gateway-client"
		providerArgs := func(base, token string, ws bool) []string {
			provider := fmt.Sprintf(`model_providers.fixture={name="Fixture",base_url="%s",model_catalog_url="%s/models",experimental_bearer_token="%s",wire_api="responses",supports_websockets=%t}`, base, base, token, ws)
			return []string{"-c", `model_provider="fixture"`, "-c", provider}
		}
		transports := []struct {
			name, kind string
			ws         bool
		}{{"SSE", "http", false}, {"WebSocket", "ws", true}}
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+clientToken {
				http.Error(w, "fixture client credential required", http.StatusUnauthorized)
				return
			}
			c, _ := gin.CreateTestContext(w)
			c.Request = r
			c.Set("api_key", &service.APIKey{ID: 7})
			expectFailure := failAfterDelta.Load()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
				m, err := gateway.RefreshCodexModelsManifest(r.Context(), account, r.URL.Query().Get("client_version"))
				if err == nil {
					err = gateway.CompleteAPIKeyCodexModelsManifestForClient(m, account)
				}
				if err != nil {
					t.Error(err)
					http.Error(w, "models", 502)
					return
				}
				w.Header().Set("ETag", m.ETag)
				if m.NotModified || service.CodexModelsManifestETagMatches(r.Header.Get("If-None-Match"), m.ETag) {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write(m.Body)
			case r.Method == http.MethodPost && r.URL.Path == "/v1/responses":
				service.SetOpenAIClientTransport(c, service.OpenAIClientTransportHTTP)
				body, err := pkghttputil.ReadRequestBodyWithPrealloc(r)
				if err != nil {
					t.Error(err)
					return
				}
				if _, err = gateway.Forward(r.Context(), c, account, body); err != nil && !expectFailure {
					t.Error(err)
				}
			case r.Method == http.MethodGet && r.URL.Path == "/v1/responses" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
				if gateway.HasWSUpgradeRefusal(c) {
					http.Error(w, "upstream WebSocket upgrade refused", http.StatusUpgradeRequired)
					return
				}
				ws, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.CloseNow()
				ws.SetReadLimit(16 << 20)
				_, first, err := ws.Read(r.Context())
				if err != nil {
					t.Error(err)
					return
				}
				service.SetOpenAIClientTransport(c, service.OpenAIClientTransportWS)
				if err = gateway.ProxyResponsesWebSocketFromClient(r.Context(), c, ws, account, fixtureAPIKey, first, nil); err != nil {
					gateway.RememberWSUpgradeRefusal(c, account, err)
					if !expectFailure && (allowWS.Load() || !gateway.HasWSUpgradeRefusal(c)) {
						t.Error(err)
					}
					var closeErr *service.OpenAIWSClientCloseError
					if errors.As(err, &closeErr) {
						_ = ws.Close(closeErr.StatusCode(), closeErr.Reason())
					} else {
						_ = ws.Close(websocket.StatusInternalError, "upstream websocket proxy failed")
					}
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer front.Close()
		upstream := "https://api.openai.com/v1"
		if kind == service.AccountTypeOAuth {
			upstream = "https://chatgpt.com/backend-api/codex"
		}
		compareResponseSequence := func(t *testing.T, run func(base, token string) string) (string, string, []string) {
			t.Helper()
			direct, want := samples.responseSequence(t, func() string { return run(upstream, fixtureAPIKey) })
			proxied, got := samples.responseSequence(t, func() string { return run(front.URL+"/v1", clientToken) })
			t.Logf("upstream Responses sequence: direct=%q gateway=%q", want, got)
			require.NotEmpty(t, want)
			require.Equal(t, want, got)
			return direct, proxied, want
		}
		successfulRun := func(t *testing.T, ws bool) []string {
			t.Helper()
			direct, proxied, steps := compareResponseSequence(t, func(base, token string) string {
				args := append(providerArgs(base, token, ws), execArgs...)
				return string(runCLI(t, args...))
			})
			require.Contains(t, direct, "wire-ok")
			require.Contains(t, proxied, "wire-ok")
			return steps
		}
		if model == baselineCodexModel && !withTool {
			t.Run("models", func(t *testing.T) {
				readPair := func(wantName string) {
					t.Helper()
					before := len(samples.get("models"))
					direct := runCLI(t, append(providerArgs(upstream, fixtureAPIKey, false), "debug", "models")...)
					afterDirect := len(samples.get("models"))
					proxied := runCLI(t, append(providerArgs(front.URL+"/v1", clientToken, false), "debug", "models")...)
					directGETs, gatewayGETs := afterDirect-before, len(samples.get("models"))-afterDirect
					t.Logf("catalog %q: direct GETs=%d, gateway GETs=%d, gateway display_name=%q", wantName, directGETs, gatewayGETs, gjson.GetBytes(proxied, "models.0.display_name").Str)
					require.Positive(t, directGETs)
					require.Equal(t, directGETs, gatewayGETs)
					require.Equal(t, wantName, gjson.GetBytes(direct, "models.0.display_name").Str)
					require.Equal(t, wantName, gjson.GetBytes(proxied, "models.0.display_name").Str)
					require.JSONEq(t, string(direct), string(proxied))
				}
				readPair(remoteDisplayName)
				// An account may expose just one model. Exercise that smaller catalog
				// twice so a shared cached response cannot mask an upstream revision.
				limitedCatalog, err := sjson.SetRaw(`{"models":[]}`, "models.0", gjson.GetBytes(remoteCatalog, "models.0").Raw)
				require.NoError(t, err)
				liveCatalog.Store(&catalogFixture{etag: `"fixture-limited"`, body: []byte(limitedCatalog)})
				defer liveCatalog.Store(fullCatalog)
				readPair(remoteDisplayName)
				const updatedDisplayName = "Updated upstream catalog fixture"
				updatedCatalog, err := sjson.Set(limitedCatalog, "models.0.display_name", updatedDisplayName)
				require.NoError(t, err)
				liveCatalog.Store(&catalogFixture{etag: `"fixture-limited-v2"`, body: []byte(updatedCatalog)})
				readPair(updatedDisplayName)
			})
			t.Run("upgrade_426", func(t *testing.T) {
				allowWS.Store(false)
				require.Equal(t, []string{"WebSocket upgrade", "http generate"}, successfulRun(t, true))
			})
			t.Run("failed_after_delta", func(t *testing.T) {
				failAfterDelta.Store(true)
				defer failAfterDelta.Store(false)
				for _, tc := range transports {
					t.Run(tc.name, func(t *testing.T) {
						allowWS.Store(tc.ws)
						failure := func(url, token string) string {
							t.Helper()
							args := append(providerArgs(url, token, tc.ws), "exec", "--json", "--ephemeral", "--skip-git-repo-check", "-s", "read-only", "-m", model, "Say wire-ok.")
							out, stderr, err := execCLI(t, args...)
							var exit *exec.ExitError
							require.ErrorAs(t, err, &exit, stderr)
							require.Equal(t, 1, exit.ExitCode(), stderr)
							var failures []string
							for line := range bytes.Lines(out) {
								event := gjson.ParseBytes(line)
								require.NotEqual(t, "turn.completed", event.Get("type").Str)
								if event.Get("type").Str == "turn.failed" {
									require.Contains(t, event.Get("error.message").Str, failureMessage)
									failures = append(failures, event.Get("error").Raw)
								}
							}
							require.Len(t, failures, 1, stderr)
							return failures[0]
						}
						direct, proxied, _ := compareResponseSequence(t, failure)
						require.JSONEq(t, direct, proxied)
					})
				}
			})
			t.Run("first_delta", func(t *testing.T) {
				for _, transport := range []string{"SSE", "WebSocket"} {
					t.Run(transport, func(t *testing.T) {
						allowWS.Store(transport == "WebSocket")
						gate := make(chan struct{})
						releaseAfterDelta.Store(&gate)
						release := sync.OnceFunc(func() {
							close(gate)
							releaseAfterDelta.Store(nil)
						})
						defer release()
						checkCodexVisibleDelta(t, front, clientToken, model, transport, release)
					})
				}
			})
		}
		for _, tc := range transports {
			t.Run(tc.name, func(t *testing.T) {
				allowWS.Store(tc.ws)
				successfulRun(t, tc.ws)
				if withTool {
					got := samples.get(tc.kind)
					require.NotEmpty(t, got)
					last, err := got[len(got)-1].jsonBody()
					require.NoError(t, err)
					checkPlanOutput(t, last)
				}
			})
		}
	})
}

// The upstream waits after flushing its delta. Only a downstream reader on
// the other side of the gateway can release the completion event.
func checkCodexVisibleDelta(t *testing.T, front *httptest.Server, token, model, transport string, release func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	body, err := json.Marshal(map[string]any{"model": model, "input": "Say wire-ok.", "stream": true, "store": false})
	require.NoError(t, err)
	seenDelta := false
	completed := func(event []byte) bool {
		switch gjson.GetBytes(event, "type").Str {
		case "response.output_text.delta":
			require.Equal(t, "wire-ok", gjson.GetBytes(event, "delta").Str)
			seenDelta = true
			release()
		case "response.completed":
			require.True(t, seenDelta)
			return true
		}
		return false
	}
	h := http.Header{"Authorization": {"Bearer " + token}}
	if transport == "WebSocket" {
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(front.URL, "http")+"/v1/responses", &websocket.DialOptions{HTTPHeader: h})
		require.NoError(t, err)
		defer ws.CloseNow()
		frame, err := sjson.SetBytes(body, "type", "response.create")
		require.NoError(t, err)
		require.NoError(t, ws.Write(ctx, websocket.MessageText, frame))
		for {
			_, msg, err := ws.Read(ctx)
			require.NoError(t, err)
			if completed(msg) {
				require.NoError(t, ws.Close(websocket.StatusNormalClosure, ""))
				return
			}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/v1/responses", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header = h
	req.Header.Set("Content-Type", "application/json")
	resp, err := front.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if data, ok := bytes.CutPrefix(scanner.Bytes(), []byte("data: ")); ok && completed(data) {
			return
		}
	}
	require.NoError(t, scanner.Err())
	t.Fatal("stream ended before response.completed")
}

// The direct-transport and project-key checks compare all bytes. For OAuth
// destinations, replayed IDs are allowed to be credential-scoped, but must be
// well-formed and retain their relationships. Names and fixed values still fail.
func compareCodexObservation(t *testing.T, want, got codexObservation, ids *codexVariableIDs) {
	t.Helper()
	require.Equal(t, want.tlsVersion, got.tlsVersion, "TLS version")
	require.Equal(t, want.cipherSuite, got.cipherSuite, "negotiated cipher")
	require.Equal(t, want.alpn, got.alpn, "application protocol")
	for name, pair := range map[string][2]string{"method": {want.method, got.method}, "host": {want.host, got.host}, "uri": {want.uri, got.uri}, "protocol": {want.protocol, got.protocol}} {
		if pair[0] != pair[1] {
			t.Errorf("%s: CLI %q, gateway %q", name, pair[0], pair[1])
		}
	}
	left, right := want.body, got.body
	// Each compressed length remains checked against the actual encoded bytes.
	got.headers = got.headers.Clone()
	if ids != nil && want.headers.Get("Content-Encoding") == "zstd" && got.headers.Get("Content-Encoding") == "zstd" {
		for _, o := range []codexObservation{want, got} {
			require.Equal(t, int64(len(o.body)), o.length)
			require.Equal(t, strconv.Itoa(len(o.body)), o.headers.Get("Content-Length"))
		}
		z, err := zstd.NewReader(nil)
		require.NoError(t, err)
		defer z.Close()
		left, err = z.DecodeAll(left, nil)
		require.NoError(t, err)
		right, err = z.DecodeAll(right, nil)
		require.NoError(t, err)
		got.headers.Set("Content-Length", want.headers.Get("Content-Length"))
	} else if want.length != got.length {
		t.Errorf("content length differs: CLI %d, gateway %d", want.length, got.length)
	}
	if ids != nil {
		for _, name := range []string{"Session-Id", "Thread-Id", "X-Client-Request-Id", "X-Codex-Window-Id", "X-Codex-Installation-Id"} {
			if a, b := want.headers.Get(name), got.headers.Get(name); b != "" {
				got.headers.Set(name, ids.value(a, b))
			}
		}
		const turnHeader = "X-Codex-Turn-Metadata"
		if b := got.headers.Get(turnHeader); b != "" {
			got.headers.Set(turnHeader, string(ids.metadata([]byte(want.headers.Get(turnHeader)), []byte(b), "")))
		}
		right = ids.metadata(left, right, "client_metadata.")
		if a, b := gjson.GetBytes(left, "prompt_cache_key"), gjson.GetBytes(right, "prompt_cache_key"); a.Type == gjson.String && b.Type == gjson.String && a.Str != b.Str {
			if v := ids.value(a.Str, b.Str); v != b.Str {
				right, _ = sjson.SetBytes(right, "prompt_cache_key", v)
			}
		}
	}
	names := map[string]bool{}
	for name := range want.headers {
		names[name] = true
	}
	for name := range got.headers {
		names[name] = true
	}
	for name := range names {
		a, b := want.headers.Values(name), got.headers.Values(name)
		if strings.EqualFold(name, "Sec-WebSocket-Key") && len(a) == 1 && len(b) == 1 {
			for _, key := range []string{a[0], b[0]} {
				nonce, err := base64.StdEncoding.DecodeString(key)
				require.NoError(t, err)
				require.Len(t, nonce, 16)
			}
			require.NotEqual(t, a[0], b[0], "WebSocket challenges must be generated per connection")
			continue
		}
		if !slices.Equal(a, b) {
			if strings.EqualFold(name, "X-Codex-Turn-Metadata") && len(a) == 1 && len(b) == 1 {
				var x, y any
				if json.Unmarshal([]byte(a[0]), &x) == nil && json.Unmarshal([]byte(b[0]), &y) == nil && reflect.DeepEqual(x, y) {
					t.Errorf("fixed header difference: %s (JSON serialization)", name)
					continue
				}
			}
			t.Errorf("fixed header difference: %s", name)
		}
	}
	if !bytes.Equal(left, right) {
		var a, b any
		if json.Unmarshal(left, &a) == nil && json.Unmarshal(right, &b) == nil {
			logCodexJSONDifferences(t, "body", a, b)
		}
		t.Errorf("request body differs after permitted variable substitutions (CLI %d bytes, gateway %d bytes)", len(left), len(right))
	}
}

// Prefix/suffix structure is significant. Two distinct original IDs must not
// collapse into a single value, and repeated references must stay consistent.
type codexVariableIDs struct{ toCLI, fromCLI map[string]string }

func (ids codexVariableIDs) value(a, b string) string {
	if a == "" || b == "" {
		return b
	}
	x, xSuffix, xOrdinal := strings.Cut(a, ":")
	y, ySuffix, yOrdinal := strings.Cut(b, ":")
	if xOrdinal != yOrdinal || xSuffix != ySuffix || len(x) != 36 || len(y) != 36 || uuid.Validate(x) != nil || uuid.Validate(y) != nil {
		return b
	}
	if prev := ids.toCLI[y]; prev != "" && prev != x {
		return b
	}
	if prev := ids.fromCLI[x]; prev != "" && prev != y {
		return b
	}
	ids.toCLI[y] = x
	ids.fromCLI[x] = y
	return a
}
func (ids codexVariableIDs) metadata(a, b []byte, prefix string) []byte {
	for _, key := range []string{"installation_id", "session_id", "thread_id", "turn_id", "window_id", "context_window_id", "x-codex-window-id", "x-codex-installation-id"} {
		path := prefix + key
		x, y := gjson.GetBytes(a, path), gjson.GetBytes(b, path)
		if x.Type == gjson.String && y.Type == gjson.String {
			if v := ids.value(x.Str, y.Str); v != y.Str {
				b, _ = sjson.SetBytes(b, path, v)
			}
		}
	}
	if prefix != "" {
		path := prefix + "x-codex-turn-metadata"
		x, y := gjson.GetBytes(a, path), gjson.GetBytes(b, path)
		if x.Type == gjson.String && y.Type == gjson.String {
			changed := ids.metadata([]byte(x.Str), []byte(y.Str), "")
			if string(changed) != y.Str {
				b, _ = sjson.SetBytes(b, path, string(changed))
			}
		}
	}
	return b
}

// Report only schema paths, never a prompt, credential or model output.
func logCodexJSONDifferences(t *testing.T, path string, a, b any) {
	t.Helper()
	if reflect.DeepEqual(a, b) {
		return
	}
	switch v := a.(type) {
	case map[string]any:
		w, ok := b.(map[string]any)
		if !ok {
			break
		}
		for k, x := range v {
			y, ok := w[k]
			if !ok {
				t.Logf("missing %s.%s", path, k)
				continue
			}
			logCodexJSONDifferences(t, path+"."+k, x, y)
		}
		for k := range w {
			if _, ok := v[k]; !ok {
				t.Logf("added %s.%s", path, k)
			}
		}
		return
	case []any:
		w, ok := b.([]any)
		if !ok {
			break
		}
		if len(v) != len(w) {
			t.Logf("array %s changed from %d to %d items", path, len(v), len(w))
		}
		for i := 0; i < min(len(v), len(w)); i++ {
			logCodexJSONDifferences(t, fmt.Sprintf("%s[%d]", path, i), v[i], w[i])
		}
		return
	case string:
		w, ok := b.(string)
		if ok && strings.HasSuffix(path, "x-codex-turn-metadata") {
			var x, y any
			if json.Unmarshal([]byte(v), &x) == nil && json.Unmarshal([]byte(w), &y) == nil {
				logCodexJSONDifferences(t, path, x, y)
				return
			}
		}
	}
	t.Logf("changed %s", path)
}
