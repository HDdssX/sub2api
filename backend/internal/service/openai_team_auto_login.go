package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// OpenAITeamAutoLoginInput carries the credentials for the Team auto-login flow.
type OpenAITeamAutoLoginInput struct {
	Email     string
	Password  string
	TOTP      string
	EmailCode string
	ProxyID   *int64
}

// runOpenAITeamBrowserLogin is replaceable in tests.
var runOpenAITeamBrowserLogin = openai.RunTeamBrowserLogin

// Limit concurrent Chromium sessions to keep memory bounded on small hosts.
var openAITeamAutoLoginSlots = make(chan struct{}, 2)

// TeamAutoLogin logs into OpenAI with email/password/2FA in a headless browser
// using the selected proxy, selects the Team workspace, and exchanges the
// resulting OAuth code for tokens.
func (s *OpenAIOAuthService) TeamAutoLogin(ctx context.Context, input *OpenAITeamAutoLoginInput) (*OpenAITokenInfo, error) {
	if input == nil ||
		strings.TrimSpace(input.Email) == "" ||
		strings.TrimSpace(input.Password) == "" ||
		strings.TrimSpace(input.TOTP) == "" {
		return nil, infraerrors.New(
			http.StatusBadRequest,
			"OPENAI_TEAM_AUTO_LOGIN_INVALID_INPUT",
			"请输入 邮箱----密码----2fa 格式的账号信息",
		)
	}
	if input.ProxyID == nil {
		return nil, infraerrors.New(
			http.StatusBadRequest,
			"OPENAI_TEAM_AUTO_LOGIN_PROXY_REQUIRED",
			"请先选择可用的代理",
		)
	}
	if s.proxyRepo == nil {
		return nil, infraerrors.New(
			http.StatusBadRequest,
			"OPENAI_TEAM_AUTO_LOGIN_PROXY_REQUIRED",
			"请先选择可用的代理",
		)
	}
	proxy, err := s.proxyRepo.GetByID(ctx, *input.ProxyID)
	if err != nil || proxy == nil {
		return nil, infraerrors.New(
			http.StatusBadRequest,
			"OPENAI_TEAM_AUTO_LOGIN_PROXY_NOT_FOUND",
			"所选代理不存在",
		)
	}
	if !proxy.IsActive() || proxy.IsExpired(time.Now()) {
		return nil, infraerrors.New(
			http.StatusBadRequest,
			"OPENAI_TEAM_AUTO_LOGIN_PROXY_UNAVAILABLE",
			"所选代理不可用",
		)
	}
	proxyURL := strings.TrimSpace(proxy.URL())
	if proxyURL == "" {
		return nil, infraerrors.New(
			http.StatusBadRequest,
			"OPENAI_TEAM_AUTO_LOGIN_PROXY_REQUIRED",
			"请先选择可用的代理",
		)
	}

	select {
	case openAITeamAutoLoginSlots <- struct{}{}:
		defer func() { <-openAITeamAutoLoginSlots }()
	case <-ctx.Done():
		return nil, infraerrors.New(
			http.StatusRequestTimeout,
			"OPENAI_TEAM_AUTO_LOGIN_CANCELLED",
			"自动登录已取消",
		)
	}

	// Reuse the normal OAuth session generation so token exchange validates the
	// same PKCE/state pair as the manual flow.
	authResult, err := s.GenerateAuthURL(ctx, input.ProxyID, "", openai.OAuthPlatformOpenAI)
	if err != nil {
		return nil, err
	}

	loginCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	loginResult, err := runOpenAITeamBrowserLogin(loginCtx, openai.TeamBrowserLoginRequest{
		AuthURL:     authResult.AuthURL,
		RedirectURI: openai.DefaultRedirectURI,
		ProxyURL:    proxyURL,
		Email:       strings.TrimSpace(input.Email),
		Password:    input.Password,
		TOTP:        strings.TrimSpace(input.TOTP),
		EmailCode:   strings.TrimSpace(input.EmailCode),
	})
	if err != nil {
		s.sessionStore.Delete(authResult.SessionID)
		if errors.Is(err, openai.ErrTeamEmailVerificationRequired) {
			return nil, infraerrors.New(
				http.StatusBadGateway,
				"OPENAI_TEAM_AUTO_LOGIN_EMAIL_VERIFICATION_REQUIRED",
				"该账号登录需要邮箱验证码，请查收邮箱验证码后按 邮箱----密码----2fa----邮箱验证码 重试",
			)
		}
		return nil, infraerrors.Newf(
			http.StatusBadGateway,
			"OPENAI_TEAM_AUTO_LOGIN_FAILED",
			"OpenAI 自动登录失败：%v",
			err,
		).WithMetadata(map[string]string{"detail": err.Error()}).WithCause(err)
	}

	tokenInfo, err := s.ExchangeCode(loginCtx, &OpenAIExchangeCodeInput{
		SessionID:   authResult.SessionID,
		Code:        loginResult.Code,
		State:       loginResult.State,
		RedirectURI: openai.DefaultRedirectURI,
		ProxyID:     input.ProxyID,
	})
	if err != nil {
		s.sessionStore.Delete(authResult.SessionID)
		return nil, err
	}

	tokenEmail := strings.TrimSpace(tokenInfo.Email)
	if tokenEmail == "" || !strings.EqualFold(tokenEmail, strings.TrimSpace(input.Email)) {
		return nil, infraerrors.New(
			http.StatusBadGateway,
			"OPENAI_TEAM_AUTO_LOGIN_EMAIL_MISMATCH",
			"登录返回的账号邮箱与输入不一致",
		)
	}
	if !isSupportedOpenAIAutoLoginPlan(tokenInfo.PlanType) {
		return nil, infraerrors.New(
			http.StatusBadGateway,
			"OPENAI_TEAM_WORKSPACE_REQUIRED",
			"该账号没有可用的 Team / Team Premium / Plus 订阅",
		)
	}

	return tokenInfo, nil
}

// isSupportedOpenAIAutoLoginPlan accepts paid ChatGPT subscription tiers
// (Team, Team Premium/Business Premium, Plus, Pro, Enterprise, etc.) and
// rejects free/unknown/abnormal accounts.
func isSupportedOpenAIAutoLoginPlan(planType string) bool {
	switch strings.ToLower(strings.TrimSpace(planType)) {
	case "", "free", "unknown", "abnormal":
		return false
	default:
		return true
	}
}
