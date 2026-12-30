//go:build unit

package unit

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestDistributedGeneratesClusterPerNode(t *testing.T) {
	objects := renderTemplate(t, "distributed-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	if len(clusters) != 3 {
		t.Fatalf("expected 3 Cluster resources, got %d", len(clusters))
	}

	expectedNames := []string{"pgedge-n1", "pgedge-n2", "pgedge-n3"}
	for i, name := range expectedNames {
		if clusters[i].GetName() != name {
			t.Errorf("cluster %d: expected name %q, got %q", i, name, clusters[i].GetName())
		}
	}
}

func TestDistributedNodeOrdinals(t *testing.T) {
	objects := renderTemplate(t, "distributed-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	expected := map[string]string{
		"pgedge-n1": "1",
		"pgedge-n2": "2",
		"pgedge-n3": "3",
	}

	for _, cluster := range clusters {
		name := cluster.GetName()
		wantOrd := expected[name]

		snowflake := getNestedString(&cluster, "spec", "postgresql", "parameters", "snowflake.node")
		if snowflake != wantOrd {
			t.Errorf("%s: expected snowflake.node=%q, got %q", name, wantOrd, snowflake)
		}

		lolor := getNestedString(&cluster, "spec", "postgresql", "parameters", "lolor.node")
		if lolor != wantOrd {
			t.Errorf("%s: expected lolor.node=%q, got %q", name, wantOrd, lolor)
		}
	}
}

func TestDistributedMergesNodeClusterSpec(t *testing.T) {
	objects := renderTemplate(t, "distributed-values.yaml")

	n1 := findByKindAndName(objects, "Cluster", "pgedge-n1")
	if n1 == nil {
		t.Fatal("pgedge-n1 Cluster not found")
	}

	// n1 should have instances: 3 (node override)
	instances, found, _ := unstructured.NestedInt64(n1.Object, "spec", "instances")
	if !found || instances != 3 {
		t.Errorf("pgedge-n1: expected instances=3, got %d (found=%v)", instances, found)
	}

	// n2 should inherit default instances: 1
	n2 := findByKindAndName(objects, "Cluster", "pgedge-n2")
	if n2 == nil {
		t.Fatal("pgedge-n2 Cluster not found")
	}
	instances2, found2, _ := unstructured.NestedInt64(n2.Object, "spec", "instances")
	if !found2 || instances2 != 1 {
		t.Errorf("pgedge-n2: expected instances=1, got %d (found=%v)", instances2, found2)
	}
}

func TestSingleNodeSingleCluster(t *testing.T) {
	objects := renderTemplate(t, "single-node-minimal-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	if len(clusters) != 1 {
		t.Fatalf("expected 1 Cluster resource, got %d", len(clusters))
	}
	if clusters[0].GetName() != "pgedge-n1" {
		t.Errorf("expected name pgedge-n1, got %q", clusters[0].GetName())
	}
}

func TestCustomOrdinal(t *testing.T) {
	objects := renderTemplate(t, "custom-ordinal-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	expected := map[string]string{
		"pgedge-n1": "10",
		"pgedge-n2": "20",
	}

	for _, cluster := range clusters {
		name := cluster.GetName()
		wantOrd := expected[name]

		snowflake := getNestedString(&cluster, "spec", "postgresql", "parameters", "snowflake.node")
		if snowflake != wantOrd {
			t.Errorf("%s: expected snowflake.node=%q, got %q", name, wantOrd, snowflake)
		}
	}
}

func TestClusterDefaultPostgreSQLParameters(t *testing.T) {
	objects := renderTemplate(t, "single-node-minimal-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	if len(clusters) != 1 {
		t.Fatalf("expected 1 Cluster, got %d", len(clusters))
	}

	cluster := &clusters[0]

	params := map[string]string{
		"wal_level":                      "logical",
		"track_commit_timestamp":         "on",
		"spock.conflict_resolution":      "last_update_wins",
		"spock.enable_ddl_replication":   "on",
		"spock.include_ddl_repset":       "on",
		"spock.allow_ddl_from_functions": "on",
		"output_plugin_libraries":        "pgoutput, test_decoding, spock_output",
	}
	for key, want := range params {
		got := getNestedString(cluster, "spec", "postgresql", "parameters", key)
		if got != want {
			t.Errorf("expected %s=%q, got %q", key, want, got)
		}
	}
}

