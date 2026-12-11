// internal/pg/pg_test.go
package pg

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBuildConnConfig(t *testing.T) {
	certPath, keyPath, caPath := generateTempCerts(t)

	cfg, err := buildConnConfig("pgedge-n1-rw", "app", "admin", certPath, keyPath, caPath)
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
	_, err := buildConnConfig("host", "db", "user",
		"/nonexistent/tls.crt", "/nonexistent/tls.key", "/nonexistent/ca.crt")
	if err == nil {
		t.Error("expected error for missing cert files")
	}
}

func TestBuildConnConfigMissingCA(t *testing.T) {
	certPath, keyPath, _ := generateTempCerts(t)
	_, err := buildConnConfig("host", "db", "user", certPath, keyPath, "/nonexistent/ca.crt")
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
	_, err := buildConnConfig("host", "db", "user", certPath, keyPath, empty)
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
	otherCA, otherKey := newCA(t, "other-ca")
	otherCert, otherCertKey := issue(t, otherCA, otherKey, x509.ExtKeyUsageServerAuth, "", "pgedge-n1-rw")

	tests := []struct {
		name       string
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := buildConnConfig(tt.host, "app", "admin",
				filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt"))
			if err != nil {
				t.Fatalf("buildConnConfig: %v", err)
			}
			server := tls.Certificate{Certificate: [][]byte{tt.cert}, PrivateKey: tt.key}
			version, err := handshake(t, cfg.TLSConfig, &tls.Config{
				Certificates: []tls.Certificate{server},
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
	host := connectHost("external", "internal")
	if host != "internal" {
		t.Errorf("expected internal, got %q", host)
	}

	host = connectHost("external", "")
	if host != "external" {
		t.Errorf("expected external, got %q", host)
	}
}

func TestBuildPoolConfigPrefersInternalHostname(t *testing.T) {
	certPath, keyPath, caPath := generateTempCerts(t)

	cfg, err := buildPoolConfig("external.example.com", "pgedge-n1-rw",
		"app", "admin", certPath, keyPath, caPath)
	if err != nil {
		t.Fatalf("buildPoolConfig: %v", err)
	}
	if cfg.ConnConfig.Host != "pgedge-n1-rw" {
		t.Errorf("Host: got %q, want internalHostname pgedge-n1-rw", cfg.ConnConfig.Host)
	}
	if cfg.ConnConfig.TLSConfig.ServerName != "pgedge-n1-rw" {
		t.Errorf("ServerName: got %q, want pgedge-n1-rw", cfg.ConnConfig.TLSConfig.ServerName)
	}
}

func TestBuildPoolConfigFallsBackToHostname(t *testing.T) {
	certPath, keyPath, caPath := generateTempCerts(t)

	cfg, err := buildPoolConfig("external.example.com", "",
		"app", "admin", certPath, keyPath, caPath)
	if err != nil {
		t.Fatalf("buildPoolConfig: %v", err)
	}
	if cfg.ConnConfig.Host != "external.example.com" {
		t.Errorf("Host: got %q, want hostname external.example.com", cfg.ConnConfig.Host)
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

func issue(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, usage x509.ExtKeyUsage, cn string, dnsNames ...string) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     dnsNames,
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
