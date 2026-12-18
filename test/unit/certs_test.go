//go:build unit

package unit

import (
	"fmt"
	"slices"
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
	if alg, size, rot := certKey(t, objects, cluster+"-server-cert"); alg != "ECDSA" || size != 384 || rot != "Always" {
		t.Errorf("%s: server key %s %d %s, want ECDSA 384 Always like the client certificates", cluster, alg, size, rot)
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
	if !slices.Contains(dns, "database.example.com") {
		t.Errorf("dnsNames %v missing serverAltDNSNames entry database.example.com", dns)
	}
	// CloudNativePG rejects serverAltDNSNames alongside serverTLSSecret.
	c1 := findByKindAndName(objects, "Cluster", "pgedge-n1")
	if alt, found, _ := unstructured.NestedStringSlice(c1.Object, "spec", "certificates", "serverAltDNSNames"); found {
		t.Errorf("n1 Cluster keeps serverAltDNSNames %v next to the chart's serverTLSSecret", alt)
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

func TestServerTLSLeftToUserWhenCertsNotProvisioned(t *testing.T) {
	objects := renderTemplate(t, "no-certs-values.yaml")

	// The chart issues no server certificate, so it must not point the Cluster
	// at one: if the secret didn't exist, CloudNativePG couldn't start pods.
	c := findByKindAndName(objects, "Cluster", "pgedge-n1")
	for _, key := range []string{"serverTLSSecret", "serverCASecret"} {
		if got := getNestedString(c, "spec", "certificates", key); got != "" {
			t.Errorf("%s %q, want unset", key, got)
		}
	}
}

func TestVerifyServerCertsOff(t *testing.T) {
	// Also renders with ssl_max_protocol_version TLSv1.2, which is only
	// rejected while server certificates are verified.
	objects := renderTemplate(t, "verify-off-values.yaml")

	if findByKindAndName(objects, "Certificate", "pgedge-n1-server-cert") != nil {
		t.Error("expected no server Certificate with verifyServerCerts off")
	}
	c := findByKindAndName(objects, "Cluster", "pgedge-n1")
	if got := getNestedString(c, "spec", "certificates", "serverTLSSecret"); got != "" {
		t.Errorf("serverTLSSecret %q, want unset", got)
	}

	if jobVerifies(t, objects) {
		t.Error("init-spock job verifies, want VERIFY_SERVER_CERTS=false")
	}
}

// jobVerifies reports whether the init-spock job verifies server
// certificates: the chart sets VERIFY_SERVER_CERTS=false only when it doesn't.
func jobVerifies(t *testing.T, objects []unstructured.Unstructured) bool {
	t.Helper()
	job := findByKindAndName(objects, "Job", "pgedge-init-spock")
	if job == nil {
		t.Fatal("no init-spock Job")
	}
	containers, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "containers")
	env, _, _ := unstructured.NestedSlice(containers[0].(map[string]interface{}), "env")
	for _, e := range env {
		if m := e.(map[string]interface{}); m["name"] == "VERIFY_SERVER_CERTS" {
			if m["value"] != "false" {
				t.Fatalf("VERIFY_SERVER_CERTS=%v, want false or unset", m["value"])
			}
			return false
		}
	}
	return true
}

// When verifyServerCerts is unset, the chart verifies only when it issues
// every node's server certificate, so upgrades of setups that manage their
// own certificates or span clusters keep working.
func TestVerifyServerCertsDefault(t *testing.T) {
	cases := []struct {
		name   string
		values string
		args   []string
		want   bool
	}{
		{"chart issues all certificates", "distributed-values.yaml", nil, true},
		{"provisionCerts off", "no-certs-values.yaml", nil, false},
		{"provisionCerts off, set to true", "no-certs-values.yaml", []string{"--set", "pgEdge.verifyServerCerts=true"}, true},
		{"node sets its own server TLS", "server-cert-values.yaml", []string{"--set", "pgEdge.verifyServerCerts=null"}, false},
		{"global clusterSpec sets serverCASecret", "distributed-values.yaml", []string{"--set", "pgEdge.clusterSpec.certificates.serverCASecret=my-ca"}, false},
		{"externalNodes", "external-nodes-values.yaml", nil, false},
		{"externalNodes, set to true", "external-nodes-values.yaml", []string{"--set", "pgEdge.verifyServerCerts=true"}, true},
		{"set to false", "distributed-values.yaml", []string{"--set", "pgEdge.verifyServerCerts=false"}, false},
		{"set to the string true", "distributed-values.yaml", []string{"--set-string", "pgEdge.verifyServerCerts=true"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objects := renderTemplate(t, tc.values, tc.args...)
			if got := jobVerifies(t, objects); got != tc.want {
				t.Errorf("job verifies = %v, want %v", got, tc.want)
			}
			// The chart issues server certificates only when Spock verifies
			// them, and only with provisionCerts.
			issued := findByKindAndName(objects, "Certificate", "pgedge-n1-server-cert") != nil
			wantIssued := tc.want && tc.values != "no-certs-values.yaml"
			if issued != wantIssued {
				t.Errorf("pgedge-n1-server-cert issued = %v, want %v", issued, wantIssued)
			}
		})
	}
}

func TestVerifyServerCertsInvalid(t *testing.T) {
	out := renderTemplateExpectError(t, "distributed-values.yaml", "--set-string", "pgEdge.verifyServerCerts=yes")
	if !strings.Contains(out, "pgEdge.verifyServerCerts must be true, false or unset") {
		t.Errorf("expected verifyServerCerts validation error, got:\n%s", out)
	}
}

func TestServerCertForExternalNode(t *testing.T) {
	objects := renderTemplate(t, "external-nodes-values.yaml", "--set", "pgEdge.verifyServerCerts=true")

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

// projectedCA returns, for each secret source of a Cluster's projected volume
// or of the init-spock job's admin-client-cert volume, the secret name and the
// item that provides path, and how many secret sources have no items.
func projectedCA(t *testing.T, sources []interface{}, path string) (from []string, unfiltered int) {
	t.Helper()
	for _, s := range sources {
		secret, ok := s.(map[string]interface{})["secret"].(map[string]interface{})
		if !ok {
			continue
		}
		items, _ := secret["items"].([]interface{})
		if len(items) == 0 {
			unfiltered++
		}
		for _, it := range items {
			m := it.(map[string]interface{})
			if m["path"] == path {
				from = append(from, fmt.Sprintf("%v/%v", secret["name"], m["key"]))
			}
		}
	}
	return from, unfiltered
}

func clusterSources(t *testing.T, objects []unstructured.Unstructured, name string) []interface{} {
	t.Helper()
	c := findByKindAndName(objects, "Cluster", name)
	if c == nil {
		t.Fatalf("no Cluster %s", name)
	}
	sources, _, _ := unstructured.NestedSlice(c.Object, "spec", "projectedVolumeTemplate", "sources")
	return sources
}

func jobSources(t *testing.T, objects []unstructured.Unstructured) []interface{} {
	t.Helper()
	job := findByKindAndName(objects, "Job", "pgedge-init-spock")
	if job == nil {
		t.Fatal("no init-spock Job")
	}
	volumes, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "volumes")
	for _, v := range volumes {
		m := v.(map[string]interface{})
		if m["name"] == "admin-client-cert" {
			sources, _, _ := unstructured.NestedSlice(m, "projected", "sources")
			return sources
		}
	}
	t.Fatal("no admin-client-cert volume")
	return nil
}

// Spock and init-spock trust the CA certificate in the client CA secret,
// which cert-manager updates when the CA renews. The ca.crt in a client
// certificate secret is a copy from when it was issued, and goes stale.
func TestTrustedCAFromCASecret(t *testing.T) {
	ownSources := `[{"secret":{"name":"pgedge-client-cert","items":[{"key":"tls.crt","path":"pgedge/certificates/tls.crt"},{"key":"tls.key","path":"pgedge/certificates/tls.key"}]}},` +
		`{"secret":{"name":"my-bundle","items":[{"key":"ca.crt","path":"pgedge/certificates/ca.crt"}]}}]`
	cases := []struct {
		name    string
		values  string
		args    []string
		spock   string // where Spock's ca.crt comes from
		initJob string // where init-spock's ca.crt comes from
	}{
		{"default", "distributed-values.yaml", nil, "client-ca-key-pair/ca.crt", "client-ca-key-pair/ca.crt"},
		{"custom clientCASecret", "distributed-values.yaml", []string{"--set", "pgEdge.clusterSpec.certificates.clientCASecret=my-ca"}, "my-ca/ca.crt", "my-ca/ca.crt"},
		{"own projected volume", "distributed-values.yaml", []string{"--set-json", "pgEdge.clusterSpec.projectedVolumeTemplate.sources=" + ownSources}, "client-ca-key-pair/ca.crt", "client-ca-key-pair/ca.crt"},
		// While the chart issues the certificates, turning verification off
		// keeps the volumes as they are, so the pods don't restart.
		{"verification off", "distributed-values.yaml", []string{"--set", "pgEdge.verifyServerCerts=false"}, "client-ca-key-pair/ca.crt", "client-ca-key-pair/ca.crt"},
		// With certificates managed outside the chart and no verification,
		// nothing checks ca.crt: the volumes stay as they were, and the CA
		// secret doesn't have to exist.
		{"own certificates", "distributed-values.yaml", []string{"--set", "pgEdge.provisionCerts=false"}, "pgedge-client-cert/ca.crt", "admin-client-cert/ca.crt"},
		{"own certificates, verified", "distributed-values.yaml", []string{"--set", "pgEdge.provisionCerts=false", "--set", "pgEdge.verifyServerCerts=true"}, "client-ca-key-pair/ca.crt", "client-ca-key-pair/ca.crt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objects := renderTemplate(t, tc.values, tc.args...)
			for _, node := range []string{"pgedge-n1", "pgedge-n2", "pgedge-n3"} {
				from, unfiltered := projectedCA(t, clusterSources(t, objects, node), "pgedge/certificates/ca.crt")
				if len(from) != 1 || from[0] != tc.spock {
					t.Errorf("%s: ca.crt from %v, want [%s]", node, from, tc.spock)
				}
				if unfiltered != 0 {
					t.Errorf("%s: %d secret sources project every key", node, unfiltered)
				}
				tls, _ := projectedCA(t, clusterSources(t, objects, node), "pgedge/certificates/tls.key")
				if len(tls) != 1 || tls[0] != "pgedge-client-cert/tls.key" {
					t.Errorf("%s: tls.key from %v, want [pgedge-client-cert/tls.key]", node, tls)
				}
			}
			from, unfiltered := projectedCA(t, jobSources(t, objects), "ca.crt")
			if len(from) != 1 || from[0] != tc.initJob || unfiltered != 0 {
				t.Errorf("init-spock: ca.crt from %v (%d unfiltered), want [%s]", from, unfiltered, tc.initJob)
			}
			if key, _ := projectedCA(t, jobSources(t, objects), "tls.key"); len(key) != 1 || key[0] != "admin-client-cert/tls.key" {
				t.Errorf("init-spock: tls.key from %v, want [admin-client-cert/tls.key]", key)
			}
		})
	}
}
