// internal/pg/pg.go
package pg

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultPort     = 5432
	connectTimeout  = 3 * time.Second
	defaultCertPath = "/certificates/admin/tls.crt"
	defaultKeyPath  = "/certificates/admin/tls.key"
	defaultCAPath   = "/certificates/admin/ca.crt"
)

// connectHost returns the host to use for connectivity checks.
// Uses internalHostname if set, otherwise falls back to hostname.
func connectHost(hostname, internalHostname string) string {
	if internalHostname != "" {
		return internalHostname
	}
	return hostname
}

// buildConnConfig creates a pgx connection config that authenticates with a
// TLS client certificate, verifies the server certificate and hostname
// against the CA, and requires TLS 1.3.
func buildConnConfig(host, dbName, user, certPath, keyPath, caPath string) (*pgx.ConnConfig, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load TLS client cert: %w", err)
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read CA cert: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("no CA certificates found in %s", caPath)
	}

	connStr := fmt.Sprintf(
		"host=%s port=%d dbname=%s user=%s sslmode=verify-full connect_timeout=%d",
		host, defaultPort, dbName, user, int(connectTimeout.Seconds()),
	)
	cfg, err := pgx.ParseConfig(connStr)
	if err != nil {
		return nil, fmt.Errorf("parse connection string: %w", err)
	}

	cfg.TLSConfig = &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      roots,
		ServerName:   host,
		MinVersion:   tls.VersionTLS13,
	}

	return cfg, nil
}

// Connect creates a new pgx connection to the given host.
func Connect(ctx context.Context, host, dbName, user string) (*pgx.Conn, error) {
	cfg, err := buildConnConfig(host, dbName, user, defaultCertPath, defaultKeyPath, defaultCAPath)
	if err != nil {
		return nil, err
	}
	return pgx.ConnectConfig(ctx, cfg)
}

// buildPoolConfig creates a pgxpool config, preferring internalHostname when set.
func buildPoolConfig(hostname, internalHostname, dbName, user, certPath, keyPath, caPath string) (*pgxpool.Config, error) {
	host := connectHost(hostname, internalHostname)
	connCfg, err := buildConnConfig(host, dbName, user, certPath, keyPath, caPath)
	if err != nil {
		return nil, err
	}
	poolCfg, err := pgxpool.ParseConfig(connCfg.ConnString())
	if err != nil {
		return nil, fmt.Errorf("parse pool config: %w", err)
	}
	poolCfg.ConnConfig = connCfg
	return poolCfg, nil
}

// ConnectPool creates a new pgxpool connection pool to the node.
// Uses internalHostname if set, otherwise falls back to hostname.
// The pool is safe for concurrent use from multiple goroutines.
func ConnectPool(ctx context.Context, hostname, internalHostname, dbName, user string) (*pgxpool.Pool, error) {
	poolCfg, err := buildPoolConfig(hostname, internalHostname, dbName, user, defaultCertPath, defaultKeyPath, defaultCAPath)
	if err != nil {
		return nil, err
	}
	return pgxpool.NewWithConfig(ctx, poolCfg)
}

// WaitReady polls until PostgreSQL accepts connections on the node.
// Uses internalHostname for the check, falls back to hostname.
func WaitReady(ctx context.Context, hostname, internalHostname, dbName, user string) error {
	host := connectHost(hostname, internalHostname)
	for {
		conn, err := Connect(ctx, host, dbName, user)
		if err == nil {
			conn.Close(ctx)
			slog.Info("node accepting connections", "hostname", hostname)
			return nil
		}
		slog.Info("waiting for node", "hostname", hostname, "error", err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for %s: %w", hostname, ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
}
