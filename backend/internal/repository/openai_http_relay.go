package repository

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexcli"
	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyutil"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// New API forwards with a reusable standard-library transport, a channel proxy
// and a no-follow HTTP client. Pool lifetime and limits here belong to the
// gateway's selected account and proxy.
func newAPIRelayTransport(settings poolSettings, proxy *url.URL, protocol string) *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || base == nil {
		return nil
	}
	tr := base.Clone()
	tr.Proxy = nil // only the egress chosen for this account may see its traffic
	tr.MaxIdleConns = settings.maxIdleConns
	tr.MaxIdleConnsPerHost = settings.maxIdleConnsPerHost
	tr.MaxConnsPerHost = settings.maxConnsPerHost
	tr.IdleConnTimeout = settings.idleConnTimeout
	tr.ResponseHeaderTimeout = settings.responseHeaderTimeout
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	tr.Protocols.SetHTTP2(protocol == upstreamProtocolModeOpenAIH2)
	if err := proxyutil.ConfigureTransportProxy(tr, proxy); err != nil {
		return nil
	}
	return tr
}

func (s *httpUpstreamService) openAIRelayClient(client *http.Client, entry *upstreamClientEntry, req *http.Request, proxyURL string) (*http.Client, bool) {
	if req == nil {
		return client, false
	}
	mode := service.OpenAIHTTPRelayFromContext(req.Context())
	if mode == service.OpenAIHTTPRelaySub2API {
		return client, false
	}
	selected := *client
	selected.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if codexcli.NativeEndpoint(req.URL, req.Method) {
		if entry.nativeCodex != nil {
			selected.Transport = newAPIRelaySender{name: "Codex HTTP client", primary: entry.nativeCodex}
		} else {
			selected.Transport = unavailableNativeCodex{proxy: proxyURL}
			// The official CLI can send a buffered POST on the account's
			// direct route. Neither a missing worker nor a failed send may
			// switch this first-party request to a different implementation.
			if mode == service.OpenAIHTTPRelayCodex && s.codexRelay != nil && proxyURL == "" &&
				!s.shouldValidateResolvedIP() && client.CheckRedirect == nil && codexcli.IsProjectRelayURL(req.URL) {
				selected.Transport = codexRelaySender{local: s.codexRelay, fallback: selected.Transport}
			}
		}
		return &selected, entry.nativeCodex != nil
	}
	if entry.newAPIRelay == nil {
		return client, false
	}
	selected.Transport = newAPIRelaySender{name: "New API HTTP relay", primary: entry.newAPIRelay, fallback: client.Transport}
	return &selected, false
}

type unavailableNativeCodex struct{ proxy string }

func (s unavailableNativeCodex) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, codexcli.NativeTransportError(s.proxy)
}

type newAPIRelaySender struct {
	name              string
	primary, fallback http.RoundTripper
}

func (s newAPIRelaySender) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	codexcli.StripRelayHeaders(out.Header)
	// Own the replay decision even when a caller supplies an idempotency key.
	out.GetBody = nil
	resp, dialFailed, err := roundTripOpenAIRelay(s.primary, out, s.name)
	if s.fallback == nil || !dialFailed || req.GetBody == nil || req.Context().Err() != nil {
		return resp, err
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	retry := out.WithContext(req.Context())
	retry.Body = body
	resp, _, err = roundTripOpenAIRelay(s.fallback, retry, "sub2api HTTP transport")
	return resp, err
}

// Only a failed dial with no acquired connection proves this transport never
// delivered the POST. A partial write, lost response, or unknown error is final.
func roundTripOpenAIRelay(sender http.RoundTripper, req *http.Request, name string) (*http.Response, bool, error) {
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	resp, err := sender.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if err == nil {
		return resp, false, nil
	}
	if ctxErr := req.Context().Err(); ctxErr != nil {
		return nil, false, ctxErr
	}
	var op *net.OpError
	if !connected.Load() && errors.As(err, &op) && op.Op == "dial" {
		return nil, true, err
	}
	return nil, false, &relayDeliveryError{sender: name, cause: err}
}
