// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/basicauthextension"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configopaque"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/config/configtls"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// Placeholders only. They are not credentials.
const (
	cleartextUser   = "placeholder-user"
	cleartextSecret = "placeholder-password"
	cleartextMarker = "cleartext-span-marker"
)

// TestFactoryDoesNotExposeStorageInCleartext is the spec for the ClickHouse
// client's default of opening a native or HTTP connection with no TLS.
//
// It fails while NewFactory copies basic auth onto that connection and dials
// it in the clear. A fix makes these cases return an error, or negotiate TLS,
// before the peer can read the basic-auth secret or a span, query, dependency,
// metric, purge, or schema payload.
//
// Native cases stop at the handshake: the fixture does not implement the
// native server hello, so a native insert or query body is not captured here.
// Those calls use the same connection NewFactory opens (CreateTraceWriter,
// CreateTraceReader, CreateDependencyWriter, CreateDependencyReader,
// CreateMetricsReader, Purge, and schema build). The HTTP cases reach them.
func TestFactoryDoesNotExposeStorageInCleartext(t *testing.T) {
	t.Parallel()

	remote := nonLoopbackIPv4(t)

	tests := []struct {
		name         string
		protocol     string
		loopback     bool
		basicAuth    bool
		insecureTLS  bool
		createSchema bool
	}{
		{
			name:      "default native protocol with basic auth on loopback",
			loopback:  true,
			basicAuth: true,
		},
		{
			name:      "native with basic auth on loopback",
			protocol:  "native",
			loopback:  true,
			basicAuth: true,
		},
		{
			name:      "http with basic auth on loopback",
			protocol:  "http",
			loopback:  true,
			basicAuth: true,
		},
		{
			name:      "native with basic auth on a remote address",
			protocol:  "native",
			basicAuth: true,
		},
		{
			name:      "http with basic auth on a remote address",
			protocol:  "http",
			basicAuth: true,
		},
		{
			name:     "native without auth on a remote address",
			protocol: "native",
		},
		{
			name:     "http without auth on a remote address",
			protocol: "http",
		},
		{
			name:        "native treats an insecure TLS block as no TLS",
			protocol:    "native",
			basicAuth:   true,
			insecureTLS: true,
		},
		{
			name:        "http treats an insecure TLS block as no TLS",
			protocol:    "http",
			basicAuth:   true,
			insecureTLS: true,
		},
		{
			name:         "http schema creation on a remote address",
			protocol:     "http",
			basicAuth:    true,
			createSchema: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			upstream := ""
			if tt.protocol == "http" {
				srv := clickhousetest.NewServer(clickhousetest.FailureConfig{})
				t.Cleanup(srv.Close)
				upstream = srv.Listener.Addr().String()
			}

			host := remote
			if tt.loopback {
				host = "127.0.0.1"
			}
			peer := listenCapture(t, host, upstream)

			cfg := Configuration{
				Protocol:    tt.protocol,
				Addresses:   []string{peer.addr},
				Database:    "jaeger",
				DialTimeout: 500 * time.Millisecond,
			}
			if tt.basicAuth {
				cfg.Auth.Basic = configoptional.Some(basicauthextension.ClientAuthSettings{
					Username: cleartextUser,
					Password: cleartextSecret,
				})
			}
			if tt.insecureTLS {
				cfg.TLS = configoptional.Some(configtls.ClientConfig{
					Insecure: true,
				})
			}
			if tt.createSchema {
				cfg.CreateSchema = true
				cfg.TableEngine = localTableEngine
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			factory, err := NewFactory(ctx, cfg, telemetry.NoopSettings())
			if factory != nil {
				exerciseStorage(t, factory)
				require.NoError(t, factory.Close())
			}
			payload := peer.stop()

			require.Falsef(t, containsSecret(payload),
				"peer read basic-auth material in the clear (%d bytes, prefix %x)",
				len(payload), prefix(payload))
			require.Falsef(t, cleartextPayload(payload),
				"peer read a cleartext ClickHouse handshake (%d bytes, prefix %x)",
				len(payload), prefix(payload))
			require.Error(t, err)
		})
	}
}

