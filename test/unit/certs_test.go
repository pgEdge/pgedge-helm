//go:build unit

package unit

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestCertsProvisionedByDefault(t *testing.T) {
	objects := renderTemplate(t, "distributed-values.yaml")

	issuers := filterByKind(objects, "Issuer")
	if len(issuers) != 2 {
		t.Errorf("expected 2 Issuers, got %d", len(issuers))
	}

	certs := filterByKind(objects, "Certificate")
	// 5 certificates: client-ca, streaming-replica, pgedge, admin, app
	if len(certs) != 5 {
		t.Errorf("expected 5 Certificates, got %d", len(certs))
	}
}

func TestCertsSkippedWhenDisabled(t *testing.T) {
	objects := renderTemplate(t, "no-certs-values.yaml")

	issuers := filterByKind(objects, "Issuer")
	if len(issuers) != 0 {
		t.Errorf("expected 0 Issuers, got %d", len(issuers))
	}

	certs := filterByKind(objects, "Certificate")
	if len(certs) != 0 {
		t.Errorf("expected 0 Certificates, got %d", len(certs))
	}
}

// certKey returns the privateKey algorithm, size and rotationPolicy of a rendered Certificate.
func certKey(t *testing.T, objects []unstructured.Unstructured, name string) (string, int64, string) {
	t.Helper()
	cert := findByKindAndName(objects, "Certificate", name)
	if cert == nil {
		t.Fatalf("Certificate %s not rendered", name)
	}
	size, _, _ := unstructured.NestedInt64(cert.Object, "spec", "privateKey", "size")
	return getNestedString(cert, "spec", "privateKey", "algorithm"), size,
		getNestedString(cert, "spec", "privateKey", "rotationPolicy")
}

func TestCertKeysUseP384(t *testing.T) {
	objects := renderTemplate(t, "distributed-values.yaml")

	if alg, size, rot := certKey(t, objects, "client-ca"); alg != "ECDSA" || size != 384 || rot != "Never" {
		t.Errorf("client-ca: expected ECDSA 384 Never, got %s %d %s", alg, size, rot)
	}
	for _, name := range []string{"streaming-replica-client-cert", "pgedge-client-cert", "admin-client-cert", "app-client-cert"} {
		if alg, size, rot := certKey(t, objects, name); alg != "ECDSA" || size != 384 || rot != "Always" {
			t.Errorf("%s: expected ECDSA 384 Always, got %s %d %s", name, alg, size, rot)
		}
	}
}

func TestCAKeySizeOverride(t *testing.T) {
	objects := renderTemplate(t, "ca-key-size-256-values.yaml")

	if _, size, _ := certKey(t, objects, "client-ca"); size != 256 {
		t.Errorf("client-ca: expected size 256, got %d", size)
	}
	if _, size, _ := certKey(t, objects, "pgedge-client-cert"); size != 384 {
		t.Errorf("pgedge-client-cert: expected size 384 regardless of caKeySize, got %d", size)
	}
}

func TestInvalidCAKeySizeRejected(t *testing.T) {
	output := renderTemplateExpectError(t, "invalid-ca-key-size-values.yaml")
	if !strings.Contains(output, "pgEdge.caKeySize must be 256 or 384") {
		t.Errorf("expected caKeySize validation error, got:\n%s", output)
	}
}
