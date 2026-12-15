//go:build integration

package integration

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pgEdge/pgedge-helm/test/pkg/wait"
)

// dropSlotsSQL is a PL/pgSQL block that terminates walsenders and drops all
// logical replication slots, retrying until the async termination completes.
var dropSlotsSQL = `DO $body$
DECLARE
  r RECORD;
  attempts INT;
BEGIN
  FOR r IN SELECT slot_name FROM pg_replication_slots WHERE slot_type = 'logical'
  LOOP
    attempts := 0;
    LOOP
      PERFORM pg_terminate_backend(active_pid)
        FROM pg_replication_slots
        WHERE slot_name = r.slot_name AND active;
      BEGIN
        PERFORM pg_drop_replication_slot(r.slot_name);
        EXIT;
      EXCEPTION WHEN object_in_use THEN
        attempts := attempts + 1;
        IF attempts > 20 THEN
          RAISE EXCEPTION 'failed to drop slot % after 20 attempts', r.slot_name;
        END IF;
        PERFORM pg_sleep(0.5);
      END;
    END LOOP;
  END LOOP;
END $body$;`

// TestSlotLossRecovery simulates a PG upgrade or database restore where
// replication slots are lost but subscriptions remain. Re-running init-spock
// should detect missing slots and recreate subscriptions (which recreates slots).
func TestSlotLossRecovery(t *testing.T) {
	t.Cleanup(func() { uninstallChart(t) })
	installChart(t, "distributed-minimal-values.yaml")

	clusterNames := []string{"pgedge-n1", "pgedge-n2"}
	pods := []string{"pgedge-n1-1", "pgedge-n2-1"}

	for _, name := range clusterNames {
		if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
			t.Fatalf("cluster %s not healthy: %v", name, err)
		}
	}
	if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
		logs, _ := testKube.Logs("job/pgedge-init-spock")
		t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
	}

	// Verify initial replication works.
	_, err := testKube.ExecSQL("pgedge-n1-1",
		"CREATE TABLE test_slot_recovery (id int PRIMARY KEY, val text);")
	if err != nil {
		t.Fatalf("failed to create test table: %v", err)
	}
	_, err = testKube.ExecSQL("pgedge-n1-1",
		"INSERT INTO test_slot_recovery VALUES (1, 'before-slot-drop');")
	if err != nil {
		t.Fatalf("failed to insert: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err = wait.Until(ctx, 2*time.Second, func() (bool, error) {
		out, err := testKube.ExecSQL("pgedge-n2-1",
			"SELECT val FROM test_slot_recovery WHERE id = 1;")
		if err != nil {
			return false, nil
		}
		return strings.Contains(out, "before-slot-drop"), nil
	})
	if err != nil {
		t.Fatalf("initial replication failed: row did not reach n2")
	}

	// Simulate slot loss: terminate walsenders and drop all logical replication slots.
	// pg_terminate_backend is asynchronous, so we retry the drop in a loop until
	// the walsender has fully exited.
	t.Run("drop_all_slots", func(t *testing.T) {
		for _, pod := range pods {
			_, err := testKube.ExecSQL(pod, dropSlotsSQL)
			if err != nil {
				t.Fatalf("failed to drop replication slots on %s: %v", pod, err)
			}

			// Verify slots are gone.
			out, err := testKube.ExecSQL(pod,
				"SELECT count(*) FROM pg_replication_slots WHERE slot_type = 'logical';")
			if err != nil {
				t.Fatalf("failed to count slots on %s: %v", pod, err)
			}
			if strings.TrimSpace(out) != "0" {
				t.Errorf("pod %s: expected 0 slots after drop, got: %s", pod, out)
			}
		}
	})

	// Verify subscriptions still exist (they survive slot loss).
	t.Run("subscriptions_survive_slot_loss", func(t *testing.T) {
		for _, pod := range pods {
			out, err := testKube.ExecSQL(pod,
				"SELECT count(*) FROM spock.subscription;")
			if err != nil {
				t.Fatalf("failed to query subscriptions on %s: %v", pod, err)
			}
			if strings.TrimSpace(out) != "1" {
				t.Errorf("pod %s: expected 1 subscription to survive, got: %s", pod, out)
			}
		}
	})

	// Re-run init-spock — should detect missing slots and recreate subscriptions.
	t.Run("recovery_via_upgrade", func(t *testing.T) {
		upgradeChart(t, "distributed-minimal-values.yaml")

		for _, name := range clusterNames {
			if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
				t.Fatalf("cluster %s not healthy after recovery: %v", name, err)
			}
		}
		if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
			logs, _ := testKube.Logs("job/pgedge-init-spock")
			t.Fatalf("init-spock job failed during recovery: %v\nlogs:\n%s", err, logs)
		}
	})

	// Verify slots are restored.
	t.Run("slots_restored", func(t *testing.T) {
		for _, pod := range pods {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
				out, err := testKube.ExecSQL(pod,
					"SELECT count(*) FROM pg_replication_slots WHERE slot_type = 'logical';")
				if err != nil {
					return false, nil
				}
				return strings.TrimSpace(out) == "1", nil
			})
			if err != nil {
				t.Errorf("pod %s: replication slot not restored after recovery", pod)
			}
		}
	})

	// Verify replication works after recovery.
	t.Run("replication_works_after_recovery", func(t *testing.T) {
		_, err := testKube.ExecSQL("pgedge-n1-1",
			"INSERT INTO test_slot_recovery VALUES (2, 'after-recovery');")
		if err != nil {
			t.Fatalf("failed to insert after recovery: %v", err)
		}

		ctx1, cancel1 := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel1()

		err = wait.Until(ctx1, 2*time.Second, func() (bool, error) {
			out, err := testKube.ExecSQL("pgedge-n2-1",
				"SELECT val FROM test_slot_recovery WHERE id = 2;")
			if err != nil {
				return false, nil
			}
			return strings.Contains(out, "after-recovery"), nil
		})
		if err != nil {
			t.Error("replication broken after slot recovery")
		}

		// Verify active-active: n2 → n1.
		_, err = testKube.ExecSQL("pgedge-n2-1",
			"INSERT INTO test_slot_recovery VALUES (3, 'n2-after-recovery');")
		if err != nil {
			t.Fatalf("failed to insert on n2 after recovery: %v", err)
		}

		ctx2, cancel2 := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel2()

		err = wait.Until(ctx2, 2*time.Second, func() (bool, error) {
			out, err := testKube.ExecSQL("pgedge-n1-1",
				"SELECT val FROM test_slot_recovery WHERE id = 3;")
			if err != nil {
				return false, nil
			}
			return strings.Contains(out, "n2-after-recovery"), nil
		})
		if err != nil {
			t.Error("active-active replication broken after slot recovery")
		}
	})
}

