package service

import (
	"bytes"
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func oauthInputMetadataHistory(items, textBytes, metadataEvery int) []byte {
	var body strings.Builder
	_, _ = body.WriteString(`{"model":"gpt-5.5","opaque":9007199254740993,"input":[`)
	text := strings.Repeat("x", textBytes)
	for i := 0; i < items; i++ {
		if i > 0 {
			_ = body.WriteByte(',')
		}
		_, _ = body.WriteString(`{"role":"user","content":"`)
		_, _ = body.WriteString(text)
		_ = body.WriteByte('"')
		if metadataEvery > 0 && i%metadataEvery == 0 {
			_, _ = body.WriteString(`,"internal_chat_message_metadata_passthrough":{"content_item_kinds":["text"],"content_token_count":12}`)
		}
		_ = body.WriteByte('}')
	}
	_, _ = body.WriteString(`],"tail":{"keep":true}}`)
	return []byte(body.String())
}

func TestOAuthInputInternalMetadataLargeHistory(t *testing.T) {
	for _, fixture := range []struct {
		name          string
		metadataEvery int
	}{
		{name: "all", metadataEvery: 1},
		{name: "sparse", metadataEvery: 32},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			body := oauthInputMetadataHistory(128, 16<<10, fixture.metadataEvery)
			original := bytes.Clone(body)
			out, changed, err := normalizeOpenAIOAuthResponsesCompatibilityBody(body)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, original, body, "normalization must not mutate caller-owned history")
			require.True(t, gjson.ValidBytes(out))
			require.Equal(t, int64(128), gjson.GetBytes(out, "input.#").Int())
			require.NotContains(t, string(out), "content_token_count")
			require.Equal(t, "9007199254740993", gjson.GetBytes(out, "opaque").Raw)
			require.True(t, gjson.GetBytes(out, "tail.keep").Bool())
			text := strings.Repeat("x", 16<<10)
			for i, item := range gjson.GetBytes(out, "input").Array() {
				kinds := item.Get("internal_chat_message_metadata_passthrough.content_item_kinds")
				if i%fixture.metadataEvery == 0 {
					require.Equal(t, `["text"]`, kinds.Raw)
				} else {
					require.False(t, kinds.Exists())
				}
				require.Equal(t, "user", item.Get("role").String())
				require.Equal(t, text, item.Get("content").String())
			}
		})
	}
}

func TestOAuthInputInternalMetadataPreservesRawContent(t *testing.T) {
	const body = ` {"opaque":9007199254740993,"inpu\u0074":[null,42,"keep",{"type":"function_call_output","call_id":"call_keep","output":[{"type":"input_image","image_url":"https://example.com/image.png","internal_chat_message_metadata_passthrough":{"keep":true}}],"internal_chat_message_metadata_passthrou\u0067h":null},{"role":"user","content":"internal_chat_message_metadata_passthrough"}],"tail" : "unchanged" } `
	out, changed, err := normalizeOpenAIOAuthResponsesCompatibilityBody([]byte(body))
	require.NoError(t, err)
	require.True(t, changed)
	require.True(t, bytes.HasPrefix(out, []byte(` {"opaque":9007199254740993,"inpu\u0074":`)))
	require.True(t, bytes.HasSuffix(out, []byte(`,"tail" : "unchanged" } `)))
	require.Equal(t, `[null,42,"keep",{"type":"function_call_output","call_id":"call_keep","output":[{"type":"input_image","image_url":"https://example.com/image.png","internal_chat_message_metadata_passthrough":{"keep":true}}]},{"role":"user","content":"internal_chat_message_metadata_passthrough"}]`, gjson.GetBytes(out, "input").Raw)
}

func TestOAuthInputInternalMetadataUnchangedHistory(t *testing.T) {
	body := oauthInputMetadataHistory(128, 16<<10, 0)
	original := bytes.Clone(body)
	out, changed, err := normalizeOpenAIOAuthResponsesCompatibilityBody(body)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, original, out)
	require.Same(t, &body[0], &out[0], "unchanged history should retain the caller's buffer")
}

func BenchmarkOAuthInputInternalMetadataHistory(b *testing.B) {
	for _, fixture := range []struct {
		name          string
		items         int
		metadataEvery int
	}{
		{name: "1_item", items: 1, metadataEvery: 1},
		{name: "32_items", items: 32, metadataEvery: 1},
		{name: "128_items", items: 128, metadataEvery: 1},
		{name: "128_items_sparse", items: 128, metadataEvery: 32},
		{name: "128_items_unchanged", items: 128},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			body := oauthInputMetadataHistory(fixture.items, 16<<10, fixture.metadataEvery)
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, changed, err := normalizeOpenAIOAuthResponsesCompatibilityBody(body)
				if err != nil || changed != (fixture.metadataEvery > 0) {
					b.Fatalf("changed=%v err=%v", changed, err)
				}
				runtime.KeepAlive(out)
			}
		})
	}
}

