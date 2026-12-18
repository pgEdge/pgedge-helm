//go:build integration

package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pgEdge/pgedge-helm/test/pkg/wait"
)

func TestDistributedInstall(t *testing.T) {
	t.Cleanup(func() { uninstallChart(t) })
	installChart(t, "distributed-minimal-values.yaml")

	clusterNames := []string{"pgedge-n1", "pgedge-n2"}

	t.Run("clusters_healthy", func(t *testing.T) {
		for _, name := range clusterNames {
			if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
				t.Errorf("cluster %s not healthy: %v", name, err)
			}
		}
	})

	t.Run("init_spock_job_succeeds", func(t *testing.T) {
		if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
			logs, _ := testKube.Logs("job/pgedge-init-spock")
			t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
		}
	})

	t.Run("certificates_ready", func(t *testing.T) {
		certs := []string{
			"client-ca",
			"streaming-replica-client-cert",
			"pgedge-client-cert",
			"admin-client-cert",
			"app-client-cert",
			"pgedge-n1-server-cert",
			"pgedge-n2-server-cert",
		}
		for _, cert := range certs {
			if err := wait.ForCertReady(testKube, cert, timeout); err != nil {
				t.Errorf("certificate %s not ready: %v", cert, err)
			}
		}
	})

	t.Run("certificates_use_p384", func(t *testing.T) {
		for _, name := range []string{"client-ca-key-pair", "streaming-replica-client-cert", "pgedge-client-cert", "admin-client-cert", "app-client-cert"} {
			cert, err := secretCert(name)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			if key, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || key.Curve != elliptic.P384() {
				t.Errorf("%s: expected an ECDSA P-384 key, got %T", name, cert.PublicKey)
			}
			if cert.SignatureAlgorithm != x509.ECDSAWithSHA384 {
				t.Errorf("%s: expected an ECDSA-SHA384 signature, got %s", name, cert.SignatureAlgorithm)
			}
		}
	})

	t.Run("admin_can_connect", func(t *testing.T) {
		out, err := testKube.ConnectWithCert("pgedge-n1-rw", "admin-client-cert", "admin", "app", "SELECT current_user;")
		if err != nil {
			t.Fatalf("admin cert auth connection failed: %v", err)
		}
		if !strings.Contains(out, "admin") {
			t.Errorf("expected current_user=admin, got: %s", out)
		}
	})

	t.Run("app_can_connect", func(t *testing.T) {
		out, err := testKube.ConnectWithCert("pgedge-n1-rw", "app-client-cert", "app", "app", "SELECT current_user;")
		if err != nil {
			t.Fatalf("app cert auth connection failed: %v", err)
		}
		if !strings.Contains(out, "app") {
			t.Errorf("expected current_user=app, got: %s", out)
		}
	})

	// The chart sets ssl_groups on PostgreSQL 18+ nodes, so a client that
	// offers only the hybrid post-quantum group can still connect, as long as
	// the image's OpenSSL knows the group (3.5 or later). Older 18.x images
	// skip the optional group and use X25519, as the docs describe.
	t.Run("server_offers_pq_key_exchange", func(t *testing.T) {
		// Same rule as templates/cluster.yaml: a pgedge-postgres or
		// pgedge-postgres-internal image tagged 18 or later, not by digest.
		if postgresImg != "" {
			repo, tag, _ := strings.Cut(path.Base(postgresImg), ":")
			major, _ := strconv.Atoi(regexp.MustCompile(`^[0-9]+`).FindString(tag))
			if (repo != "pgedge-postgres" && repo != "pgedge-postgres-internal") || strings.Contains(tag, "@") || major < 18 {
				t.Skipf("the chart only sets ssl_groups on pgEdge Postgres 18+ images, POSTGRES_IMAGE is %s", postgresImg)
			}
		}
		version, err := testKube.Exec("pgedge-n2-1", "postgres", "openssl", "version")
		if err != nil {
			t.Fatalf("openssl version: %v", err)
		}
		if !opensslAtLeast(version, 3, 5) {
			t.Skipf("the image's OpenSSL doesn't support X25519MLKEM768: %s", strings.TrimSpace(version))
		}
		out, err := testKube.Exec("pgedge-n1-1", "postgres", "openssl", "s_client",
			"-starttls", "postgres", "-connect", "pgedge-n2-rw:5432", "-groups", "X25519MLKEM768")
		if err != nil {
			t.Fatalf("TLS handshake offering only X25519MLKEM768 failed: %v", err)
		}
		if !strings.Contains(out, "Negotiated TLS1.3 group: X25519MLKEM768") {
			t.Errorf("expected X25519MLKEM768 key exchange, got: %s", out)
		}
	})

	t.Run("pgedge_replication_user_exists", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod,
					"SELECT rolsuper, rolreplication FROM pg_roles WHERE rolname = 'pgedge';")
				if err != nil {
					t.Fatalf("failed to query pg_roles on %s: %v", pod, err)
				}
				if !strings.Contains(out, "t|t") {
					t.Errorf("pod %s: expected pgedge role with superuser+replication, got: %s", pod, out)
				}
			})
		}
	})

	t.Run("spock_nodes_exist", func(t *testing.T) {
		pods := []string{"pgedge-n1-1", "pgedge-n2-1"}
		for _, pod := range pods {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod, "SELECT node_name FROM spock.node ORDER BY node_name;")
				if err != nil {
					t.Fatalf("failed to query spock.node on %s: %v", pod, err)
				}
				for _, expected := range []string{"n1", "n2"} {
					if !strings.Contains(out, expected) {
						t.Errorf("pod %s: spock.node missing %s, got: %s", pod, expected, out)
					}
				}
			})
		}
	})

	t.Run("spock_node_dsn_uses_hostname", func(t *testing.T) {
		expected := map[string]string{
			"n1": "pgedge-n1-rw",
			"n2": "pgedge-n2-rw",
		}
		pod := "pgedge-n1-1"
		for node, hostname := range expected {
			t.Run(node, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod,
					"SELECT if_dsn FROM spock.node_interface WHERE if_nodeid = (SELECT node_id FROM spock.node WHERE node_name = '"+node+"');")
				if err != nil {
					t.Fatalf("failed to query node interface DSN for %s: %v", node, err)
				}
				if !strings.Contains(out, "host="+hostname) {
					t.Errorf("expected DSN to contain host=%s, got: %s", hostname, out)
				}
			})
		}
	})

	t.Run("subscription_count_and_direction", func(t *testing.T) {
		// 2-node cluster: each node should have exactly 1 subscription (to its peer)
		for _, tc := range []struct {
			pod  string
			peer string
		}{
			{"pgedge-n1-1", "n2"},
			{"pgedge-n2-1", "n1"},
		} {
			t.Run(tc.pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(tc.pod,
					"SELECT count(*) FROM spock.subscription;")
				if err != nil {
					t.Fatalf("failed to query subscription count on %s: %v", tc.pod, err)
				}
				if strings.TrimSpace(out) != "1" {
					t.Errorf("pod %s: expected 1 subscription, got: %s", tc.pod, out)
				}

				out, err = testKube.ExecSQL(tc.pod,
					"SELECT sub_enabled FROM spock.subscription WHERE sub_name LIKE '%"+tc.peer+"%';")
				if err != nil {
					t.Fatalf("failed to query subscription for peer %s on %s: %v", tc.peer, tc.pod, err)
				}
				if !strings.Contains(out, "t") {
					t.Errorf("pod %s: expected enabled subscription to %s, got: %s", tc.pod, tc.peer, out)
				}
			})
		}
	})

	t.Run("replication_slots_exist", func(t *testing.T) {
		// Each node acts as a provider for its peer's subscription,
		// so each primary should have exactly 1 logical replication slot.
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod,
					"SELECT count(*) FROM pg_replication_slots WHERE slot_type = 'logical';")
				if err != nil {
					t.Fatalf("failed to query replication slots on %s: %v", pod, err)
				}
				if strings.TrimSpace(out) != "1" {
					t.Errorf("pod %s: expected 1 logical replication slot, got: %s", pod, out)
				}
			})
		}
	})

	t.Run("data_replicates", func(t *testing.T) {
		_, err := testKube.ExecSQL("pgedge-n1-1",
			"CREATE TABLE test_repl (id int PRIMARY KEY, val text);")
		if err != nil {
			t.Fatalf("failed to create test table: %v", err)
		}

		_, err = testKube.ExecSQL("pgedge-n1-1",
			"INSERT INTO test_repl VALUES (1, 'from-n1');")
		if err != nil {
			t.Fatalf("failed to insert on n1: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		t.Run("replicate_to_n2", func(t *testing.T) {
			err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
				out, err := testKube.ExecSQL("pgedge-n2-1", "SELECT val FROM test_repl WHERE id = 1;")
				if err != nil {
					return false, nil
				}
				return strings.Contains(out, "from-n1"), nil
			})
			if err != nil {
				t.Error("row did not replicate to n2 within timeout")
			}
		})

		_, err = testKube.ExecSQL("pgedge-n2-1",
			"INSERT INTO test_repl VALUES (2, 'from-n2');")
		if err != nil {
			t.Fatalf("failed to insert on n2: %v", err)
		}

		t.Run("active_active_n1", func(t *testing.T) {
			err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
				out, err := testKube.ExecSQL("pgedge-n1-1", "SELECT val FROM test_repl WHERE id = 2;")
				if err != nil {
					return false, nil
				}
				return strings.Contains(out, "from-n2"), nil
			})
			if err != nil {
				t.Error("active-active row did not replicate to n1")
			}
		})
	})

	t.Run("spock_connections_verify_server", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod, `
					SELECT count(*) FILTER (WHERE i.if_dsn NOT LIKE '%sslmode=verify-full%'
						OR i.if_dsn NOT LIKE '%sslrootcert=%'
						OR i.if_dsn NOT LIKE '%ssl_min_protocol_version=TLSv1.3%')
					FROM spock.subscription s
					JOIN spock.node_interface i ON i.if_id = s.sub_origin_if;`)
				if err != nil {
					t.Fatalf("failed to query subscription DSNs on %s: %v", pod, err)
				}
				if strings.TrimSpace(out) != "0" {
					t.Errorf("pod %s: %s subscription(s) don't verify the server with TLS 1.3", pod, strings.TrimSpace(out))
				}

				// The provider side of each Spock connection is a walsender.
				out, err = testKube.ExecSQL(pod, `
					SELECT string_agg(DISTINCT coalesce(l.version, 'none'), ',')
					FROM pg_stat_activity a
					JOIN pg_stat_ssl l USING (pid)
					WHERE a.backend_type = 'walsender' AND a.application_name LIKE 'spk_%';`)
				if err != nil {
					t.Fatalf("failed to query pg_stat_ssl on %s: %v", pod, err)
				}
				if strings.TrimSpace(out) != "TLSv1.3" {
					t.Errorf("pod %s: Spock connections use %q, want TLSv1.3", pod, strings.TrimSpace(out))
				}
			})
		}
	})

	t.Run("server_certificate_hostname_checked", func(t *testing.T) {
		// The pod IP isn't in the server certificate, so verify-full must
		// refuse it, while the service name in the certificate is accepted.
		check := `psql "host=%s dbname=app user=pgedge sslmode=verify-full sslrootcert=/projected/pgedge/certificates/ca.crt sslcert=/projected/pgedge/certificates/tls.crt sslkey=/projected/pgedge/certificates/tls.key" -tAc 'SELECT 1'`
		out, err := testKube.Exec("pgedge-n1-1", "postgres", "sh", "-c", fmt.Sprintf(check, "pgedge-n2-rw"))
		if err != nil || strings.TrimSpace(out) != "1" {
			t.Errorf("verify-full to pgedge-n2-rw failed: %v: %s", err, out)
		}

		raw, err := testKube.GetJSON("pod", "pgedge-n2-1")
		var pod struct {
			Status struct {
				PodIP string `json:"podIP"`
			} `json:"status"`
		}
		if err == nil {
			err = json.Unmarshal(raw, &pod)
		}
		podIP := pod.Status.PodIP
		if err != nil || podIP == "" {
			t.Fatalf("failed to get pgedge-n2-1 pod IP: %v", err)
		}
		_, err = testKube.Exec("pgedge-n1-1", "postgres", "sh", "-c", fmt.Sprintf(check, podIP))
		if err == nil || !strings.Contains(err.Error(), "does not match host name") {
			t.Errorf("expected a host name mismatch for pod IP %s, got: %v", podIP, err)
		}
	})

	t.Run("idempotent_upgrade", func(t *testing.T) {
		// Point sub_n1_n2 at an interface with the connection string older
		// chart versions used, which doesn't verify the server. The upgrade
		// must switch it to the current one.
		legacy := "host=pgedge-n1-rw dbname=app user=pgedge sslcert=/projected/pgedge/certificates/tls.crt sslkey=/projected/pgedge/certificates/tls.key sslmode=require port=5432"
		_, err := testKube.ExecSQL("pgedge-n2-1", fmt.Sprintf(`
			SELECT spock.node_add_interface('n1', 'legacy', '%s');
			SELECT spock.sub_alter_interface('sub_n1_n2', 'legacy');`, legacy))
		if err != nil {
			t.Fatalf("failed to switch sub_n1_n2 to a legacy interface: %v", err)
		}

		upgradeChart(t, "distributed-minimal-values.yaml")

		t.Run("clusters_healthy", func(t *testing.T) {
			for _, name := range clusterNames {
				if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
					t.Errorf("cluster %s not healthy after upgrade: %v", name, err)
				}
			}
		})

		t.Run("init_spock_succeeds", func(t *testing.T) {
			if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
				logs, _ := testKube.Logs("job/pgedge-init-spock")
				t.Fatalf("init-spock job failed after upgrade: %v\nlogs:\n%s", err, logs)
			}
		})

		t.Run("replication_still_works", func(t *testing.T) {
			_, err := testKube.ExecSQL("pgedge-n1-1",
				"INSERT INTO test_repl VALUES (3, 'after-upgrade');")
			if err != nil {
				t.Fatalf("failed to insert after upgrade: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			err = wait.Until(ctx, 2*time.Second, func() (bool, error) {
				out, err := testKube.ExecSQL("pgedge-n2-1",
					"SELECT val FROM test_repl WHERE id = 3;")
				if err != nil {
					return false, nil
				}
				return strings.Contains(out, "after-upgrade"), nil
			})
			if err != nil {
				t.Error("replication broken after idempotent upgrade")
			}
		})

		t.Run("legacy_connection_string_migrated", func(t *testing.T) {
			out, err := testKube.ExecSQL("pgedge-n2-1", `
				SELECT i.if_name <> 'legacy', i.if_dsn LIKE '%sslmode=verify-full%',
					(SELECT count(*) FROM spock.node_interface WHERE if_name = 'legacy')
				FROM spock.subscription s
				JOIN spock.node_interface i ON i.if_id = s.sub_origin_if
				WHERE s.sub_name = 'sub_n1_n2';`)
			if err != nil {
				t.Fatalf("failed to query sub_n1_n2 interface: %v", err)
			}
			if strings.TrimSpace(out) != "t|t|0" {
				t.Errorf("expected sub_n1_n2 on a new verify-full interface and the legacy one dropped, got: %s", out)
			}
		})
	})

	// Turning verifyServerCerts off moves the subscriptions back to
	// sslmode=require, and turning it on again moves them to verify-full.
	for i, step := range []struct{ values, sslmode string }{
		{"distributed-verify-off-values.yaml", "require"},
		{"distributed-minimal-values.yaml", "verify-full"},
	} {
		t.Run("verify_server_certs_"+step.sslmode, func(t *testing.T) {
			upgradeChart(t, step.values)
			if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
				logs, _ := testKube.Logs("job/pgedge-init-spock")
				t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
			}

			pods := []string{"pgedge-n1-1", "pgedge-n2-1"}
			for _, pod := range pods {
				out, err := testKube.ExecSQL(pod, `
					SELECT string_agg(DISTINCT substring(i.if_dsn from 'sslmode=([a-z-]+)'), ',')
					FROM spock.subscription s
					JOIN spock.node_interface i ON i.if_id = s.sub_origin_if;`)
				if err != nil {
					t.Fatalf("failed to query subscription DSNs on %s: %v", pod, err)
				}
				if got := strings.TrimSpace(out); got != step.sslmode {
					t.Errorf("pod %s: subscriptions use sslmode=%s, want %s", pod, got, step.sslmode)
				}
			}

			// Write on each node and wait for the row on the other one.
			for j, pod := range pods {
				id := 100 + 10*i + j
				if _, err := testKube.ExecSQL(pod, fmt.Sprintf("INSERT INTO test_repl VALUES (%d, 'verify-%s');", id, step.sslmode)); err != nil {
					t.Fatalf("failed to insert on %s: %v", pod, err)
				}
				other := pods[1-j]
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
					out, err := testKube.ExecSQL(other, fmt.Sprintf("SELECT count(*) FROM test_repl WHERE id = %d;", id))
					return err == nil && strings.TrimSpace(out) == "1", nil
				})
				cancel()
				if err != nil {
					t.Errorf("row %d written on %s didn't reach %s", id, pod, other)
				}
			}
		})
	}

	// cert-manager renews the CA with the same key but a new certificate, and
	// doesn't update the ca.crt copies in the client certificate secrets. Once
	// the old CA certificate expires, a client that trusts such a copy
	// rejects every server. Spock and init-spock read ca.crt from the CA
	// secret instead, so after a renewal the pods pick up the new CA
	// certificate without a restart, and connections keep verifying.
	t.Run("ca_renewal", func(t *testing.T) {
		pods := []string{"pgedge-n1-1", "pgedge-n2-1"}
		uids := map[string]string{}
		for _, pod := range pods {
			uids[pod] = podUID(t, pod)
		}
		before := secretCertSerial(t, "client-ca-key-pair", "ca.crt")

		patch := fmt.Sprintf(`{"status":{"conditions":[{"type":"Issuing","status":"True","reason":"ManuallyTriggered","message":"ca_renewal test","lastTransitionTime":%q}]}}`,
			time.Now().UTC().Format(time.RFC3339))
		if err := testKube.PatchStatus("certificate", "client-ca", patch); err != nil {
			t.Fatalf("trigger CA renewal: %v", err)
		}
		var renewed string
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
			renewed = secretCertSerial(t, "client-ca-key-pair", "ca.crt")
			return renewed != before, nil
		}); err != nil {
			t.Fatalf("CA wasn't renewed: %v", err)
		}
		t.Logf("CA renewed: %s -> %s; ca.crt copy in pgedge-client-cert: %s", before, renewed, secretCertSerial(t, "pgedge-client-cert", "ca.crt"))

		// The kubelet refreshes projected secrets within about a minute.
		for _, pod := range pods {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			var got string
			err := wait.Until(ctx, 5*time.Second, func() (bool, error) {
				out, err := testKube.Exec(pod, "postgres", "cat", "/projected/pgedge/certificates/ca.crt")
				if err != nil {
					return false, nil
				}
				got = pemSerial(t, out)
				return got == renewed, nil
			})
			cancel()
			if err != nil {
				t.Fatalf("%s: Spock's ca.crt has serial %s, want the renewed CA %s", pod, got, renewed)
			}
			if uid := podUID(t, pod); uid != uids[pod] {
				t.Errorf("%s restarted after the CA renewal", pod)
			}
		}

		// New Spock connections verify with the renewed CA certificate.
		for _, sub := range []struct{ pod, name string }{{"pgedge-n1-1", "sub_n2_n1"}, {"pgedge-n2-1", "sub_n1_n2"}} {
			if _, err := testKube.ExecSQL(sub.pod, fmt.Sprintf("SELECT spock.sub_disable('%s'); SELECT spock.sub_enable('%s');", sub.name, sub.name)); err != nil {
				t.Fatalf("reconnect %s: %v", sub.name, err)
			}
		}
		for j, pod := range pods {
			id := 200 + j
			if _, err := testKube.ExecSQL(pod, fmt.Sprintf("INSERT INTO test_repl VALUES (%d, 'ca-renewal');", id)); err != nil {
				t.Fatalf("failed to insert on %s: %v", pod, err)
			}
			other := pods[1-j]
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
				out, err := testKube.ExecSQL(other, fmt.Sprintf("SELECT count(*) FROM test_repl WHERE id = %d;", id))
				return err == nil && strings.TrimSpace(out) == "1", nil
			})
			cancel()
			if err != nil {
				t.Errorf("row %d written on %s didn't reach %s after the reconnect", id, pod, other)
			}
		}

		// init-spock reads the same CA secret.
		upgradeChart(t, "distributed-minimal-values.yaml")
		if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
			logs, _ := testKube.Logs("job/pgedge-init-spock")
			t.Fatalf("init-spock job failed after the CA renewal: %v\nlogs:\n%s", err, logs)
		}
	})
}

