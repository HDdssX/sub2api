package openai

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
	"github.com/pquerna/otp/totp"
	"golang.org/x/net/proxy"
)

const (
	teamBrowserLoginTimeout = 2 * time.Minute
	teamBrowserLoginUA      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
)

// ErrTeamEmailVerificationRequired is returned when OpenAI requires an email
// verification code in addition to the authenticator 2FA code.
var ErrTeamEmailVerificationRequired = errors.New("OpenAI 登录需要邮箱验证码")

// TeamBrowserLoginRequest describes one OpenAI email/password/2FA browser login.
type TeamBrowserLoginRequest struct {
	AuthURL     string
	RedirectURI string
	ProxyURL    string
	Email       string
	Password    string
	TOTP        string
	EmailCode   string
}

// TeamBrowserLoginResult is the OAuth callback captured after browser login.
type TeamBrowserLoginResult struct {
	CallbackURL string
	Code        string
	State       string
}

// RunTeamBrowserLogin drives a headless Chromium through OpenAI's login flow
// and returns the OAuth authorization code from the callback URL.
func RunTeamBrowserLogin(ctx context.Context, req TeamBrowserLoginRequest) (*TeamBrowserLoginResult, error) {
	email := strings.TrimSpace(req.Email)
	totpInput := strings.TrimSpace(req.TOTP)
	if email == "" || req.Password == "" || totpInput == "" {
		return nil, errors.New("邮箱、密码和 2FA 不能为空")
	}
	if strings.TrimSpace(req.AuthURL) == "" {
		return nil, errors.New("缺少 OpenAI 授权链接")
	}
	// Validate the 2FA input before launching the browser.
	if _, err := resolveTeamTOTP(totpInput); err != nil {
		return nil, err
	}
	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" {
		redirectURI = DefaultRedirectURI
	}
	callbackPrefix := redirectURI
	if i := strings.Index(callbackPrefix, "?"); i >= 0 {
		callbackPrefix = callbackPrefix[:i]
	}

	chromePath, err := findChromiumBinary()
	if err != nil {
		return nil, err
	}

	var relay *localProxyRelay
	if strings.TrimSpace(req.ProxyURL) != "" {
		relay, err = startLocalProxyRelay(req.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("初始化登录代理失败: %w", err)
		}
		defer relay.Close()
	}

	allocOpts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	allocOpts = append(allocOpts,
		chromedp.ExecPath(chromePath),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-setuid-sandbox", true),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("lang", "en-US"),
		chromedp.UserAgent(teamBrowserLoginUA),
		chromedp.WindowSize(1366, 900),
	)
	if relay != nil {
		allocOpts = append(allocOpts, chromedp.Flag("proxy-server", relay.URL()))
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, allocOpts...)
	defer cancelAlloc()

	targetCtx, cancelTarget := chromedp.NewContext(allocCtx,
		chromedp.WithLogf(func(string, ...any) {}),
		chromedp.WithErrorf(func(string, ...any) {}),
	)
	defer cancelTarget()

	runCtx, cancelRun := context.WithTimeout(targetCtx, teamBrowserLoginTimeout)
	defer cancelRun()

	callbackCh := make(chan string, 1)
	var callbackMu sync.Mutex
	var callbackURL string

	chromedp.ListenTarget(runCtx, func(ev any) {
		e, ok := ev.(*network.EventRequestWillBeSent)
		if !ok || e.Request == nil {
			return
		}
		u := e.Request.URL
		if !strings.HasPrefix(u, callbackPrefix) {
			return
		}
		callbackMu.Lock()
		if callbackURL == "" {
			callbackURL = u
			select {
			case callbackCh <- u:
			default:
			}
		}
		callbackMu.Unlock()
	})

	if err := chromedp.Run(runCtx,
		chromedp.ActionFunc(func(ctx context.Context) error {
			return network.Enable().Do(ctx)
		}),
		chromedp.Navigate(req.AuthURL),
	); err != nil {
		return nil, fmt.Errorf("打开 OpenAI 登录页失败: %w", err)
	}

	emailSel := `input[type="email"], input[autocomplete="email"], input[name="email"]`
	passwordSel := `input[type="password"]`
	mfaSel := `input[name="code"], input[autocomplete="one-time-code"]`
	workspaceSel := `input[name="workspace_id"]`

	// Wait for either the email login page or a consent/workspace page.
	if ok, err := waitOnPage(runCtx, 75*time.Second, emailSel, workspaceSel); err != nil || !ok {
		return nil, pageFlowError(runCtx, "加载登录页超时", err)
	}

	emailVisible, _ := isElementVisible(runCtx, emailSel)
	if emailVisible {
		if err := setInputValue(runCtx, emailSel, email); err != nil {
			return nil, pageFlowError(runCtx, "填写邮箱失败", err)
		}
		if err := clickContinue(runCtx); err != nil {
			return nil, pageFlowError(runCtx, "提交邮箱失败", err)
		}
		// Password page is normally next.
		if ok, err := waitOnPage(runCtx, 25*time.Second, passwordSel, workspaceSel); err != nil || !ok {
			return nil, pageFlowError(runCtx, "等待密码输入页超时", err)
		}
		passwordVisible, _ := isElementVisible(runCtx, passwordSel)
		if passwordVisible {
			if err := setInputValue(runCtx, passwordSel, req.Password); err != nil {
				return nil, pageFlowError(runCtx, "填写密码失败", err)
			}
			if err := clickContinue(runCtx); err != nil {
				return nil, pageFlowError(runCtx, "提交密码失败", err)
			}
		}
	}

	// After password, handle verification challenges (2FA TOTP and/or email
	// verification code) until the workspace consent page or callback appears.
	totpUsed := false
	emailCodeUsed := false
	var cb string
	for step := 0; step < 4; step++ {
		hasCode, gotCB, err := waitMFAOrWorkspaceOrCallback(runCtx, 30*time.Second, mfaSel, workspaceSel, callbackCh)
		if err != nil {
			return nil, pageFlowError(runCtx, "等待验证页超时", err)
		}
		if gotCB != "" {
			return parseTeamCallback(gotCB)
		}
		if !hasCode {
			break // workspace consent page
		}
		mfaVisible, _ := isElementVisible(runCtx, mfaSel)
		if !mfaVisible {
			continue
		}
		if isTeamEmailVerificationPage(runCtx) {
			emailCode := strings.TrimSpace(req.EmailCode)
			if emailCode == "" {
				return nil, ErrTeamEmailVerificationRequired
			}
			if emailCodeUsed {
				return nil, pageFlowError(runCtx, "邮箱验证码无效或已过期", nil)
			}
			if err := setInputValue(runCtx, mfaSel, emailCode); err != nil {
				return nil, pageFlowError(runCtx, "填写邮箱验证码失败", err)
			}
			oldURL := currentPageURL(runCtx)
			if err := clickContinue(runCtx); err != nil {
				return nil, pageFlowError(runCtx, "提交邮箱验证码失败", err)
			}
			emailCodeUsed = true
			if _, gotCB, err := waitAfterChallengeSubmit(runCtx, oldURL, 30*time.Second, workspaceSel, callbackCh); err != nil {
				return nil, pageFlowError(runCtx, "邮箱验证码校验未通过", err)
			} else if gotCB != "" {
				return parseTeamCallback(gotCB)
			}
			continue
		}
		if totpUsed {
			return nil, pageFlowError(runCtx, "两步验证未通过", nil)
		}
		code, err := resolveTeamTOTP(totpInput)
		if err != nil {
			return nil, err
		}
		if err := setInputValue(runCtx, mfaSel, code); err != nil {
			return nil, pageFlowError(runCtx, "填写 2FA 验证码失败", err)
		}
		oldURL := currentPageURL(runCtx)
		if err := clickContinue(runCtx); err != nil {
			return nil, pageFlowError(runCtx, "提交 2FA 验证码失败", err)
		}
		totpUsed = true
		if _, gotCB, err := waitAfterChallengeSubmit(runCtx, oldURL, 30*time.Second, workspaceSel, callbackCh); err != nil {
			return nil, pageFlowError(runCtx, "两步验证未通过", err)
		} else if gotCB != "" {
			return parseTeamCallback(gotCB)
		}
	}

	if cb == "" {
		// Consent / workspace selection page.
		if err := selectTeamWorkspace(runCtx, workspaceSel); err != nil {
			return nil, pageFlowError(runCtx, "选择工作区失败", err)
		}
		time.Sleep(400 * time.Millisecond)
		if err := clickContinue(runCtx); err != nil {
			return nil, pageFlowError(runCtx, "确认工作区失败", err)
		}
		select {
		case cb = <-callbackCh:
		case <-time.After(30 * time.Second):
			return nil, pageFlowError(runCtx, "等待 OAuth 回调超时", nil)
		case <-runCtx.Done():
			return nil, runCtx.Err()
		}
	}

	return parseTeamCallback(cb)
}

