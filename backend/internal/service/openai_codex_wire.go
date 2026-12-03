package service

import (
	"bytes"
	"io"
	"net/http"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexcli"
	"github.com/klauspost/compress/zstd"
)

var codexRequestEncoders sync.Pool

// PrepareOpenAIWireRequest runs after request transformations and before the
// transport takes ownership of Body. Codex 0.173 compresses HTTP Responses
// turns for the ChatGPT backend with Zstandard level 3. The public API,
// compaction, token counts and WebSocket messages use their original bodies.
func PrepareOpenAIWireRequest(req *http.Request) (*http.Request, error) {
	if req == nil || OpenAIHTTPRelayFromContext(req.Context()) == OpenAIHTTPRelaySub2API {
		return req, nil
	}
	out := req.Clone(req.Context())
	codexcli.StripRelayHeaders(out.Header)
	if req.Method != http.MethodPost || req.URL.String() != chatgptCodexURL ||
		req.Body == nil || req.Body == http.NoBody || req.Header.Get("Content-Encoding") != "" {
		return out, nil
	}
	defer req.Body.Close()
	var encoded bytes.Buffer
	enc, _ := codexRequestEncoders.Get().(*zstd.Encoder)
	if enc == nil {
		var err error
		enc, err = zstd.NewWriter(&encoded, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(3)), zstd.WithEncoderConcurrency(1))
		if err != nil {
			return nil, err
		}
	} else {
		enc.Reset(&encoded)
	}
	if _, err := io.Copy(enc, req.Body); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	enc.Reset(io.Discard)
	codexRequestEncoders.Put(enc)
	wire := encoded.Bytes()
	out.Body = io.NopCloser(bytes.NewReader(wire))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(wire)), nil }
	out.ContentLength = int64(len(wire))
	out.Header.Del("Content-Length")
	out.Header.Set("Content-Encoding", "zstd")
	return out, nil
}