// TestOrphanSlotCleanupAfterNodeRemoval verifies that orphan replication slots
// on surviving nodes are cleaned up when a node is removed from the config.
func TestOrphanSlotCleanupAfterNodeRemoval(t *testing.T) {
	t.Cleanup(func() { uninstallChart(t) })
	installChart(t, "distributed-3node-values.yaml")

	allClusters := []string{"pgedge-n1", "pgedge-n2", "pgedge-n3"}
	for _, name := range allClusters {
		if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
			t.Fatalf("cluster %s not healthy: %v", name, err)
		}
	}
	if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
		logs, _ := testKube.Logs("job/pgedge-init-spock")
		t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
	}

	// Verify 3-node mesh: each node should have 2 logical replication slots.
	t.Run("initial_slot_count", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1", "pgedge-n3-1"} {
			out, err := testKube.ExecSQL(pod,
				"SELECT count(*) FROM pg_replication_slots WHERE slot_type = 'logical';")
			if err != nil {
				t.Fatalf("failed to query slots on %s: %v", pod, err)
			}
			if strings.TrimSpace(out) != "2" {
				t.Errorf("pod %s: expected 2 slots in 3-node mesh, got: %s", pod, out)
			}
		}
	})

	// Remove n3: downgrade to 2-node config.
	upgradeChart(t, "distributed-minimal-values.yaml")

	for _, name := range []string{"pgedge-n1", "pgedge-n2"} {
		if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
			t.Fatalf("cluster %s not healthy after removal: %v", name, err)
		}
	}
	if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
		logs, _ := testKube.Logs("job/pgedge-init-spock")
		t.Fatalf("init-spock job failed after removal: %v\nlogs:\n%s", err, logs)
	}

	// Verify orphan slots from n3 are cleaned up.
	t.Run("orphan_slots_cleaned", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()

				err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
					out, err := testKube.ExecSQL(pod,
						"SELECT count(*) FROM pg_replication_slots WHERE slot_type = 'logical' AND slot_name LIKE 'spk_%';")
					if err != nil {
						return false, nil
					}
					return strings.TrimSpace(out) == "1", nil
				})
				if err != nil {
					// Log the actual slot names for debugging.
					out, _ := testKube.ExecSQL(pod,
						"SELECT slot_name FROM pg_replication_slots WHERE slot_type = 'logical' AND slot_name LIKE 'spk_%';")
					t.Errorf("pod %s: expected 1 slot after removing n3, remaining slots: %s", pod, out)
				}
			})
		}
	})

	// Verify no slot names reference n3.
	t.Run("no_n3_slot_references", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod,
					"SELECT slot_name FROM pg_replication_slots WHERE slot_type = 'logical' AND slot_name LIKE 'spk_%';")
				if err != nil {
					t.Fatalf("failed to query slot names on %s: %v", pod, err)
				}
				if strings.Contains(out, "n3") {
					t.Errorf("pod %s: found slot referencing removed node n3: %s", pod, out)
				}
			})
		}
	})

	// Verify spock.node on both survivors has no entry for n3.
	t.Run("no_n3_spock_node_entries", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod,
					"SELECT node_name FROM spock.node WHERE node_name = 'n3';")
				if err != nil {
					t.Fatalf("failed to query spock.node on %s: %v", pod, err)
				}
				if strings.Contains(out, "n3") {
					t.Errorf("pod %s: stale spock.node entry for n3 still exists: %s", pod, out)
				}
			})
		}
	})

	// Verify replication still works between surviving nodes.
	t.Run("replication_works_after_cleanup", func(t *testing.T) {
		_, err := testKube.ExecSQL("pgedge-n1-1",
			"CREATE TABLE test_orphan_cleanup (id int PRIMARY KEY, val text);")
		if err != nil {
			t.Fatalf("failed to create test table: %v", err)
		}
		_, err = testKube.ExecSQL("pgedge-n1-1",
			"INSERT INTO test_orphan_cleanup VALUES (1, 'after-cleanup');")
		if err != nil {
			t.Fatalf("failed to insert: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		err = wait.Until(ctx, 2*time.Second, func() (bool, error) {
			out, err := testKube.ExecSQL("pgedge-n2-1",
				"SELECT val FROM test_orphan_cleanup WHERE id = 1;")
			if err != nil {
				return false, nil
			}
			return strings.Contains(out, "after-cleanup"), nil
		})
		if err != nil {
			t.Error("replication broken between surviving nodes after orphan cleanup")
		}
	})
}