// TestEmptyTLSBlockNegotiatesTLS locks the behavior of an empty TLS block.
// LoadTLSConfig returns a verifying *tls.Config for that block, so the peer
// must see a TLS handshake rather than the native or HTTP protocol.
func TestEmptyTLSBlockNegotiatesTLS(t *testing.T) {
	t.Parallel()

	for _, protocol := range []string{"native", "http"} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			peer := listenCapture(t, "127.0.0.1", "")
			cfg := Configuration{
				Protocol:    protocol,
				Addresses:   []string{peer.addr},
				Database:    "jaeger",
				DialTimeout: 500 * time.Millisecond,
				Auth: Authentication{
					Basic: configoptional.Some(basicauthextension.ClientAuthSettings{
						Username: cleartextUser,
						Password: cleartextSecret,
					}),
				},
				TLS: configoptional.Some(configtls.ClientConfig{}),
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			factory, err := NewFactory(ctx, cfg, telemetry.NoopSettings())
			if factory != nil {
				require.NoError(t, factory.Close())
			}
			payload := peer.stop()
			require.Error(t, err)
			require.False(t, containsSecret(payload))
			require.Falsef(t, cleartextPayload(payload),
				"empty TLS block did not negotiate TLS (prefix %x)", prefix(payload))
			require.NotEmpty(t, payload)
		})
	}
}

// TestTrustedTLSCarriesAuthInsideTLS locks the path that already has a
// trusted certificate: the handshake on the wire is TLS, and the basic-auth
// secret is not readable from it.
func TestTrustedTLSCarriesAuthInsideTLS(t *testing.T) {
	t.Parallel()

	cert, certPEM := selfSignedServerCert(t)
	peer := listenTLS(t, cert)
	cfg := Configuration{
		Protocol:    "native",
		Addresses:   []string{peer.addr},
		Database:    "jaeger",
		DialTimeout: time.Second,
		Auth: Authentication{
			Basic: configoptional.Some(basicauthextension.ClientAuthSettings{
				Username: cleartextUser,
				Password: cleartextSecret,
			}),
		},
		TLS: configoptional.Some(configtls.ClientConfig{
			ServerName: "clickhouse.test",
			Config: configtls.Config{
				CAPem: configopaque.String(certPEM),
			},
		}),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	factory, err := NewFactory(ctx, cfg, telemetry.NoopSettings())
	if factory != nil {
		require.NoError(t, factory.Close())
	}
	payload := peer.stop()
	require.Error(t, err)
	require.NotEmpty(t, payload)
	require.False(t, containsSecret(payload))
	require.False(t, cleartextPayload(payload))
}

func exerciseStorage(t *testing.T, factory *Factory) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	writer, err := factory.CreateTraceWriter()
	require.NoError(t, err)
	_ = writer.WriteTraces(ctx, markerTraces())

	reader, err := factory.CreateTraceReader()
	require.NoError(t, err)
	_, _ = reader.GetServices(ctx)
	_, _ = reader.GetOperations(ctx, tracestore.OperationQueryParams{ServiceName: cleartextMarker})

	depWriter, err := factory.CreateDependencyWriter()
	require.NoError(t, err)
	_ = depWriter.WriteDependencies(ctx, time.Unix(0, 0).UTC(), []model.DependencyLink{{
		Parent:    cleartextMarker,
		Child:     "child",
		CallCount: 1,
	}})

	depReader, err := factory.CreateDependencyReader()
	require.NoError(t, err)
	_, _ = depReader.GetDependencies(ctx, depstore.QueryParameters{
		StartTime: time.Unix(0, 0).UTC(),
		EndTime:   time.Unix(60, 0).UTC(),
	})

	metricsReader, err := factory.CreateMetricsReader()
	require.NoError(t, err)
	_, _ = metricsReader.GetCallRates(ctx, &metricstore.CallRateQueryParameters{
		BaseQueryParameters: metricstore.BaseQueryParameters{
			ServiceNames: []string{cleartextMarker},
			SpanKinds:    []string{"SPAN_KIND_SERVER"},
		},
	})
	_, _ = metricsReader.GetLatencies(ctx, &metricstore.LatenciesQueryParameters{
		BaseQueryParameters: metricstore.BaseQueryParameters{
			ServiceNames: []string{cleartextMarker},
			SpanKinds:    []string{"SPAN_KIND_SERVER"},
		},
		Quantile: 0.95,
	})
	_, _ = metricsReader.GetErrorRates(ctx, &metricstore.ErrorRateQueryParameters{
		BaseQueryParameters: metricstore.BaseQueryParameters{
			ServiceNames: []string{cleartextMarker},
			SpanKinds:    []string{"SPAN_KIND_SERVER"},
		},
	})

	_ = factory.Purge(ctx)
}