func isTeamEmailVerificationPage(ctx context.Context) bool {
	var result bool
	expr := `(() => {
  const path = location.pathname || '';
  const text = (document.body && document.body.innerText) ? document.body.innerText : '';
  return path.includes('/email-verification') || /check your inbox|check your email/i.test(text);
})()`
	if err := evalExpr(ctx, expr, &result); err != nil {
		return false
	}
	return result
}

func currentPageURL(ctx context.Context) string {
	var u string
	if err := evalExpr(ctx, "location.href", &u); err != nil {
		return ""
	}
	return u
}

// waitAfterChallengeSubmit waits for the verification page to navigate after
// submitting a code, preventing the next loop iteration from reading the same
// still-visible input during the navigation tick.
func waitAfterChallengeSubmit(
	ctx context.Context,
	oldURL string,
	timeout time.Duration,
	workspaceSel string,
	callbackCh <-chan string,
) (bool, string, error) {
	deadline := time.Now().Add(timeout)
	workspaceExpr := visibleExpr(workspaceSel)
	for {
		select {
		case cb := <-callbackCh:
			return false, cb, nil
		default:
		}
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		var ws bool
		if err := evalExpr(ctx, workspaceExpr, &ws); err == nil && ws {
			return false, "", nil
		}
		if url := currentPageURL(ctx); url != "" && url != oldURL {
			return true, "", nil
		}
		if time.Now().After(deadline) {
			return false, "", context.DeadlineExceeded
		}
		select {
		case <-ctx.Done():
			return false, "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func parseTeamCallback(raw string) (*TeamBrowserLoginResult, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("解析 OAuth 回调失败: %w", err)
	}
	q := u.Query()
	if msg := strings.TrimSpace(q.Get("error_description")); msg != "" {
		return nil, fmt.Errorf("OpenAI 授权失败: %s", msg)
	}
	if code := strings.TrimSpace(q.Get("error")); code != "" {
		return nil, fmt.Errorf("OpenAI 授权失败: %s", code)
	}
	code := strings.TrimSpace(q.Get("code"))
	state := strings.TrimSpace(q.Get("state"))
	if code == "" {
		return nil, errors.New("OAuth 回调缺少授权码")
	}
	return &TeamBrowserLoginResult{CallbackURL: raw, Code: code, State: state}, nil
}

func resolveTeamTOTP(input string) (string, error) {
	v := strings.TrimSpace(input)
	if len(v) == 6 && isDigits(v) {
		return v, nil
	}
	secret := strings.ToUpper(strings.NewReplacer(" ", "", "-", "", "_", "").Replace(v))
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		return "", errors.New("无效的 2FA 密钥格式")
	}
	return code, nil
}

