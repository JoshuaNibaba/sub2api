package tlsfingerprint

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFingerprintProxyNegotiationIsCancelable(t *testing.T) {
	for _, scheme := range []string{"socks5", "http", "https", "direct"} {
		for _, cancelOnly := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cancel=%v", scheme, cancelOnly), func(t *testing.T) {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				defer listener.Close()
				peer := make(chan net.Conn, 2)
				go func() {
					c, e := listener.Accept()
					if e == nil {
						peer <- c
					}
				}()
				ctx, cancel := context.WithCancel(context.Background())
				if cancelOnly {
					timer := time.AfterFunc(80*time.Millisecond, cancel)
					defer timer.Stop()
				} else {
					cancel()
					ctx, cancel = context.WithTimeout(context.Background(), 80*time.Millisecond)
				}
				defer cancel()
				proxyURL, _ := url.Parse(scheme + "://" + listener.Addr().String())
				var dial func(context.Context, string, string) (net.Conn, error)
				switch scheme {
				case "socks5":
					dial = NewSOCKS5ProxyDialer(nil, proxyURL).DialTLSContext
				case "http", "https":
					dial = NewHTTPProxyDialer(nil, proxyURL).DialTLSContext
				default:
					dial = NewDialer(nil, nil).DialTLSContext
				}
				target := "upstream.example:443"
				if scheme == "direct" {
					target = listener.Addr().String()
				}
				started := time.Now()
				conn, err := dial(ctx, "tcp", target)
				require.Error(t, err)
				require.Nil(t, conn)
				require.Less(t, time.Since(started), time.Second)
				select {
				case c := <-peer:
					defer c.Close()
				case <-time.After(time.Second):
					t.Fatal("no accepted proxy connection")
				}
			})
		}
	}
}

func TestFingerprintEstablishmentRetriesOnlyTransientErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		calls int
	}{
		{"EOF", io.EOF, 2}, {"reset", io.ErrUnexpectedEOF, 2}, {"proxy auth", errors.New("proxy CONNECT status 407"), 1}, {"invalid preset", errors.New("apply TLS preset"), 1}, {"certificate", errors.New("x509: certificate signed by unknown authority"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			conn, err := establishTLS(context.Background(), "test", func(context.Context) (net.Conn, error) {
				calls++
				if calls == 1 {
					return nil, tc.err
				}
				return client, nil
			})
			require.Equal(t, tc.calls, calls)
			if tc.calls == 2 {
				require.NoError(t, err)
				require.Same(t, client, conn)
			} else {
				require.ErrorIs(t, err, tc.err)
			}
		})
	}
	calls := 0
	_, err := establishTLS(context.Background(), "test", func(context.Context) (net.Conn, error) { calls++; return nil, io.EOF })
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 2, calls)
}

// Use a subprocess to load this test CA through the normal platform trust store
// before its first TLS handshake. Production certificate verification stays on.
func TestFingerprintLocalTunnelRequests(t *testing.T) {
	if os.Getenv("SUB2API_TLS_LOCAL_CHILD") == "1" {
		runFingerprintLocalRequests(t)
		return
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "HTTP/1.1", r.Proto)
		_, _ = io.WriteString(w, "start")
		w.(http.Flusher).Flush()
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, "done")
	}))
	target.EnableHTTP2 = true
	target.StartTLS()
	defer target.Close()
	certPath := filepath.Join(t.TempDir(), "root.pem")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: target.Certificate().Raw}), 0600))
	connectHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" {
			w.WriteHeader(405)
			return
		}
		upstream, err := net.DialTimeout("tcp", r.Host, time.Second)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		client, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = rw.Flush()
		go func() { _, _ = io.Copy(upstream, rw); _ = upstream.Close() }()
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
	})
	httpProxy := httptest.NewServer(connectHandler)
	defer httpProxy.Close()
	httpsProxy := httptest.NewTLSServer(connectHandler)
	defer httpsProxy.Close()
	socksURL, calls := startFingerprintSOCKSProxy(t, true)
	cmd := exec.Command(os.Args[0], "-test.run=^TestFingerprintLocalTunnelRequests$", "-test.v")
	cmd.Env = append(os.Environ(), "SUB2API_TLS_LOCAL_CHILD=1", "SSL_CERT_FILE="+certPath, "SUB2API_TLS_TARGET="+target.URL, "SUB2API_TLS_HTTP_PROXY="+httpProxy.URL, "SUB2API_TLS_HTTPS_PROXY="+httpsProxy.URL, "SUB2API_TLS_SOCKS_PROXY="+socksURL)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	t.Log(string(output))
	require.EqualValues(t, 2, calls.Load(), "one transient proxy EOF, one successful reusable connection")
}

