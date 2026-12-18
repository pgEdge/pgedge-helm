// internal/pg/pg.go
package pg

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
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

// VerifyServerCerts makes the job verify server certificates. The job sets it
// from the chart's pgEdge.verifyServerCerts value.
var VerifyServerCerts = true

// buildConnConfig creates a pgx connection config that connects to host,
// authenticates with a TLS client certificate, verifies the server
// certificate against the CA and serverName, and requires TLS 1.3. With
// VerifyServerCerts off, it only encrypts, like libpq's sslmode=require.
//
// serverName is the node's hostname even when host is its internalHostname:
// Spock connects to the hostname and verifies the certificate against it, so
// checking the same name here makes the job fail before it moves a
// subscription to a connection string that Spock can't verify.
func buildConnConfig(host, serverName, dbName, user, certPath, keyPath, caPath string) (*pgx.ConnConfig, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load TLS client cert: %w", err)
	}
	if !VerifyServerCerts {
		cfg, err := pgx.ParseConfig(fmt.Sprintf(
			"host=%s port=%d dbname=%s user=%s sslmode=require connect_timeout=%d",
			host, defaultPort, dbName, user, int(connectTimeout.Seconds()),
		))
		if err != nil {
			return nil, fmt.Errorf("parse connection string: %w", err)
		}
		cfg.TLSConfig = &tls.Config{
			Certificates:       []tls.Certificate{cert},
			InsecureSkipVerify: true, //nolint:gosec // G402: the user turned off verifyServerCerts; matches libpq sslmode=require
			MinVersion:         tls.VersionTLS12,
		}
		return cfg, nil
	}
	caPEM, err := os.ReadFile(caPath) //nolint:gosec // G304: caPath is the CA file mounted into the init-spock pod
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
		ServerName:   serverName,
		MinVersion:   tls.VersionTLS13,
	}

	return cfg, nil
}

// Connect creates a new pgx connection to host, verifying the server
// certificate against serverName.
func Connect(ctx context.Context, host, serverName, dbName, user string) (*pgx.Conn, error) {
	cfg, err := buildConnConfig(host, serverName, dbName, user, defaultCertPath, defaultKeyPath, defaultCAPath)
	if err != nil {
		return nil, err
	}
	return pgx.ConnectConfig(ctx, cfg)
}

// buildPoolConfig creates a pgxpool config that connects to internalHostname
// when set and verifies the server certificate against hostname.
func buildPoolConfig(hostname, internalHostname, dbName, user, certPath, keyPath, caPath string) (*pgxpool.Config, error) {
	host := connectHost(hostname, internalHostname)
	connCfg, err := buildConnConfig(host, hostname, dbName, user, certPath, keyPath, caPath)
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

// verifyGrace is how long WaitReady keeps retrying while a node's server
// certificate fails verification. Right after an upgrade that turns
// verification on, a node can serve its old certificate for a few seconds,
// until cert-manager issues the new one and CloudNativePG loads it. A failure
// that lasts longer is a configuration problem that retrying won't fix.
var verifyGrace = 2 * time.Minute

// retryInterval is how long WaitReady waits between attempts.
var retryInterval = 3 * time.Second

// isCertVerifyError reports whether err is a failure to verify the server's
// certificate: not signed by the CA, or not valid for the hostname.
func isCertVerifyError(err error) bool {
	var certErr *tls.CertificateVerificationError
	return errors.As(err, &certErr)
}

// WaitReady polls until PostgreSQL accepts connections on the node.
// Connects to internalHostname when set, falls back to hostname, and verifies
// the server certificate against hostname. It gives up early when the server
// certificate keeps failing verification.
func WaitReady(ctx context.Context, hostname, internalHostname, dbName, user string) error {
	host := connectHost(hostname, internalHostname)
	return waitReady(ctx, hostname, func(ctx context.Context) error {
		conn, err := Connect(ctx, host, hostname, dbName, user)
		if err == nil {
			_ = conn.Close(ctx)
		}
		return err
	})
}

func waitReady(ctx context.Context, hostname string, connect func(context.Context) error) error {
	var verifyFailingSince time.Time
	for {
		err := connect(ctx)
		if err == nil {
			slog.Info("node accepting connections", "hostname", hostname)
			return nil
		}
		if isCertVerifyError(err) {
			if verifyFailingSince.IsZero() {
				verifyFailingSince = time.Now()
			}
			if time.Since(verifyFailingSince) >= verifyGrace {
				return fmt.Errorf("server certificate of %s failed verification for %s: %w. "+
					"Each node must serve a certificate that is signed by the CA in the client certificates' ca.crt and covers its hostname. "+
					"Fix the node's certificates.serverTLSSecret, or set pgEdge.verifyServerCerts to false",
					hostname, verifyGrace, err)
			}
			slog.Warn("waiting for node: server certificate failed verification", "hostname", hostname, "error", err)
		} else {
			verifyFailingSince = time.Time{}
			slog.Info("waiting for node", "hostname", hostname, "error", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for %s: %w (last error: %w)", hostname, ctx.Err(), err)
		case <-time.After(retryInterval):
		}
	}
}
