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
	stops int
}

func (r *quotaMonitorRepo) SetSchedulable(_ context.Context, id int64, on bool) error {
	if on || id != 8 {
		return errors.New("unexpected scheduling change")
	}
	r.stops++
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

func TestQuotaMonitorReset(t *testing.T) {
	for _, tc := range []struct {
		decision, model string
		stop            bool
	}{
		{"scored", "gpt-5.6-luna", true}, {"scored", monitorModel, false}, {"unscorable", "gpt-5.6-luna", false}, {"scored", "gpt-6-luna", false}, {"", "", false},
	} {
		now := time.Now().Truncate(time.Second)
		a := Account{ID: 8, Extra: map[string]any{"codex_5h_reset_at": now.Add(time.Minute).Format(time.RFC3339)}}
		repo := &quotaMonitorRepo{}
		probes, emails := 0, 0
		m := quotaMonitor{dir: t.TempDir(), repo: repo, probe: func(_ context.Context, id int64, model string) (*DubiasTestResult, error) {
			probes++
			require.Equal(t, "gpt-6.2-sol", model)
			if tc.decision == "" {
				return nil, context.DeadlineExceeded
			}
			return &DubiasTestResult{Decision: tc.decision, Prediction: tc.model}, nil
		}, send: func(_, body string) error {
			emails++
			require.Contains(t, body, "gpt-5.6-luna")
			require.Equal(t, 1, repo.stops)
			if emails == 1 {
				return errors.New("offline")
			}
			return nil
		}}
		check := func(offset time.Duration) error { return m.checkReset(context.Background(), &a, now.Add(offset)) }
		require.NoError(t, check(0))
		require.Zero(t, probes)
		a.Extra["codex_5h_reset_at"] = now.Add(5 * time.Hour).Format(time.RFC3339)
		err := check(time.Minute)
		if tc.stop || tc.decision == "" {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		require.NoError(t, check(2*time.Minute))
		require.NoError(t, check(3*time.Minute))
		require.Equal(t, 1, probes)
		if tc.stop {
			require.Equal(t, 2, emails)
			require.Equal(t, 1, repo.stops)
		} else {
			require.Zero(t, emails)
			require.Zero(t, repo.stops)
		}
	}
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
