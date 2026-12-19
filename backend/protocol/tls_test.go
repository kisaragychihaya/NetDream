package protocol

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/quic-go/quic-go/http3"
)

// testCA is a throwaway CA the TLS tests sign leaf certificates with.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating the CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "NetDream TLS test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("creating the CA certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parsing the CA certificate: %v", err)
	}
	return &testCA{
		cert: cert,
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

// leaf signs a server certificate for the given names.
func (ca *testCA) leaf(t *testing.T, dnsNames []string, ips []net.IP) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating the leaf key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("creating the leaf certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// writeCA writes the CA certificate in PEM form and returns its path.
func (ca *testCA) writeCA(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(path, ca.pem, 0o600); err != nil {
		t.Fatalf("writing the CA certificate: %v", err)
	}
	return path
}

// tlsServer starts an HTTPS server serving cert.
func tlsServer(t *testing.T, cert tls.Certificate, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestHTTPCustomCA(t *testing.T) {
	ca := newTestCA(t)
	cert := ca.leaf(t, []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1)})
	caFile := ca.writeCA(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: hello\n\n")
	})
	srv := tlsServer(t, cert, mux)

	// Without the CA the self-signed chain is rejected.
	if _, err := Do(t.Context(), HTTPRequest{URL: srv.URL + "/ok", Timeout: 10}, nil); err == nil {
		t.Fatal("request without TLS options succeeded against an untrusted CA")
	}

	resp, err := Do(t.Context(), HTTPRequest{URL: srv.URL + "/ok", TLSCAFile: caFile, Timeout: 10}, nil)
	if err != nil {
		t.Fatalf("request with custom CA failed: %v", err)
	}
	if resp.Status != http.StatusOK || resp.Body != "ok" {
		t.Fatalf("status = %d, body = %q, want 200 ok", resp.Status, resp.Body)
	}

	// SSE runs through the same HTTP transport and must honour the CA too.
	var events []SSEEvent
	resp, err = Do(t.Context(), HTTPRequest{URL: srv.URL + "/sse", TLSCAFile: caFile, Timeout: 10}, func(m SSEMessage) error {
		if m.Event != nil {
			events = append(events, *m.Event)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("SSE request with custom CA failed: %v", err)
	}
	if resp.Status != http.StatusOK || len(events) != 1 || events[0].Data != "hello" {
		t.Fatalf("SSE status = %d events = %+v, want 200 with one hello event", resp.Status, events)
	}

	// The shared default transport must not have picked up the custom roots
	// (Clone in the standard library fills in its own default TLS config, so
	// check the fields the options touch rather than nilness).
	shared := proxiedTransport()
	if shared.TLSClientConfig != nil &&
		(shared.TLSClientConfig.RootCAs != nil || shared.TLSClientConfig.ServerName != "" || shared.TLSClientConfig.InsecureSkipVerify) {
		t.Fatal("proxiedTransport was modified by a custom-CA request")
	}
	if _, err := Do(t.Context(), HTTPRequest{URL: srv.URL + "/ok", Timeout: 10}, nil); err == nil {
		t.Fatal("a later request without TLS options trusted the custom CA")
	}
}

func TestTLSSkipVerifyAndServerName(t *testing.T) {
	ca := newTestCA(t)
	// The leaf names a host other than 127.0.0.1, so verification fails the
	// hostname check unless the ServerName is overridden or checks are skipped.
	cert := ca.leaf(t, []string{"mitm.test"}, nil)
	caFile := ca.writeCA(t)
	srv := tlsServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))

	// The CA alone still fails the hostname check.
	if _, err := Do(t.Context(), HTTPRequest{URL: srv.URL, TLSCAFile: caFile, Timeout: 10}, nil); err == nil {
		t.Fatal("request with a mismatched hostname succeeded without skip-verify or ServerName")
	}

	// Skip verification accepts the mismatched certificate.
	resp, err := Do(t.Context(), HTTPRequest{URL: srv.URL, TLSSkipVerify: true, Timeout: 10}, nil)
	if err != nil {
		t.Fatalf("request with TLSSkipVerify failed: %v", err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Status)
	}

	// A matching ServerName verifies the leaf against the custom CA.
	resp, err = Do(t.Context(), HTTPRequest{
		URL:           srv.URL,
		TLSCAFile:     caFile,
		TLSServerName: "mitm.test",
		Timeout:       10,
	}, nil)
	if err != nil {
		t.Fatalf("request with custom CA and ServerName failed: %v", err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Status)
	}
}

func TestTLSInvalidCAFileErrors(t *testing.T) {
	srv := tlsServer(t, newTestCA(t).leaf(t, []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1)}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))

	missing := filepath.Join(t.TempDir(), "does-not-exist.crt")
	_, err := Do(t.Context(), HTTPRequest{URL: srv.URL, TLSCAFile: missing, Timeout: 10}, nil)
	if err == nil || !strings.Contains(err.Error(), "读取 TLS CA 证书") {
		t.Fatalf("err = %v, want an unreadable CA certificate error", err)
	}

	bad := filepath.Join(t.TempDir(), "bad.crt")
	if err := os.WriteFile(bad, []byte("not a certificate"), 0o600); err != nil {
		t.Fatalf("writing the bad CA file: %v", err)
	}
	_, err = Do(t.Context(), HTTPRequest{URL: srv.URL, TLSCAFile: bad, Timeout: 10}, nil)
	if err == nil || !strings.Contains(err.Error(), "解析 TLS CA 证书") {
		t.Fatalf("err = %v, want an invalid CA certificate error", err)
	}
}

