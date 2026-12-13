// h3-demo 是 HTTP/3 (QUIC) 调试的本地演示服务器（UDP 127.0.0.1:8443）。TLS 证书
// 在启动时于内存里现签（ecdsa P256，SAN 含 localhost / 127.0.0.1 / ::1），不落盘。
//
// 运行：go run ./scripts/h3-demo（或 bun run h3:demo）
// 常用试法（URL 用 https://localhost:8443，传输模式选 auto 或 force）：
//   - GET  /      → JSON 回显 r.Proto（应为 "HTTP/3"）、方法、URL 与部分请求头
//   - POST /echo  → 原样回显请求体，Content-Type 一并带回
//   - GET  /sse   → text/event-stream，每 500ms 一条 data，共 10 条
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/quic-go/quic-go/http3"
)

func main() {
	cert, err := selfSignedCert()
	if err != nil {
		log.Fatalf("生成自签证书失败: %v", err)
	}

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8443})
	if err != nil {
		log.Fatalf("监听 127.0.0.1:8443 (UDP) 失败: %v", err)
	}

	server := &http3.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
		Handler:   handler(),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
		}
		_ = conn.Close()
	}()

	fmt.Println("HTTP/3 demo server (QUIC over UDP)")
	fmt.Println("  GET  https://localhost:8443/     回显协议版本、方法、URL 与部分请求头")
	fmt.Println("  POST https://localhost:8443/echo 回显请求体（Content-Type 原样带回）")
	fmt.Println("  GET  https://localhost:8443/sse  每 500ms 一条 SSE，共 10 条")
	fmt.Println()
	fmt.Println("提示：证书为启动时内存自签，客户端需信任该证书或仅在测试环境使用（如 curl -k）。")
	fmt.Println("按 Ctrl+C 退出。")

	if err := server.Serve(conn); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		// 只回显调试时常用的几个头，不把整份请求头铺开。
		headers := map[string]string{"host": r.Host}
		for name, key := range map[string]string{
			"accept":       "Accept",
			"content-type": "Content-Type",
			"user-agent":   "User-Agent",
		} {
			if v := r.Header.Get(key); v != "" {
				headers[name] = v
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"proto":   r.Proto,
			"method":  r.Method,
			"url":     r.URL.String(),
			"headers": headers,
		})
	})

	mux.HandleFunc("POST /echo", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		_, _ = w.Write(body)
	})

	mux.HandleFunc("GET /sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for i := 1; i <= 10; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
			}
			fmt.Fprintf(w, "data: event-%d\n\n", i)
			flusher.Flush()
		}
	})

	return mux
}

// selfSignedCert 现签一张内存证书：ecdsa P256、SAN 含 localhost / 127.0.0.1 / ::1、
// 10 年有效期。每次启动都是新的证书，不写盘也就不进 git。
func selfSignedCert() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "NetDream HTTP/3 demo"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
