package admin

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestDubiasMonitorToggle(t *testing.T) {
	s := &stubAdminService{getAccountResult: &service.Account{ID: 1, Platform: service.PlatformOpenAI}}
	h := AccountHandler{adminService: s}
	r := gin.New()
	r.POST("/:id/dubias-monitor", h.SetDubiasMonitor)
	post := func(body string, status int) string {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/1/dubias-monitor", strings.NewReader(body))
		r.ServeHTTP(w, req)
		require.Equal(t, status, w.Code)
		return w.Body.String()
	}
	post("{}", 400)
	require.NotContains(t, post(`{"enabled":true}`, 200), `"since":""`)
	require.Contains(t, post(`{"enabled":false}`, 200), `"since":""`)
	s.getAccountResult.Platform = service.PlatformAnthropic
	post(`{"enabled":true}`, 400)
	require.Equal(t, 2, s.updateAccountExtraCalls)
}
