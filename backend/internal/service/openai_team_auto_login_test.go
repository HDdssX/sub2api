//go:build unit

package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

type openaiTeamAutoLoginOAuthStub struct {
	exchangeFn func(ctx context.Context, code, codeVerifier, redirectURI, proxyURL, clientID string) (*openai.TokenResponse, error)
}

func (s *openaiTeamAutoLoginOAuthStub) ExchangeCode(ctx context.Context, code, codeVerifier, redirectURI, proxyURL, clientID string) (*openai.TokenResponse, error) {
	if s.exchangeFn != nil {
		return s.exchangeFn(ctx, code, codeVerifier, redirectURI, proxyURL, clientID)
	}
	return nil, errors.New("not implemented")
}

func (s *openaiTeamAutoLoginOAuthStub) RefreshToken(ctx context.Context, refreshToken, proxyURL string) (*openai.TokenResponse, error) {
	return nil, errors.New("not implemented")
}

func (s *openaiTeamAutoLoginOAuthStub) RefreshTokenWithClientID(ctx context.Context, refreshToken, proxyURL string, clientID string) (*openai.TokenResponse, error) {
	return nil, errors.New("not implemented")
}

func buildOpenAITestIDToken(t *testing.T, email, planType string) string {
	t.Helper()
	claims := map[string]any{
		"email": email,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "account-1",
			"chatgpt_user_id":    "user-1",
			"chatgpt_plan_type":  planType,
		},
	}
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	enc := base64.RawURLEncoding.EncodeToString(payload)
	return "e30." + enc + ".sig"
}

func newTeamAutoLoginTestService(proxy *Proxy, client OpenAIOAuthClient) *OpenAIOAuthService {
	repo := &mockProxyRepoForOAuth{
		getByIDFunc: func(context.Context, int64) (*Proxy, error) {
			if proxy == nil {
				return nil, errors.New("not found")
			}
			return proxy, nil
		},
	}
	return NewOpenAIOAuthService(repo, client)
}

func TestOpenAIOAuthServiceTeamAutoLoginRejectsInvalidInput(t *testing.T) {
	svc := newTeamAutoLoginTestService(&Proxy{ID: 1, Protocol: "http", Host: "127.0.0.1", Port: 8080, Status: StatusActive}, &openaiTeamAutoLoginOAuthStub{})
	defer svc.Stop()

	_, err := svc.TeamAutoLogin(context.Background(), &OpenAITeamAutoLoginInput{Email: "user@example.com"})
	appErr, ok := err.(*infraerrors.ApplicationError)
	require.True(t, ok)
	require.Equal(t, "OPENAI_TEAM_AUTO_LOGIN_INVALID_INPUT", appErr.Reason)

	_, err = svc.TeamAutoLogin(context.Background(), &OpenAITeamAutoLoginInput{
		Email: "user@example.com", Password: "pw", TOTP: "secret",
	})
	appErr, ok = err.(*infraerrors.ApplicationError)
	require.True(t, ok)
	require.Equal(t, "OPENAI_TEAM_AUTO_LOGIN_PROXY_REQUIRED", appErr.Reason)
}

func TestOpenAIOAuthServiceTeamAutoLoginSuccess(t *testing.T) {
	orig := runOpenAITeamBrowserLogin
	origSlots := openAITeamAutoLoginSlots
	openAITeamAutoLoginSlots = make(chan struct{}, 2)
	t.Cleanup(func() {
		runOpenAITeamBrowserLogin = orig
		openAITeamAutoLoginSlots = origSlots
	})

	proxyID := int64(7)
	proxy := &Proxy{
		ID: proxyID, Protocol: "http", Host: "172.24.0.1", Port: 18086,
		Username: "u", Password: "p", Status: StatusActive,
	}
	var gotLogin openai.TeamBrowserLoginRequest
	runOpenAITeamBrowserLogin = func(ctx context.Context, req openai.TeamBrowserLoginRequest) (*openai.TeamBrowserLoginResult, error) {
		gotLogin = req
		parsed, err := url.Parse(req.AuthURL)
		require.NoError(t, err)
		return &openai.TeamBrowserLoginResult{
			Code:  "auth-code",
			State: parsed.Query().Get("state"),
		}, nil
	}

	var gotCode, gotVerifier, gotProxyURL string
	client := &openaiTeamAutoLoginOAuthStub{
		exchangeFn: func(_ context.Context, code, codeVerifier, redirectURI, proxyURL, clientID string) (*openai.TokenResponse, error) {
			gotCode = code
			gotVerifier = codeVerifier
			gotProxyURL = proxyURL
			return &openai.TokenResponse{
				AccessToken:  "access-token",
				RefreshToken: "rt-1",
				IDToken:      buildOpenAITestIDToken(t, "User@Example.com", "team"),
				ExpiresIn:    3600,
			}, nil
		},
	}
	svc := newTeamAutoLoginTestService(proxy, client)
	defer svc.Stop()

	tokenInfo, err := svc.TeamAutoLogin(context.Background(), &OpenAITeamAutoLoginInput{
		Email: "user@example.com", Password: "secret-pass", TOTP: "JBSWY3DPEHPK3PXP", ProxyID: &proxyID,
	})
	require.NoError(t, err)
	require.Equal(t, "User@Example.com", tokenInfo.Email)
	require.Equal(t, "team", tokenInfo.PlanType)
	require.Equal(t, "auth-code", gotCode)
	require.NotEmpty(t, gotVerifier)
	require.Contains(t, gotProxyURL, "172.24.0.1:18086")
	require.Equal(t, "user@example.com", gotLogin.Email)
	require.Equal(t, "secret-pass", gotLogin.Password)
	require.Equal(t, "JBSWY3DPEHPK3PXP", gotLogin.TOTP)
	require.Contains(t, gotLogin.ProxyURL, "172.24.0.1:18086")
	require.True(t, strings.HasPrefix(gotLogin.AuthURL, "https://auth.openai.com/oauth/authorize"))
}

