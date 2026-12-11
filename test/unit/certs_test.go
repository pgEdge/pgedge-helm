//go:build unit

package unit

import (
	"slices"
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
	// 5 certificates: client-ca, streaming-replica, pgedge, admin, app,
	// plus a server certificate per node
	if len(certs) != 8 {
		t.Errorf("expected 8 Certificates, got %d", len(certs))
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

func TestServerCertPerNode(t *testing.T) {
	objects := renderTemplate(t, "distributed-values.yaml")

	for _, node := range []string{"n1", "n2", "n3"} {
		cluster := "pgedge-" + node
		assertServerCert(t, objects, cluster)

		c := findByKindAndName(objects, "Cluster", cluster)
		if got := getNestedString(c, "spec", "certificates", "serverTLSSecret"); got != cluster+"-server-cert" {
			t.Errorf("%s: serverTLSSecret %q", node, got)
		}
		if got := getNestedString(c, "spec", "certificates", "serverCASecret"); got != "client-ca-key-pair" {
			t.Errorf("%s: serverCASecret %q, want client-ca-key-pair", node, got)
		}
	}
}

// assertServerCert checks the chart's server Certificate for a cluster.
func assertServerCert(t *testing.T, objects []unstructured.Unstructured, cluster string) {
	t.Helper()
	cert := findByKindAndName(objects, "Certificate", cluster+"-server-cert")
	if cert == nil {
		t.Fatalf("no server Certificate for %s", cluster)
	}
	if got := getNestedString(cert, "spec", "issuerRef", "name"); got != "client-ca-issuer" {
		t.Errorf("%s: issuer %q, want client-ca-issuer", cluster, got)
	}
	if got := getNestedString(cert, "spec", "secretName"); got != cluster+"-server-cert" {
		t.Errorf("%s: secretName %q", cluster, got)
	}
	usages, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "usages")
	if !slices.Equal(usages, []string{"server auth"}) {
		t.Errorf("%s: usages %v, want [server auth]", cluster, usages)
	}
	dns, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	for _, want := range []string{cluster + "-rw", cluster + "-rw.default.svc", cluster + "-ro", cluster + "-r"} {
		if !slices.Contains(dns, want) {
			t.Errorf("%s: dnsNames %v missing %s", cluster, dns, want)
		}
	}
}

func TestServerCertHostnames(t *testing.T) {
	objects := renderTemplate(t, "internal-hostname-values.yaml")

	cert := findByKindAndName(objects, "Certificate", "pgedge-n1-server-cert")
	if cert == nil {
		t.Fatal("no server Certificate for n1")
	}
	dns, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	for _, want := range []string{"pgedge-n1.external.example.com", "pgedge-n1-rw"} {
		if !slices.Contains(dns, want) {
			t.Errorf("dnsNames %v missing %s", dns, want)
		}
	}
	if n := len(slices.Compact(slices.Sorted(slices.Values(dns)))); n != len(dns) {
		t.Errorf("dnsNames has duplicates: %v", dns)
	}
}

func TestServerCertIPHostnameAndOverride(t *testing.T) {
	objects := renderTemplate(t, "server-cert-values.yaml")

	cert := findByKindAndName(objects, "Certificate", "pgedge-n1-server-cert")
	if cert == nil {
		t.Fatal("no server Certificate for n1")
	}
	ips, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "ipAddresses")
	if !slices.Equal(ips, []string{"10.0.0.11"}) {
		t.Errorf("ipAddresses %v, want [10.0.0.11]", ips)
	}
	dns, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	if slices.Contains(dns, "10.0.0.11") {
		t.Errorf("IP hostname must not be in dnsNames: %v", dns)
	}

	// n2 names its own server certificate, so the chart doesn't issue one.
	if findByKindAndName(objects, "Certificate", "pgedge-n2-server-cert") != nil {
		t.Error("expected no server Certificate for n2, which sets serverTLSSecret")
	}
	c := findByKindAndName(objects, "Cluster", "pgedge-n2")
	if got := getNestedString(c, "spec", "certificates", "serverTLSSecret"); got != "my-n2-server-cert" {
		t.Errorf("n2 serverTLSSecret %q, want my-n2-server-cert", got)
	}
	if got := getNestedString(c, "spec", "certificates", "serverCASecret"); got != "my-server-ca" {
		t.Errorf("n2 serverCASecret %q, want my-server-ca", got)
	}

	// n3 sets only serverCASecret, so its server TLS is left to the user and
	// CloudNativePG, and the chart issues nothing for it.
	if findByKindAndName(objects, "Certificate", "pgedge-n3-server-cert") != nil {
		t.Error("expected no server Certificate for n3, which sets serverCASecret")
	}
	c = findByKindAndName(objects, "Cluster", "pgedge-n3")
	if got := getNestedString(c, "spec", "certificates", "serverCASecret"); got != "my-n3-server-ca" {
		t.Errorf("n3 serverCASecret %q, want my-n3-server-ca", got)
	}
	if got := getNestedString(c, "spec", "certificates", "serverTLSSecret"); got != "" {
		t.Errorf("n3 serverTLSSecret %q, want unset", got)
	}
}

func TestServerCertExpectedWhenCertsNotProvisioned(t *testing.T) {
	objects := renderTemplate(t, "no-certs-values.yaml")

	// The user provides the secret, so the Cluster still references it.
	c := findByKindAndName(objects, "Cluster", "pgedge-n1")
	if got := getNestedString(c, "spec", "certificates", "serverTLSSecret"); got != "pgedge-n1-server-cert" {
		t.Errorf("serverTLSSecret %q, want pgedge-n1-server-cert", got)
	}
}

func TestServerCertForExternalNode(t *testing.T) {
	objects := renderTemplate(t, "external-nodes-values.yaml")

	// Issued here so it can be copied to the cluster that runs n3.
	cert := findByKindAndName(objects, "Certificate", "pgedge-n3-server-cert")
	if cert == nil {
		t.Fatal("no server Certificate for external node n3")
	}
	dns, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	for _, want := range []string{"external-n3.example.com", "pgedge-n3-rw"} {
		if !slices.Contains(dns, want) {
			t.Errorf("dnsNames %v missing %s", dns, want)
		}
	}
	if findByKindAndName(objects, "Cluster", "pgedge-n3") != nil {
		t.Error("external node n3 must not get a Cluster")
	}
}
