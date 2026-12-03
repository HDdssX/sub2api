//go:build unix

// codex-relay runs in its own container/network namespace. Only this process
// can reach the unauthenticated loopback listeners of its Codex children.
// The gateway connects over a private Unix socket shared between containers.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexcli"
)

type relay struct {
	binary string
	slots  chan struct{}
}

func (s relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	upstream, supported := codexcli.ProjectRelayURL(r.RequestURI)
	if !supported {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodOptions {
		w.Header().Set("Allow", "OPTIONS, POST")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" || strings.ContainsAny(token, " \t\r\n") {
		http.Error(w, "missing project API key", http.StatusUnauthorized)
		return
	}

	w.Header().Set(codexcli.RelayUnavailableHeader, "1")
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-r.Context().Done():
		return
	}
	dir, err := os.MkdirTemp("", "codex-responses-")
	if err != nil {
		http.Error(w, "unable to initialize Codex", http.StatusServiceUnavailable)
		return
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	info := filepath.Join(dir, "server.json")
	// The CLI listens on /v1/responses for every operation. Its fixed public
	// upstream must match this request, including compaction and token counts.
	cmd := exec.CommandContext(ctx, s.binary, "responses-api-proxy", "--server-info", info, "--upstream-url", upstream)
	cmd.Dir = dir
	cmd.Env = []string{"CODEX_HOME=" + dir, "HOME=" + dir, "PATH=" + os.Getenv("PATH")}
	cmd.Stdin = strings.NewReader(token + "\n")
	if err := cmd.Start(); err != nil {
		http.Error(w, "unable to start Codex", http.StatusServiceUnavailable)
		return
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	defer func() { cancel(); <-done }()

	port, err := waitForPort(ctx, info, done)
	if err != nil {
		http.Error(w, "Codex failed to start", http.StatusServiceUnavailable)
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(port)+codexcli.ResponsesPath, r.Body)
	if err != nil {
		http.Error(w, "invalid relay request", http.StatusBadRequest)
		return
	}
	req.ContentLength = r.ContentLength
	req.Header = r.Header.Clone()
	req.Header.Del("Authorization")
	// The credential travels only through stdin. The raw CLI proxy expects
	// the provider request's metadata on its incoming loopback connection.
	codexcli.StripRelayHeaders(req.Header)
	req.Header.Del("Connection")
	req.Header.Del("Proxy-Authorization")

	// A fresh connection belongs to this child only. Its ephemeral port may
	// immediately be reused by another account after the process exits.
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true}
	w.Header().Del(codexcli.RelayUnavailableHeader)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		// Delivery is ambiguous once the CLI has accepted the request. A closed
		// connection is distinct from a retryable upstream HTTP status.
		panic(http.ErrAbortHandler)
	}
	defer resp.Body.Close()
	// tiny_http can return an empty 500 when the native client loses its
	// upstream response. Its POST may already have reached the provider.
	if resp.StatusCode == http.StatusInternalServerError && resp.ContentLength == 0 && resp.Header.Get("X-Request-Id") == "" {
		panic(http.ErrAbortHandler)
	}
	for k, vals := range resp.Header {
		if k != "Connection" && k != "Transfer-Encoding" && !strings.EqualFold(k, codexcli.RelayUnavailableHeader) {
			w.Header()[k] = vals
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func waitForPort(ctx context.Context, path string, done <-chan struct{}) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-done:
			return 0, errors.New("Codex exited before startup")
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-t.C:
			var info struct{ Port uint16 }
			data, err := os.ReadFile(path)
			if err == nil && json.Unmarshal(data, &info) == nil && info.Port != 0 {
				return int(info.Port), nil
			}
		}
	}
}

func main() {
	socket := flag.String("socket", "/run/sub2api-codex/relay.sock", "private gateway Unix socket")
	capacity := flag.Int("max-processes", 8, "maximum simultaneous CLI processes")
	flag.Parse()
	if *capacity < 1 {
		log.Fatal("max-processes must be positive")
	}
	binary := codexcli.FindBinary()
	if binary == "" {
		log.Fatal("Codex CLI is unavailable")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	// Restrict permissions from the instant the socket appears.
	syscall.Umask(0077)
	directory, err := os.Open(filepath.Dir(*socket))
	if err != nil {
		log.Fatal(err)
	}
	defer directory.Close()
	if err := syscall.Flock(int(directory.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		log.Fatal("another Codex relay owns this socket directory")
	}
	// The worker owns this private volume. Recover its socket after a crash,
	// while leaving regular files or links at the configured path intact.
	if info, err := os.Lstat(*socket); err == nil && info.Mode()&os.ModeSocket != 0 {
		if conn, err := net.DialTimeout("unix", *socket, time.Second); err == nil {
			conn.Close()
			log.Fatal("relay socket is already active")
		} else if errors.Is(err, syscall.ECONNREFUSED) {
			if err := os.Remove(*socket); err != nil {
				log.Fatal(err)
			}
		}
	}
	ln, err := net.Listen("unix", *socket)
	if err != nil {
		log.Fatal(err)
	}
	defer ln.Close()
	server := &http.Server{Handler: relay{binary: binary, slots: make(chan struct{}, *capacity)}, ReadHeaderTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		wait, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = server.Shutdown(wait)
	}()
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-stopped
}
