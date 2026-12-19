package protocol

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

// h3ExtraRoots holds the roots an HTTP/3 transport trusts instead of the
// system's. It stays nil in production; a test sets it so its own CA is
// trusted.
var h3ExtraRoots *x509.CertPool

// h3Fallback, when set, replaces the transport an "auto" request falls back to
// once its QUIC connection failed to come up. It stays nil in production,
// leaving that leg to proxiedTransport or the h2c transport; a test sets it so
// its own CA is trusted.
var h3Fallback http.RoundTripper

var (
	h3Once   sync.Once
	h3Shared *http3.Transport
)

// h3Transport returns the one transport every "force" request sends through
// when no TLS option is set. It pools QUIC connections itself and is safe for
// concurrent use.
func h3Transport() *http3.Transport {
	h3Once.Do(func() {
		h3Shared = newH3Transport(nil, nil)
	})
	return h3Shared
}

var (
	h3CustomMu  sync.Mutex
	h3CustomMap = map[tlsOptions]*http3.Transport{}
)

// h3ClientConfig returns the config an HTTP/3 transport gets for these options.
// A nil config keeps the default path (including the test hook); custom
// options get their own clone so transports never share mutable TLS state.
func h3ClientConfig(opts tlsOptions, cfg *tls.Config) *tls.Config {
	if !opts.enabled() || cfg == nil {
		return nil
	}
	return cfg.Clone()
}

// h3TransportFor is the HTTP/3 transport a "force" request uses: the shared
// default one with no TLS options, else one cached per option combination so
// custom roots or SNI never leak into other requests.
func h3TransportFor(opts tlsOptions, cfg *tls.Config) *http3.Transport {
	if !opts.enabled() {
		return h3Transport()
	}
	h3CustomMu.Lock()
	defer h3CustomMu.Unlock()
	if transport, ok := h3CustomMap[opts]; ok {
		return transport
	}
	transport := newH3Transport(nil, h3ClientConfig(opts, cfg))
	h3CustomMap[opts] = transport
	return transport
}

// newH3Transport builds a transport that speaks HTTP/3 over QUIC. onDial runs
// once a QUIC connection is up: "auto" uses it to learn whether the request
// ever left, since an error after that point is the request's own and must not
// fall back. A nil tlsConfig is the default path and picks up the test hook.
func newH3Transport(onDial func(), tlsConfig *tls.Config) *http3.Transport {
	if tlsConfig == nil {
		tlsConfig = &tls.Config{}
		if h3ExtraRoots != nil {
			tlsConfig.RootCAs = h3ExtraRoots
		}
	}
	return &http3.Transport{
		TLSClientConfig: tlsConfig,
		// quic-go fills in the server name and the h3 ALPN on this config.
		Dial: func(ctx context.Context, addr string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
			conn, err := quic.DialAddr(ctx, addr, tlsCfg, cfg)
			if err != nil {
				return nil, err
			}
			if onDial != nil {
				onDial()
			}
			return conn, nil
		},
	}
}

// fallbackTransport is what an "auto" request retries through once QUIC could
// not connect: the test hook when one is set, else the transport the other
// modes send through (with the request's own TLS options).
func fallbackTransport(req HTTPRequest, target *url.URL, opts tlsOptions, cfg *tls.Config) http.RoundTripper {
	if h3Fallback != nil {
		return h3Fallback
	}
	if req.HTTP2 && target.Scheme == "http" {
		return h2cTransport()
	}
	return transportForOptions(opts, cfg)
}

// h3Enabled maps req.HTTP3 to the mode a request runs in: "" when off, else
// "auto" or "force". An unknown value stays off.
func h3Enabled(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "auto":
		return "auto"
	case "force":
		return "force"
	}
	return ""
}