// TestResetSpock verifies that the resetSpock flag drops and recreates all
// Spock state. Simulates stale spock catalog state (foreign node entries,
// wrong node_interface DSN) and verifies resetSpock cleans it up.
func TestResetSpock(t *testing.T) {
	t.Cleanup(func() { uninstallChart(t) })
	installChart(t, "distributed-minimal-values.yaml")

	clusterNames := []string{"pgedge-n1", "pgedge-n2"}
	for _, name := range clusterNames {
		if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
			t.Fatalf("cluster %s not healthy: %v", name, err)
		}
	}
	if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
		logs, _ := testKube.Logs("job/pgedge-init-spock")
		t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
	}

	// Set up repset state to verify it survives the reset:
	// - A user table added to the default repset
	// - A custom repset with its own table
	t.Run("setup_repsets", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			// Create a table that DDL replication auto-adds to the default repset.
			_, err := testKube.ExecSQL(pod,
				"CREATE TABLE IF NOT EXISTS test_default_repset (id int PRIMARY KEY, val text);")
			if err != nil {
				t.Fatalf("failed to create default repset table on %s: %v", pod, err)
			}

			// Create a custom repset with a table only in that repset.
			// Disable AutoDDL so the table isn't auto-added to default.
			_, err = testKube.ExecSQL(pod, `
				SET spock.enable_ddl_replication = off;
				CREATE TABLE IF NOT EXISTS test_custom_repset (id int PRIMARY KEY, val text);
				SELECT spock.repset_create('custom_repset');
				SELECT spock.repset_add_table('custom_repset', 'test_custom_repset');
			`)
			if err != nil {
				t.Fatalf("failed to create custom repset on %s: %v", pod, err)
			}
		}
	})

	// Simulate a realistic post-restore state: corrupt DSN, drop slots, drop subscription.
	t.Run("simulate_stale_restore", func(t *testing.T) {
		// Corrupt the node_interface DSN.
		_, err := testKube.ExecSQL("pgedge-n1-1", `
			SELECT spock.repair_mode('True');
			UPDATE spock.node_interface SET if_dsn = 'host=CORRUPTED dbname=app user=pgedge port=5432';
		`)
		if err != nil {
			t.Fatalf("failed to corrupt node_interface: %v", err)
		}

		// Drop all subscriptions on n1 (simulates stale/missing subs after restore).
		_, err = testKube.ExecSQL("pgedge-n1-1",
			"SELECT spock.sub_drop(sub_name, true) FROM spock.subscription;")
		if err != nil {
			t.Fatalf("failed to drop subscriptions on n1: %v", err)
		}

		// Drop replication slots on n1 (slots aren't copied during restore).
		_, err = testKube.ExecSQL("pgedge-n1-1", dropSlotsSQL)
		if err != nil {
			t.Fatalf("failed to drop slots on n1: %v", err)
		}

		// Verify the damage.
		out, err := testKube.ExecSQL("pgedge-n1-1",
			"SELECT count(*) FROM spock.subscription;")
		if err != nil {
			t.Fatalf("failed to query subscriptions: %v", err)
		}
		if strings.TrimSpace(out) != "0" {
			t.Fatalf("expected 0 subscriptions after drop, got: %s", out)
		}

		out, err = testKube.ExecSQL("pgedge-n1-1",
			"SELECT count(*) FROM pg_replication_slots WHERE slot_type = 'logical';")
		if err != nil {
			t.Fatalf("failed to query slots: %v", err)
		}
		if strings.TrimSpace(out) != "0" {
			t.Fatalf("expected 0 slots after drop, got: %s", out)
		}
	})

	// Upgrade with resetSpock: true.
	t.Run("reset_via_upgrade", func(t *testing.T) {
		// Hold n2's origin like an apply worker that has not exited yet, and
		// let go only after the reset has tried to drop it. The reset must
		// wait for it instead of leaving it behind.
		if _, err := testKube.ExecSQL("pgedge-n2-1", "SELECT spock.sub_disable('sub_n1_n2', true);"); err != nil {
			t.Fatalf("failed to disable sub_n1_n2 on n2: %v", err)
		}
		// The apply worker may not have exited yet, so retry while it still
		// holds the origin. The application name says the origin is held.
		held := make(chan error, 1)
		go func() {
			_, err := testKube.ExecSQL("pgedge-n2-1", `
				DO $$
				BEGIN
					FOR i IN 1..50 LOOP
						BEGIN
							PERFORM pg_replication_origin_session_setup('spk_app_n1_sub_n1_n2');
							PERFORM set_config('application_name', 'origin_holder', false);
							RETURN;
						EXCEPTION WHEN object_in_use THEN
							PERFORM pg_sleep(0.2);
						END;
					END LOOP;
					RAISE EXCEPTION 'origin spk_app_n1_sub_n1_n2 still in use';
				END $$;
				SELECT pg_sleep(600);`)
			held <- err
		}()
		holdCtx, holdCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer holdCancel()
		err := wait.Until(holdCtx, time.Second, func() (bool, error) {
			select {
			case err := <-held:
				return false, fmt.Errorf("holder exited: %w", err)
			default:
			}
			out, err := testKube.ExecSQL("pgedge-n2-1",
				"SELECT count(*) FROM pg_stat_activity WHERE application_name = 'origin_holder';")
			return err == nil && strings.TrimSpace(out) == "1", nil
		})
		if err != nil {
			t.Fatalf("failed to hold origin on n2: %v", err)
		}

		// helm waits for the init-spock job, so release the origin alongside
		// the upgrade: a few seconds after the reset dropped Spock on n2, by
		// which time it has tried to drop the origin at least once.
		released := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			err := wait.Until(ctx, time.Second, func() (bool, error) {
				logs, _ := testKube.Logs("job/pgedge-init-spock")
				return strings.Contains(logs, `"msg":"dropped spock extension","node":"n2"`), nil
			})
			if err == nil {
				time.Sleep(3 * time.Second)
				_, err = testKube.ExecSQL("pgedge-n2-1",
					"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'origin_holder';")
			}
			released <- err
		}()

		upgradeChart(t, "distributed-reset-spock-values.yaml")

		for _, name := range clusterNames {
			if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
				t.Fatalf("cluster %s not healthy after reset: %v", name, err)
			}
		}
		err = wait.ForJobComplete(testKube, "pgedge-init-spock", timeout)
		logs, _ := testKube.Logs("job/pgedge-init-spock")
		if err != nil {
			t.Fatalf("init-spock job failed after reset: %v\nlogs:\n%s", err, logs)
		}
		if err := <-released; err != nil {
			t.Fatalf("failed to release origin on n2: %v", err)
		}
		if strings.Contains(logs, "drop replication origin failed") {
			t.Errorf("reset left a replication origin behind:\n%s", logs)
		}
	})

	// Verify the corrupted DSN was fixed by the reset.
	t.Run("node_interface_dsn_restored", func(t *testing.T) {
		out, err := testKube.ExecSQL("pgedge-n1-1",
			"SELECT if_dsn FROM spock.node_interface WHERE if_name = 'n1';")
		if err != nil {
			t.Fatalf("failed to query node_interface: %v", err)
		}
		if strings.Contains(out, "CORRUPTED") {
			t.Errorf("node_interface DSN still corrupted after reset: %s", out)
		}
		if !strings.Contains(out, "pgedge-n1-rw") {
			t.Errorf("node_interface DSN doesn't contain expected hostname: %s", out)
		}
	})

	// Verify correct node count and names.
	t.Run("correct_nodes_exist", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod,
					"SELECT node_name FROM spock.node ORDER BY node_name;")
				if err != nil {
					t.Fatalf("failed to query spock.node on %s: %v", pod, err)
				}
				got := strings.Fields(strings.TrimSpace(out))
				if len(got) != 2 || got[0] != "n1" || got[1] != "n2" {
					t.Errorf("pod %s: expected exactly [n1 n2], got: %v", pod, got)
				}
			})
		}
	})

	// Verify correct subscription count.
	t.Run("subscriptions_reestablished", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod,
					"SELECT count(*) FROM spock.subscription;")
				if err != nil {
					t.Fatalf("failed to query subscriptions on %s: %v", pod, err)
				}
				if strings.TrimSpace(out) != "1" {
					t.Errorf("pod %s: expected 1 subscription, got: %s", pod, out)
				}
			})
		}
	})

	// Verify repset configuration survived the reset.
	t.Run("repsets_preserved", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				// Custom repset still exists.
				out, err := testKube.ExecSQL(pod,
					"SELECT set_name FROM spock.replication_set WHERE set_name = 'custom_repset';")
				if err != nil {
					t.Fatalf("failed to query repsets on %s: %v", pod, err)
				}
				if !strings.Contains(out, "custom_repset") {
					t.Errorf("pod %s: custom_repset not restored after reset", pod)
				}

				// Custom repset table assignment preserved.
				out, err = testKube.ExecSQL(pod,
					"SELECT set_reloid::regclass::text FROM spock.replication_set_table rst JOIN spock.replication_set rs ON rst.set_id = rs.set_id WHERE rs.set_name = 'custom_repset';")
				if err != nil {
					t.Fatalf("failed to query custom repset tables on %s: %v", pod, err)
				}
				if !strings.Contains(out, "test_custom_repset") {
					t.Errorf("pod %s: test_custom_repset not in custom_repset after reset, got: %s", pod, out)
				}

				// Default repset table assignment preserved.
				out, err = testKube.ExecSQL(pod,
					"SELECT set_reloid::regclass::text FROM spock.replication_set_table rst JOIN spock.replication_set rs ON rst.set_id = rs.set_id WHERE rs.set_name = 'default';")
				if err != nil {
					t.Fatalf("failed to query default repset tables on %s: %v", pod, err)
				}
				if !strings.Contains(out, "test_default_repset") {
					t.Errorf("pod %s: test_default_repset not in default repset after reset, got: %s", pod, out)
				}
			})
		}
	})

	// Verify replication slots restored.
	t.Run("slots_restored", func(t *testing.T) {
		for _, pod := range []string{"pgedge-n1-1", "pgedge-n2-1"} {
			t.Run(pod, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()

				err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
					out, err := testKube.ExecSQL(pod,
						"SELECT count(*) FROM pg_replication_slots WHERE slot_type = 'logical';")
					if err != nil {
						return false, nil
					}
					return strings.TrimSpace(out) == "1", nil
				})
				if err != nil {
					t.Errorf("pod %s: replication slot not restored after reset", pod)
				}
			})
		}
	})

	// Verify replication works after reset.
	t.Run("replication_works_after_reset", func(t *testing.T) {
		_, err := testKube.ExecSQL("pgedge-n1-1",
			"CREATE TABLE IF NOT EXISTS test_reset (id int PRIMARY KEY, val text);")
		if err != nil {
			t.Fatalf("failed to create test table: %v", err)
		}
		_, err = testKube.ExecSQL("pgedge-n1-1",
			"INSERT INTO test_reset VALUES (1, 'after-reset');")
		if err != nil {
			t.Fatalf("failed to insert: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		err = wait.Until(ctx, 2*time.Second, func() (bool, error) {
			out, err := testKube.ExecSQL("pgedge-n2-1",
				"SELECT val FROM test_reset WHERE id = 1;")
			if err != nil {
				return false, nil
			}
			return strings.Contains(out, "after-reset"), nil
		})
		if err != nil {
			t.Error("replication broken after resetSpock")
		}
	})
}

