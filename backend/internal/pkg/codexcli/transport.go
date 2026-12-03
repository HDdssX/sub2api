package codexcli

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// NativeTransportBinary locates the helper linked to the pinned Codex crates.
func NativeTransportBinary() string {
	name := os.Getenv("SUB2API_CODEX_TRANSPORT_BIN")
	if name == "" {
		name = "sub2api-codex-transport"
		if executable, err := os.Executable(); err == nil {
			if sibling, err := exec.LookPath(filepath.Join(filepath.Dir(executable), name)); err == nil {
				return sibling
			}
		}
	}
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) {
		return ""
	}
	return path
}

// NativeEndpoint restricts the helper to the built-in provider endpoints.
// All custom URLs and gateway protocols retain their own transports.
func NativeEndpoint(u *url.URL, method string) bool {
	if u == nil || u.User != nil || u.Fragment != "" || u.RawPath != "" || (u.Port() != "" && u.Port() != "443") ||
		(u.Scheme != "https" && u.Scheme != "wss") {
		return false
	}
	var prefix string
	host := strings.ToLower(u.Hostname())
	switch host {
	case "api.openai.com", "gov.api.openai.com":
		prefix = "/v1/"
	case "chatgpt.com", "gov.chatgpt.com":
		prefix = "/backend-api/codex/"
	default:
		return false
	}
	route, ok := strings.CutPrefix(u.Path, prefix)
	if !ok {
		return false
	}
	if u.Scheme == "wss" {
		if method != http.MethodGet {
			return false
		}
		if route == "responses" || route == "realtime" {
			return true
		}
		if prefix == "/v1/" {
			route, ok = strings.CutPrefix(route, "live/")
			if !ok {
				return false
			}
		}
		// Frameless Live uses a single upstream-issued call ID as its path.
		return nativeLiveCallID(route)
	}
	switch method {
	case http.MethodGet:
		return route == "models"
	case http.MethodPost:
		return route == "responses" || route == "responses/compact" || route == "responses/input_tokens" ||
			route == "images/generations" || route == "images/edits" || route == "alpha/search" || route == "realtime/calls" ||
			(prefix == "/v1/" && (route == "chat/completions" || route == "live"))
	}
	return false
}

func nativeLiveCallID(id string) bool {
	if !strings.HasPrefix(id, "rtc_") && !strings.HasPrefix(id, "call_") {
		return false
	}
	for _, c := range id {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func NativeProxySupported(proxy string) bool {
	return proxy == "" || strings.HasPrefix(proxy, "http://") || strings.HasPrefix(proxy, "https://")
}

func NativeTransportError(proxy string) error {
	if !NativeProxySupported(proxy) {
		return errors.New("native Codex transport requires a direct connection or an HTTP/HTTPS account proxy")
	}
	return errors.New("native Codex transport unavailable: install sub2api-codex-transport beside the gateway or set SUB2API_CODEX_TRANSPORT_BIN")
}

// NewNativeTransport uses HTTP/1 only on private pipes. The Codex client
// negotiates the actual upstream protocol. Keep the caller's pool limits.
func NewNativeTransport(binary, proxy string, base *http.Transport) *http.Transport {
	if binary == "" || !NativeProxySupported(proxy) {
		return nil
	}
	tr := base.Clone()
	tr.Proxy = nil
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	tr.DisableCompression = true
	tr.DialTLSContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		host = strings.ToLower(host)
		if err != nil || port != "443" {
			return nil, errors.New("unsupported Codex upstream address")
		}
		switch host {
		case "api.openai.com", "chatgpt.com", "gov.api.openai.com", "gov.chatgpt.com":
		default:
			return nil, errors.New("unsupported Codex upstream address")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return dialNative(binary, host, proxy)
	}
	tr.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("Codex upstream requires TLS")
	}
	return tr
}

type processConn struct {
	reader, writer *os.File
	process        *os.Process
	addr           processAddr
	once           sync.Once
}

type processAddr string

func (a processAddr) Network() string { return "pipe" }
func (a processAddr) String() string  { return string(a) }

func dialNative(binary, host, proxy string) (net.Conn, error) {
	input, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer input.Close()
	reader, output, err := os.Pipe()
	if err != nil {
		writer.Close()
		return nil, err
	}
	defer output.Close()
	cmd := exec.Command(binary, host)
	cmd.Stdin, cmd.Stdout = input, output
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	for _, k := range []string{"SystemRoot", "SSL_CERT_FILE", "SSL_CERT_DIR", "CODEX_CA_CERTIFICATE"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	if proxy != "" {
		cmd.Env = append(cmd.Env, "HTTPS_PROXY="+proxy, "HTTP_PROXY="+proxy, "ALL_PROXY="+proxy)
	} else {
		cmd.Env = append(cmd.Env, "NO_PROXY=*")
	}
	if err := cmd.Start(); err != nil {
		writer.Close()
		reader.Close()
		return nil, &net.OpError{Op: "dial", Net: "pipe", Err: err}
	}
	// Pipes are owned by the connection; Wait only reaps the child.
	go func() { _ = cmd.Wait() }()
	return &processConn{reader: reader, writer: writer, process: cmd.Process, addr: processAddr(host)}, nil
}

func (c *processConn) Read(p []byte) (int, error)  { return c.reader.Read(p) }
func (c *processConn) Write(p []byte) (int, error) { return c.writer.Write(p) }
func (c *processConn) Close() error {
	c.once.Do(func() {
		_ = c.writer.Close()
		_ = c.reader.Close()
		_ = c.process.Kill()
	})
	return nil
}
func (c *processConn) LocalAddr() net.Addr  { return processAddr("gateway") }
func (c *processConn) RemoteAddr() net.Addr { return c.addr }
func (c *processConn) SetDeadline(t time.Time) error {
	return errors.Join(c.SetReadDeadline(t), c.SetWriteDeadline(t))
}
func (c *processConn) SetReadDeadline(t time.Time) error  { return c.reader.SetReadDeadline(t) }
func (c *processConn) SetWriteDeadline(t time.Time) error { return c.writer.SetWriteDeadline(t) }