// secretCertSerial returns the serial number of the certificate stored under
// key in a secret.
func secretCertSerial(t *testing.T, secret, key string) string {
	t.Helper()
	out, err := testKube.GetJSON("secret", secret)
	if err != nil {
		t.Fatalf("get secret %s: %v", secret, err)
	}
	var s struct {
		Data map[string][]byte `json:"data"`
	}
	if err := json.Unmarshal(out, &s); err != nil {
		t.Fatalf("parse secret %s: %v", secret, err)
	}
	return pemSerial(t, string(s.Data[key]))
}

// pemSerial returns the serial number of a PEM certificate, in hex.
func pemSerial(t *testing.T, data string) string {
	t.Helper()
	block, _ := pem.Decode([]byte(data))
	if block == nil {
		t.Fatalf("no PEM certificate in %q", data)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	return cert.SerialNumber.Text(16)
}

func podUID(t *testing.T, pod string) string {
	t.Helper()
	out, err := testKube.GetJSON("pod", pod)
	if err != nil {
		t.Fatalf("get pod %s: %v", pod, err)
	}
	var p struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatalf("parse pod %s: %v", pod, err)
	}
	return p.Metadata.UID
}

func TestCustomDatabaseInstall(t *testing.T) {
	t.Cleanup(func() { uninstallChart(t) })
	installChart(t, "custom-database-values.yaml")

	t.Run("cluster_healthy", func(t *testing.T) {
		if err := wait.ForClusterHealthy(testKube, "pgedge-n1", timeout); err != nil {
			t.Fatalf("cluster pgedge-n1 not healthy: %v", err)
		}
	})

	t.Run("init_spock_job_succeeds", func(t *testing.T) {
		if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
			logs, _ := testKube.Logs("job/pgedge-init-spock")
			t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
		}
	})

	t.Run("certificates_ready", func(t *testing.T) {
		for _, cert := range []string{"admin-client-cert", "app-client-cert"} {
			if err := wait.ForCertReady(testKube, cert, timeout); err != nil {
				t.Fatalf("certificate %s not ready: %v", cert, err)
			}
		}
	})

	t.Run("custom_admin_can_connect", func(t *testing.T) {
		out, err := testKube.ConnectWithCert("pgedge-n1-rw", "admin-client-cert", "dbadmin", "mydb", "SELECT current_user;")
		if err != nil {
			t.Fatalf("dbadmin cert auth connection failed: %v", err)
		}
		if !strings.Contains(out, "dbadmin") {
			t.Errorf("expected current_user=dbadmin, got: %s", out)
		}
	})

	t.Run("custom_owner_can_connect", func(t *testing.T) {
		out, err := testKube.ConnectWithCert("pgedge-n1-rw", "app-client-cert", "myuser", "mydb", "SELECT current_user;")
		if err != nil {
			t.Fatalf("myuser cert auth connection failed: %v", err)
		}
		if !strings.Contains(out, "myuser") {
			t.Errorf("expected current_user=myuser, got: %s", out)
		}
	})

	t.Run("spock_initialized_on_custom_db", func(t *testing.T) {
		pod := getPodName("pgedge-n1")
		out, err := testKube.ExecSQLWith(pod, "SELECT node_name FROM spock.node;", "dbadmin", "mydb")
		if err != nil {
			t.Fatalf("failed to query spock.node on mydb: %v", err)
		}
		if !strings.Contains(out, "n1") {
			t.Errorf("expected spock node n1 registered on mydb, got: %s", out)
		}
	})

	t.Run("default_app_database_does_not_exist", func(t *testing.T) {
		pod := getPodName("pgedge-n1")
		out, err := testKube.ExecSQLWith(pod,
			"SELECT 1 FROM pg_database WHERE datname = 'app';", "dbadmin", "mydb")
		if err != nil {
			t.Fatalf("failed to query pg_database: %v", err)
		}
		if strings.Contains(out, "1") {
			t.Error("expected 'app' database to not exist, but it does")
		}
	})
}