func TestOAuthInputInternalMetadata(t *testing.T) {
	const field = "internal_chat_message_metadata_passthrough"
	const body = `{
		"model":"gpt-5.5",
		"input":[
			{"role":"user","content":[{"type":"input_text","text":"hello","internal_chat_message_metadata_passthrough":{"keep":true}}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["text"]}},
			{"type":"function_call","call_id":"fc_123","name":"echo","arguments":"{\"internal_chat_message_metadata_passthrough\":true}","internal_chat_message_metadata_passthrough":null},
			{"type":"function_call_output","call_id":"fc_123","output":"result","internal_chat_message_metadata_passthrough":{"turn_id":"turn-first","create_time":1796306593.0835443}},
			{"role":"user","content":"next","internal_chat_message_metadata_passthrough":{"turn_id":"turn-second","content_item_kinds":["text"],"content_item_metadata":[{"provenance":{"type":"user"}}],"create_time":1796306594.000000001,"content_token_count":4}},
			{"role":"user","content":"unstamped"}
		],
		"internal_chat_message_metadata_passthrough":{"keep":true}
	}`
	tests := []struct {
		name      string
		normalize func([]byte) ([]byte, bool, error)
		strip     bool
	}{
		{"transformed OAuth", func(b []byte) ([]byte, bool, error) {
			var req map[string]any
			if err := decodeOpenAIJSONUseNumber(b, &req); err != nil {
				return nil, false, err
			}
			result := applyCodexOAuthTransform(req, false, false)
			out, err := json.Marshal(req)
			return out, result.Modified, err
		}, true},
		{"OAuth passthrough", func(b []byte) ([]byte, bool, error) { return normalizeOpenAIPassthroughOAuthBody(b, false) }, true},
		{"OAuth compact", func(b []byte) ([]byte, bool, error) { return normalizeOpenAIPassthroughOAuthBody(b, true) }, true},
		{"OAuth websocket", func(b []byte) ([]byte, bool, error) {
			return normalizeOpenAIResponsesWebSocketCompatibilityBody(b, &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, false)
		}, true},
		{"API key websocket", func(b []byte) ([]byte, bool, error) {
			return normalizeOpenAIResponsesWebSocketCompatibilityBody(b, &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, false)
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := tt.normalize([]byte(body))
			require.NoError(t, err)
			require.Equal(t, `["text"]`, gjson.GetBytes(out, "input.0."+field+".content_item_kinds").Raw)
			require.Equal(t, !tt.strip, gjson.GetBytes(out, "input.1."+field).Exists())
			require.Equal(t, "hello", gjson.GetBytes(out, "input.0.content.0.text").String())
			require.True(t, gjson.GetBytes(out, "input.0.content.0."+field+".keep").Bool())
			require.True(t, gjson.GetBytes(out, field+".keep").Bool())
			require.Equal(t, `{"internal_chat_message_metadata_passthrough":true}`, gjson.GetBytes(out, "input.1.arguments").String())
			require.Equal(t, "fc_123", gjson.GetBytes(out, "input.1.call_id").String())
			require.Equal(t, "result", gjson.GetBytes(out, "input.2.output").String())
			require.Equal(t, "turn-first", gjson.GetBytes(out, "input.2."+field+".turn_id").Str)
			require.Equal(t, "1796306593.0835443", gjson.GetBytes(out, "input.2."+field+".create_time").Raw)
			require.Equal(t, "turn-second", gjson.GetBytes(out, "input.3."+field+".turn_id").Str)
			require.Equal(t, "1796306594.000000001", gjson.GetBytes(out, "input.3."+field+".create_time").Raw)
			require.Equal(t, `["text"]`, gjson.GetBytes(out, "input.3."+field+".content_item_kinds").Raw)
			require.Equal(t, "user", gjson.GetBytes(out, "input.3."+field+".content_item_metadata.0.provenance.type").Str)
			require.Equal(t, !tt.strip, gjson.GetBytes(out, "input.3."+field+".content_token_count").Exists())
			require.False(t, gjson.GetBytes(out, "input.4."+field).Exists())
		})
	}
}

