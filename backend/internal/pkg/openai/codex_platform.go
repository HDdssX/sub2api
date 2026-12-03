package openai

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexcli"
	"github.com/shirou/gopsutil/v4/host"
	"golang.org/x/net/http/httpguts"
)

// CodexUserAgentPlatform describes the process sending the request. Codex
// builds this part from os_info and terminal-detection in get_codex_user_agent.
func CodexUserAgentPlatform() string {
	if binary := codexcli.NativeTransportBinary(); binary != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, binary, "--platform").Output()
		if suffix := strings.TrimRight(string(out), "\r\n"); err == nil && strings.HasPrefix(suffix, " (") && httpguts.ValidHeaderFieldValue(suffix) {
			return suffix
		}
	}
	platform, _, version, _ := host.PlatformInformation()
	names := map[string]string{
		"alpine": "Alpine Linux", "amzn": "Amazon Linux AMI", "arch": "Arch Linux",
		"centos": "CentOS", "darwin": "Mac OS", "debian": "Debian", "fedora": "Fedora",
		"freebsd": "FreeBSD", "linuxmint": "Linux Mint", "nixos": "NixOS",
		"rhel": "Red Hat Enterprise Linux", "rocky": "Rocky Linux", "ubuntu": "Ubuntu",
	}
	name := names[strings.ToLower(platform)]
	if name == "" {
		name = platform
		if name == "" {
			name = runtime.GOOS
		}
	}
	arch, _ := host.KernelArch()
	if arch == "" {
		arch = "unknown"
	}
	return strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return '_'
		}
		return r
	}, " ("+name+" "+codexOSVersion(version)+"; "+arch+") "+codexTerminal(os.LookupEnv))
}

func codexOSVersion(version string) string {
	if version == "" {
		return "Unknown"
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimSpace(version), "."), ".")
	if len(parts) > 3 {
		return version
	}
	result := [3]string{"0", "0", "0"}
	for i, part := range parts {
		number, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return version
		}
		result[i] = strconv.FormatUint(number, 10)
	}
	return strings.Join(result[:], ".")
}

func codexTerminal(lookup func(string) (string, bool)) string {
	get := func(key string) string { value, _ := lookup(key); return value }
	has := func(key string) bool { _, ok := lookup(key); return ok }
	withVersion := func(name, version string) string {
		if strings.TrimSpace(version) != "" {
			return name + "/" + version
		}
		return name
	}
	term := get("TERM")
	program := get("TERM_PROGRAM")
	token := "unknown"
	switch {
	case strings.TrimSpace(program) != "" && !strings.EqualFold(program, "tmux"):
		token = withVersion(program, get("TERM_PROGRAM_VERSION"))
	case strings.TrimSpace(get("GHOSTTY_RESOURCES_DIR")) != "":
		token = "Ghostty"
	case has("WEZTERM_VERSION"):
		token = withVersion("WezTerm", get("WEZTERM_VERSION"))
	case has("ITERM_SESSION_ID"), has("ITERM_PROFILE"), has("ITERM_PROFILE_NAME"):
		token = "iTerm.app"
	case has("KITTY_WINDOW_ID"), strings.Contains(term, "kitty"):
		token = "kitty"
	case has("ALACRITTY_SOCKET"), term == "alacritty":
		token = "Alacritty"
	case has("KONSOLE_VERSION"):
		token = withVersion("Konsole", get("KONSOLE_VERSION"))
	case has("GNOME_TERMINAL_SCREEN"):
		token = "gnome-terminal"
	case has("VTE_VERSION"):
		token = withVersion("VTE", get("VTE_VERSION"))
	case has("WT_SESSION"):
		token = "WindowsTerminal"
	case strings.TrimSpace(term) != "":
		token = term
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("-_./", r):
			return r
		default:
			return '_'
		}
	}, token)
}
