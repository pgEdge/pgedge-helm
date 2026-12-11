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

    Upgrading the operator can trigger a rolling restart of the Postgres pods on your existing nodes. See the CloudNativePG [upgrade documentation](https://cloudnative-pg.io/docs/1.30/installation_upgrade/#upgrades) for details.

Both approaches require stopping all writes from your applications to existing nodes in order to ensure data remains aligned during the upgrade process.

In addition to stopping writes from your applications, you should also ensure that outstanding writes have been replicated to all existing nodes before performing an upgrade.

!!! info

    Postgres 18 introduces stricter pg_upgrade verification: any negative or high WAL lag in logical replication slots can cause the upgrade to fail. You can monitor existing replication lag for  using the `spock.lag_tracker` view on each node. The `replication_lag_bytes` column should be zero across all subscriptions before proceeding.

!!! warning

    You should thoroughly test upgrade scenarios in a separate environment before proceeding on your production database. In addition, you should take backups of the existing data using CloudNativePG, and be prepared to restore in the event of unforseen problems.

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

CloudNativePG supports in-place major version upgrades using its [Offline In-Place Major Upgrades](https://cloudnative-pg.io/docs/1.30/postgres_upgrades/#offline-in-place-major-upgrades) approach.

!!! warning

    An in-place major upgrade leaves Spock replication down until you repair it by hand. `pg_upgrade` carries over the logical replication slots but not Spock's replication origins, so after the upgrade every subscription shows `down` in `spock.sub_show_status()` and the Postgres logs repeat `ERROR: replication origin "spk_..." does not exist`. Re-running `helm upgrade` does not fix it.

    We recommend [upgrading via Spock bootstrap](#upgrading-major-versions-via-spock-bootstrap) instead. If you do upgrade in place, follow the [post-upgrade step](#restoring-replication-after-an-in-place-upgrade) below on every node.

In order to perform a major version upgrade using this chart, simply update the `imageName` in the `clusterSpec` and perform a `helm upgrade`.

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

You can perform a major version upgrade from 18 to 19 by specifying a new image for Postgres 19:

```yaml
pgEdge:
  appName: pgedge
  nodes:
    - name: n1
      hostname: pgedge-n1-rw
    - name: n2
      hostname: pgedge-n2-rw

  clusterSpec:
    imageName: ghcr.io/pgedge/pgedge-postgres:19-spock5-standard
    storage:
      size: 1Gi
```

After running `helm upgrade`, CloudNativePG will orchestrate the upgrade, performing checks and replacing pods as needed.

You can monitor upgrade progress using `kubectl get clusters` or `kubectl cnpg status <node>`.

#### Restoring replication after an in-place upgrade

Once every node reports `Cluster in healthy state`, recreate the missing Spock replication origins. Run this on each node, in the database Spock replicates (`app` by default):

```shell
kubectl cnpg psql pgedge-n1 -- -d app -c "
  SELECT pg_replication_origin_create(sub_slot_name)
  FROM spock.subscription s
  WHERE NOT EXISTS (
    SELECT 1 FROM pg_replication_origin o WHERE o.roname = s.sub_slot_name
  );"
```

Repeat for `pgedge-n2` and any other nodes. The query only creates origins that are missing, so it is safe to run more than once.

Then confirm that every subscription on each node is `replicating`:

```shell
kubectl cnpg psql pgedge-n1 -- -d app -c "SELECT subscription_name, status FROM spock.sub_show_status();"
```

Writes made while replication was down are applied once the subscriptions resume.

For detailed instructions and troubleshooting for in-place upgrades, refer to the [CloudNativePG documentation](https://cloudnative-pg.io/docs/1.30/postgres_upgrades/#offline-in-place-major-upgrades).