// TestIdempotentReconciliation verifies that running init-spock a second time
// on an already-configured cluster produces no side effects — no subscription
// drops/recreates, no slot changes. This catches regressions like the old Python
// script's accidental full-recreation behavior.
func TestIdempotentReconciliation(t *testing.T) {
	t.Cleanup(func() { uninstallChart(t) })
	installChart(t, "distributed-minimal-values.yaml")

	clusterNames := []string{"pgedge-n1", "pgedge-n2"}
	pods := []string{"pgedge-n1-1", "pgedge-n2-1"}

	for _, name := range clusterNames {
		if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
			t.Fatalf("cluster %s not healthy: %v", name, err)
		}
	}
	if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
		logs, _ := testKube.Logs("job/pgedge-init-spock")
		t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
	}

	// Record subscription identities on each node.
	subsBefore := map[string]string{}
	for _, pod := range pods {
		out, err := testKube.ExecSQL(pod,
			"SELECT sub_id, sub_name FROM spock.subscription ORDER BY sub_name;")
		if err != nil {
			t.Fatalf("failed to query subscriptions on %s: %v", pod, err)
		}
		subsBefore[pod] = strings.TrimSpace(out)
	}

	// Record slot names on each node.
	slotsBefore := map[string]string{}
	for _, pod := range pods {
		out, err := testKube.ExecSQL(pod,
			"SELECT slot_name FROM pg_replication_slots WHERE slot_type = 'logical' ORDER BY slot_name;")
		if err != nil {
			t.Fatalf("failed to query slots on %s: %v", pod, err)
		}
		slotsBefore[pod] = strings.TrimSpace(out)
	}

	// Re-run init-spock.
	upgradeChart(t, "distributed-minimal-values.yaml")

	for _, name := range clusterNames {
		if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
			t.Fatalf("cluster %s not healthy after re-run: %v", name, err)
		}
	}
	if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
		logs, _ := testKube.Logs("job/pgedge-init-spock")
		t.Fatalf("init-spock job failed on re-run: %v\nlogs:\n%s", err, logs)
	}

	// Verify subscriptions were NOT recreated (same sub_id means same subscription).
	t.Run("subscriptions_unchanged", func(t *testing.T) {
		for _, pod := range pods {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod,
					"SELECT sub_id, sub_name FROM spock.subscription ORDER BY sub_name;")
				if err != nil {
					t.Fatalf("failed to query subscriptions on %s: %v", pod, err)
				}
				after := strings.TrimSpace(out)
				if after != subsBefore[pod] {
					t.Errorf("pod %s: subscriptions changed after idempotent re-run\nbefore: %s\nafter:  %s",
						pod, subsBefore[pod], after)
				}
			})
		}
	})

	// Verify slot names unchanged.
	t.Run("slots_unchanged", func(t *testing.T) {
		for _, pod := range pods {
			t.Run(pod, func(t *testing.T) {
				out, err := testKube.ExecSQL(pod,
					"SELECT slot_name FROM pg_replication_slots WHERE slot_type = 'logical' ORDER BY slot_name;")
				if err != nil {
					t.Fatalf("failed to query slots on %s: %v", pod, err)
				}
				after := strings.TrimSpace(out)
				if after != slotsBefore[pod] {
					t.Errorf("pod %s: slots changed after idempotent re-run\nbefore: %s\nafter:  %s",
						pod, slotsBefore[pod], after)
				}
			})
		}
	})

	// Verify replication still works.
	t.Run("replication_still_works", func(t *testing.T) {
		_, err := testKube.ExecSQL("pgedge-n1-1",
			"CREATE TABLE test_idempotent (id int PRIMARY KEY, val text);")
		if err != nil {
			t.Fatalf("failed to create test table: %v", err)
		}
		_, err = testKube.ExecSQL("pgedge-n1-1",
			"INSERT INTO test_idempotent VALUES (1, 'idempotent-check');")
		if err != nil {
			t.Fatalf("failed to insert: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		err = wait.Until(ctx, 2*time.Second, func() (bool, error) {
			out, err := testKube.ExecSQL("pgedge-n2-1",
				"SELECT val FROM test_idempotent WHERE id = 1;")
			if err != nil {
				return false, nil
			}
			return strings.Contains(out, "idempotent-check"), nil
		})
		if err != nil {
			t.Error("replication broken after idempotent re-run")
		}
	})
}