func TestDistributedHAInstall(t *testing.T) {
	t.Cleanup(func() { uninstallChart(t) })
	installChart(t, "distributed-ha-values.yaml")

	clusterNames := []string{"pgedge-n1", "pgedge-n2"}

	t.Run("clusters_healthy", func(t *testing.T) {
		for _, name := range clusterNames {
			if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
				t.Errorf("cluster %s not healthy: %v", name, err)
			}
		}
	})

	t.Run("init_spock_job_succeeds", func(t *testing.T) {
		if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
			logs, _ := testKube.Logs("job/pgedge-init-spock")
			t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
		}
	})

	t.Run("spock_nodes_exist", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod, "SELECT node_name FROM spock.node ORDER BY node_name;")
				if err != nil {
					t.Fatalf("failed to query spock.node on %s: %v", pod, err)
				}
				for _, expected := range []string{"n1", "n2"} {
					if !strings.Contains(out, expected) {
						t.Errorf("pod %s: spock.node missing %s, got: %s", pod, expected, out)
					}
				}
			})
		}
	})

	t.Run("subscriptions_established", func(t *testing.T) {
		for _, tc := range []struct {
			pod  string
			peer string
		}{
			{"pgedge-n1-1", "n2"},
			{"pgedge-n2-1", "n1"},
		} {
			t.Run(tc.pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(tc.pod,
					"SELECT count(*) FROM spock.subscription;")
				if err != nil {
					t.Fatalf("failed to query subscription count on %s: %v", tc.pod, err)
				}
				if strings.TrimSpace(out) != "1" {
					t.Errorf("pod %s: expected 1 subscription, got: %s", tc.pod, out)
				}
			})
		}
	})

	t.Run("replication_slots_exist", func(t *testing.T) {
		// Each node acts as a provider for its peer's subscription,
		// so each primary should have exactly 1 logical replication slot.
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod,
					"SELECT count(*) FROM pg_replication_slots WHERE slot_type = 'logical';")
				if err != nil {
					t.Fatalf("failed to query replication slots on %s: %v", pod, err)
				}
				if strings.TrimSpace(out) != "1" {
					t.Errorf("pod %s: expected 1 logical replication slot, got: %s", pod, out)
				}
			})
		}
	})

	t.Run("data_replicates_with_replicas", func(t *testing.T) {
		_, err := testKube.ExecSQL("pgedge-n1-1",
			"CREATE TABLE test_ha (id int PRIMARY KEY, val text);")
		if err != nil {
			t.Fatalf("failed to create test table: %v", err)
		}

		_, err = testKube.ExecSQL("pgedge-n1-1",
			"INSERT INTO test_ha VALUES (1, 'from-n1');")
		if err != nil {
			t.Fatalf("failed to insert on n1: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		t.Run("replicate_to_n2", func(t *testing.T) {
			err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
				out, err := testKube.ExecSQL("pgedge-n2-1", "SELECT val FROM test_ha WHERE id = 1;")
				if err != nil {
					return false, nil
				}
				return strings.Contains(out, "from-n1"), nil
			})
			if err != nil {
				t.Error("row did not replicate to n2 within timeout")
			}
		})

		_, err = testKube.ExecSQL("pgedge-n2-1",
			"INSERT INTO test_ha VALUES (2, 'from-n2');")
		if err != nil {
			t.Fatalf("failed to insert on n2: %v", err)
		}

		t.Run("active_active_n1", func(t *testing.T) {
			err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
				out, err := testKube.ExecSQL("pgedge-n1-1", "SELECT val FROM test_ha WHERE id = 2;")
				if err != nil {
					return false, nil
				}
				return strings.Contains(out, "from-n2"), nil
			})
			if err != nil {
				t.Error("active-active row did not replicate to n1")
			}
		})
	})
}

