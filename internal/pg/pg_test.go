// internal/pg/pg_test.go
package pg

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestBuildConnConfig(t *testing.T) {
	certPath, keyPath, caPath := generateTempCerts(t)

	cfg, err := buildConnConfig("pgedge-n1-rw", defaultPort, "pgedge-n1-rw", "app", "admin", certPath, keyPath, caPath)
	if err != nil {
		t.Fatalf("buildConnConfig: %v", err)
	}
	if cfg.Host != "pgedge-n1-rw" {
		t.Errorf("Host: got %q", cfg.Host)
	}
	if cfg.Database != "app" {
		t.Errorf("Database: got %q", cfg.Database)
	}
	if cfg.User != "admin" {
		t.Errorf("User: got %q", cfg.User)
	}
	if cfg.Port != 5432 {
		t.Errorf("Port: got %d", cfg.Port)
	}
	tlsCfg := cfg.TLSConfig
	if tlsCfg == nil {
		t.Fatal("expected TLS config to be set")
	}
	if tlsCfg.InsecureSkipVerify {
		t.Error("server certificate verification must not be skipped")
	}
	if tlsCfg.RootCAs == nil {
		t.Error("expected RootCAs to be set from the CA file")
	}
	if tlsCfg.ServerName != "pgedge-n1-rw" {
		t.Errorf("ServerName: got %q, want pgedge-n1-rw", tlsCfg.ServerName)
	}
	if tlsCfg.MinVersion != tls.VersionTLS13 {
		t.Errorf("MinVersion: got %#x, want TLS 1.3", tlsCfg.MinVersion)
	}
}

func TestBuildConnConfigMissingCerts(t *testing.T) {
	_, err := buildConnConfig("host", defaultPort, "host", "db", "user",
		"/nonexistent/tls.crt", "/nonexistent/tls.key", "/nonexistent/ca.crt")
	if err == nil {
		t.Error("expected error for missing cert files")
	}
}

func TestBuildConnConfigMissingCA(t *testing.T) {
	certPath, keyPath, _ := generateTempCerts(t)
	_, err := buildConnConfig("host", defaultPort, "host", "db", "user", certPath, keyPath, "/nonexistent/ca.crt")
	if err == nil {
		t.Error("expected error for missing CA file")
	}
}

func TestBuildConnConfigEmptyCA(t *testing.T) {
	certPath, keyPath, _ := generateTempCerts(t)
	empty := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := buildConnConfig("host", defaultPort, "host", "db", "user", certPath, keyPath, empty)
	if err == nil {
		t.Error("expected error for CA file without certificates")
	}
}

