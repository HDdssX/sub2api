package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type quotaMonitorRepo struct {
	AccountRepository
	current *Account
}

func (r *quotaMonitorRepo) GetByID(context.Context, int64) (*Account, error) { return r.current, nil }
func (r *quotaMonitorRepo) SetSchedulable(_ context.Context, id int64, on bool) error {
	if id != r.current.ID || on == r.current.Schedulable {
		return errors.New("unexpected scheduling change")
	}
	r.current.Schedulable = on
	return nil
}

func TestQuotaMonitorGroup(t *testing.T) {
	now := time.Now()
	n := 0
	m := quotaMonitor{dir: t.TempDir(), send: func(string, string) error { n++; return nil }}
	a := Account{Status: StatusActive, Schedulable: true, Groups: []*Group{{Name: "1"}}, Extra: map[string]any{"codex_5h_used_percent": 50.0}}
	other := a
	other.Groups = []*Group{{Name: "2"}}
	paused := a
	paused.Schedulable = false
	require.NoError(t, m.checkGroup([]Account{a, a}, now))
	require.Zero(t, n)
	for range 2 {
		require.NoError(t, m.checkGroup([]Account{a, paused, other}, now))
	}
	require.Equal(t, 1, n)
	a.Extra["codex_5h_reset_at"] = now.Add(-time.Minute).Format(time.RFC3339)
	require.NoError(t, m.checkGroup([]Account{a}, now))
	require.NoError(t, m.checkGroup(nil, now))
	require.Equal(t, 2, n)
}

func TestQuotaMonitorDubias(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	a := Account{ID: 8, Status: StatusActive, Platform: PlatformOpenAI, Schedulable: true, Extra: map[string]any{}}
	repo := &quotaMonitorRepo{current: &a}
	probes, emails := 0, 0
	result := DubiasTestResult{Decision: "scored", Prediction: "gpt-5.6-luna"}
	m := quotaMonitor{dir: t.TempDir(), repo: repo, probe: func(_ context.Context, id int64, model string) (*DubiasTestResult, error) {
		probes++
		require.Equal(t, "gpt-6.2-sol", model)
		return &result, nil
	}, send: func(_, body string) error {
		emails++
		if emails == 1 {
			return errors.New("offline")
		}
		require.Contains(t, body, result.Prediction)
		return nil
	}}
	check := func(minutes int) error {
		return m.checkDubias(context.Background(), &a, now.Add(time.Duration(minutes)*time.Minute))
	}
	require.NoError(t, check(0))
	require.Zero(t, probes)
	a.Extra[DubiasMonitorSince] = now.Format(time.RFC3339)
	for _, key := range []string{"codex_5h_reset_at", "codex_7d_reset_at"} {
		a.Extra[key] = now.Add(5 * time.Minute).Format(time.RFC3339)
	}
	require.NoError(t, check(4))
	require.Zero(t, probes)
	require.Error(t, check(5))
	require.False(t, a.Schedulable)
	require.NoError(t, check(6))
	require.Equal(t, 2, emails)
	require.NoError(t, check(124))
	require.Equal(t, 1, probes)
	result.Prediction = monitorModel
	require.NoError(t, check(125))
	require.True(t, a.Schedulable)
	require.Equal(t, 3, emails)
	require.Equal(t, 2, probes)
	require.NoError(t, check(130))
	require.Equal(t, 3, probes)
	require.Equal(t, 3, emails)
	a.Extra["codex_7d_reset_at"] = now.Add(132 * time.Minute).Format(time.RFC3339)
	require.NoError(t, check(131))
	result.Decision = "unscorable"
	result.Prediction = "gpt-5.6-luna"
	require.NoError(t, check(132))
	require.True(t, a.Schedulable)
	require.Equal(t, 4, probes)
	a.Extra["codex_5h_reset_at"] = now.Add(134 * time.Minute).Format(time.RFC3339)
	require.NoError(t, check(133))
	result.Decision = "scored"
	result.Prediction = "gpt-6-luna"
	require.NoError(t, check(134))
	require.Equal(t, 5, probes)
	require.True(t, a.Schedulable)
	m.probe = func(context.Context, int64, string) (*DubiasTestResult, error) {
		delete(a.Extra, DubiasMonitorSince)
		return &DubiasTestResult{Decision: "scored", Prediction: "gpt-5.6-luna"}, nil
	}
	require.NoError(t, check(139))
	require.True(t, a.Schedulable)
	require.Equal(t, 3, emails)
}

func TestQuotaMonitorDrift(t *testing.T) {
	var w resetWatch
	require.False(t, w.observe(10000, 9990))
	require.False(t, w.observe(10003, 10000))
	require.True(t, w.observe(10003, 10004))
	require.False(t, w.observe(10007, 10005))
	require.False(t, w.observe(10007, 10008))
	require.False(t, w.observe(28000, 10010))
	require.True(t, w.observe(46000, 28001))
	require.EqualValues(t, 46000, w.Due)
}
