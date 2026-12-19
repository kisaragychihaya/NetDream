package protocol

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
)

// tlsOptions is the request-level TLS override every encrypted protocol shares:
// skip verification, a ServerName override and a custom CA certificate file.
// The zero value keeps the system roots and the URL host name.
type tlsOptions struct {
	SkipVerify bool
	ServerName string
	CAFile     string
}

// tlsOptionsFrom collects the options a request carries, trimming user input
// so a stray space does not turn into an unreadable path or an empty SNI.
func tlsOptionsFrom(skipVerify bool, serverName, caFile string) tlsOptions {
	return tlsOptions{
		SkipVerify: skipVerify,
		ServerName: strings.TrimSpace(serverName),
		CAFile:     strings.TrimSpace(caFile),
	}
}

func (o tlsOptions) enabled() bool {
	return o.SkipVerify || o.ServerName != "" || o.CAFile != ""
}

// config builds the TLS client config the options ask for. A CA file that
// cannot be read or parsed is an error: silently falling back to the system
// roots would make the user believe interception is in effect when it is not.
// A non-empty CA file replaces the system roots with the certificates it holds.
func (o tlsOptions) config() (*tls.Config, error) {
	cfg := &tls.Config{
		InsecureSkipVerify: o.SkipVerify,
		ServerName:         o.ServerName,
	}
	if o.CAFile != "" {
		data, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, fmt.Errorf("读取 TLS CA 证书 %s 失败: %w", o.CAFile, err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("解析 TLS CA 证书 %s 失败: 不是有效的 PEM 证书", o.CAFile)
		}
		cfg.RootCAs = roots
	}
	return cfg, nil
}

var (
	tlsTransportMu  sync.Mutex
	tlsTransportMap = map[tlsOptions]*http.Transport{}
)

// transportForOptions returns the transport a request sends through: the
// shared default one when no TLS option is set, else a transport cloned from
// the default and cached per option combination. Proxy lookup is the same
// proxyForRequest every request uses, and the shared proxiedTransport is never
// modified, so other requests keep the system roots.
func transportForOptions(opts tlsOptions, cfg *tls.Config) *http.Transport {
	if !opts.enabled() {
		return proxiedTransport()
	}
	tlsTransportMu.Lock()
	defer tlsTransportMu.Unlock()
	if transport, ok := tlsTransportMap[opts]; ok {
		return transport
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = proxyForRequest
	transport.TLSClientConfig = cfg
	tlsTransportMap[opts] = transport
	return transport
}