// TestTLSConfigVerifiesServer runs real TLS handshakes with the config
// buildConnConfig returns.
func TestTLSConfigVerifiesServer(t *testing.T) {
	dir := t.TempDir()
	ca, caKey := newCA(t, "test-ca")
	writeCert(t, dir, "ca.crt", ca.Raw)
	clientCert, clientKey := issue(t, ca, caKey, x509.ExtKeyUsageClientAuth, "admin")
	writeCert(t, dir, "tls.crt", clientCert)
	writeKey(t, dir, "tls.key", clientKey)

	serverCert, serverKey := issue(t, ca, caKey, x509.ExtKeyUsageServerAuth, "", "pgedge-n1-rw")
	ipCert, ipKey := issue(t, ca, caKey, x509.ExtKeyUsageServerAuth, "", "pgedge-n1-rw", "203.0.113.10")
	otherCA, otherKey := newCA(t, "other-ca")
	otherCert, otherCertKey := issue(t, otherCA, otherKey, x509.ExtKeyUsageServerAuth, "", "pgedge-n1-rw")

	tests := []struct {
		name       string
		dial       string
		host       string
		cert       []byte
		key        *ecdsa.PrivateKey
		maxVersion uint16
		wantErr    bool
	}{
		{name: "matching CA and hostname", host: "pgedge-n1-rw", cert: serverCert, key: serverKey},
		{name: "hostname not in certificate", host: "pgedge-n2-rw", cert: serverCert, key: serverKey, wantErr: true},
		{name: "certificate from another CA", host: "pgedge-n1-rw", cert: otherCert, key: otherCertKey, wantErr: true},
		{name: "server limited to TLS 1.2", host: "pgedge-n1-rw", cert: serverCert, key: serverKey, maxVersion: tls.VersionTLS12, wantErr: true},
		// The job connects to internalHostname, but Spock connects to
		// hostname, so the certificate must cover hostname.
		{name: "certificate covers internalHostname but not hostname", dial: "pgedge-n1-rw", host: "n1.example.com", cert: serverCert, key: serverKey, wantErr: true},
		{name: "certificate covers hostname, dialed via internalHostname", dial: "pgedge-n1-internal", host: "pgedge-n1-rw", cert: serverCert, key: serverKey},
		// A hostname that is an IP address must be in the certificate's IP
		// addresses, as libpq requires.
		{name: "IP hostname in certificate", dial: "pgedge-n1-rw", host: "203.0.113.10", cert: ipCert, key: ipKey},
		{name: "IP hostname not in certificate", dial: "pgedge-n1-rw", host: "203.0.113.10", cert: serverCert, key: serverKey, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dial := tt.dial
			if dial == "" {
				dial = tt.host
			}
			cfg, err := buildConnConfig(dial, defaultPort, tt.host, "app", "admin",
				filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt"))
			if err != nil {
				t.Fatalf("buildConnConfig: %v", err)
			}
			server := tls.Certificate{Certificate: [][]byte{tt.cert}, PrivateKey: tt.key}
			version, err := handshake(t, cfg.TLSConfig, &tls.Config{
				Certificates: []tls.Certificate{server},
				MinVersion:   tls.VersionTLS12,
				MaxVersion:   tt.maxVersion,
			})
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected the handshake to fail")
				}
				return
			}
			if err != nil {
				t.Fatalf("handshake: %v", err)
			}
			if version != tls.VersionTLS13 {
				t.Errorf("negotiated %#x, want TLS 1.3", version)
			}
		})
	}
}

func TestConnectHost(t *testing.T) {
	host, port := connectHost("external", "internal", 30449)
	if host != "internal" || port != defaultPort {
		t.Errorf("expected internal:%d, got %s:%d", defaultPort, host, port)
	}

	host, port = connectHost("external", "", 30449)
	if host != "external" || port != 30449 {
		t.Errorf("expected external:30449, got %s:%d", host, port)
	}
}

func TestBuildPoolConfigPrefersInternalHostname(t *testing.T) {
	certPath, keyPath, caPath := generateTempCerts(t)

	cfg, err := buildPoolConfig("external.example.com", "pgedge-n1-rw", 30449,
		"app", "admin", certPath, keyPath, caPath)
	if err != nil {
		t.Fatalf("buildPoolConfig: %v", err)
	}
	if cfg.ConnConfig.Host != "pgedge-n1-rw" {
		t.Errorf("Host: got %q, want internalHostname pgedge-n1-rw", cfg.ConnConfig.Host)
	}
	if cfg.ConnConfig.Port != defaultPort {
		t.Errorf("Port: got %d, want %d: the hostname's port doesn't apply to internalHostname", cfg.ConnConfig.Port, defaultPort)
	}
	if cfg.ConnConfig.TLSConfig.ServerName != "external.example.com" {
		t.Errorf("ServerName: got %q, want hostname external.example.com", cfg.ConnConfig.TLSConfig.ServerName)
	}
}