func runFingerprintLocalRequests(t *testing.T) {
	target := os.Getenv("SUB2API_TLS_TARGET")
	for _, route := range []string{"direct", "SOCKS", "HTTP", "HTTPS"} {
		t.Run(route, func(t *testing.T) {
			profile := &Profile{Name: "stable", ALPNProtocols: []string{"http/1.1"}}
			var dial func(context.Context, string, string) (net.Conn, error)
			if route == "direct" {
				dial = NewDialer(profile, nil).DialTLSContext
			} else {
				u, err := url.Parse(os.Getenv("SUB2API_TLS_" + route + "_PROXY"))
				require.NoError(t, err)
				if route == "SOCKS" {
					dial = NewSOCKS5ProxyDialer(profile, u).DialTLSContext
				} else {
					dial = NewHTTPProxyDialer(profile, u).DialTLSContext
				}
			}
			transport := &http.Transport{DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				// Deliberately cancel this dial-only context immediately after success;
				// the response body must still complete and the connection stay reusable.
				ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
				defer cancel()
				return dial(ctx, network, addr)
			}}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
			for i := 0; i < 3; i++ {
				resp, err := client.Post(target, "application/json", strings.NewReader(`{"messages":[]}`))
				require.NoError(t, err)
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, "startdone", string(body))
			}
		})
	}
	// Reject h2 at establishment instead of writing an HTTP/1.1 POST onto it.
	u, _ := url.Parse(target)
	conn, err := NewDialer(&Profile{ALPNProtocols: []string{"h2", "http/1.1"}}, nil).DialTLSContext(context.Background(), "tcp", u.Host)
	require.ErrorContains(t, err, "ALPN incompatible")
	require.Nil(t, conn)
	calls := 0
	invalidHostDialer := NewDialer(nil, func(ctx context.Context, network, _ string) (net.Conn, error) {
		calls++
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	})
	conn, err = invalidHostDialer.DialTLSContext(context.Background(), "tcp", "invalid.example:443")
	require.Error(t, err, "certificate hostname verification must remain enabled")
	require.Nil(t, conn)
	require.Equal(t, 1, calls, "certificate errors are permanent and must not retry")

}

func startFingerprintSOCKSProxy(t *testing.T, failFirst bool) (string, *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	calls := &atomic.Int64{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := calls.Add(1)
			go func() {
				defer c.Close()
				if failFirst && n == 1 {
					return
				}
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				br := bufio.NewReader(c)
				greeting := make([]byte, 2)
				if _, err := io.ReadFull(br, greeting); err != nil {
					return
				}
				methods := make([]byte, int(greeting[1]))
				if _, err := io.ReadFull(br, methods); err != nil {
					return
				}
				if _, err := c.Write([]byte{5, 0}); err != nil {
					return
				}
				header := make([]byte, 4)
				if _, err := io.ReadFull(br, header); err != nil {
					return
				}
				size := 0
				switch header[3] {
				case 1:
					size = 4
				case 4:
					size = 16
				case 3:
					n, err := br.ReadByte()
					if err != nil {
						return
					}
					size = int(n)
				default:
					return
				}
				host := make([]byte, size)
				if _, err := io.ReadFull(br, host); err != nil {
					return
				}
				port := make([]byte, 2)
				if _, err := io.ReadFull(br, port); err != nil {
					return
				}
				name := string(host)
				if header[3] != 3 {
					name = net.IP(host).String()
				}
				upstream, err := net.DialTimeout("tcp", net.JoinHostPort(name, fmt.Sprint(binary.BigEndian.Uint16(port))), time.Second)
				if err != nil {
					return
				}
				defer upstream.Close()
				if _, err := c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
					return
				}
				_ = c.SetDeadline(time.Time{})
				go func() { _, _ = io.Copy(upstream, br); _ = upstream.Close() }()
				_, _ = io.Copy(c, upstream)
			}()
		}
	}()
	return "socks5://" + ln.Addr().String(), calls
}
