# Upgrading Postgres

You can use simple chart modifications to perform either a minor or major version upgrade of Spock or pgEdge Distributed Postgres.

## Minor Version Upgrades

This chart utilizes a mutable tag by default to pull the latest pgEdge Enterprise Postgres image for Postgres 18 and Spock 5.

The use of this mutable tag in the chart makes it easier to keep examples updated as new versions of Postgres and Spock are released.

```yaml
clusterSpec:
  imagePullPolicy: Always
  imageName: ghcr.io/pgedge/pgedge-postgres:18-spock5-standard
```

!!! note

    When deploying this chart in your production environment, we recommend pinning to the latest immutable tag for your desired versions and image flavor.

You can find a tag for your desired Postgres and Spock version in the [pgEdge GitHub Container Registry](https://github.com/pgEdge/postgres-images/pkgs/container/pgedge-postgres).

For example, this pins to a specific Postgres minor version and Spock minor version for the `standard` image flavor.

```yaml
clusterSpec:
  imagePullPolicy: Always
  imageName: ghcr.io/pgedge/pgedge-postgres:18.3-spock5.0.6-standard
```

In order to perform minor version upgrades for Postgres or Spock, simply update the `imageName` and perform a `helm upgrade`. CloudNativePG will handle rolling out the new image across your nodes.

## Major Version Upgrades

For Postgres major version upgrades, this chart supports two strategies:

- Using Spock to bootstrap new nodes with a new major version.
- Performing an in-place upgrade via CloudNativePG to a new major version.

!!! note

    PostgreSQL 19 requires CloudNativePG 1.30 or later. Before you upgrade any node to Postgres 19 with either strategy, check which operator version you are running:

    ```shell
    kubectl get deployment -n cnpg-system -l app.kubernetes.io/name=cloudnative-pg \
      -o jsonpath='{.items[0].spec.template.spec.containers[0].image}'
    ```

    If it is older than 1.30, upgrade the operator first:

    ```shell
    helm repo update
    helm upgrade cnpg pgedge/cloudnative-pg --namespace cnpg-system
    ```

    Upgrading the operator can trigger a rolling restart of the Postgres pods on your existing nodes. See the CloudNativePG [upgrade documentation](https://cloudnative-pg.io/docs/1.31/installation_upgrade/#upgrades) for details.

Both approaches require stopping all writes from your applications to existing nodes in order to ensure data remains aligned during the upgrade process.

In addition to stopping writes from your applications, you should also ensure that outstanding writes have been replicated to all existing nodes before performing an upgrade.

!!! info

    You can monitor replication lag using the `spock.lag_tracker` view on each node. The `replication_lag_bytes` column should be zero across all subscriptions before proceeding. For in-place upgrades, `spock.lag_tracker` is not enough, because `pg_upgrade` also checks the state of every logical replication slot. Use the slot check described in [Performing in-place upgrades via CloudNativePG](#performing-in-place-upgrades-via-cloudnativepg).

!!! warning

    You should thoroughly test upgrade scenarios in a separate environment before proceeding on your production database. In addition, you should take backups of the existing data using CloudNativePG, and be prepared to restore in the event of unforeseen problems.

### Upgrading major versions via Spock bootstrap

If your database schema is compatible across major versions, you can use Spock to bootstrap upgraded nodes into your installation in order to gradually perform a major version upgrade.

For example, let's assume you have 2 nodes running Postgres 18:

```yaml
pgEdge:
  appName: pgedge
  nodes:
    - name: n1
      hostname: pgedge-n1-rw
    - name: n2
      hostname: pgedge-n2-rw

  clusterSpec:
    imageName: ghcr.io/pgedge/pgedge-postgres:18-spock5-standard
    storage:
      size: 1Gi
```

You can add a new node (n3) running Postgres 19, with bootstrap configuration to load data from an existing node running Postgres 18:

```yaml
pgEdge:
  appName: pgedge
  nodes:
    - name: n1
      hostname: pgedge-n1-rw
    - name: n2
      hostname: pgedge-n2-rw
    - name: n3
      hostname: pgedge-n3-rw
      bootstrap:
        mode: spock
        sourceNode: n1
      clusterSpec:
        imageName: ghcr.io/pgedge/pgedge-postgres:19-spock5-standard

  clusterSpec:
    imageName: ghcr.io/pgedge/pgedge-postgres:18-spock5-standard
    storage:
      size: 1Gi
```

Using this approach, you can gradually upgrade to Postgres 19 by removing existing Postgres 18 nodes.

### Performing in-place upgrades via CloudNativePG

CloudNativePG supports in-place major version upgrades using its [Offline In-Place Major Upgrades](https://cloudnative-pg.io/docs/1.31/postgres_upgrades/#offline-in-place-major-upgrades) approach.

!!! warning

    Upgrade **one node at a time** and follow every step below. If you prefer to avoid `pg_upgrade` altogether, [upgrade via Spock bootstrap](#upgrading-major-versions-via-spock-bootstrap) instead.

Do not change the chart-wide `clusterSpec.imageName` to upgrade every node at once. All nodes then shut down together, so they stop consuming each other's replication slots, and `pg_upgrade` can reject those slots with `The slot "spk_..." has not consumed the WAL yet`. A zero `replication_lag_bytes` in `spock.lag_tracker` does not detect this problem.

`pg_upgrade` does not carry over Spock's replication origins. Until the origins are recreated, every subscription on the upgraded node shows `down` in `spock.sub_show_status()`, and the Postgres logs repeat `ERROR: replication origin "spk_..." does not exist`. The `init-spock` job that runs at the end of each `helm upgrade` recreates any missing origin at the position the node last recorded as applied in `spock.progress`, which `pg_upgrade` keeps. The subscriptions then resume from that position, so the node does not apply the same changes twice. See [#95](https://github.com/pgEdge/pgedge-helm/issues/95) for details.

For example, given the following two node configuration running Postgres 18:

```yaml
pgEdge:
  appName: pgedge
  nodes:
    - name: n1
      hostname: pgedge-n1-rw
    - name: n2
      hostname: pgedge-n2-rw
  clusterSpec:
    imageName: ghcr.io/pgedge/pgedge-postgres:18-spock5-standard
    storage:
      size: 1Gi
```

Upgrade each node in turn as follows.

1.  Before you upgrade a node, confirm that its peers have consumed all of its logical replication slots. A `replicating` status does not show this, and `pg_upgrade` rejects any slot that has not consumed its WAL. Run this on the node you are about to upgrade, for example `pgedge-n1`:

    ```shell
    kubectl cnpg psql pgedge-n1 -- -d app -c "
      SELECT slot_name, plugin, active, invalidation_reason,
             pg_wal_lsn_diff(pg_current_wal_lsn(), confirmed_flush_lsn) AS pending_bytes
      FROM pg_replication_slots
      WHERE slot_type = 'logical' AND NOT temporary;"
    ```

    `pg_upgrade` checks every permanent logical slot, not only Spock's, so the query lists them all. It rejects any slot that has been invalidated or that still has changes its consumer has not received. Every slot must show an empty `invalidation_reason`.

    Every Spock slot (named `spk_...`) must show `active` as `t` and `pending_bytes` as `0`. With writes stopped, a Spock slot reaches `0` within a few seconds. If a Spock slot stays inactive or `pending_bytes` stays above `0`, check the subscriptions on the peer that consumes that slot before you continue. If a Spock slot has been invalidated, see [Recovering Lost Replication Slots](monitoring.md#recovering-lost-replication-slots).

    For other logical slots, for example for change data capture, make sure their consumers have received all changes. `pending_bytes` is only a guide for these slots: it can stay above `0` after the consumer has caught up, because it also counts WAL that contains no row changes, such as checkpoints, which `pg_upgrade` ignores. On Postgres 17 or later, `pg_upgrade` makes the final check. If it rejects a slot, it fails before it changes any data, and you can recover as described in [Recovering a node that fails to upgrade](#recovering-a-node-that-fails-to-upgrade). On Postgres 16, `pg_upgrade` does not check these slots, so confirm that every consumer has received all changes before you upgrade.

    The query skips temporary slots because they are dropped when the node shuts down for the upgrade, and `pg_upgrade` does not check them. If an application reads changes through a temporary slot, stop it first, because it loses its slot and position.

    If the node runs Postgres 16, remove `invalidation_reason` from the query, because Postgres 16 does not have that column, and apply the same checks to the other columns. The check matters even more on Postgres 16. `pg_upgrade` only carries logical slots over from Postgres 17 or later, so it drops the node's slots. The `init-spock` job that runs during the `helm upgrade` in step 2 then recreates the subscriptions that read from the node, starting from the node's current position, and any change that a peer has not received is lost. Other logical slots on the node, for example for change data capture, are dropped too. Recreate them after the upgrade and before you resume writes, because a new slot only streams changes committed after it is created.

2.  Set the Postgres 19 image for that node only, using its `clusterSpec`, and run `helm upgrade`:

    ```yaml
    pgEdge:
      appName: pgedge
      nodes:
        - name: n1
          hostname: pgedge-n1-rw
          clusterSpec:
            imageName: ghcr.io/pgedge/pgedge-postgres:19-spock5-standard
        - name: n2
          hostname: pgedge-n2-rw
      clusterSpec:
        imageName: ghcr.io/pgedge/pgedge-postgres:18-spock5-standard
        storage:
          size: 1Gi
    ```

    CloudNativePG runs `pg_upgrade` and replaces the node's pods. You can monitor progress using `kubectl get clusters` or `kubectl cnpg status pgedge-n1`.

    When you upgrade from Postgres 16 or 17 to 18 or later, this `helm upgrade` doesn't add the [`ssl_groups` setting](../configuration.md#post-quantum-key-exchange) yet, because `pg_upgrade` starts the old server with the node's configuration, and Postgres 16 and 17 don't start with it. The next `helm upgrade` adds it, for example the one in step 5, with a reload and no restart.

    If you deploy with `helm template`, for example with Argo CD, the chart can't read the node's data version, and the sync that changes its image from 16 or 17 sets `ssl_groups`. `pg_upgrade` then can't start the old server, and the node stays in the `Upgrading Postgres major version` phase. Set `pgEdge.sslGroups: ""` in the values for this sync, and remove it once the node's upgrade finishes, as described in [Post-quantum key exchange](../configuration.md#post-quantum-key-exchange). If `pg_upgrade` already failed this way, follow [Recovering a node that fails to upgrade](#recovering-a-node-that-fails-to-upgrade): set the node's image back to the previous version, then retry with `sslGroups: ""`.

    `helm upgrade` does not return until the `init-spock` job completes. The job waits until every node reports `Cluster in healthy state` and its data runs on the image in its spec, so it waits for `pg_upgrade` to finish even if CloudNativePG starts the upgrade after the job does. If that takes longer than the Helm timeout (5 minutes by default), Helm marks the release as failed even though the upgrade continues. Pass a `--timeout` longer than you expect the upgrade to take, for example `--timeout 30m`.

3.  Once `helm upgrade` returns and the node reports `Cluster in healthy state`, confirm that the `init-spock` job recreated the node's Spock replication origins. The job logs `recreated missing replication origin` for each origin it recreates. The following query lists any subscription that still has no origin, and should return no rows. Run it in the database Spock replicates (`app` by default):

    ```shell
    kubectl cnpg psql pgedge-n1 -- -d app -c "
      SELECT sub_name, sub_slot_name
      FROM spock.subscription s
      WHERE NOT EXISTS (
        SELECT 1 FROM pg_replication_origin o WHERE o.roname = s.sub_slot_name
      );"
    ```

    If the query returns rows, for example because the `init-spock` job failed or timed out, check the job logs with `kubectl logs job/pgedge-init-spock` and run `helm upgrade` again with the same values.

    In a [multi-cluster deployment](../multicluster.md), only the release with `pgEdge.initSpock: true` runs the `init-spock` job. If you upgraded a node in a release with `pgEdge.initSpock: false`, its origins stay missing until that job runs. Run `helm upgrade` with unchanged values for the release that has `pgEdge.initSpock: true`, against the Kubernetes context of the cluster it is installed in. Then run the query above on the upgraded node.

4.  Confirm that every subscription is `replicating` on **every** node, not only the one you upgraded:

    ```shell
    kubectl cnpg psql pgedge-n1 -- -d app -c "SELECT subscription_name, status FROM spock.sub_show_status();"
    kubectl cnpg psql pgedge-n2 -- -d app -c "SELECT subscription_name, status FROM spock.sub_show_status();"
    ```

    Do not start the next node until all subscriptions are `replicating`.

5.  Repeat steps 1 to 4 for the next node (`n2`), starting with the slot check on `pgedge-n2`. Once every node runs Postgres 19, move the image to the chart-wide `clusterSpec.imageName` and remove the per-node overrides. This last `helm upgrade` does not change any running image.

#### Recovering a node that fails to upgrade

If `pg_upgrade` fails, the cluster stays in the `Upgrading Postgres major version` phase and the `helm upgrade` that started it does not return until its `--timeout` expires. Until then, any other `helm upgrade` fails with `another operation (install/upgrade/rollback) is in progress`. Once that command returns, set the node's `imageName` back to the previous major version and run `helm upgrade` again. CloudNativePG deletes the failed upgrade job and starts the node again on its original data.

!!! note

    CloudNativePG runs `pg_upgrade` in link mode. If `pg_upgrade` fails during its checks, as it does when a slot has not consumed its WAL, the original data is untouched and the revert works as described. If it fails later, after it has started linking files, it has already renamed `global/pg_control` in the original data directory to `global/pg_control.old`, and the previous version cannot start until that file is renamed back. See the PostgreSQL [pg_upgrade documentation](https://www.postgresql.org/docs/current/pgupgrade.html) on reverting to the old cluster, and restore from a backup if you cannot recover the node.

Once the node is running again, make sure every subscription on every node is `replicating`, checking for missing origins as in step 3 where needed, and that the slot check in step 1 passes on the node, before you try again.

For detailed instructions and troubleshooting for in-place upgrades, refer to the [CloudNativePG documentation](https://cloudnative-pg.io/docs/1.31/postgres_upgrades/#offline-in-place-major-upgrades).
