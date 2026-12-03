package codexcli

import (
	"net/http"
	"net/url"
	"strings"
)

// RelayUnavailableHeader is set by the private worker only before dispatch to
// Codex. Strip it from upstream responses before exposing them to the gateway.
const RelayUnavailableHeader = "X-Sub2api-Codex-Unavailable"

// ResponsesPath is the only local POST endpoint served by the official CLI.
const ResponsesPath = "/v1/responses"

// ProjectRelayURL maps each supported worker operation to a fixed public
// OpenAI API endpoint. Neither the HTTP caller nor a header selects a host.
func ProjectRelayURL(path string) (string, bool) {
	switch path {
	case ResponsesPath, ResponsesPath + "/compact", ResponsesPath + "/input_tokens", "/v1/chat/completions":
		return "https://api.openai.com" + path, true
	default:
		return "", false
	}
}

func IsProjectRelayURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	target, ok := ProjectRelayURL(u.Path)
	return ok && u.String() == target
}

// StripRelayHeaders removes private IPC controls. The provider request already
// owns its headers. The Codex responses-api-proxy forwards them verbatim,
// replacing only the upstream Host and Authorization.
func StripRelayHeaders(headers http.Header) {
	if headers == nil {
		return
	}
	for key := range headers {
		if strings.HasPrefix(strings.ToLower(key), "x-sub2api-") {
			delete(headers, key)
		} else if key != "User-Agent" && strings.EqualFold(key, "User-Agent") {
			if _, ok := headers["User-Agent"]; !ok {
				headers["User-Agent"] = headers[key]
			}
			delete(headers, key)
		}
	}
	// net/http injects Go-http-client when the header is absent. The raw
	// reqwest proxy leaves it absent if its caller supplied no User-Agent.
	if _, ok := headers["User-Agent"]; !ok {
		headers["User-Agent"] = nil
	}
}
