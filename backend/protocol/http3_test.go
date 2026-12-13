package protocol

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"
)

// The certificate a test server serves and the roots that verify it are built
// once: the "force" transport is a singleton, created by the first test that
// uses it, so every later test server has to answer to the same CA.
var (
	h3CertOnce  sync.Once
	h3TestCert  tls.Certificate
	h3TestRoots *x509.CertPool
)

// h3Server starts an HTTP/3 server on a loopback UDP port and returns its
// host:port. It points h3ExtraRoots at the CA it serves.
func h3Server(t *testing.T) string {
	t.Helper()

	h3CertOnce.Do(func() {
		h3TestCert, h3TestRoots = buildH3TestCert()
	})
	h3ExtraRoots = h3TestRoots
	t.Cleanup(func() { h3ExtraRoots = nil })

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listening for QUIC: %v", err)
	}
	server := &http3.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{h3TestCert}},
		Handler:   h3Handler(),
	}
	go func() { _ = server.Serve(conn) }()
	t.Cleanup(func() {
		_ = server.Close()
		conn.Close()
	})
	return conn.LocalAddr().String()
}

// h3Handler serves what the tests ask for: the protocol the request arrived
// on, an echo, and a three-event stream.
func h3Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"proto":  r.Proto,
			"method": r.Method,
		})
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 1; i <= 3; i++ {
			fmt.Fprintf(w, "data: event-%d\n\n", i)
		}
	})
	return mux
}

// buildH3TestCert makes an ECDSA P256 CA and a localhost leaf it signs.
func buildH3TestCert() (tls.Certificate, *x509.CertPool) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	notBefore := time.Now().Add(-time.Hour)
	notAfter := time.Now().Add(24 * time.Hour)

	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "NetDream HTTP/3 test CA"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		panic(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		panic(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		panic(err)
	}
	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}, roots
}

func TestHTTP3ForceGet(t *testing.T) {
	addr := h3Server(t)
	resp, err := Do(t.Context(), HTTPRequest{
		Method:  "GET",
		URL:     "https://" + addr + "/json",
		HTTP3:   "force",
		Timeout: 10,
	}, nil)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Status)
	}
	if resp.Proto != "HTTP/3" {
		t.Fatalf("proto = %q, want HTTP/3", resp.Proto)
	}
	if !strings.Contains(resp.Body, "HTTP/3") {
		t.Fatalf("body does not report HTTP/3: %s", resp.Body)
	}
	if !strings.Contains(resp.Body, `"method":"GET"`) {
		t.Fatalf("body does not report GET: %s", resp.Body)
	}
}

func TestHTTP3ForcePostEcho(t *testing.T) {
	addr := h3Server(t)
	payload := `{"hello":"http3"}`
	resp, err := Do(t.Context(), HTTPRequest{
		Method:   "POST",
		URL:      "https://" + addr + "/echo",
		HTTP3:    "force",
		BodyType: "raw",
		Raw:      payload,
		RawType:  "json",
		Timeout:  10,
	}, nil)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	if resp.Body != payload {
		t.Fatalf("body = %q, want %q", resp.Body, payload)
	}
	if resp.Proto != "HTTP/3" {
		t.Fatalf("proto = %q, want HTTP/3", resp.Proto)
	}
}

func TestHTTP3ForceEventStream(t *testing.T) {
	addr := h3Server(t)
	var (
		open   *SSEOpen
		events []SSEEvent
	)
	emit := func(m SSEMessage) error {
		if m.Open != nil {
			open = m.Open
		}
		if m.Event != nil {
			events = append(events, *m.Event)
		}
		return nil
	}
	resp, err := Do(t.Context(), HTTPRequest{
		Method:  "GET",
		URL:     "https://" + addr + "/sse",
		HTTP3:   "force",
		Timeout: 10,
	}, emit)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	if open == nil {
		t.Fatal("no stream head was emitted")
	}
	if open.Proto != "HTTP/3" {
		t.Fatalf("stream head proto = %q, want HTTP/3", open.Proto)
	}
	if resp.Proto != "HTTP/3" {
		t.Fatalf("meta proto = %q, want HTTP/3", resp.Proto)
	}
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3: %+v", len(events), events)
	}
	for i, ev := range events {
		want := fmt.Sprintf("event-%d", i+1)
		if ev.Data != want {
			t.Fatalf("event %d data = %q, want %q", i+1, ev.Data, want)
		}
	}
}

func TestHTTP3AutoFallsBackWhenQUICFails(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "fell back to %s", r.Proto)
	}))
	t.Cleanup(srv.Close)

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	h3Fallback = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
	t.Cleanup(func() { h3Fallback = nil })

	resp, err := Do(t.Context(), HTTPRequest{
		URL:     srv.URL,
		HTTP3:   "auto",
		Timeout: 10,
	}, nil)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Status)
	}
	if !strings.HasPrefix(resp.Proto, "HTTP/1") {
		t.Fatalf("proto = %q, want the HTTP/1.x fallback", resp.Proto)
	}
	if !strings.Contains(resp.Body, "fell back to HTTP/1") {
		t.Fatalf("body = %q, want the fallback's answer", resp.Body)
	}
}

func TestHTTP3ForceFailsWithoutQUICListener(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("tcp only"))
	}))
	t.Cleanup(srv.Close)

	_, err := Do(t.Context(), HTTPRequest{
		URL:     srv.URL,
		HTTP3:   "force",
		Timeout: 10,
	}, nil)
	if err == nil {
		t.Fatal("forcing HTTP/3 to a target without a QUIC listener succeeded")
	}
}

func TestHTTP3RejectsPlainHTTP(t *testing.T) {
	for _, mode := range []string{"auto", "force"} {
		t.Run(mode, func(t *testing.T) {
			_, err := Do(t.Context(), HTTPRequest{
				URL:     "http://127.0.0.1:1/json",
				HTTP3:   mode,
				Timeout: 5,
			}, nil)
			if err == nil || !strings.Contains(err.Error(), "HTTP/3 需要 https:// URL") {
				t.Fatalf("err = %v, want the https-only error", err)
			}
		})
	}
}

func TestHTTP3IgnoresHTTP2Flag(t *testing.T) {
	addr := h3Server(t)
	resp, err := Do(t.Context(), HTTPRequest{
		Method:  "GET",
		URL:     "https://" + addr + "/json",
		HTTP3:   "force",
		HTTP2:   true,
		Timeout: 10,
	}, nil)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	if resp.Proto != "HTTP/3" {
		t.Fatalf("proto = %q, want HTTP/3", resp.Proto)
	}

	// The h2c flag must not pull a plain-text URL back into service either.
	_, err = Do(t.Context(), HTTPRequest{
		URL:     "http://127.0.0.1:1/json",
		HTTP3:   "auto",
		HTTP2:   true,
		Timeout: 5,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP/3 需要 https:// URL") {
		t.Fatalf("err = %v, want the https-only error", err)
	}
}
