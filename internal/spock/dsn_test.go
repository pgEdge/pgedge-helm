package spock

import "testing"

func TestNodeDSN(t *testing.T) {
	const host = "host=pgedge-n1-rw dbname=app user=pgedge sslcert=/projected/pgedge/certificates/tls.crt sslkey=/projected/pgedge/certificates/tls.key "
	if got, want := nodeDSN("pgedge-n1-rw", 5432, "app", "pgedge"),
		host+"sslrootcert=/projected/pgedge/certificates/ca.crt sslmode=verify-full ssl_min_protocol_version=TLSv1.3 port=5432"; got != want {
		t.Errorf("verify on:\n got %s\nwant %s", got, want)
	}

	VerifyServerCerts = false
	t.Cleanup(func() { VerifyServerCerts = true })
	// Must match the earlier chart's connection string exactly, so turning
	// verification off on upgrade leaves existing subscriptions untouched.
	if got, want := nodeDSN("pgedge-n1-rw", 5432, "app", "pgedge"), host+"sslmode=require port=5432"; got != want {
		t.Errorf("verify off:\n got %s\nwant %s", got, want)
	}
}

func TestNodeDSNPort(t *testing.T) {
	got := nodeDSN("n1.example.com", 30449, "app", "pgedge")
	want := "host=n1.example.com dbname=app user=pgedge sslcert=/projected/pgedge/certificates/tls.crt sslkey=/projected/pgedge/certificates/tls.key " +
		"sslrootcert=/projected/pgedge/certificates/ca.crt sslmode=verify-full ssl_min_protocol_version=TLSv1.3 port=30449"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
