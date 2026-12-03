package service

import (
	"context"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexcli"
)

type OpenAIHTTPRelayMode uint8

const (
	OpenAIHTTPRelaySub2API OpenAIHTTPRelayMode = iota
	OpenAIHTTPRelayNewAPI
	OpenAIHTTPRelayCodex
)

type openAIHTTPRelayKey struct{}

func OpenAIHTTPRelayFromContext(ctx context.Context) OpenAIHTTPRelayMode {
	mode, _ := ctx.Value(openAIHTTPRelayKey{}).(OpenAIHTTPRelayMode)
	return mode
}

// The handler knows whether the downstream needs immediate deltas. An upstream
// SSE response can still use the CLI when the handler buffers it for the caller.
func markOpenAIHTTPRelay(req *http.Request, account *Account, stream bool) *http.Request {
	if account == nil || account.IsShadow() || req.URL == nil {
		return req
	}
	if req.Method == http.MethodGet && codexcli.NativeEndpoint(req.URL, req.Method) {
		if account.IsOpenAIApiKey() || (account.IsOpenAIOAuth() && !account.IsOpenAIAgentIdentity() &&
			!account.IsOpenAIPersonalAccessToken() && !account.IsChatGPTAccountFedRAMP()) {
			req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
			return req.WithContext(context.WithValue(req.Context(), openAIHTTPRelayKey{}, OpenAIHTTPRelayNewAPI))
		}
	}
	if req.Method != http.MethodPost {
		return req
	}
	mode := OpenAIHTTPRelayNewAPI
	switch {
	case account.IsOpenAIApiKey():
		applyOpenAIProjectProviderHeaders(req.Header, account)
		if codexcli.IsProjectRelayURL(req.URL) {
			if !stream {
				mode = OpenAIHTTPRelayCodex
			}
		} else if !codexcli.NativeEndpoint(req.URL, req.Method) && (account.GetOpenAIUserAgent() != "" || account.IsHeaderOverrideEnabled()) {
			// Custom providers may bind credentials to operator-supplied headers.
			return req
		}
	case account.IsOpenAIOAuth() && !account.IsOpenAIPersonalAccessToken() &&
		!account.IsOpenAIAgentIdentity() && !account.IsChatGPTAccountFedRAMP():
		if !codexcli.NativeEndpoint(req.URL, req.Method) || req.URL.Hostname() != "chatgpt.com" {
			return req
		}
	default:
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), openAIHTTPRelayKey{}, mode))
}

func (s *OpenAIGatewayService) doOpenAIRelayUpstream(req *http.Request, proxyURL string, account *Account, stream bool) (*http.Response, error) {
	return s.doOpenAIUpstream(markOpenAIHTTPRelay(req, account, stream), proxyURL, account)
}

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

// doOpenAIUpstream 只在 OpenAI OAuth 能力绑定已启用时把真实请求交给插件。
// 插件返回标准 http.Response，响应解析、错误映射、SSE 和计费仍由现有核心链处理。
func (s *OpenAIGatewayService) doOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}

// doOpenAIAccountTestUpstream 让 OpenAI OAuth 账号测试与真实转发使用同一插件路径。
// API Key 和未命中插件的账号保持各自原有的 HTTPUpstream 行为。
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	useTLSFallback bool,
) (*http.Response, error) {
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	if useTLSFallback {
		return s.httpUpstream.DoWithTLS(
			request,
			proxyURL,
			account.ID,
			account.Concurrency,
			s.tlsFPProfileService.ResolveTLSProfile(account),
		)
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}