func TestOutputPluginLibrariesGlobalNullOverride(t *testing.T) {
	objects := renderTemplate(t, "output-plugin-libraries-global-null-values.yaml")
	cluster := findByKindAndName(objects, "Cluster", "pgedge-n1")
	if cluster == nil {
		t.Fatal("pgedge-n1 Cluster not found")
	}

	params, found, _ := unstructured.NestedMap(cluster.Object, "spec", "postgresql", "parameters")
	if !found {
		t.Fatal("expected postgresql.parameters to be set")
	}
	if _, present := params["output_plugin_libraries"]; present {
		t.Errorf("expected output_plugin_libraries to be absent, got %v", params["output_plugin_libraries"])
	}
}

// Unlike the global override, a per-node clusterSpec merges onto the
// default via Sprig's mergeOverwrite, which copies a nil value into the
// map instead of deleting the key — so the key is present but nil here,
// not absent as in TestOutputPluginLibrariesGlobalNullOverride. This is
// NOT a safe substitute for the global override: confirmed live, the
// Kubernetes API stores that nil as an empty string rather than dropping
// the key, and a pre-patch PostgreSQL still rejects the parameter with an
// empty value exactly as it would any other value. A template-only test
// can't see that far, so this only pins the divergence at this layer.
func TestOutputPluginLibrariesPerNodeNullOverride(t *testing.T) {
	objects := renderTemplate(t, "output-plugin-libraries-null-values.yaml")
	cluster := findByKindAndName(objects, "Cluster", "pgedge-n1")
	if cluster == nil {
		t.Fatal("pgedge-n1 Cluster not found")
	}

	params, found, _ := unstructured.NestedMap(cluster.Object, "spec", "postgresql", "parameters")
	if !found {
		t.Fatal("expected postgresql.parameters to be set")
	}
	value, present := params["output_plugin_libraries"]
	if !present {
		t.Fatal("expected output_plugin_libraries key to be present (as nil) in the rendered manifest, but it was absent")
	}
	if value != nil {
		t.Errorf("expected output_plugin_libraries to be nil, got %v", value)
	}
}

// spock.failover_slots_database (Spock 5.0.14+) is derived from the
// chart-wide initdb database, the database init-spock configures Spock in,
// so the failover slot worker decodes slot copies in the Spock database.
func TestFailoverSlotsDatabaseDefaultsToInitdbDatabase(t *testing.T) {
	for _, tc := range []struct {
		values string
		want   string
	}{
		{"single-node-minimal-values.yaml", "app"},
		{"custom-database-values.yaml", "mydb"},
	} {
		t.Run(tc.values, func(t *testing.T) {
			objects := renderTemplate(t, tc.values)
			cluster := findByKindAndName(objects, "Cluster", "pgedge-n1")
			if cluster == nil {
				t.Fatal("pgedge-n1 Cluster not found")
			}
			got := getNestedString(cluster, "spec", "postgresql", "parameters", "spock.failover_slots_database")
			if got != tc.want {
				t.Errorf("expected spock.failover_slots_database=%q, got %q", tc.want, got)
			}
		})
	}
}

// A node bootstrapped from a backup sets bootstrap.initdb to null. It must
// still render, and still get the chart-wide Spock database that init-spock
// configures on every node.
func TestFailoverSlotsDatabaseRecoveryNode(t *testing.T) {
	objects := renderTemplate(t, "recovery-node-values.yaml")
	for _, name := range []string{"pgedge-n1", "pgedge-n2"} {
		cluster := findByKindAndName(objects, "Cluster", name)
		if cluster == nil {
			t.Fatalf("%s Cluster not found", name)
		}
		got := getNestedString(cluster, "spec", "postgresql", "parameters", "spock.failover_slots_database")
		if got != "app" {
			t.Errorf("%s: expected spock.failover_slots_database=%q, got %q", name, "app", got)
		}
	}
}