func TestHTTP3CustomCA(t *testing.T) {
	ca := newTestCA(t)
	cert := ca.leaf(t, []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1)})
	caFile := ca.writeCA(t)

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listening for QUIC: %v", err)
	}
	server := &http3.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("h3 ok"))
		}),
	}
	go func() { _ = server.Serve(conn) }()
	t.Cleanup(func() {
		_ = server.Close()
		conn.Close()
	})

	url := "https://" + conn.LocalAddr().String() + "/"
	if _, err := Do(t.Context(), HTTPRequest{URL: url, HTTP3: "force", Timeout: 10}, nil); err == nil {
		t.Fatal("HTTP/3 request without TLS options trusted a custom CA")
	}
	resp, err := Do(t.Context(), HTTPRequest{URL: url, HTTP3: "force", TLSCAFile: caFile, Timeout: 10}, nil)
	if err != nil {
		t.Fatalf("HTTP/3 request with custom CA failed: %v", err)
	}
	if resp.Status != http.StatusOK || resp.Body != "h3 ok" || resp.Proto != "HTTP/3" {
		t.Fatalf("status = %d proto = %q body = %q, want 200 HTTP/3 h3 ok", resp.Status, resp.Proto, resp.Body)
	}
}

// tlsWebSocketServer starts a TLS WebSocket server serving cert.
func tlsWebSocketServer(t *testing.T, cert tls.Certificate) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// connectWebSocketOnce dials params and reports whether the connection opened.
// A successful connection is cancelled and awaited before returning.
func connectWebSocketOnce(t *testing.T, params ConnectParams) error {
	t.Helper()
	sink := newSocketLog()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := connectAsync(ctx, params, sink)
	select {
	case <-sink.opened:
		cancel()
		if err := waitConnect(t, done); err != nil {
			t.Fatalf("Connect returned %v after cancelling an open connection", err)
		}
		return nil
	case err := <-done:
		if err == nil {
			t.Fatal("Connect returned nil without opening")
		}
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Connect neither opened nor failed")
		return nil
	}
}

// tlsSocketIOServer starts a minimal TLS Socket.IO server that completes the
// Engine.IO / Socket.IO handshake and then stays silent.
func tlsSocketIOServer(t *testing.T, cert tls.Certificate) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		if err := ws.WriteMessage(websocket.TextMessage, []byte(`0{"pingInterval":25000,"pingTimeout":20000}`)); err != nil {
			return
		}
		if _, _, err := ws.ReadMessage(); err != nil {
			return
		}
		if err := ws.WriteMessage(websocket.TextMessage, []byte(`40{"sid":"test"}`)); err != nil {
			return
		}
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestSocketIOTLSOptions(t *testing.T) {
	ca := newTestCA(t)
	cert := ca.leaf(t, []string{"sio.test"}, nil)
	caFile := ca.writeCA(t)
	srv := tlsSocketIOServer(t, cert)

	if err := connectWebSocketOnce(t, ConnectParams{ID: t.Name() + "-default", Kind: "socketio", URL: srv.URL}); err == nil {
		t.Fatal("Socket.IO without TLS options succeeded against an untrusted CA")
	}
	if err := connectWebSocketOnce(t, ConnectParams{
		ID: t.Name() + "-ca-sni", Kind: "socketio", URL: srv.URL, TLSCAFile: caFile, TLSServerName: "sio.test",
	}); err != nil {
		t.Fatalf("Socket.IO with custom CA and ServerName failed: %v", err)
	}
	if err := connectWebSocketOnce(t, ConnectParams{
		ID: t.Name() + "-skip", Kind: "socketio", URL: srv.URL, TLSSkipVerify: true,
	}); err != nil {
		t.Fatalf("Socket.IO with TLSSkipVerify failed: %v", err)
	}
}

func TestWebSocketTLSOptions(t *testing.T) {
	ca := newTestCA(t)
	cert := ca.leaf(t, []string{"ws.test"}, nil)
	caFile := ca.writeCA(t)
	srv := tlsWebSocketServer(t, cert)
	target := "wss" + strings.TrimPrefix(srv.URL, "https")

	if err := connectWebSocketOnce(t, ConnectParams{ID: t.Name() + "-default", Kind: "websocket", URL: target}); err == nil {
		t.Fatal("WebSocket without TLS options succeeded against an untrusted CA")
	}
	if err := connectWebSocketOnce(t, ConnectParams{
		ID: t.Name() + "-ca", Kind: "websocket", URL: target, TLSCAFile: caFile,
	}); err == nil {
		t.Fatal("WebSocket with the CA but a mismatched hostname succeeded")
	}
	if err := connectWebSocketOnce(t, ConnectParams{
		ID: t.Name() + "-ca-sni", Kind: "websocket", URL: target, TLSCAFile: caFile, TLSServerName: "ws.test",
	}); err != nil {
		t.Fatalf("WebSocket with custom CA and ServerName failed: %v", err)
	}
	if err := connectWebSocketOnce(t, ConnectParams{
		ID: t.Name() + "-skip", Kind: "websocket", URL: target, TLSSkipVerify: true,
	}); err != nil {
		t.Fatalf("WebSocket with TLSSkipVerify failed: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing.crt")
	if err := connectWebSocketOnce(t, ConnectParams{
		ID: t.Name() + "-bad-ca", Kind: "websocket", URL: target, TLSCAFile: missing,
	}); err == nil || !strings.Contains(err.Error(), "读取 TLS CA 证书") {
		t.Fatalf("err = %v, want an unreadable CA certificate error", err)
	}
}
