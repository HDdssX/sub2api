//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCountTokensVertexServiceAccountReturnsNotFoundWithoutUpstream(t *testing.T) {
	h := newDrainMessagesHarnessWith(t, drainHarnessOptions{account: &service.Account{
		ID: 41601, Name: "vertex", Platform: service.PlatformAnthropic,
		Type: service.AccountTypeServiceAccount, Status: service.StatusActive, Schedulable: true,
		Concurrency: 1, AccountGroups: []service.AccountGroup{{AccountID: 41601, GroupID: 9700}},
		Credentials: map[string]any{"project_id": "vertex-proj", "location": "us-east5"},
	}})
	close(h.upstream.release)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := `{"model":"claude-sonnet-4.5","messages":[{"role":"user","content":"test"}]}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), h.apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: h.apiKey.UserID, Concurrency: 5})
	h.handler.CountTokens(c)

	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Equal(t, "error", gjson.GetBytes(rec.Body.Bytes(), "type").String(), rec.Body.String())
	require.Equal(t, "not_found_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String(), rec.Body.String())
	require.Contains(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), "count_tokens")
	require.Zero(t, h.upstream.calls.Load())
	require.Empty(t, h.usageRepo.snapshot())
}
