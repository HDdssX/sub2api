package service

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexcli"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The 0.173 Responses client preserves declaration IDs and returns the
// upstream's call_id when submitting tool output. Legacy clients continue
// to use the gateway's ID compatibility rules.
func codexPreservesWireItemIDs(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	ua := c.Request.UserAgent()
	version, ok := openai.ParseCodexEngineVersion(ua)
	return ok && openai.IsCodexOfficialClientRequestStrict(ua) && CompareVersions(version, "0.173.0") >= 0
}

// OpenAI's built-in provider adds its build version on top of the default
// client headers. Use the actual CLI's values when it supplied the request.
// Explicit provider configuration has the last word, including an omitted
// header whose configured template couldn't be expanded.
func applyOpenAIProjectProviderHeaders(h http.Header, account *Account) {
	if account == nil || !account.IsOpenAIApiKey() || !isOfficialOpenAIModelsBaseURL(account.GetOpenAIBaseURL()) {
		return
	}
	identity := resolveCodexOutboundIdentity("")
	if origin, _, ok := openai.PairCodexClientIdentity(h.Get("User-Agent")); ok {
		if version := NormalizeCodexClientVersion(openai.CodexUserAgentVersion(h.Get("User-Agent"))); version != "" {
			identity = codexOutboundIdentity{userAgent: h.Get("User-Agent"), originator: origin, version: version}
		}
	}
	overrides := account.GetHeaderOverrides()
	if _, explicit := overrides["user-agent"]; !explicit {
		if custom := account.GetOpenAIUserAgent(); custom != "" {
			h.Set("User-Agent", custom)
		} else {
			h.Set("User-Agent", identity.userAgent)
		}
	}
	if _, explicit := overrides["originator"]; !explicit {
		h.Set("Originator", identity.originator)
	}
	if _, explicit := overrides["version"]; !explicit {
		h.Set("Version", identity.version)
	}
}

// The models manager sends major.minor.patch for content negotiation even
// when the full provider build version includes a prerelease suffix.
func codexCatalogClientVersion(version string) string {
	release, _, _ := strings.Cut(version, "-")
	return release
}

// The native Responses client reads SSE even when its consumer wants only
// the completed response. The caller's stream flag still selects the gateway's
// downstream writer. Background jobs and unary operations have separate
// response contracts.
func newOpenAIResponsesHTTPRequest(ctx context.Context, account *Account, target string, body []byte) (*http.Request, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	publicTurn := account != nil && account.IsOpenAIApiKey() && u.Path == "/v1/responses" &&
		codexcli.NativeEndpoint(u, http.MethodPost) && !gjson.GetBytes(body, "background").Bool()
	if publicTurn && gjson.GetBytes(body, "stream").Type != gjson.True {
		var err error
		body, err = sjson.SetBytes(body, "stream", true)
		if err != nil {
			return nil, err
		}
	}
	if publicTurn && !gjson.GetBytes(body, "store").Exists() {
		var err error
		body, err = sjson.SetBytes(body, "store", false)
		if err != nil {
			return nil, err
		}
	}
	if publicTurn && !gjson.GetBytes(body, "store").Bool() && !gjson.GetBytes(body, "include").Exists() {
		body, err = sjson.SetBytes(body, "include", []string{"reasoning.encrypted_content"})
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if publicTurn {
		req.Header.Set("Accept", "text/event-stream")
	}
	return req, nil
}