// TestInvalidatedSlotRecovery covers a provider slot that Postgres has
// invalidated (wal_status 'lost'). The slot stays in pg_replication_slots, but
// the subscription is down for good. Re-running init-spock should recreate the
// subscription and its slot.
func TestInvalidatedSlotRecovery(t *testing.T) {
	const values = "distributed-idle-slot-timeout-values.yaml"
	const slotStatus = "SELECT coalesce((SELECT wal_status FROM pg_replication_slots WHERE slot_name = 'spk_app_n1_sub_n1_n2'), 'missing');"
	const subStatus = "SELECT status FROM spock.sub_show_status('sub_n1_n2');"

	// idle_replication_slot_timeout exists from Postgres 18, the chart default.
	// Image tags start with the major version, e.g. "17-spock5-standard".
	if postgresImg != "" {
		tag := postgresImg[strings.LastIndex(postgresImg, ":")+1:]
		if major, _ := strconv.Atoi(strings.SplitN(tag, "-", 2)[0]); major < 18 {
			t.Skipf("needs Postgres 18 or later for idle_replication_slot_timeout, POSTGRES_IMAGE is %s", postgresImg)
		}
	}

	t.Cleanup(func() { uninstallChart(t) })
	installChart(t, values)

	clusterNames := []string{"pgedge-n1", "pgedge-n2"}
	for _, name := range clusterNames {
		if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
			t.Fatalf("cluster %s not healthy: %v", name, err)
		}
	}
	if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
		logs, _ := testKube.Logs("job/pgedge-init-spock")
		t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
	}

	if _, err := testKube.ExecSQL("pgedge-n1-1",
		"CREATE TABLE test_invalidated_slot (id int PRIMARY KEY, val text);"); err != nil {
		t.Fatalf("failed to create test table: %v", err)
	}
	waitForRow := func(pod string, id int) error {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		return wait.Until(ctx, 2*time.Second, func() (bool, error) {
			out, err := testKube.ExecSQL(pod,
				fmt.Sprintf("SELECT count(*) FROM test_invalidated_slot WHERE id = %d;", id))
			return err == nil && strings.TrimSpace(out) == "1", nil
		})
	}
	waitForSQL := func(pod, sql, want string, d time.Duration) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		var out string
		err := wait.Until(ctx, 3*time.Second, func() (bool, error) {
			o, err := testKube.ExecSQL(pod, sql)
			out = strings.TrimSpace(o)
			return err == nil && out == want, nil
		})
		return out, err
	}

	// Stop the subscriber long enough for Postgres to invalidate the idle
	// provider slot, then start it again: it can no longer read the slot.
	t.Run("invalidate_slot", func(t *testing.T) {
		// The table's DDL must reach n2 before its apply worker stops.
		if out, err := waitForSQL("pgedge-n2-1",
			"SELECT to_regclass('test_invalidated_slot') IS NOT NULL;", "t", 60*time.Second); err != nil {
			t.Fatalf("test table did not reach n2, got %q", out)
		}
		if _, err := testKube.ExecSQL("pgedge-n2-1",
			"SELECT spock.sub_disable('sub_n1_n2', true);"); err != nil {
			t.Fatalf("failed to disable subscription: %v", err)
		}
		// Invalidation happens at a checkpoint once the slot has been idle
		// longer than idle_replication_slot_timeout.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		var out string
		err := wait.Until(ctx, 3*time.Second, func() (bool, error) {
			if _, err := testKube.ExecSQL("pgedge-n1-1", "CHECKPOINT;"); err != nil {
				return false, nil
			}
			o, err := testKube.ExecSQL("pgedge-n1-1", slotStatus)
			out = strings.TrimSpace(o)
			return err == nil && out == "lost", nil
		})
		if err != nil {
			t.Fatalf("slot not invalidated: wal_status %q", out)
		}
		if _, err := testKube.ExecSQL("pgedge-n2-1",
			"SELECT spock.sub_enable('sub_n1_n2', true);"); err != nil {
			t.Fatalf("failed to enable subscription: %v", err)
		}
		if out, err := waitForSQL("pgedge-n2-1", subStatus, "down", 60*time.Second); err != nil {
			t.Fatalf("subscription should be down on an invalidated slot, got %q", out)
		}
	})

	t.Run("recovery_via_upgrade", func(t *testing.T) {
		upgradeChart(t, values)
		if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
			logs, _ := testKube.Logs("job/pgedge-init-spock")
			t.Fatalf("init-spock job failed during recovery: %v\nlogs:\n%s", err, logs)
		}
		if out, err := waitForSQL("pgedge-n1-1", slotStatus, "reserved", 60*time.Second); err != nil {
			t.Errorf("slot not recreated: wal_status %q", out)
		}
		if out, err := waitForSQL("pgedge-n2-1", subStatus, "replicating", 60*time.Second); err != nil {
			t.Errorf("subscription not replicating after recovery, got %q", out)
		}
	})

	t.Run("replication_works_after_recovery", func(t *testing.T) {
		if _, err := testKube.ExecSQL("pgedge-n1-1",
			"INSERT INTO test_invalidated_slot VALUES (1, 'n1-after-recovery');"); err != nil {
			t.Fatalf("failed to insert on n1: %v", err)
		}
		if err := waitForRow("pgedge-n2-1", 1); err != nil {
			t.Error("n1 -> n2 replication broken after recovery")
		}
		if _, err := testKube.ExecSQL("pgedge-n2-1",
			"INSERT INTO test_invalidated_slot VALUES (2, 'n2-after-recovery');"); err != nil {
			t.Fatalf("failed to insert on n2: %v", err)
		}
		if err := waitForRow("pgedge-n1-1", 2); err != nil {
			t.Error("n2 -> n1 replication broken after recovery")
		}
	})
}