// A node restored from a backup replaces the default initdb with recovery
// by setting initdb to null. The key must be absent from the Cluster, not
// null: server-side apply rejects null for bootstrap.initdb, an object.
func TestRecoveryNodeDropsNullInitdb(t *testing.T) {
	objects := renderTemplate(t, "recovery-node-values.yaml")

	restored := findByKindAndName(objects, "Cluster", "pgedge-n2")
	if restored == nil {
		t.Fatal("pgedge-n2 Cluster not found")
	}
	bootstrap, found, _ := unstructured.NestedMap(restored.Object, "spec", "bootstrap")
	if !found {
		t.Fatal("expected pgedge-n2 spec.bootstrap to be set")
	}
	if _, present := bootstrap["initdb"]; present {
		t.Errorf("expected bootstrap.initdb to be absent, got %v", bootstrap["initdb"])
	}
	if got := getNestedString(restored, "spec", "bootstrap", "recovery", "source"); got != "pgedge-n1" {
		t.Errorf("expected bootstrap.recovery.source=%q, got %q", "pgedge-n1", got)
	}

	// The other node keeps the default initdb.
	initdb := findByKindAndName(objects, "Cluster", "pgedge-n1")
	if initdb == nil {
		t.Fatal("pgedge-n1 Cluster not found")
	}
	if got := getNestedString(initdb, "spec", "bootstrap", "initdb", "database"); got != "app" {
		t.Errorf("expected pgedge-n1 bootstrap.initdb.database=%q, got %q", "app", got)
	}
}

func TestFailoverSlotsDatabaseExplicitOverride(t *testing.T) {
	objects := renderTemplate(t, "failover-slots-database-override-values.yaml")
	cluster := findByKindAndName(objects, "Cluster", "pgedge-n1")
	if cluster == nil {
		t.Fatal("pgedge-n1 Cluster not found")
	}

	params, found, _ := unstructured.NestedMap(cluster.Object, "spec", "postgresql", "parameters")
	if !found {
		t.Fatal("expected postgresql.parameters to be set")
	}
	value, present := params["spock.failover_slots_database"]
	if !present {
		t.Fatal("expected spock.failover_slots_database to be present")
	}
	if value != "" {
		t.Errorf("expected explicit spock.failover_slots_database=\"\" to be kept, got %v", value)
	}
}

// An override on a single node's clusterSpec applies to that node only; the
// chart's default still applies to the other nodes.
func TestFailoverSlotsDatabasePerNodeOverride(t *testing.T) {
	objects := renderTemplate(t, "failover-slots-database-per-node-override-values.yaml")

	n1 := findByKindAndName(objects, "Cluster", "pgedge-n1")
	if n1 == nil {
		t.Fatal("pgedge-n1 Cluster not found")
	}
	params, found, _ := unstructured.NestedMap(n1.Object, "spec", "postgresql", "parameters")
	if !found {
		t.Fatal("expected postgresql.parameters to be set on pgedge-n1")
	}
	value, present := params["spock.failover_slots_database"]
	if !present {
		t.Fatal("expected spock.failover_slots_database to be present on pgedge-n1")
	}
	if value != "" {
		t.Errorf("pgedge-n1: expected per-node override \"\" to be kept, got %v", value)
	}

	n2 := findByKindAndName(objects, "Cluster", "pgedge-n2")
	if n2 == nil {
		t.Fatal("pgedge-n2 Cluster not found")
	}
	if got := getNestedString(n2, "spec", "postgresql", "parameters", "spock.failover_slots_database"); got != "app" {
		t.Errorf("pgedge-n2: expected spock.failover_slots_database=%q, got %q", "app", got)
	}
}

// ssl_groups is set from pgEdge.sslGroups on nodes running a pgEdge Postgres
// image tagged 18 or later, so they offer hybrid post-quantum key exchange.
func TestSSLGroupsDefault(t *testing.T) {
	objects := renderTemplate(t, "distributed-values.yaml")
	for _, name := range []string{"pgedge-n1", "pgedge-n2", "pgedge-n3"} {
		cluster := findByKindAndName(objects, "Cluster", name)
		if cluster == nil {
			t.Fatalf("%s Cluster not found", name)
		}
		// "?" keeps images without OpenSSL 3.5 starting.
		want := "?X25519MLKEM768:X25519:prime256v1"
		if got := getNestedString(cluster, "spec", "postgresql", "parameters", "ssl_groups"); got != want {
			t.Errorf("%s: expected ssl_groups=%q, got %q", name, want, got)
		}
	}
}

