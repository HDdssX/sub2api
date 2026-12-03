package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai/codexcatalog"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNativeCodexDispatchFromResponses(t *testing.T) {
	for _, tc := range []struct {
		name, base, payload string
		mode                OpenAIHTTPRelayMode
	}{
		{"buffered", "", `{"model":"gpt-5.4","input":"hi","stream":false}`, OpenAIHTTPRelayCodex},
		{"stream", "", `{"model":"gpt-5.4","input":"hi","stream":true}`, OpenAIHTTPRelayNewAPI},
		{"custom provider", "https://example.com", `{"model":"gpt-5.4","input":"hi"}`, OpenAIHTTPRelayNewAPI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var called bool
			up := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
				called = true
				require.Equal(t, int64(123), accountID)
				require.Equal(t, tc.mode, OpenAIHTTPRelayFromContext(req.Context()))
				result := `{"id":"resp_fixture","object":"response","status":"completed","model":"gpt-5.4","output":[],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}`
				contentType := "application/json"
				if tc.name == "stream" {
					contentType = "text/event-stream"
					result = "event: response.completed\ndata: " + `{"type":"response.completed","response":` + result + "}\n\n"
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(result))}, nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
			a := &Account{ID: 123, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
				Credentials: map[string]any{"api_key": "fixture-key", "base_url": tc.base}, Extra: map[string]any{"use_responses_api": true}}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			result, err := svc.Forward(t.Context(), c, a, []byte(tc.payload))
			require.NoError(t, err)
			require.True(t, called)
			require.Equal(t, 5, result.Usage.InputTokens)
			require.Equal(t, 2, result.Usage.OutputTokens)
		})
	}
}

func TestOpenAIHTTPRelayAccountEligibility(t *testing.T) {
	parent := int64(99)
	for _, tc := range []struct {
		name        string
		accountType string
		credentials map[string]any
		parent      *int64
		target      string
		want        OpenAIHTTPRelayMode
	}{
		{"OAuth", AccountTypeOAuth, nil, nil, chatgptCodexURL, OpenAIHTTPRelayNewAPI},
		{"OAuth compact", AccountTypeOAuth, nil, nil, chatgptCodexURL + "/compact", OpenAIHTTPRelayNewAPI},
		{"signed", AccountTypeOAuth, map[string]any{"auth_mode": OpenAIAuthModeAgentIdentity}, nil, chatgptCodexURL, OpenAIHTTPRelaySub2API},
		{"personal token", AccountTypeOAuth, map[string]any{"auth_mode": OpenAIAuthModePersonalAccessToken}, nil, chatgptCodexURL, OpenAIHTTPRelaySub2API},
		{"FedRAMP", AccountTypeOAuth, map[string]any{"chatgpt_account_is_fedramp": true}, nil, chatgptCodexURL, OpenAIHTTPRelaySub2API},
		{"shadow", AccountTypeOAuth, nil, &parent, chatgptCodexURL, OpenAIHTTPRelaySub2API},
		{"custom identity", AccountTypeAPIKey, map[string]any{"user_agent": "fixture"}, nil, "https://example.com/v1/responses", OpenAIHTTPRelaySub2API},
		{"direct chat", AccountTypeAPIKey, nil, nil, "https://api.openai.com/v1/chat/completions", OpenAIHTTPRelayCodex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Account{Platform: PlatformOpenAI, Type: tc.accountType, Credentials: tc.credentials, ParentAccountID: tc.parent}
			req := httptest.NewRequest(http.MethodPost, tc.target, nil)
			require.Equal(t, tc.want, OpenAIHTTPRelayFromContext(markOpenAIHTTPRelay(req, a, false).Context()))
		})
	}
}

func TestCodexProjectRequestContracts(t *testing.T) {
	a := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	for _, tc := range []struct {
		url, body  string
		wantStream bool
	}{
		{openaiPlatformAPIURL, `{"model":"gpt-5.5","input":"x","stream":false}`, true},
		{openaiPlatformAPIURL, `{"model":"gpt-5.5","input":"x","background":true}`, false},
		{openaiPlatformAPIURL + "/compact", `{"model":"gpt-5.5","input":[]}`, false},
		{openaiPlatformAPIInputTokensURL, `{"model":"gpt-5.5","input":[]}`, false},
		{"https://custom.example/v1/responses", `{"model":"gpt-5.5","input":"x"}`, false},
	} {
		req, err := newOpenAIResponsesHTTPRequest(t.Context(), a, tc.url, []byte(tc.body))
		require.NoError(t, err)
		data, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		if tc.wantStream {
			require.Equal(t, "text/event-stream", req.Header.Get("Accept"))
			require.True(t, gjson.GetBytes(data, "stream").Bool())
			require.Equal(t, gjson.False, gjson.GetBytes(data, "store").Type)
			require.Equal(t, "reasoning.encrypted_content", gjson.GetBytes(data, "include.0").String())
		} else {
			require.Equal(t, tc.body, string(data))
		}
	}
}