// dropOriginsSQL drops the replication origin of every subscription,
// retrying until the apply workers of the (already disabled) subscriptions
// have exited and released them. Run it in its own transaction after the
// subscriptions are disabled, so the workers see the change.
var dropOriginsSQL = `DO $body$
DECLARE
  r RECORD;
  attempts INT;
BEGIN
  FOR r IN SELECT sub_slot_name FROM spock.subscription
  LOOP
    attempts := 0;
    LOOP
      BEGIN
        PERFORM pg_replication_origin_drop(r.sub_slot_name);
        EXIT;
      EXCEPTION WHEN object_in_use THEN
        attempts := attempts + 1;
        IF attempts > 20 THEN
          RAISE EXCEPTION 'failed to drop origin % after 20 attempts', r.sub_slot_name;
        END IF;
        PERFORM pg_sleep(0.5);
      END;
    END LOOP;
  END LOOP;
END $body$;`

// missingOriginsSQL counts subscriptions without a replication origin.
const missingOriginsSQL = `SELECT count(*) FROM spock.subscription s
  WHERE NOT EXISTS (SELECT 1 FROM pg_replication_origin o WHERE o.roname = s.sub_slot_name);`

// TestReplicationOriginLossRecovery simulates the state an in-place major
// upgrade leaves a node in: subscriptions and provider slots survive, but
// pg_upgrade does not carry over the replication origins, so the apply
// workers fail. Re-running init-spock should recreate the origins at the
// applied position without recreating the subscriptions, and the changes
// written while replication was down should then arrive.
func TestReplicationOriginLossRecovery(t *testing.T) {
	t.Cleanup(func() { uninstallChart(t) })
	installOriginTest(t, "test_origin_recovery")

	// sub_id is a hash of the subscription name, so a dropped and recreated
	// subscription keeps it. sub_created_at is set only on insert.
	subBefore, err := testKube.ExecSQL("pgedge-n2-1", "SELECT sub_created_at FROM spock.subscription;")
	if err != nil {
		t.Fatalf("failed to query subscription on n2: %v", err)
	}

	// The position n2 has applied from n1, which init-spock must restore the
	// origin to. Read after the origin is dropped, once the apply worker has
	// stopped and flushed its progress.
	var appliedLSN string

	t.Run("drop_origins", func(t *testing.T) {
		dropN2Origins(t)

		out, err := testKube.ExecSQL("pgedge-n2-1", `SELECT p.remote_lsn FROM spock.progress p
		  JOIN spock.subscription s ON p.node_id = s.sub_target AND p.remote_node_id = s.sub_origin;`)
		if err != nil {
			t.Fatalf("failed to read spock.progress on n2: %v", err)
		}
		appliedLSN = strings.TrimSpace(out)
		if appliedLSN == "" || appliedLSN == "0/0" {
			t.Fatalf("expected spock.progress on n2 to record an applied position, got %q", appliedLSN)
		}
	})

	// Written while n2 cannot apply changes; must arrive after recovery.
	_, err = testKube.ExecSQL("pgedge-n1-1",
		"INSERT INTO test_origin_recovery VALUES (1, 'during-outage');")
	if err != nil {
		t.Fatalf("failed to insert on n1: %v", err)
	}

	t.Run("recovery_via_upgrade", recoverViaUpgrade)

	t.Run("origins_restored", func(t *testing.T) {
		out, err := testKube.ExecSQL("pgedge-n2-1", missingOriginsSQL)
		if err != nil {
			t.Fatalf("failed to count missing origins on n2: %v", err)
		}
		if strings.TrimSpace(out) != "0" {
			t.Errorf("expected every subscription on n2 to have an origin, %s missing", strings.TrimSpace(out))
		}
	})

	// Recreating the origin at 0/0 would make n1 resend anything n2 applied
	// but had not confirmed, so init-spock must restore the applied position.
	t.Run("origin_restored_at_applied_position", func(t *testing.T) {
		assertOriginRecreatedAt(t, appliedLSN)
	})

	t.Run("subscription_not_recreated", func(t *testing.T) {
		subAfter, err := testKube.ExecSQL("pgedge-n2-1", "SELECT sub_created_at FROM spock.subscription;")
		if err != nil {
			t.Fatalf("failed to query subscription on n2: %v", err)
		}
		if strings.TrimSpace(subAfter) != strings.TrimSpace(subBefore) {
			t.Errorf("subscription was recreated: sub_created_at before %s, after %s",
				strings.TrimSpace(subBefore), strings.TrimSpace(subAfter))
		}
	})

	t.Run("outage_changes_arrive", func(t *testing.T) {
		waitForRowOnN2(t, "test_origin_recovery", 1, "during-outage")
	})

	t.Run("replication_works_after_recovery", func(t *testing.T) {
		verifyMeshReplication(t, "test_origin_recovery", []string{"pgedge-n1-1", "pgedge-n2-1"}, 100)
	})
}