func isDigits(v string) bool {
	for _, r := range v {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func findChromiumBinary() (string, error) {
	if p := strings.TrimSpace(os.Getenv("SUB2API_CHROMIUM_BIN")); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("SUB2API_CHROMIUM_BIN 指向的程序不存在: %w", err)
		}
		return p, nil
	}
	candidates := []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome", "msedge"}
	for _, name := range candidates {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", errors.New("未找到 Chromium/Chrome，请安装 Chromium 或设置 SUB2API_CHROMIUM_BIN")
}

func jsString(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func visibleExpr(selector string) string {
	return fmt.Sprintf(`(() => {
  const el = document.querySelector(%s);
  if (!el) return false;
  const rect = el.getBoundingClientRect();
  const style = window.getComputedStyle(el);
  return rect.width > 0 && rect.height > 0 && style.display !== 'none' && style.visibility !== 'hidden';
})()`, jsString(selector))
}

func anyVisibleExpr(selectors ...string) string {
	parts := make([]string, 0, len(selectors))
	for _, sel := range selectors {
		parts = append(parts, visibleExpr(sel))
	}
	return "(" + strings.Join(parts, " || ") + ")"
}

const clickContinueExpr = `(() => {
  const labels = ['continue', 'next', 'verify', 'submit', '继续', '下一步', '验证'];
  const els = Array.from(document.querySelectorAll('button, [role="button"], input[type="submit"]'));
  for (const el of els) {
    if (el.disabled) continue;
    const style = window.getComputedStyle(el);
    if (style.display === 'none' || style.visibility === 'hidden') continue;
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) continue;
    const text = ((el.innerText || el.value || el.textContent || '') + '').trim().toLowerCase();
    if (labels.includes(text)) {
      el.click();
      return true;
    }
  }
  return false;
})()`

const selectTeamWorkspaceExpr = `(() => {
  const inputs = Array.from(document.querySelectorAll('input[name="workspace_id"]'));
  if (!inputs.length) return JSON.stringify({ ok: false, reason: 'empty' });
  const options = inputs.map((input) => {
    const label = input.closest('label');
    const text = ((label ? label.innerText : input.value) || '').replace(/\s+/g, ' ').trim();
    return { value: input.value, text };
  });
  const isPersonal = (text) => /personal|个人/i.test(text || '');
  // Prefer an organization workspace (Team / Team Premium); Plus accounts only
  // have a Personal workspace, so fall back to it.
  let pick = options.find((o) => !isPersonal(o.text) && /team|business|workspace|团队|企业/i.test(o.text));
  if (!pick) pick = options.find((o) => !isPersonal(o.text));
  if (!pick) pick = options.find((o) => isPersonal(o.text));
  if (!pick) pick = options[0];
  if (!pick) return JSON.stringify({ ok: false, reason: 'no_workspace', options });
  const target = inputs.find((i) => i.value === pick.value);
  if (!target) return JSON.stringify({ ok: false, reason: 'missing', options });
  target.click();
  if (!target.checked) {
    target.checked = true;
    target.dispatchEvent(new Event('change', { bubbles: true }));
  }
  return JSON.stringify({ ok: true, selected: pick, options });
})()`

func evalExpr(ctx context.Context, expr string, out any) error {
	return chromedp.Run(ctx, chromedp.Evaluate(expr, out))
}

func evalBool(ctx context.Context, expr string) (bool, error) {
	var ok bool
	err := evalExpr(ctx, expr, &ok)
	return ok, err
}

func isElementVisible(ctx context.Context, selector string) (bool, error) {
	return evalBool(ctx, visibleExpr(selector))
}

// waitOnPage polls until one of selectors is visible.
func waitOnPage(ctx context.Context, timeout time.Duration, selectors ...string) (bool, error) {
	expr := anyVisibleExpr(selectors...)
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		ok, err := evalBool(ctx, expr)
		if err == nil && ok {
			return true, nil
		}
		if err != nil {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return false, lastErr
			}
			return false, context.DeadlineExceeded
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func setInputValue(ctx context.Context, selector, value string) error {
	expr := fmt.Sprintf(`(() => {
  const el = document.querySelector(%s);
  if (!el) return false;
  const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  const setter = Object.getOwnPropertyDescriptor(proto, 'value')?.set;
  el.focus();
  if (setter) setter.call(el, %s); else el.value = %s;
  el.dispatchEvent(new Event('input', { bubbles: true }));
  el.dispatchEvent(new Event('change', { bubbles: true }));
  return true;
})()`, jsString(selector), jsString(value), jsString(value))
	ok, err := evalBool(ctx, expr)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("输入框不存在")
	}
	return nil
}

func clickContinue(ctx context.Context) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, err := evalBool(ctx, clickContinueExpr)
		if err == nil && ok {
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return errors.New("未找到可点击的继续按钮")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func waitMFAOrWorkspaceOrCallback(
	ctx context.Context,
	timeout time.Duration,
	mfaSel, workspaceSel string,
	callbackCh <-chan string,
) (bool, string, error) {
	mfaExpr := visibleExpr(mfaSel)
	workspaceExpr := visibleExpr(workspaceSel)
	deadline := time.Now().Add(timeout)
	for {
		select {
		case cb := <-callbackCh:
			return false, cb, nil
		default:
		}
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		var mfa bool
		if err := evalExpr(ctx, mfaExpr, &mfa); err == nil && mfa {
			return true, "", nil
		}
		var ws bool
		if err := evalExpr(ctx, workspaceExpr, &ws); err == nil && ws {
			return false, "", nil
		}
		if time.Now().After(deadline) {
			return false, "", context.DeadlineExceeded
		}
		select {
		case <-ctx.Done():
			return false, "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func waitWorkspaceOrCallback(
	ctx context.Context,
	timeout time.Duration,
	workspaceSel string,
	callbackCh <-chan string,
) (bool, string, error) {
	workspaceExpr := visibleExpr(workspaceSel)
	deadline := time.Now().Add(timeout)
	for {
		select {
		case cb := <-callbackCh:
			return false, cb, nil
		default:
		}
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		var ws bool
		if err := evalExpr(ctx, workspaceExpr, &ws); err == nil && ws {
			return true, "", nil
		}
		if time.Now().After(deadline) {
			return false, "", context.DeadlineExceeded
		}
		select {
		case <-ctx.Done():
			return false, "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func selectTeamWorkspace(ctx context.Context, selector string) error {
	if ok, err := evalBool(ctx, anyVisibleExpr(selector)); err != nil || !ok {
		return errors.New("未出现工作区选项")
	}
	// Wait briefly for the workspace list to populate.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var raw string
		if err := evalExpr(ctx, selectTeamWorkspaceExpr, &raw); err == nil && raw != "" {
			var res struct {
				OK      bool   `json:"ok"`
				Reason  string `json:"reason"`
				Options []struct {
					Value string `json:"value"`
					Text  string `json:"text"`
				} `json:"options"`
			}
			if err := json.Unmarshal([]byte(raw), &res); err == nil {
				if res.OK {
					return nil
				}
				if res.Reason == "no_workspace" || res.Reason == "no_team" {
					return errors.New("该账号没有可用的工作区")
				}
			}
		}
		if time.Now().After(deadline) {
			return errors.New("无法选择工作区")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func pageFlowError(ctx context.Context, prefix string, cause error) error {
	info := currentPageInfo(ctx)
	if cause != nil && errors.Is(cause, context.Canceled) {
		return fmt.Errorf("%s: %w", prefix, cause)
	}
	if info != "" {
		return fmt.Errorf("%s: %s", prefix, info)
	}
	if cause != nil {
		return fmt.Errorf("%s: %w", prefix, cause)
	}
	return errors.New(prefix)
}

func currentPageInfo(ctx context.Context) string {
	var page map[string]string
	expr := `(() => {
  const alert = document.querySelector('[role="alert"]');
  const bodyText = (document.body && document.body.innerText) ? document.body.innerText : '';
  const alertText = alert ? (alert.innerText || '') : '';
  return JSON.stringify({
    url: location.href,
    alert: alertText.replace(/\s+/g, ' ').trim().slice(0, 200),
    text: bodyText.replace(/\s+/g, ' ').trim().slice(0, 160)
  });
})()`
	var raw string
	if err := evalExpr(ctx, expr, &raw); err != nil || raw == "" {
		return ""
	}
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		return ""
	}
	details := make([]string, 0, 3)
	if page["url"] != "" {
		details = append(details, "页面="+page["url"])
	}
	if page["alert"] != "" {
		details = append(details, "提示="+page["alert"])
	} else if page["text"] != "" {
		details = append(details, "内容="+page["text"])
	}
	return strings.Join(details, "，")
}

// localProxyRelay is a small local HTTP proxy that forwards CONNECT tunnels
// through the configured upstream proxy (including proxy authentication).
// Chromium cannot pass proxy credentials via --proxy-server, so the browser
// talks to this local relay instead.
type localProxyRelay struct {
	listener net.Listener
	upstream *url.URL
	once     sync.Once
}

func startLocalProxyRelay(proxyURL string) (*localProxyRelay, error) {
	u, err := url.Parse(strings.TrimSpace(proxyURL))
	if err != nil || u.Host == "" {
		return nil, errors.New("代理地址无效")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("不支持的代理协议: %s", u.Scheme)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r := &localProxyRelay{listener: ln, upstream: u}
	go r.serve()
	return r, nil
}

func (r *localProxyRelay) URL() string {
	return "http://" + r.listener.Addr().String()
}

func (r *localProxyRelay) Close() {
	r.once.Do(func() {
		_ = r.listener.Close()
	})
}

func (r *localProxyRelay) serve() {
	for {
		conn, err := r.listener.Accept()
		if err != nil {
			return
		}
		go r.handleConn(conn)
	}
}

func (r *localProxyRelay) handleConn(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Method == http.MethodConnect {
		r.handleConnect(conn, br, req)
		return
	}
	r.handlePlainHTTP(conn, br, req)
}

func (r *localProxyRelay) handleConnect(conn net.Conn, br *bufio.Reader, req *http.Request) {
	target := req.Host
	if !strings.Contains(target, ":") {
		target += ":443"
	}
	upConn, err := r.dialTarget(target)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer upConn.Close()
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upConn, br)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(conn, upConn)
		done <- struct{}{}
	}()
	<-done
}

func (r *localProxyRelay) handlePlainHTTP(conn net.Conn, br *bufio.Reader, req *http.Request) {
	target := req.URL.Host
	if !strings.Contains(target, ":") {
		target += ":80"
	}
	upConn, err := r.dialTarget(target)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer upConn.Close()
	req2 := req.Clone(req.Context())
	req2.RequestURI = ""
	req2.URL.Scheme = ""
	req2.URL.Host = ""
	if err := req2.Write(upConn); err != nil {
		return
	}
	_, _ = io.Copy(conn, bufio.NewReader(upConn))
}

func (r *localProxyRelay) dialTarget(target string) (net.Conn, error) {
	scheme := strings.ToLower(r.upstream.Scheme)
	if scheme == "socks5" || scheme == "socks5h" {
		var auth *proxy.Auth
		if r.upstream.User != nil {
			pass, _ := r.upstream.User.Password()
			auth = &proxy.Auth{User: r.upstream.User.Username(), Password: pass}
		}
		dialer, err := proxy.SOCKS5("tcp", r.upstream.Host, auth, proxy.Direct)
		if err != nil {
			return nil, err
		}
		return dialer.Dial("tcp", target)
	}
	// HTTP / HTTPS upstream proxy: establish a CONNECT tunnel.
	upConn, err := net.DialTimeout("tcp", r.upstream.Host, 20*time.Second)
	if err != nil {
		return nil, err
	}
	if scheme == "https" {
		host := r.upstream.Hostname()
		tlsConn := tls.Client(upConn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if err := tlsConn.Handshake(); err != nil {
			_ = upConn.Close()
			return nil, err
		}
		upConn = tlsConn
	}
	var sb strings.Builder
	sb.WriteString("CONNECT ")
	sb.WriteString(target)
	sb.WriteString(" HTTP/1.1\r\nHost: ")
	sb.WriteString(target)
	sb.WriteString("\r\n")
	if r.upstream.User != nil {
		pass, _ := r.upstream.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(r.upstream.User.Username() + ":" + pass))
		sb.WriteString("Proxy-Authorization: Basic ")
		sb.WriteString(cred)
		sb.WriteString("\r\n")
	}
	sb.WriteString("\r\n")
	if _, err := io.WriteString(upConn, sb.String()); err != nil {
		_ = upConn.Close()
		return nil, err
	}
	upReader := bufio.NewReader(upConn)
	resp, err := http.ReadResponse(upReader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = upConn.Close()
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = upConn.Close()
		return nil, fmt.Errorf("上游代理 CONNECT 返回 %s", resp.Status)
	}
	return &bufferedConn{Conn: upConn, reader: upReader}, nil
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}
