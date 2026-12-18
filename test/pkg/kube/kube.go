package kube

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Kubectl wraps the kubectl CLI.
type Kubectl struct {
	Context   string
	Namespace string
}

func (k *Kubectl) baseArgs() []string {
	var args []string
	if k.Context != "" {
		args = append(args, "--context", k.Context)
	}
	if k.Namespace != "" {
		args = append(args, "-n", k.Namespace)
	}
	return args
}

// Get runs kubectl get and returns the output.
func (k *Kubectl) Get(resource, name string) (string, error) {
	args := append(k.baseArgs(), "get", resource, name)
	return k.run(args...)
}

// GetJSON runs kubectl get with -o json.
func (k *Kubectl) GetJSON(resource, name string) ([]byte, error) {
	args := append(k.baseArgs(), "get", resource, name, "-o", "json")
	out, err := k.run(args...)
	return []byte(out), err
}

// Exec runs a command in a pod.
func (k *Kubectl) Exec(pod, container string, cmd ...string) (string, error) {
	args := append(k.baseArgs(), "exec", pod)
	if container != "" {
		args = append(args, "-c", container)
	}
	args = append(args, "--")
	args = append(args, cmd...)
	return k.run(args...)
}

// ExecSQL runs a SQL query via psql in a pod against the default "app" database as the "admin" user.
func (k *Kubectl) ExecSQL(pod, sql string) (string, error) {
	return k.ExecSQLWith(pod, sql, "admin", "app")
}

// ExecSQLWith runs a SQL query via psql in a pod as the specified user and database.
func (k *Kubectl) ExecSQLWith(pod, sql, user, db string) (string, error) {
	return k.Exec(pod, "postgres", "psql", "-U", user, "-d", db, "-tAc", sql)
}

// Logs returns the logs for a pod.
func (k *Kubectl) Logs(pod string) (string, error) {
	args := append(k.baseArgs(), "logs", pod)
	return k.run(args...)
}

// WaitForCondition runs kubectl wait.
func (k *Kubectl) WaitForCondition(resource, name, condition string, timeout string) error {
	args := append(k.baseArgs(), "wait", resource+"/"+name,
		"--for=condition="+condition, "--timeout="+timeout)
	_, err := k.run(args...)
	return err
}

// WaitForDelete polls until no resources matching the label selector exist.
func (k *Kubectl) WaitForDelete(resource, labelSelector string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		args := append(k.baseArgs(), "get", resource,
			"-l", labelSelector, "-o", "name", "--no-headers")
		out, err := k.run(args...)
		if err != nil {
			return fmt.Errorf("failed checking %s with label %s: %w", resource, labelSelector, err)
		}
		if out == "" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s with label %s to be deleted (remaining: %s)", resource, labelSelector, out)
		}
		time.Sleep(2 * time.Second)
	}
}

// ConnectWithCert creates a temporary pod to connect to a PostgreSQL service
// using TLS client certificate authentication from a Kubernetes secret.
// The secret must contain tls.crt and tls.key. The CA certificate comes from
// the client-ca-key-pair secret, as the connecting docs describe.
// The command is specified in the container override to bypass the postgres entrypoint.
func (k *Kubectl) ConnectWithCert(service, certSecret, user, db, sql string) (string, error) {
	podName := fmt.Sprintf("cert-test-%s", user)

	connStr := fmt.Sprintf(
		"host=%s port=5432 dbname=%s user=%s sslmode=verify-full sslrootcert=/certs/ca.crt sslcert=/certs/tls.crt sslkey=/certs/tls.key",
		service, db, user,
	)

	overrides := map[string]any{
		"spec": map[string]any{
			"volumes": []map[string]any{
				{
					"name": "certs",
					"projected": map[string]any{
						"defaultMode": 384,
						"sources": []map[string]any{
							{"secret": map[string]any{"name": certSecret, "items": []map[string]any{
								{"key": "tls.crt", "path": "tls.crt"}, {"key": "tls.key", "path": "tls.key"},
							}}},
							{"secret": map[string]any{"name": "client-ca-key-pair", "items": []map[string]any{
								{"key": "ca.crt", "path": "ca.crt"},
							}}},
						},
					},
				},
			},
			"containers": []map[string]any{
				{
					"name":    podName,
					"image":   "postgres:17",
					"command": []string{"psql", connStr, "-tAc", sql},
					"volumeMounts": []map[string]any{
						{
							"name":      "certs",
							"mountPath": "/certs",
							"readOnly":  true,
						},
					},
				},
			},
		},
	}

	overridesJSON, err := json.Marshal(overrides)
	if err != nil {
		return "", fmt.Errorf("failed to marshal overrides: %w", err)
	}

	args := append(k.baseArgs(), "run", podName, "--rm", "-i", "--restart=Never",
		"--image=postgres:17", "--overrides", string(overridesJSON))

	return k.run(args...)
}

// PatchStatus applies a JSON merge patch to the status subresource of a
// resource, for example to trigger a cert-manager renewal like cmctl renew.
func (k *Kubectl) PatchStatus(resource, name, patch string) error {
	args := append(k.baseArgs(), "patch", resource, name, "--subresource", "status", "--type", "merge", "-p", patch)
	_, err := k.run(args...)
	return err
}

// CreateNamespace creates a Kubernetes namespace.
func (k *Kubectl) CreateNamespace(name string) error {
	args := []string{"create", "namespace", name}
	if k.Context != "" {
		args = append([]string{"--context", k.Context}, args...)
	}
	_, err := k.run(args...)
	return err
}

// DeleteNamespace deletes a Kubernetes namespace.
func (k *Kubectl) DeleteNamespace(name string) error {
	args := []string{"delete", "namespace", name, "--ignore-not-found"}
	if k.Context != "" {
		args = append([]string{"--context", k.Context}, args...)
	}
	_, err := k.run(args...)
	return err
}

// Apply pipes input to kubectl apply -f -.
func (k *Kubectl) Apply(input string) error {
	args := append(k.baseArgs(), "apply", "-f", "-")
	cmd := exec.Command("kubectl", args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("kubectl apply failed: %w\n%s", err, string(out))
	}
	return nil
}

func (k *Kubectl) run(args ...string) (string, error) {
	cmd := exec.Command("kubectl", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("kubectl %s failed: %w\n%s", strings.Join(args, " "), err, string(out))
	}
	return strings.TrimSpace(string(out)), nil
}