func markerTraces() ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", cleartextMarker)
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName(cleartextMarker)
	span.SetStartTimestamp(pcommon.Timestamp(1))
	span.SetEndTimestamp(pcommon.Timestamp(2))
	return td
}

func containsSecret(payload []byte) bool {
	if bytes.Contains(payload, []byte(cleartextSecret)) {
		return true
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(cleartextUser + ":" + cleartextSecret))
	return bytes.Contains(payload, []byte(encoded))
}

// cleartextPayload reports whether b is a native or HTTP ClickHouse greeting
// rather than a TLS record. An empty buffer is a connection that was never
// written, which is what a refusal before dial looks like.
func cleartextPayload(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	if len(b) >= 3 && b[0] == 0x16 && b[1] == 0x03 && b[2] <= 0x04 {
		return false
	}
	return true
}

func prefix(b []byte) []byte {
	if len(b) > 8 {
		return b[:8]
	}
	return b
}

func nonLoopbackIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipNet.IP.To4()
		if ip == nil || ip.IsLoopback() {
			continue
		}
		return ip.String()
	}
	t.Fatal("no non-loopback IPv4 address is assigned")
	return ""
}

// captureConn records bytes read from accepted sockets. When upstream is
// non-empty, each connection is proxied there so an HTTP test server can
// answer and later storage calls share that connection.
type captureConn struct {
	addr string
	ln   net.Listener

	mu  sync.Mutex
	buf bytes.Buffer
	wg  sync.WaitGroup
}

func listenCapture(t *testing.T, host, upstream string) *captureConn {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	require.NoError(t, err)
	c := &captureConn{addr: ln.Addr().String(), ln: ln}
	go c.accept(upstream)
	return c
}

func (c *captureConn) accept(upstream string) {
	for {
		conn, err := c.ln.Accept()
		if err != nil {
			return
		}
		c.wg.Add(1)
		go c.handle(conn, upstream)
	}
}

func (c *captureConn) handle(conn net.Conn, upstream string) {
	defer c.wg.Done()
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if upstream == "" {
		c.record(conn)
		return
	}
	up, err := net.Dial("tcp", upstream)
	if err != nil {
		c.record(conn)
		return
	}
	defer up.Close()
	_ = up.SetDeadline(time.Now().Add(3 * time.Second))
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		c.recordCopy(up, conn)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(conn, up)
	}()
	wg.Wait()
}

func (c *captureConn) record(r io.Reader) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			c.mu.Lock()
			c.buf.Write(buf[:n])
			c.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (c *captureConn) recordCopy(dst net.Conn, src net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			c.mu.Lock()
			c.buf.Write(buf[:n])
			c.mu.Unlock()
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *captureConn) stop() []byte {
	_ = c.ln.Close()
	c.wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...)
}

func listenTLS(t *testing.T, cert tls.Certificate) *captureConn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	c := &captureConn{addr: ln.Addr().String(), ln: ln}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	go func() {
		for {
			conn, err := c.ln.Accept()
			if err != nil {
				return
			}
			c.wg.Add(1)
			go func() {
				defer c.wg.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				// tap records the ciphertext Read sees. The plaintext the TLS
				// server produces is discarded, so the assertion buffer is the
				// bytes a network observer would have.
				server := tls.Server(&tapConn{Conn: conn, note: c.note}, tlsCfg)
				if err := server.Handshake(); err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, server)
			}()
		}
	}()
	return c
}

func (c *captureConn) note(p []byte) {
	c.mu.Lock()
	c.buf.Write(p)
	c.mu.Unlock()
}

// tapConn records the bytes read from the underlying connection.
type tapConn struct {
	net.Conn
	note func([]byte)
}

func (t *tapConn) Read(p []byte) (int, error) {
	n, err := t.Conn.Read(p)
	if n > 0 {
		t.note(p[:n])
	}
	return n, err
}

func selfSignedServerCert(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "clickhouse.test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		DNSNames:              []string{"clickhouse.test"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	return cert, certPEM
}