// TestReplicationOriginStaleProgress covers a spock.progress row left behind
// by an earlier node with the same name. Spock never deletes these rows, so
// after a node is removed and re-added, its peers keep the old node's position
// until the new node's first change is applied. Restoring a lost origin to
// that position would skip the new node's changes, so init-spock must ignore
// a position recorded before the subscription was created and use 0/0.
func TestReplicationOriginStaleProgress(t *testing.T) {
	t.Cleanup(func() { uninstallChart(t) })
	installOriginTest(t, "test_origin_stale")

	t.Run("drop_origins", func(t *testing.T) {
		dropN2Origins(t)

		// Make n2's progress row look like it belongs to a previous n1: a
		// position far ahead of n1's WAL, recorded before the subscription
		// was created.
		_, err := testKube.ExecSQL("pgedge-n2-1", `UPDATE spock.progress p
		    SET remote_lsn = 'FF/0', remote_commit_ts = s.sub_created_at - interval '1 hour'
		   FROM spock.subscription s
		  WHERE p.node_id = s.sub_target AND p.remote_node_id = s.sub_origin;`)
		if err != nil {
			t.Fatalf("failed to make spock.progress stale on n2: %v", err)
		}
	})

	// Skipped if the origin were restored to the stale position.
	_, err := testKube.ExecSQL("pgedge-n1-1",
		"INSERT INTO test_origin_stale VALUES (1, 'after-stale');")
	if err != nil {
		t.Fatalf("failed to insert on n1: %v", err)
	}

	t.Run("recovery_via_upgrade", recoverViaUpgrade)

	t.Run("origin_restored_at_zero", func(t *testing.T) {
		assertOriginRecreatedAt(t, "0/0")
	})

	t.Run("changes_arrive", func(t *testing.T) {
		waitForRowOnN2(t, "test_origin_stale", 1, "after-stale")
	})
}