// PostgreSQL 16 and 17 don't know ssl_groups and won't start with it, and the
// chart can't tell the version of a digest or a custom image, so those nodes
// are left alone. A node that sets ssl_groups keeps its value.
func TestSSLGroupsPerImage(t *testing.T) {
	objects := renderTemplate(t, "ssl-groups-values.yaml")
	cases := map[string]string{
		"pgedge-n1": "X25519MLKEM768:X25519", // default image, PostgreSQL 18
		"pgedge-n2": "",                      // PostgreSQL 17
		"pgedge-n3": "X25519MLKEM768:X25519", // mirrored image, PostgreSQL 19
		"pgedge-n4": "",                      // digest
		"pgedge-n5": "",                      // custom image
		"pgedge-n6": "X25519:prime256v1",     // set on the node
		"pgedge-n7": "X25519MLKEM768:X25519", // internal image, PostgreSQL 18
		"pgedge-n8": "X25519MLKEM768:X25519", // minor version in the tag
	}
	for name, want := range cases {
		cluster := findByKindAndName(objects, "Cluster", name)
		if cluster == nil {
			t.Fatalf("%s Cluster not found", name)
		}
		params, _, _ := unstructured.NestedMap(cluster.Object, "spec", "postgresql", "parameters")
		got, present := params["ssl_groups"]
		if want == "" {
			if present {
				t.Errorf("%s: expected no ssl_groups, got %v", name, got)
			}
			continue
		}
		if got != want {
			t.Errorf("%s: expected ssl_groups=%q, got %v", name, want, got)
		}
	}
}

func TestSSLGroupsDisabled(t *testing.T) {
	objects := renderTemplate(t, "ssl-groups-disabled-values.yaml")
	cluster := findByKindAndName(objects, "Cluster", "pgedge-n1")
	if cluster == nil {
		t.Fatal("pgedge-n1 Cluster not found")
	}
	params, _, _ := unstructured.NestedMap(cluster.Object, "spec", "postgresql", "parameters")
	if got, present := params["ssl_groups"]; present {
		t.Errorf("expected no ssl_groups with sslGroups \"\", got %v", got)
	}
}

func TestClusterDefaultBootstrapConfig(t *testing.T) {
	objects := renderTemplate(t, "single-node-minimal-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	if len(clusters) != 1 {
		t.Fatalf("expected 1 Cluster, got %d", len(clusters))
	}

	cluster := &clusters[0]

	// initdb.database = app
	db := getNestedString(cluster, "spec", "bootstrap", "initdb", "database")
	if db != "app" {
		t.Errorf("expected bootstrap.initdb.database=app, got %q", db)
	}

	// initdb.owner = app
	owner := getNestedString(cluster, "spec", "bootstrap", "initdb", "owner")
	if owner != "app" {
		t.Errorf("expected bootstrap.initdb.owner=app, got %q", owner)
	}

	// postInitApplicationSQL contains CREATE EXTENSION spock
	sqlSlice, found, _ := unstructured.NestedStringSlice(cluster.Object,
		"spec", "bootstrap", "initdb", "postInitApplicationSQL")
	if !found || len(sqlSlice) == 0 {
		t.Fatal("expected postInitApplicationSQL to be set")
	}
	foundSpock := false
	for _, s := range sqlSlice {
		if strings.Contains(s, "CREATE EXTENSION spock") {
			foundSpock = true
			break
		}
	}
	if !foundSpock {
		t.Errorf("expected postInitApplicationSQL to contain 'CREATE EXTENSION spock', got %v", sqlSlice)
	}
}