func TestBuildPoolConfigFallsBackToHostname(t *testing.T) {
	certPath, keyPath, caPath := generateTempCerts(t)

	cfg, err := buildPoolConfig("external.example.com", "", 30449,
		"app", "admin", certPath, keyPath, caPath)
	if err != nil {
		t.Fatalf("buildPoolConfig: %v", err)
	}
	if cfg.ConnConfig.Host != "external.example.com" {
		t.Errorf("Host: got %q, want hostname external.example.com", cfg.ConnConfig.Host)
	}
	if cfg.ConnConfig.Port != 30449 {
		t.Errorf("Port: got %d, want the hostname's port 30449", cfg.ConnConfig.Port)
	}
}

// handshake runs a TLS handshake between client and server over a local
// connection and returns the negotiated version.
func handshake(t *testing.T, client, server *tls.Config) (uint16, error) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", server)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.(*tls.Conn).Handshake()
	}()

	conn, err := tls.Dial("tcp", ln.Addr().String(), client)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	return conn.ConnectionState().Version, nil
}

// generateTempCerts writes a CA and a client certificate signed by it.
func generateTempCerts(t *testing.T) (certPath, keyPath, caPath string) {
	t.Helper()
	dir := t.TempDir()
	ca, caKey := newCA(t, "test-ca")
	cert, key := issue(t, ca, caKey, x509.ExtKeyUsageClientAuth, "admin")
	return writeCert(t, dir, "tls.crt", cert), writeKey(t, dir, "tls.key", key), writeCert(t, dir, "ca.crt", ca.Raw)
}

func newCA(t *testing.T, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// issue signs a certificate for names, which may be DNS names or IP addresses.
func issue(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, usage x509.ExtKeyUsage, cn string, names ...string) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	var dnsNames []string
	var ips []net.IP
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			ips = append(ips, ip)
		} else {
			dnsNames = append(dnsNames, n)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return der, key
}

func writeCert(t *testing.T, dir, name string, der []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeKey(t *testing.T, dir, name string, key *ecdsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBuildConnConfigVerifyOff(t *testing.T) {
	VerifyServerCerts = false
	t.Cleanup(func() { VerifyServerCerts = true })
	certPath, keyPath, _ := generateTempCerts(t)

	// No CA file is needed when server certificates aren't verified.
	cfg, err := buildConnConfig("pgedge-n1-rw", defaultPort, "pgedge-n1-rw", "app", "admin", certPath, keyPath, "/nonexistent/ca.crt")
	if err != nil {
		t.Fatalf("buildConnConfig: %v", err)
	}
	if !cfg.TLSConfig.InsecureSkipVerify {
		t.Error("expected server certificate verification to be skipped")
	}
	if cfg.TLSConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion: got %#x, want TLS 1.2", cfg.TLSConfig.MinVersion)
	}
	if len(cfg.TLSConfig.Certificates) != 1 {
		t.Error("expected the client certificate to be sent")
	}
}

// fakeTLSPostgres accepts connections, answers the SSLRequest with 'S' and
// completes the TLS handshake as a Postgres server would, then closes.
func fakeTLSPostgres(t *testing.T, server *tls.Config) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				buf := make([]byte, 8)
				if _, err := io.ReadFull(conn, buf); err != nil {
					return
				}
				if _, err := conn.Write([]byte("S")); err != nil {
					return
				}
				_ = tls.Server(conn, server).Handshake()
			}()
		}
	}()
	return listenerPort(t, ln)
}

