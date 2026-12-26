package service

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/robfig/cron/v3"
	"golang.org/x/sync/errgroup"
)

const monitorModel = "gpt-6.2-sol"

type quotaMonitor struct {
	dir   string
	repo  AccountRepository
	probe func(context.Context, int64, string) (*DubiasTestResult, error)
	send  func(string, string) error
}

func (s *ScheduledTestRunnerService) startQuotaMonitor(c *cron.Cron) {
	const path = "/run/secrets/sub2api-quota.json"
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return
	}
	var cfg struct{ From, Password, To string }
	if err != nil || json.Unmarshal(raw, &cfg) != nil || cfg.From == "" || cfg.Password == "" || cfg.To == "" {
		log.Print("[QuotaMonitor] invalid or unreadable mail config")
		return
	}
	smtp := &SMTPConfig{Host: "smtp.qq.com", Port: 465, UseTLS: true, From: cfg.From, Username: cfg.From, Password: cfg.Password, FromName: "sub2api"}
	m := quotaMonitor{dir: "/app/data/quota-monitor", repo: s.accountTestSvc.accountRepo,
		probe: func(ctx context.Context, id int64, model string) (*DubiasTestResult, error) {
			return s.accountTestSvc.dubiasTest(ctx, id, model, true)
		},
		send: func(subject, body string) error {
			return (&EmailService{}).SendEmailWithConfig(smtp, cfg.To, subject, html.EscapeString(body))
		}}
	if err := os.MkdirAll(m.dir, 0700); err != nil {
		log.Printf("[QuotaMonitor] %v", err)
		return
	}
	job := cron.NewChain(cron.SkipIfStillRunning(cron.DefaultLogger), cron.Recover(cron.DefaultLogger)).Then(cron.FuncJob(m.tick))
	if _, err := c.AddJob("* * * * *", job); err != nil {
		log.Printf("[QuotaMonitor] %v", err)
		return
	}
	log.Print("[QuotaMonitor] enabled")
}

// Single 8081 instance. Keep the observed deadline even when a fresh snapshot rolls over.
type resetWatch struct {
	Due     int64
	Checked int64
}

func (w *resetWatch) observe(reset, now int64) bool {
	if reset > now && reset > w.Checked+600 && (w.Due == 0 || (reset >= w.Due-600 && reset <= w.Due+600)) {
		w.Due = reset
	}
	if w.Due == 0 || w.Due > now {
		return false
	}
	w.Checked, w.Due = w.Due, 0
	if reset > now && reset > w.Checked+600 {
		w.Due = reset
	}
	return true
}

func saveQuotaState(path string, state any) error {
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err = os.WriteFile(path+".tmp", b, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func readQuotaState(path string, state any) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, state)
}

func (m quotaMonitor) tick() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	accounts, err := m.repo.ListByPlatform(ctx, PlatformOpenAI)
	if err != nil {
		log.Printf("[QuotaMonitor] list: %v", err)
		return
	}
	now := time.Now()
	var jobs errgroup.Group
	jobs.SetLimit(4)
	jobs.Go(func() error {
		if err := m.checkGroup(accounts, now); err != nil {
			log.Printf("[QuotaMonitor] group: %v", err)
		}
		return nil
	})
	for i := range accounts {
		a := &accounts[i]
		if a.IsSyntheticUITest() {
			continue
		}
		jobs.Go(func() error {
			if err := m.checkDubias(ctx, a, now); err != nil {
				log.Printf("[QuotaMonitor] account=%d: %v", a.ID, err)
			}
			return nil
		})
	}
	_ = jobs.Wait()
}

func (m quotaMonitor) checkGroup(accounts []Account, now time.Time) error {
	total, count, unknown := 0.0, 0, 0
	for i := range accounts {
		a := &accounts[i]
		if !a.IsSchedulable() || a.IsSyntheticUITest() {
			continue
		}
		for _, g := range a.Groups {
			if g == nil || g.Name != "1" {
				continue
			}
			count++
			reset, known := openAICodexWindowResetAt(a.Extra, "5h")
			used, ok := resolveAccountExtraNumber(a.Extra, "codex_5h_used_percent")
			if known && !reset.After(now) {
				total += 100
			} else if ok && !math.IsNaN(used) && used >= 0 && used <= 100 {
				total += 100 - used
			} else {
				unknown++
			}
			break
		}
	}
	path := filepath.Join(m.dir, "low.json")
	var low bool
	if err := readQuotaState(path, &low); err != nil {
		return err
	}
	if total < 100 && unknown > 0 {
		return fmt.Errorf("missing quota for %d accounts", unknown)
	}
	if low == (total < 100) {
		return nil
	}
	if total < 100 {
		if err := m.send("sub2api 分组 1 五小时剩余额度不足", fmt.Sprintf("%s，分组 1 正常可调度账号 %d 个，五小时剩余额度合计 %.2f%%，低于 100%%。", now.Format(time.RFC3339), count, total)); err != nil {
			return err
		}
	}
	return saveQuotaState(path, total < 100)
}