// installOriginTest installs the two-node chart and creates a replicated
// (id int, val text) table.
func installOriginTest(t *testing.T, table string) {
	t.Helper()
	installChart(t, "distributed-minimal-values.yaml")
	waitForOriginTestClusters(t)

	if _, err := testKube.ExecSQL("pgedge-n1-1",
		fmt.Sprintf("CREATE TABLE %s (id int PRIMARY KEY, val text);", table)); err != nil {
		t.Fatalf("failed to create %s: %v", table, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
		_, err := testKube.ExecSQL("pgedge-n2-1", fmt.Sprintf("SELECT 1 FROM %s;", table))
		return err == nil, nil
	})
	if err != nil {
		t.Fatalf("%s did not replicate to n2", table)
	}
}

func waitForOriginTestClusters(t *testing.T) {
	t.Helper()
	for _, name := range []string{"pgedge-n1", "pgedge-n2"} {
		if err := wait.ForClusterHealthy(testKube, name, timeout); err != nil {
			t.Fatalf("cluster %s not healthy: %v", name, err)
		}
	}
	if err := wait.ForJobComplete(testKube, "pgedge-init-spock", timeout); err != nil {
		logs, _ := testKube.Logs("job/pgedge-init-spock")
		t.Fatalf("init-spock job failed: %v\nlogs:\n%s", err, logs)
	}
}

// dropN2Origins leaves n2 the way pg_upgrade does: its subscription enabled
// but its replication origin gone. Each step runs in its own transaction,
// because disabling only stops the apply worker once it commits.
func dropN2Origins(t *testing.T) {
	t.Helper()
	steps := []struct{ name, sql string }{
		{"disable subscriptions", "SELECT spock.sub_disable(sub_name) FROM spock.subscription;"},
		{"drop replication origins", dropOriginsSQL},
		{"enable subscriptions", "SELECT spock.sub_enable(sub_name) FROM spock.subscription;"},
	}
	for _, step := range steps {
		if _, err := testKube.ExecSQL("pgedge-n2-1", step.sql); err != nil {
			t.Fatalf("failed to %s on n2: %v", step.name, err)
		}
	}
	out, err := testKube.ExecSQL("pgedge-n2-1", missingOriginsSQL)
	if err != nil {
		t.Fatalf("failed to count missing origins on n2: %v", err)
	}
	if strings.TrimSpace(out) != "1" {
		t.Fatalf("expected 1 subscription without an origin on n2, got: %s", out)
	}
}

// recoverViaUpgrade re-runs init-spock with an unchanged helm upgrade.
func recoverViaUpgrade(t *testing.T) {
	upgradeChart(t, "distributed-minimal-values.yaml")
	waitForOriginTestClusters(t)
}

// assertOriginRecreatedAt checks that init-spock logged recreating the origin
// at lsn.
func assertOriginRecreatedAt(t *testing.T, lsn string) {
	t.Helper()
	logs, err := testKube.Logs("job/pgedge-init-spock")
	if err != nil {
		t.Fatalf("failed to read init-spock logs: %v", err)
	}
	want := fmt.Sprintf(`"lsn":%q`, lsn)
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "recreated missing replication origin") {
			if !strings.Contains(line, want) {
				t.Errorf("origin recreated at the wrong position, want %s: %s", want, line)
			}
			return
		}
	}
	t.Errorf("init-spock did not log recreating the origin:\n%s", logs)
}

func waitForRowOnN2(t *testing.T, table string, id int, val string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err := wait.Until(ctx, 2*time.Second, func() (bool, error) {
		out, err := testKube.ExecSQL("pgedge-n2-1",
			fmt.Sprintf("SELECT val FROM %s WHERE id = %d;", table, id))
		if err != nil {
			return false, nil
		}
		return strings.Contains(out, val), nil
	})
	if err != nil {
		t.Errorf("row %d (%s) did not reach n2", id, val)
	}
}