func listenerPort(t *testing.T, ln net.Listener) uint16 {
	t.Helper()
	_, p, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(p, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	return uint16(port)
}

// The error pgx returns must still be recognised as a verification failure
// after pgx wraps it, or WaitReady would retry until the job times out.
func TestIsCertVerifyErrorThroughPgx(t *testing.T) {
	dir := t.TempDir()
	ca, caKey := newCA(t, "test-ca")
	writeCert(t, dir, "ca.crt", ca.Raw)
	clientCert, clientKey := issue(t, ca, caKey, x509.ExtKeyUsageClientAuth, "admin")
	writeCert(t, dir, "tls.crt", clientCert)
	writeKey(t, dir, "tls.key", clientKey)
	serverCert, serverKey := issue(t, ca, caKey, x509.ExtKeyUsageServerAuth, "", "pgedge-n1-rw")
	otherCA, otherKey := newCA(t, "other-ca")
	otherCert, otherCertKey := issue(t, otherCA, otherKey, x509.ExtKeyUsageServerAuth, "", "pgedge-n1-rw")

	tests := []struct {
		name string
		host string
		cert []byte
		key  *ecdsa.PrivateKey
	}{
		{"certificate from another CA", "pgedge-n1-rw", otherCert, otherCertKey},
		{"hostname not in certificate", "pgedge-n2-rw", serverCert, serverKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port := fakeTLSPostgres(t, &tls.Config{
				Certificates: []tls.Certificate{{Certificate: [][]byte{tt.cert}, PrivateKey: tt.key}},
				MinVersion:   tls.VersionTLS13,
			})
			cfg, err := buildConnConfig("127.0.0.1", defaultPort, tt.host, "app", "admin",
				filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt"))
			if err != nil {
				t.Fatal(err)
			}
			cfg.Port = port
			conn, err := pgx.ConnectConfig(context.Background(), cfg)
			if err == nil {
				_ = conn.Close(context.Background())
				t.Fatal("expected the connection to fail")
			}
			if !isCertVerifyError(err) {
				t.Errorf("isCertVerifyError = false for %v", err)
			}
		})
	}

	t.Run("connection refused", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listenerPort(t, ln)
		_ = ln.Close()
		cfg, err := buildConnConfig("127.0.0.1", defaultPort, "pgedge-n1-rw", "app", "admin",
			filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt"))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Port = port
		_, err = pgx.ConnectConfig(context.Background(), cfg)
		if err == nil || isCertVerifyError(err) {
			t.Errorf("want a non-verification error, got %v", err)
		}
	})
}

// shortWaits makes waitReady fast for a test.
func shortWaits(t *testing.T, grace time.Duration) {
	t.Helper()
	oldGrace, oldInterval := verifyGrace, retryInterval
	verifyGrace, retryInterval = grace, 5*time.Millisecond
	t.Cleanup(func() { verifyGrace, retryInterval = oldGrace, oldInterval })
}

var errVerify = fmt.Errorf("failed to connect: %w",
	&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}})

func TestWaitReadyGivesUpOnCertErrors(t *testing.T) {
	shortWaits(t, 50*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	err := waitReady(ctx, "pgedge-n1-rw", func(context.Context) error { return errVerify })
	if err == nil || !strings.Contains(err.Error(), "failed verification") || !strings.Contains(err.Error(), "verifyServerCerts") {
		t.Fatalf("want a verification error that says what to do, got %v", err)
	}
	if ctx.Err() != nil || time.Since(start) > 2*time.Second {
		t.Errorf("gave up after %s, want soon after the grace period", time.Since(start))
	}
}

// A node can serve its old certificate for a few seconds after an upgrade.
func TestWaitReadyRetriesShortCertErrors(t *testing.T) {
	shortWaits(t, time.Minute)
	calls := 0
	err := waitReady(context.Background(), "pgedge-n1-rw", func(context.Context) error {
		calls++
		if calls < 4 {
			return errVerify
		}
		return nil
	})
	if err != nil || calls != 4 {
		t.Errorf("err = %v after %d calls, want nil after 4", err, calls)
	}
}

// Other errors, such as a node that is still starting, are retried until the
// job's timeout, and the timeout says what the last error was.
func TestWaitReadyTimeoutIncludesLastError(t *testing.T) {
	shortWaits(t, time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := waitReady(ctx, "pgedge-n1-rw", func(context.Context) error {
		return errors.New("connection refused")
	})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "last error: connection refused") {
		t.Errorf("got %v", err)
	}
}