func TestClusterDefaultManagedRoles(t *testing.T) {
	objects := renderTemplate(t, "single-node-minimal-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	if len(clusters) != 1 {
		t.Fatalf("expected 1 Cluster, got %d", len(clusters))
	}

	cluster := &clusters[0]
	roles, found, _ := unstructured.NestedSlice(cluster.Object, "spec", "managed", "roles")
	if !found || len(roles) == 0 {
		t.Fatal("expected managed.roles to be set")
	}

	adminRole := roles[0].(map[string]interface{})
	if adminRole["name"] != "admin" {
		t.Errorf("expected first role name=admin, got %v", adminRole["name"])
	}
	if adminRole["superuser"] != true {
		t.Errorf("expected admin role superuser=true, got %v", adminRole["superuser"])
	}
	if adminRole["login"] != true {
		t.Errorf("expected admin role login=true, got %v", adminRole["login"])
	}
}

func TestClusterDefaultPgHBA(t *testing.T) {
	objects := renderTemplate(t, "single-node-minimal-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	if len(clusters) != 1 {
		t.Fatalf("expected 1 Cluster, got %d", len(clusters))
	}

	cluster := &clusters[0]
	hba, found, _ := unstructured.NestedStringSlice(cluster.Object, "spec", "postgresql", "pg_hba")
	if !found || len(hba) == 0 {
		t.Fatal("expected pg_hba to be set")
	}

	expected := []string{
		"hostssl app pgedge 0.0.0.0/0 cert",
		"hostssl app admin 0.0.0.0/0 cert",
		"hostssl app app 0.0.0.0/0 cert",
		"hostssl all streaming_replica all cert map=cnpg_streaming_replica",
	}
	for _, want := range expected {
		found := false
		for _, got := range hba {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("pg_hba missing rule: %s", want)
		}
	}
}

func TestClusterDefaultSharedPreloadLibraries(t *testing.T) {
	objects := renderTemplate(t, "single-node-minimal-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	if len(clusters) != 1 {
		t.Fatalf("expected 1 Cluster, got %d", len(clusters))
	}

	cluster := &clusters[0]
	libs, found, _ := unstructured.NestedStringSlice(cluster.Object, "spec", "postgresql", "shared_preload_libraries")
	if !found || len(libs) == 0 {
		t.Fatal("expected shared_preload_libraries to be set")
	}

	for _, want := range []string{"pg_stat_statements", "snowflake", "spock"} {
		found := false
		for _, got := range libs {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("shared_preload_libraries missing %s, got %v", want, libs)
		}
	}
}

func TestClusterDefaultProjectedVolumeTemplate(t *testing.T) {
	objects := renderTemplate(t, "single-node-minimal-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	if len(clusters) != 1 {
		t.Fatalf("expected 1 Cluster, got %d", len(clusters))
	}

	cluster := &clusters[0]
	sources, found, _ := unstructured.NestedSlice(cluster.Object,
		"spec", "projectedVolumeTemplate", "sources")
	if !found || len(sources) == 0 {
		t.Fatal("expected projectedVolumeTemplate.sources to be set")
	}

	source := sources[0].(map[string]interface{})
	secret, ok := source["secret"].(map[string]interface{})
	if !ok {
		t.Fatal("expected first source to be a secret")
	}
	if secret["name"] != "pgedge-client-cert" {
		t.Errorf("expected secret name=pgedge-client-cert, got %v", secret["name"])
	}
}

func TestClusterDefaultImagePullPolicy(t *testing.T) {
	objects := renderTemplate(t, "single-node-minimal-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	if len(clusters) != 1 {
		t.Fatalf("expected 1 Cluster, got %d", len(clusters))
	}

	policy := getNestedString(&clusters[0], "spec", "imagePullPolicy")
	if policy != "Always" {
		t.Errorf("expected imagePullPolicy=Always, got %q", policy)
	}
}

func TestClusterDefaultImageName(t *testing.T) {
	objects := renderTemplate(t, "single-node-minimal-values.yaml")
	clusters := filterByKind(objects, "Cluster")

	if len(clusters) != 1 {
		t.Fatalf("expected 1 Cluster, got %d", len(clusters))
	}

	imageName := getNestedString(&clusters[0], "spec", "imageName")
	expected := "ghcr.io/pgedge/pgedge-postgres:18-spock5-standard"
	if imageName != expected {
		t.Errorf("expected imageName=%q, got %q", expected, imageName)
	}
}
