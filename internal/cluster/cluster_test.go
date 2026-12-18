// internal/cluster/cluster_test.go
package cluster

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func newCluster(name, namespace, phase string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "postgresql.cnpg.io/v1",
			"kind":       "Cluster",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
				"labels": map[string]interface{}{
					"pgedge.com/app-name": "pgedge",
				},
			},
			"status": map[string]interface{}{
				"phase": phase,
			},
		},
	}
}

// withImages sets spec.imageName and status.pgDataImageInfo.image.
func withImages(c *unstructured.Unstructured, specImage, dataImage string) *unstructured.Unstructured {
	c.Object["spec"] = map[string]interface{}{"imageName": specImage}
	status := c.Object["status"].(map[string]interface{})
	status["image"] = specImage
	status["pgDataImageInfo"] = map[string]interface{}{"image": dataImage}
	return c
}

func TestClusterReady(t *testing.T) {
	const (
		pg18 = "ghcr.io/pgedge/pgedge-postgres:18-spock5-standard"
		pg19 = "ghcr.io/pgedge/pgedge-postgres:19-spock5-standard"
	)
	tests := []struct {
		name    string
		cluster *unstructured.Unstructured
		want    bool
	}{
		{"healthy, no image info", newCluster("n1", "default", healthyPhase), true},
		{"not healthy", newCluster("n1", "default", "Setting up primary"), false},
		{"healthy, data on spec image", withImages(newCluster("n1", "default", healthyPhase), pg19, pg19), true},
		// CloudNativePG reports this briefly before an in-place major upgrade.
		{"healthy, major upgrade not started", withImages(newCluster("n1", "default", healthyPhase), pg19, pg18), false},
		{"healthy, image catalog", withImages(newCluster("n1", "default", healthyPhase), "", pg18), true},
		{"healthy, no pgDataImageInfo image", withImages(newCluster("n1", "default", healthyPhase), pg19, ""), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := clusterReady(*tt.cluster); got != tt.want {
				t.Errorf("clusterReady() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetClusters(t *testing.T) {
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{cnpgGVR: "ClusterList"},
		newCluster("pgedge-n2", "default", "Cluster in healthy state"),
		newCluster("pgedge-n1", "default", "Cluster in healthy state"),
	)

	names, err := getClusters(context.Background(), client, "default", "pgedge")
	if err != nil {
		t.Fatalf("getClusters: %v", err)
	}
	if len(names) != 2 {
		t.Fatalf("expected 2 clusters, got %d", len(names))
	}
	// Should be sorted
	if names[0] != "pgedge-n1" || names[1] != "pgedge-n2" {
		t.Errorf("expected sorted [pgedge-n1, pgedge-n2], got %v", names)
	}
}

func TestGetClustersEmpty(t *testing.T) {
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{cnpgGVR: "ClusterList"},
	)

	names, err := getClusters(context.Background(), client, "default", "pgedge")
	if err != nil {
		t.Fatalf("getClusters: %v", err)
	}
	if len(names) != 0 {
		t.Errorf("expected 0 clusters, got %d", len(names))
	}
}

func TestWaitForAllHealthy(t *testing.T) {
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{cnpgGVR: "ClusterList"},
		newCluster("pgedge-n1", "default", "Cluster in healthy state"),
		newCluster("pgedge-n2", "default", "Cluster in healthy state"),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := waitForAll(ctx, client, "default", "pgedge")
	if err != nil {
		t.Fatalf("waitForAll: %v", err)
	}
}

func TestWaitForAllTimeout(t *testing.T) {
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{cnpgGVR: "ClusterList"},
		newCluster("pgedge-n1", "default", "Setting up primary"),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := waitForAll(ctx, client, "default", "pgedge")
	if err == nil {
		t.Error("expected timeout error for unhealthy cluster")
	}
}

func TestWaitForAllPendingMajorUpgrade(t *testing.T) {
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{cnpgGVR: "ClusterList"},
		withImages(newCluster("pgedge-n1", "default", healthyPhase),
			"ghcr.io/pgedge/pgedge-postgres:19-spock5-standard",
			"ghcr.io/pgedge/pgedge-postgres:18-spock5-standard"),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	if err := waitForAll(ctx, client, "default", "pgedge"); err == nil {
		t.Error("expected waitForAll to wait for the pending major upgrade")
	}
}