func TestOpenAIOAuthServiceTeamAutoLoginAcceptsPaidPlans(t *testing.T) {
	for _, plan := range []string{"team", "plus", "self_serve_business_prolite", "self_serve_business_usage_based", "pro", "Team"} {
		require.True(t, isSupportedOpenAIAutoLoginPlan(plan), "plan %q should be accepted", plan)
	}
	for _, plan := range []string{"", "free", "unknown", "abnormal"} {
		require.False(t, isSupportedOpenAIAutoLoginPlan(plan), "plan %q should be rejected", plan)
	}
}

func TestOpenAIOAuthServiceTeamAutoLoginRequiresTeamPlan(t *testing.T) {
	orig := runOpenAITeamBrowserLogin
	origSlots := openAITeamAutoLoginSlots
	openAITeamAutoLoginSlots = make(chan struct{}, 2)
	t.Cleanup(func() {
		runOpenAITeamBrowserLogin = orig
		openAITeamAutoLoginSlots = origSlots
	})

	proxyID := int64(7)
	proxy := &Proxy{ID: proxyID, Protocol: "http", Host: "127.0.0.1", Port: 8080, Status: StatusActive}
	runOpenAITeamBrowserLogin = func(ctx context.Context, req openai.TeamBrowserLoginRequest) (*openai.TeamBrowserLoginResult, error) {
		parsed, _ := url.Parse(req.AuthURL)
		return &openai.TeamBrowserLoginResult{Code: "code", State: parsed.Query().Get("state")}, nil
	}
	client := &openaiTeamAutoLoginOAuthStub{
		exchangeFn: func(context.Context, string, string, string, string, string) (*openai.TokenResponse, error) {
			return &openai.TokenResponse{
				AccessToken: "at",
				IDToken:     buildOpenAITestIDToken(t, "user@example.com", "free"),
				ExpiresIn:   3600,
			}, nil
		},
	}
	svc := newTeamAutoLoginTestService(proxy, client)
	defer svc.Stop()

	_, err := svc.TeamAutoLogin(context.Background(), &OpenAITeamAutoLoginInput{
		Email: "user@example.com", Password: "pw", TOTP: "123456", ProxyID: &proxyID,
	})
	appErr, ok := err.(*infraerrors.ApplicationError)
	require.True(t, ok)
	require.Equal(t, "OPENAI_TEAM_WORKSPACE_REQUIRED", appErr.Reason)
}

func TestOpenAIOAuthServiceTeamAutoLoginEmailVerificationRequired(t *testing.T) {
	orig := runOpenAITeamBrowserLogin
	origSlots := openAITeamAutoLoginSlots
	openAITeamAutoLoginSlots = make(chan struct{}, 2)
	t.Cleanup(func() {
		runOpenAITeamBrowserLogin = orig
		openAITeamAutoLoginSlots = origSlots
	})
	proxyID := int64(7)
	proxy := &Proxy{ID: proxyID, Protocol: "http", Host: "127.0.0.1", Port: 8080, Status: StatusActive}
	runOpenAITeamBrowserLogin = func(context.Context, openai.TeamBrowserLoginRequest) (*openai.TeamBrowserLoginResult, error) {
		return nil, openai.ErrTeamEmailVerificationRequired
	}
	svc := newTeamAutoLoginTestService(proxy, &openaiTeamAutoLoginOAuthStub{})
	defer svc.Stop()

	_, err := svc.TeamAutoLogin(context.Background(), &OpenAITeamAutoLoginInput{
		Email: "user@example.com", Password: "pw", TOTP: "123456", ProxyID: &proxyID,
	})
	appErr, ok := err.(*infraerrors.ApplicationError)
	require.True(t, ok)
	require.Equal(t, "OPENAI_TEAM_AUTO_LOGIN_EMAIL_VERIFICATION_REQUIRED", appErr.Reason)
}

func TestOpenAIOAuthServiceTeamAutoLoginWrapsBrowserError(t *testing.T) {
	orig := runOpenAITeamBrowserLogin
	origSlots := openAITeamAutoLoginSlots
	openAITeamAutoLoginSlots = make(chan struct{}, 2)
	t.Cleanup(func() {
		runOpenAITeamBrowserLogin = orig
		openAITeamAutoLoginSlots = origSlots
	})

	proxyID := int64(7)
	proxy := &Proxy{ID: proxyID, Protocol: "http", Host: "127.0.0.1", Port: 8080, Status: StatusActive, ExpiresAt: func() *time.Time {
		future := time.Now().Add(time.Hour)
		return &future
	}()}
	runOpenAITeamBrowserLogin = func(context.Context, openai.TeamBrowserLoginRequest) (*openai.TeamBrowserLoginResult, error) {
		return nil, errors.New("bad 2fa code")
	}
	svc := newTeamAutoLoginTestService(proxy, &openaiTeamAutoLoginOAuthStub{})
	defer svc.Stop()

	_, err := svc.TeamAutoLogin(context.Background(), &OpenAITeamAutoLoginInput{
		Email: "user@example.com", Password: "pw", TOTP: "123456", ProxyID: &proxyID,
	})
	appErr, ok := err.(*infraerrors.ApplicationError)
	require.True(t, ok)
	require.Equal(t, "OPENAI_TEAM_AUTO_LOGIN_FAILED", appErr.Reason)
	require.Equal(t, "bad 2fa code", appErr.Metadata["detail"])
}