func TestOAuthInputInternalMetadataCompatibility(t *testing.T) {
	for _, body := range []string{
		`{"input":"hello"}`,
		`{"input":{"internal_chat_message_metadata_passthrough":true}}`,
		`{"input":[null,"hello",{"role":"user","content":"hello"}]}`,
		`{"input":[{"content":{"internal_chat_message_metadata_passthrough":true}}]}`,
		`{"input":[{"type":"function_call","internal_chat_message_metadata_passthrough":{"turn_id":"original"}}]}`,
		` {"input":[{"type":"function_call_output","internal_chat_message_metadata_passthrough" : {"create_time":1.796306593083544300e9}}]} `,
		`{"input":[{"role":"user","internal_chat_message_metadata_passthrough":{"content_item_kinds":[],"content_item_metadata":[]}}]}`,
	} {
		t.Run(body, func(t *testing.T) {
			out, changed, err := normalizeOpenAIOAuthResponsesCompatibilityBody([]byte(body))
			require.NoError(t, err)
			require.False(t, changed)
			require.Equal(t, body, string(out))
			var req map[string]any
			require.NoError(t, json.Unmarshal([]byte(body), &req))
			require.False(t, normalizeOpenAIOAuthResponsesCompatibilityFields(req))
		})
	}
	// Legacy prompt aliases and later-turn payloads use the same boundary.
	body := []byte(`{"prompt":[
		{"role":"user","content":"hello","internal_chat_message_metadata_passthrough":{}},
		{"type":"function_call_output","call_id":"call_old","output":"done","internal_chat_message_metadata_passthrough":{"create_time":"invalid","turn_id":"turn-old","content_item_kinds":[42],"content_item_metadata":["bad"]}}
	],"previous_response_id":"resp_123"}`)
	out, changed, err := normalizeOpenAIOAuthResponsesCompatibilityBody(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(out, "input.0.internal_chat_message_metadata_passthrough").Exists())
	require.JSONEq(t, `{"turn_id":"turn-old"}`, gjson.GetBytes(out, "input.1.internal_chat_message_metadata_passthrough").Raw)
	require.Equal(t, "resp_123", gjson.GetBytes(out, "previous_response_id").String())
	var req map[string]any
	require.NoError(t, json.Unmarshal(body, &req))
	require.True(t, normalizeOpenAIOAuthResponsesCompatibilityFields(req))
	encoded, err := json.Marshal(req)
	require.NoError(t, err)
	require.JSONEq(t, string(out), string(encoded))
}

func TestOAuthSharedAccountKeepsHistoryAndIsolatesSessions(t *testing.T) {
	const history = `[ { "type":"message", "role":"user", "content":[{"type":"input_text","text":"hello"}], "internal_chat_message_metadata_passthrough":{"turn_id":"t1","content_item_kinds":["text"]} } ]`
	body := []byte(`{"stream":true,"store":false,"model":"gpt-5.5","instructions":"test","input" : ` + history + `,"prompt_cache_key":"session-a","client_metadata":{"session_id":"session-a"}}`)
	upstream := &httpUpstreamRecorder{}
	gateway := newOpenAIRejectedFieldTestService(upstream)
	account := newOpenAIOAuthNamespaceTestAccount()
	account.Credentials["chatgpt_account_id"] = "test-account"
	var sessions []string
	for _, keyID := range []int64{101, 202} {
		upstream.resp = newOpenAIRejectedFieldTestResponse(http.StatusOK, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n")
		upstream.resp.Header.Set("Content-Type", "text/event-stream")
		c := newOpenAIRejectedFieldTestContext(body)
		c.Set("api_key", &APIKey{ID: keyID})
		_, err := gateway.Forward(t.Context(), c, account, body)
		require.NoError(t, err)
		require.Equal(t, "Bearer "+account.GetOpenAIAccessToken(), upstream.lastReq.Header.Get("Authorization"))
		require.Equal(t, "test-account", upstream.lastReq.Header.Get("ChatGPT-Account-Id"))
		require.Equal(t, history, gjson.GetBytes(upstream.lastBody, "input").Raw)
		scoped := gjson.GetBytes(upstream.lastBody, "client_metadata.session_id").Str
		require.NotEmpty(t, scoped)
		require.Equal(t, scoped, gjson.GetBytes(upstream.lastBody, "prompt_cache_key").Str)
		sessions = append(sessions, scoped)
	}
	require.Len(t, upstream.requests, 2)
	require.NotEqual(t, sessions[0], sessions[1])
	for _, field := range []string{"User-Agent", "Originator"} {
		require.NotEmpty(t, upstream.requests[0].Header.Get(field))
		require.Equal(t, upstream.requests[0].Header.Get(field), upstream.requests[1].Header.Get(field))
	}
}