const DubiasMonitorSince = "dubias_monitor_since"

type dubiasWatch struct {
	Since      string
	Last       int64
	Scheduled  bool
	Five, Week resetWatch
	Pending    []string
}

func (m quotaMonitor) checkDubias(ctx context.Context, a *Account, now time.Time) error {
	path := filepath.Join(m.dir, fmt.Sprintf("dubias-%d.json", a.ID))
	var w dubiasWatch
	if err := readQuotaState(path, &w); err != nil {
		return err
	}
	since := a.GetExtraString(DubiasMonitorSince)
	if since != "" {
		if err := m.runDubias(ctx, a, now, since, path, &w); err != nil {
			return err
		}
	}
	for len(w.Pending) > 0 {
		if err := m.send("sub2api Dubias 调度变更", w.Pending[0]); err != nil {
			return err
		}
		w.Pending = w.Pending[1:]
		if err := saveQuotaState(path, w); err != nil {
			return err
		}
	}
	return nil
}

func (m quotaMonitor) runDubias(ctx context.Context, a *Account, now time.Time, since, path string, w *dubiasWatch) error {
	oldFive, oldWeek := w.Five, w.Week
	five, _ := openAICodexWindowResetAt(a.Extra, "5h")
	week, _ := openAICodexWindowResetAt(a.Extra, "7d")
	changed := w.Since != since || w.Scheduled != a.Schedulable
	if w.Since != since {
		start, err := time.Parse(time.RFC3339Nano, since)
		if err != nil {
			return fmt.Errorf("invalid monitor start")
		}
		*w = dubiasWatch{Since: since, Last: start.Unix(), Scheduled: a.Schedulable, Pending: w.Pending}
		// Include a deadline crossed between enabling and the first cron tick.
		updated, _ := parseTime(a.GetExtraString("codex_usage_updated_at"))
		if five.After(updated) {
			w.Five.observe(five.Unix(), start.Unix())
		}
		if week.After(updated) {
			w.Week.observe(week.Unix(), start.Unix())
		}
	} else if changed {
		w.Last, w.Scheduled = now.Unix(), a.Schedulable
	}

	fiveDue := w.Five.observe(five.Unix(), now.Unix())
	weekDue := w.Week.observe(week.Unix(), now.Unix())
	interval := 2 * time.Hour
	if a.Schedulable {
		interval = 5 * time.Minute
	}
	if !fiveDue && !weekDue && now.Unix()-w.Last < int64(interval/time.Second) {
		if changed || oldFive != w.Five || oldWeek != w.Week {
			return saveQuotaState(path, w)
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Claim before the billed request. Coincident reset and timer events share a probe.
	w.Last = now.Unix()
	if err := saveQuotaState(path, w); err != nil {
		return err
	}
	result, err := m.probe(ctx, a.ID, monitorModel)
	if err != nil || result == nil {
		return fmt.Errorf("Dubias test failed")
	}
	log.Printf("[QuotaMonitor] account=%d decision=%s model=%s", a.ID, result.Decision, result.Prediction)
	if result.Decision != "scored" {
		return nil
	}
	enable := result.Prediction == monitorModel
	if (!enable && result.Prediction != "gpt-5.6-luna") || enable == a.Schedulable {
		return nil
	}
	// A probe can take minutes. Respect changes made during the request.
	current, err := m.repo.GetByID(ctx, a.ID)
	if err != nil {
		return err
	}
	if !current.IsActive() || !current.IsOpenAI() || current.GetExtraString(DubiasMonitorSince) != since || current.Schedulable == enable {
		return nil
	}
	if err := m.repo.SetSchedulable(ctx, a.ID, enable); err != nil {
		return err
	}
	action := "关闭"
	if enable {
		action = "开启"
	}
	w.Scheduled = enable
	w.Pending = append(w.Pending, fmt.Sprintf("账号 %s（ID %d），%s 发起 Dubias 检测，请求 %s，识别为 %s，已%s调度。", current.Name, a.ID, now.Format(time.RFC3339), monitorModel, result.Prediction, action))
	return saveQuotaState(path, w)
}
