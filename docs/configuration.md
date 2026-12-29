# Configuration

This chart is built around managing each pgEdge node as a [CloudNativePG](https://cloudnative-pg.io/) `Cluster`.

The chart contains a default `clusterSpec` in `values.yaml` which defines the required configuration for deploying pgEdge with CloudNativePG, including:

- deploying with the [pgEdge Enterprise Postgres Images](https://github.com/pgedge/postgres-images).
- loading and initializing required extensions for pgEdge Distributed Postgres.
- setting up required PostgreSQL configuration parameters.
- configuring client certificate authentication for managed users (app, admin, streaming_replica).
- allowing local connections for the app and admin users for testing / development purposes.

The simplest example values file, which deploys a single primary instance for each node, looks like this:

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
  clusterSpec:
    storage:
      size: 1Gi
```

Each node in the `nodes` list supports the following properties:

| Property | Required | Description |
|----------|----------|-------------|
| `name` | Yes | Unique identifier for the node (e.g., `n1`, `n2`). Used to derive Kubernetes resource names and Spock node names. |
| `hostname` | Yes | The externally routable hostname for the node. This is stored in Spock's DSN and used by other nodes for replication connections. |
| `internalHostname` | No | An optional cluster-internal hostname used for connectivity checks during initialization. When specified, the init-spock job uses this address to verify the node is accepting connections, while still using `hostname` for replication DSNs. Useful in multi-cluster deployments where `hostname` may be an external IP not routable from within the cluster. |
| `port` | No | The port PostgreSQL listens on at `hostname`. Defaults to `5432`. Stored in Spock's DSN and used by the init-spock job when it connects to `hostname`. Useful in multi-cluster deployments where `hostname` reaches the node through a NodePort or a load balancer on another port. `internalHostname` always uses `5432`. |
| `ordinal` | No | Override the automatically derived node ordinal used for `snowflake.node` and `lolor.node` configuration. |
| `clusterSpec` | No | Node-specific CloudNativePG Cluster configuration that overrides the global `clusterSpec`. |

As shown, The default `clusterSpec` can be overridden for all nodes with specific configuration required for your Kubernetes setup.

You can also override the `clusterSpec` for specific nodes if you require more granular control.

For example, to create a 3-node cluster with 3 instances on node `n1` and single instances on nodes `n2` and `n3`, you could use:

```yaml
pgEdge:
  appName: pgedge
  nodes:
    - name: n1
      hostname: pgedge-n1-rw
      clusterSpec:
        instances: 3
        postgresql:
          synchronous:
            method: any
            number: 1
            dataDurability: required
    - name: n2
      hostname: pgedge-n2-rw
    - name: n3
      hostname: pgedge-n3-rw
```

This override behavior is enabled via `mergeOverwrite` in Helm. You should be mindful that lists are replaced, not merged.

If you override a list in the `clusterSpec` for a node, you must include all required elements in that list, pulling from the values file example, and using `helm template` to verify your configuration.

For more information about configuring CloudNativePG, see the [CloudNativePG documentation](https://cloudnative-pg.io/docs/).

## Users and authentication

The chart creates several PostgreSQL roles, each with a specific purpose. Role management is built on top of CloudNativePG's [PostgreSQL Role Management roles](https://cloudnative-pg.io/docs/1.31/declarative_role_management) and [Bootstrap](https://cloudnative-pg.io/docs/1.31/bootstrap/) configuration.

| Role | Purpose | Authentication | Configurable |
|------|---------|---------------|--------------|
| **app** (owner) | Application database owner. Created by `initdb.owner`. | Client certificate (`app-client-cert` secret) and per-node password (`pgedge-n#-<owner>` secret, default `pgedge-n#-app`) | Yes — via `initdb.owner` |
| **admin** | Superuser for database administration. Used by the init-spock job. | Client certificate (`admin-client-cert` secret) and per-node password (`pgedge-n#-<adminUser>` secret, default `pgedge-n#-admin`) | Yes — via `pgEdge.adminUser` |
| **pgedge** | Internal replication user for Spock. Created by the init-spock job. | Client certificate (`pgedge-client-cert` secret) | No |
| **streaming_replica** | Used by CloudNativePG for physical streaming replication within each node's HA cluster. | Client certificate (`streaming-replica-client-cert` secret) | No |

### Customizing the database name and owner

The default application database is named `app` with an `app` owner. To use a different name, set `pgEdge.clusterSpec.bootstrap.initdb.database` and `pgEdge.clusterSpec.bootstrap.initdb.owner`:

```yaml
pgEdge:
  clusterSpec:
    bootstrap:
      initdb:
        database: mydb
        owner: myuser
```

When changing the database or owner name, you must also override `pg_hba` and `pg_ident` to match, since these are plain values that cannot reference other values:

```yaml
    postgresql:
      pg_hba:
        - hostssl mydb pgedge 0.0.0.0/0 cert
        - hostssl mydb admin 0.0.0.0/0 cert
        - hostssl mydb myuser 0.0.0.0/0 cert
        - hostssl all streaming_replica all cert map=cnpg_streaming_replica
      pg_ident:
        - local postgres admin
        - local postgres myuser
```

The client certificate for the owner (`app-client-cert` secret) will automatically use the correct `commonName` for the new owner.

### Customizing the admin role

To change the admin role name, set `pgEdge.adminUser` and update the managed role definition to match:

```yaml
pgEdge:
  adminUser: dbadmin
  clusterSpec:
    managed:
      roles:
        - name: dbadmin
          ensure: present
          comment: Admin role
          login: true
          superuser: true
```

The `adminUser` value must match a role defined in `managed.roles` with `superuser: true`. As with the database name, you must also update `pg_hba` and `pg_ident` to reference the new admin name.

### Creating additional users

Additional users can be created using CloudNativePG's [managed roles](https://cloudnative-pg.io/documentation/current/cloudnative-pg.v1/#postgresql-cnpg-io-v1-RoleConfiguration):

```yaml
pgEdge:
  clusterSpec:
    managed:
      roles:
        - name: admin
          ensure: present
          login: true
          superuser: true
        - name: readonly
          ensure: present
          login: true
          superuser: false
```

New roles need corresponding `pg_hba` entries to connect. Add them to the `pg_hba` list in your values file.

Starting with CloudNativePG 1.31, when the operator creates the application database of a new node, for example with `initdb`, it revokes `CONNECT` from `PUBLIC` on that database. A role that is not a superuser and does not own the database then cannot connect to it until you grant `CONNECT`. A node bootstrapped from another cluster or a backup, such as with `recovery`, keeps the privileges of its source database, and nodes created with an earlier operator version keep their existing privileges. After the role exists, run this on each node as the admin user, replacing `app` with your database name if you changed `initdb.database`:

```sql
GRANT CONNECT ON DATABASE app TO readonly;
```

### Password authentication

By default, CloudNativePG generates a unique password for each managed user on each node, stored in a secret named `pgedge-n#-<username>`. This means the `app` user will have a different password on `pgedge-n1` than on `pgedge-n2`.

If your application needs a consistent password across all nodes, you can pre-create a Kubernetes secret with the desired password and reference it in the role definition using `passwordSecret`. See the [CloudNativePG managed roles documentation](https://cloudnative-pg.io/documentation/current/cloudnative-pg.v1/#postgresql-cnpg-io-v1-RoleConfiguration) for details.

The `pg_hba` rules in this chart only allow `cert` authentication for remote connections, so passwords are only usable via local connections (e.g., `kubectl cnpg psql`). To fully disable password-based login for a managed role, set `disablePassword: true` in the role definition:

```yaml
pgEdge:
  clusterSpec:
    managed:
      roles:
        - name: admin
          ensure: present
          login: true
          superuser: true
          disablePassword: true
```

## Spock configuration

This chart contains a job to initialize Spock multi-master replication across all nodes once they are all available.

This job runs by default, waiting for any clusters associated with the current deployment to be ready before performing initialization.

If you wish to disable this behavior, you can set `pgEdge.initSpock` to `false`.

### snowflake.node and lolor.node

This chart automatically configures `snowflake.node` and `lolor.node` based on the `name` property of each node.

For example, a node named `n1` will have the following Postgres configuration applied to the node to ensure snowflake and lolor are configured appropriately:

```yaml
  postgresql:
    parameters:
      lolor.node: "1"
      snowflake.node: "1"
```

If you wish to override this behavior, or plan to utilize alternate naming schemes for your node, you can set the `ordinal` property for each node:

```yaml
pgEdge:
  appName: pgedge
  nodes:
    - name: a
      hostname: pgedge-a-rw
      ordinal: 1
    - name: b
      hostname: pgedge-b-rw
      ordinal: 2
    - name: c
      hostname: pgedge-c-rw
      ordinal: 3
  clusterSpec:
    storage:
      size: 1Gi
```

## Extensions

This chart supports all extensions included in the standard flavor of the [pgEdge Enterprise Postgres Image](https://github.com/pgedge/postgres-images?tab=readme-ov-file#standard-images).

By default, `shared_preload_libraries` contains `pg_stat_statements`, `snowflake`, and `spock`. For additional extensions, you may need to override `postgresql.shared_preload_libraries` and set additional parameters in `postgresql.parameters` in your `values.yaml` to ensure the extension is loaded and configured properly.

!!! note

    Always include `spock` in `shared_preload_libraries`, as it is required for core functionality provided by this chart. This chart will call `CREATE EXTENSION` for spock when initializing each CloudNativePG Cluster.

### output_plugin_libraries and older PostgreSQL minor versions

PostgreSQL 16.15, 17.11, 18.6, newer minor versions, and all PostgreSQL 19 versions add a new `output_plugin_libraries` allow-list that gates which logical decoding output plugins a server accepts. Its built-in default is `pgoutput, test_decoding`, which does not include `spock_output`. Without it on the list, Spock cannot create its replication slot and replication stops on the provider node.

This chart sets `postgresql.parameters.output_plugin_libraries` to `pgoutput, test_decoding, spock_output` by default, so that Spock keeps working once a node is running one of the patched minor versions. Since the chart defaults to a mutable image tag, a fresh install picks up a patched version automatically.

!!! warning

    `output_plugin_libraries` is a core PostgreSQL setting, not an extension GUC. A minor version older than 16.15 / 17.11 / 18.6 does not recognize it at all, and refuses to start with `unrecognized configuration parameter "output_plugin_libraries"` if it is set to any value, including an empty one. Setting this parameter is only safe once every node in your cluster is on a patched minor version.

If you pin `clusterSpec.imageName` to a minor version older than the patched ones, override the parameter to `null` at the chart-wide level in your values file rather than removing the line:

```yaml
pgEdge:
  clusterSpec:
    postgresql:
      parameters:
        output_plugin_libraries: null
```

A YAML value of `null` here deletes the corresponding key before Helm ever renders the manifest, so the parameter is omitted entirely rather than sent through as an empty string. If you need additional output plugins beyond `spock_output`, override the parameter with the full list you need instead of unsetting it.

!!! warning

    This `null` override only works at the chart-wide `pgEdge.clusterSpec` level. Setting it to `null` on a single node's `clusterSpec` does not omit the parameter: that override is merged onto the chart-wide default with Sprig's `mergeOverwrite` rather than through Helm's own values merging, and Kubernetes stores a `null` value for a `map[string]string` entry as an empty string rather than dropping the key. An empty value is still rejected exactly like any other value on a PostgreSQL version that predates this GUC. There is currently no values-only way to exempt a single node from this default while keeping it for the rest of the cluster — pin every node's image consistently instead.

### spock.failover_slots_database

Spock 5.0.14 adds `spock.failover_slots_database`, which names the database that Spock's failover slot worker connects to on each standby. With it set, the worker decodes each replication slot copy on the standby so that the copy has a consistent snapshot, and subscribers do not miss transactions that committed on the primary shortly before a failover. It must be the Spock database, and changing it requires a restart. From Spock 5.0.15, if the worker cannot connect to the database, for example because the database does not exist yet, it tries again instead of skipping the consistent snapshot check until the next restart.

This chart sets `spock.failover_slots_database` on every node to the chart-wide `pgEdge.clusterSpec.bootstrap.initdb.database` (`app` by default), which is the database the init-spock job configures Spock in. A node's own `clusterSpec.bootstrap` does not change it, so nodes bootstrapped from a backup with `initdb: null` get the same value. The chart does not set the parameter if you set it yourself, in the chart-wide or the node's `clusterSpec`. Spock versions older than 5.0.14 don't use it: PostgreSQL keeps it as an unused placeholder setting and starts without a warning.

While the setting is in place, the worker keeps a connection open to that database on every node, including primaries. As a result:

- `DROP DATABASE` on it fails. `WITH (FORCE)` closes the worker's connection, but PostgreSQL still refuses to drop a database with active logical replication slots, which the Spock database has as long as other nodes replicate from it. To stop using a node, remove it from the cluster instead (see [Removing Nodes](usage/removing_nodes.md)).
- `ALTER DATABASE ... RENAME` on it fails, and has no `FORCE` option. Turn the setting off first (see below), wait for the rolling restart to finish, and run the rename while connected to another database. To turn the setting back on, set it to the new database name.

To turn the setting off, set it to an empty string:

```yaml
pgEdge:
  clusterSpec:
    postgresql:
      parameters:
        spock.failover_slots_database: ""
```

## Post-quantum key exchange

PostgreSQL 18 adds the `ssl_groups` setting, which lists the TLS key exchange groups the server accepts. On nodes running a pgEdge Postgres image tagged 18 or later, the chart sets `ssl_groups` to `pgEdge.sslGroups`, which defaults to `?X25519MLKEM768:X25519:prime256v1`. `X25519MLKEM768` combines the classical X25519 exchange with the post-quantum ML-KEM-768, so recorded traffic stays protected against a future quantum computer. PostgreSQL applies the setting on a configuration reload, so changing it doesn't restart pods.

A connection uses the hybrid group only when the client offers it too:

- The init-spock job offers it, so its connections use `X25519MLKEM768`.
- libpq clients in the pgEdge Postgres images, including Spock replication between nodes, follow the image's system crypto policy, which doesn't offer the hybrid group yet. These connections use `X25519` (see [pgEdge/postgres-images#44](https://github.com/pgEdge/postgres-images/issues/44)).
- Your own clients use it if their TLS library offers it, for example OpenSSL 3.5 or later with its default group list, or Go 1.24 or later. On systems with a crypto policy, such as RHEL 9, the policy must allow it, for example `DEFAULT:PQ`.

Keep the classical groups in the list. Without `X25519` and `prime256v1`, clients that don't offer the hybrid group can't connect, and Spock replication between nodes stops.

The hybrid group needs OpenSSL 3.5 or later on the server. Older pgEdge Postgres 18 images, such as `18.0-spock5.0.3-standard`, ship OpenSSL 3.2, and PostgreSQL doesn't start if `ssl_groups` lists a group that OpenSSL doesn't know. The `?` in front of `X25519MLKEM768` marks it as optional: OpenSSL skips it when it isn't available, so these nodes start and use `X25519`. Keep the `?` if you change the list and any node might run an older image.

The chart doesn't set `ssl_groups` on:

- PostgreSQL 16 and 17 images. These versions don't have `ssl_groups` and don't start with it set.
- A node whose data is still on PostgreSQL 16 or 17, as CloudNativePG reports it. During an [in-place major upgrade](usage/postgres_upgrades.md#performing-in-place-upgrades-via-cloudnativepg) to 18 or later, `pg_upgrade` starts the old server with the node's configuration, and it wouldn't start with `ssl_groups`. The next `helm upgrade` after the upgrade finishes adds it, with a reload and no restart.
- Images given by digest, images that aren't pgEdge Postgres images, and image catalogs, because the chart can't tell their PostgreSQL version. If such a node runs PostgreSQL 18 or later with OpenSSL 3.5 or later, set `ssl_groups` in its `clusterSpec.postgresql.parameters`.

If you deploy with `helm template`, for example with Argo CD, the chart can't read the node's data version, so it goes by the image tag alone and an in-place upgrade from 16 or 17 isn't protected. The sync that changes a node's image to 18 or later sets `ssl_groups`, `pg_upgrade` can't start the old server, and the node stays in the `Upgrading Postgres major version` phase. To avoid this, set `pgEdge.sslGroups: ""` in the values for each sync that changes a node's image from 16 or 17 to 18 or later. Once that node's upgrade finishes, remove it, and the next sync adds `ssl_groups` with a reload and no restart. Alternatively, keep `sslGroups: ""` for the whole upgrade and remove it after the last node. If `pg_upgrade` already failed this way, follow [Recovering a node that fails to upgrade](usage/postgres_upgrades.md#recovering-a-node-that-fails-to-upgrade): set the node's image back to the previous version, then retry with `sslGroups: ""`.

The chart also doesn't change `ssl_groups` if you set it yourself, in the chart-wide or the node's `clusterSpec`. To leave `ssl_groups` at the PostgreSQL default on every node, set `pgEdge.sslGroups` to an empty string:

```yaml
pgEdge:
  sslGroups: ""
```

Key exchange protects the session keys. The certificates that authenticate the server and clients are separate; see [Certificates](certificates.md).

## Values reference

You can customize this Helm chart by specifying configuration parameters in your `values.yaml` file.

The following table lists all available options and their descriptions.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| pgEdge.adminUser | string | `"admin"` | The name of the admin role used for database management and init-spock connections. |
| pgEdge.appName | string | `"pgedge"` | Determines the name of resources in the pgEdge cluster. Many other values are derived from this name, so it must be less than or equal to 26 characters in length. |
| pgEdge.caKeySize | string | `""` | ECDSA key size for the CA created when `provisionCerts` is true: 256 or 384. If not set, new installs use 384 and upgrades keep the size of the existing CA. See the certificates documentation for moving an existing CA to 384. |
| pgEdge.clusterSpec | object | `{"bootstrap":{"initdb":{"database":"app","encoding":"UTF8","owner":"app","postInitApplicationSQL":["CREATE EXTENSION spock;"],"postInitSQL":[],"postInitTemplateSQL":[]}},"certificates":{"clientCASecret":"client-ca-key-pair","replicationTLSSecret":"streaming-replica-client-cert"},"imageName":"ghcr.io/pgedge/pgedge-postgres:18-spock5-standard","imagePullPolicy":"Always","instances":1,"managed":{"roles":[{"comment":"Admin role","ensure":"present","login":true,"name":"admin","superuser":true}]},"postgresql":{"parameters":{"checkpoint_completion_target":"0.9","checkpoint_timeout":"15min","dynamic_shared_memory_type":"posix","hot_standby_feedback":"on","output_plugin_libraries":"pgoutput, test_decoding, spock_output","spock.allow_ddl_from_functions":"on","spock.conflict_log_level":"DEBUG","spock.conflict_resolution":"last_update_wins","spock.enable_ddl_replication":"on","spock.include_ddl_repset":"on","spock.save_resolutions":"on","track_commit_timestamp":"on","track_io_timing":"on","wal_level":"logical","wal_sender_timeout":"5s"},"pg_hba":["hostssl app pgedge 0.0.0.0/0 cert","hostssl app admin 0.0.0.0/0 cert","hostssl app app 0.0.0.0/0 cert","hostssl all streaming_replica all cert map=cnpg_streaming_replica"],"pg_ident":["local postgres admin","local postgres app"],"shared_preload_libraries":["pg_stat_statements","snowflake","spock"]},"projectedVolumeTemplate":{"sources":[{"secret":{"items":[{"key":"tls.crt","mode":384,"path":"pgedge/certificates/tls.crt"},{"key":"tls.key","mode":384,"path":"pgedge/certificates/tls.key"},{"key":"ca.crt","mode":384,"path":"pgedge/certificates/ca.crt"}],"name":"pgedge-client-cert"}}]}}` | Default CloudNativePG Cluster specification applied to all nodes, which can be overridden on a per-node basis using the `clusterSpec` field in each node definition. |
| pgEdge.externalNodes | list | `[]` | Configuration for nodes that are part of the pgEdge cluster, but managed externally to this Helm chart. This can be leveraged for multi-cluster deployments or to wire up existing CloudNativePG Clusters to a pgEdge cluster. |
| pgEdge.extraResources | list | `[]` | Array of extra Kubernetes resources to deploy alongside pgEdge (evaluated as templates). Useful for deploying NetworkPolicies, PodMonitors, ConfigMaps, etc. |
| pgEdge.initSpock | bool | `true` | Whether or not to run the init-spock job to initialize the pgEdge nodes and subscriptions In multi-cluster deployments, this should only be set to true on the last cluster to be deployed. |
| pgEdge.initSpockImageName | string | `""` | Docker image for the init-spock job. If not set, defaults to ghcr.io/pgedge/pgedge-helm-utils:v<chart-version>. Override this for local development or to use a custom image. |
| pgEdge.initSpockJobConfig.containerSecurityContext | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true}` | Container Security context for the init-spock job. Set to a Restricted profile by default. Learn more at https://kubernetes.io/docs/concepts/security/pod-security-standards/ |
| pgEdge.initSpockJobConfig.podSecurityContext | object | `{"fsGroup":65532,"runAsNonRoot":true,"seccompProfile":{"type":"RuntimeDefault"}}` | Pod Security context for the init-spock job. Set to a Restricted profile by default. Learn more at https://kubernetes.io/docs/concepts/security/pod-security-standards/ |
| pgEdge.initSpockJobConfig.resetSpock | bool | `false` | When true, the init-spock job will drop and recreate all Spock state on every node before reconciling. Use this when bootstrapping from a Barman backup that contains stale Spock configuration. Remove after successful initialization. |
| pgEdge.initSpockJobConfig.timeout | int | `7200` | Maximum time (in seconds) for the init-spock job to complete. Increase for large databases where initial sync may take longer. |
| pgEdge.nodes | list | `[]` | Configuration for each node in the pgEdge cluster. Each node will be deployed as a separate CloudNativePG Cluster. |
| pgEdge.provisionCerts | bool | `true` | Whether to deploy cert-manager to manage TLS certificates for the cluster. If false, you must provide your own TLS certificates by creating the secrets defined in `clusterSpec.certificates.clientCASecret` and `clusterSpec.certificates.replicationTLSSecret`, and set `certificates.serverTLSSecret` and `certificates.serverCASecret` in each node's `clusterSpec`. |
| pgEdge.sslGroups | string | `"?X25519MLKEM768:X25519:prime256v1"` | TLS key exchange groups that PostgreSQL offers, set as `ssl_groups` on nodes running a pgEdge Postgres image tagged 18 or later, once the node's data is on 18 or later. The default offers hybrid post-quantum key exchange (X25519MLKEM768) with classical fallbacks. The `?` makes the hybrid group optional, so images with OpenSSL older than 3.5 still start and use X25519. Set to "" to leave `ssl_groups` at the PostgreSQL default. A node that sets `ssl_groups` in its parameters keeps its value. With `helm template`, for example Argo CD, the chart can't read the data version: see the configuration docs before an in-place upgrade from 16 or 17. |
| pgEdge.verifyServerCerts | string | `""` | Whether Spock replication and the init-spock job verify each node's server certificate and hostname (`sslmode=verify-full`) and require TLS 1.3. If not set, they verify only when `provisionCerts` is true, no node sets `certificates.serverTLSSecret` or `certificates.serverCASecret` in its `clusterSpec`, and there are no `externalNodes`. Otherwise they use `sslmode=require`, which encrypts but doesn't check the server certificate. Set to true to verify in those setups too, once every node serves a certificate signed by the CA in the client CA secret's `ca.crt`, or to false to turn verification off. The init-spock job moves existing subscriptions to the matching settings when this changes. |