func TestCodexBundledMetadataForAvailableModels(t *testing.T) {
	a := newCodexModelsAPIKeyTestAccount("")
	manifest := convertOpenAIModelListToCodexManifestForAccount([]byte(`{"data":[{"id":"gpt-5.6-luna","object":"model"}]}`), a)
	models := gjson.GetBytes(manifest, "models").Array()
	require.Len(t, models, 1)
	source := gjson.ParseBytes(codexcatalog.Lookup("gpt-5.6-luna"))
	for _, field := range []string{"slug", "prefer_websockets", "context_window", "comp_hash", "model_messages.instructions_template"} {
		require.Equal(t, source.Get(field).String(), models[0].Get(field).String(), field)
	}
	require.Equal(t, source.Get("model_messages.instructions_template").String(), models[0].Get("base_instructions").String())
	require.False(t, models[0].Get("use_responses_lite").Bool())
}

func TestCodexNativeHeadersPreserveThreadReferences(t *testing.T) {
	const thread = "01a2387e-9942-7323-9d6b-6e7585dba248"
	a := newCodexModelsTestAccount()
	h := make(http.Header)
	for _, key := range []string{"thread-id", "session-id", "x-client-request-id"} {
		h.Set(key, thread)
	}
	applyCodexAccountIdentityHeaders(h, a, 23)
	require.NotEqual(t, thread, h.Get("session-id"))
	require.Equal(t, h.Get("session-id"), h.Get("thread-id"))
	require.Equal(t, h.Get("thread-id"), h.Get("x-client-request-id"))
}

func TestCodexWireBodyCanBeReplayed(t *testing.T) {
	const payload = `{"stream":true,"model":"gpt-5.5","input":"test"}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, chatgptCodexURL, strings.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("X-Sub2api-Fixture", "local")
	req = markOpenAIHTTPRelay(req, newCodexModelsTestAccount(), true)
	out, err := PrepareOpenAIWireRequest(req)
	require.NoError(t, err)
	require.Empty(t, out.Header.Get("X-Sub2api-Fixture"))
	require.Empty(t, req.Header.Get("Content-Encoding"))
	r, err := out.GetBody()
	require.NoError(t, err)
	defer r.Close()
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	decoder, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer decoder.Close()
	decoded, err := decoder.DecodeAll(data, nil)
	require.NoError(t, err)
	require.Equal(t, payload, string(decoded))
	again, err := PrepareOpenAIWireRequest(out)
	require.NoError(t, err)
	got, err := io.ReadAll(again.Body)
	require.NoError(t, err)
	require.Equal(t, data, got)
}

func requireCodexProjectPassthroughBody(t *testing.T, original, forwarded []byte) {
	t.Helper()
	var want, got map[string]any
	require.NoError(t, json.Unmarshal(original, &want))
	require.NoError(t, json.Unmarshal(forwarded, &got))
	want["stream"] = true
	want["store"] = false
	want["include"] = []any{"reasoning.encrypted_content"}
	require.Equal(t, want, got)
}

func TestCodexProjectRegions(t *testing.T) {
	for _, tc := range []struct{ key, override, responses, catalog string }{
		{"sk-proj-fixture", "", "https://api.openai.com", "chatgpt.com/backend-api/codex/models"},
		{"sk-proj-fedramp-fixture", "", "https://gov.api.openai.com", "gov.chatgpt.com/backend-api/codex/models"},
		{"sk-svcacct-fedramp-fixture", "", "https://gov.api.openai.com", "gov.chatgpt.com/backend-api/codex/models"},
		{"sk-proj-fedramp-fixture", "https://api.example.com", "https://api.example.com", "api.example.com/v1/models"},
	} {
		account := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": tc.key, "base_url": tc.override}}
		require.Equal(t, tc.responses, account.GetOpenAIBaseURL())
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			require.Equal(t, tc.catalog, req.URL.Host+req.URL.Path)
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"models":[]}`))}, nil
		}}}
		_, err := svc.FetchCodexModelsManifest(t.Context(), account, "0.173.0", "")
		require.NoError(t, err)
	}
}