func TestSingleNodeInstall(t *testing.T) {
	t.Cleanup(func() { uninstallChart(t) })
	installChart(t, "single-node-minimal-values.yaml")

	t.Run("cluster_healthy", func(t *testing.T) {
		if err := wait.ForClusterHealthy(testKube, "pgedge-n1", timeout); err != nil {
			t.Fatalf("cluster pgedge-n1 not healthy: %v", err)
		}
	})

	t.Run("init_spock_job_succeeds", func(t *testing.T) {
		if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
			logs, _ := testKube.Logs("job/pgedge-init-spock")
			t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
		}
	})

	t.Run("spock_node_registered", func(t *testing.T) {
		pod := getPodName("pgedge-n1")
		out, err := testKube.ExecSQL(pod, "SELECT node_name FROM spock.node;")
		if err != nil {
			t.Fatalf("failed to query spock.node: %v", err)
		}
		if !strings.Contains(out, "n1") {
			t.Errorf("expected spock node n1 registered, got: %s", out)
		}
	})

	t.Run("no_subscriptions", func(t *testing.T) {
		pod := getPodName("pgedge-n1")
		out, err := testKube.ExecSQL(pod, "SELECT count(*) FROM spock.subscription;")
		if err != nil {
			t.Fatalf("failed to query subscription count: %v", err)
		}
		if strings.TrimSpace(out) != "0" {
			t.Errorf("expected 0 subscriptions for single node, got: %s", out)
		}
	})

	t.Run("certificates_ready", func(t *testing.T) {
		certs := []string{
			"client-ca",
			"streaming-replica-client-cert",
			"pgedge-client-cert",
			"admin-client-cert",
			"app-client-cert",
		}
		for _, cert := range certs {
			if err := wait.ForCertReady(testKube, cert, timeout); err != nil {
				t.Errorf("certificate %s not ready: %v", cert, err)
			}
		}
	})

	t.Run("admin_can_connect", func(t *testing.T) {
		out, err := testKube.ConnectWithCert("pgedge-n1-rw", "admin-client-cert", "admin", "app", "SELECT current_user;")
		if err != nil {
			t.Fatalf("admin cert auth connection failed: %v", err)
		}
		if !strings.Contains(out, "admin") {
			t.Errorf("expected current_user=admin, got: %s", out)
		}
	})
}

// secretCert parses the tls.crt certificate from a TLS secret.
func secretCert(name string) (*x509.Certificate, error) {
	out, err := testKube.GetJSON("secret", name)
	if err != nil {
		return nil, err
	}
	var secret struct {
		Data map[string][]byte `json:"data"`
	}
	if err := json.Unmarshal(out, &secret); err != nil {
		return nil, err
	}
	block, _ := pem.Decode(secret.Data["tls.crt"])
	if block == nil {
		return nil, fmt.Errorf("no PEM certificate in tls.crt")
	}
	return x509.ParseCertificate(block.Bytes)
}

// opensslAtLeast reports whether the output of "openssl version", such as
// "OpenSSL 3.5.1 1 Jul 2025", is at least major.minor.
func opensslAtLeast(version string, major, minor int) bool {
	m := regexp.MustCompile(`OpenSSL (\d+)\.(\d+)`).FindStringSubmatch(version)
	if m == nil {
		return false
	}
	gotMajor, _ := strconv.Atoi(m[1])
	gotMinor, _ := strconv.Atoi(m[2])
	return gotMajor > major || (gotMajor == major && gotMinor >= minor)
}
