# Changelog

All notable changes to pgEdge Helm will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## v1.3.0 - 2026-12-23

### Before you upgrade

- When provisionCerts is true or server certificate verification is on, the nodes' pods restart once on upgrade (#89)
- When provisionCerts is true, the client certificates are reissued with ECDSA P-384 keys, so clients that load them must support ECDSA keys (#88)
- If you deploy with helm template, set caKeySize to 256 for existing installs until you move the CA to P-384 (#88), and set sslGroups to "" for each sync that changes a node's image from 16 or 17 to 18 or later (#87)
- After upgrading with server certificate verification on, don't use helm rollback to go back to an earlier chart version; see the certificates docs (#89)
- On CloudNativePG 1.31, roles you add that are not superusers and do not own the application database need GRANT CONNECT (#103)

### Added

- Added support for PostgreSQL 19 (`ghcr.io/pgedge/pgedge-postgres:19-spock5-standard`). PostgreSQL 18 remains the default image. Running PostgreSQL 19 requires CloudNativePG 1.30 or later. CI runs the chart install and integration tests against both PostgreSQL 18 and 19 (#91)

### Changed

- The docs, walkthrough, and tests now use CloudNativePG 1.31.0. Documented that CloudNativePG 1.31 no longer lets every role connect to the application database of a new node, so roles you add that are not superusers and do not own the database need `GRANT CONNECT` (#103)
- The init-spock job now sets up new subscriptions one at a time and waits until each one is replicating before it finishes. Previously, the job could finish while a subscription's replication slot was still being created, so changes made right after `helm install`, such as a `CREATE TABLE`, could miss the other nodes, and the next `helm upgrade` could drop and recreate that subscription. A later run waits again for a subscription whose setup hadn't finished. If a subscription the job sets up can't start within 5 minutes, for example because its provider is down, the job now fails instead of finishing with that subscription down. The job does not wait for subscriptions that finished setting up earlier and are down now (#108)

### Fixed

- Fixed a zero-downtime node add (`bootstrap.mode: spock`) that could lose rows written on the other existing nodes while the add was running. init-spock moved on before the new node had finished its initial copy from the source node, so it could start replication from the other nodes at the wrong point. It now waits for that copy to finish first (#100)
- The `init-spock` job now recreates missing Spock replication origins for existing subscriptions, at the position the node last recorded as applied in `spock.progress`. `pg_upgrade` does not carry these origins over, so after an in-place major upgrade every subscription on the upgraded node stayed `down` until they were recreated by hand. The job also waits for a pending in-place major upgrade to finish, so it no longer completes before CloudNativePG starts `pg_upgrade` (#95)

### Security

- Spock replication and the init-spock job now verify each node's server certificate and hostname (sslmode=verify-full) and require TLS 1.3 when the chart issues every node's server certificate: provisionCerts is true, no node sets serverTLSSecret or serverCASecret, and there are no externalNodes. Previously, they used sslmode=require, which doesn't check the server certificate, and the init-spock job accepted TLS 1.2. In other setups they keep using sslmode=require, so upgrades keep working; set the new verifyServerCerts value to true to verify there too, or to false to turn verification off. The chart issues a server certificate for each node from its CA, and the init-spock job moves existing subscriptions to the matching connection settings on upgrade. When provisionCerts is true or verification is on, Spock and the init-spock job read the CA certificate from the client CA secret, which cert-manager updates when it renews the CA, instead of the copy in the client certificate secrets. This changes the nodes' projected volume, so the pods restart once on upgrade. ssl_max_protocol_version can't be set below TLSv1.3 while server certificates are verified. If a node's certificate keeps failing verification for 2 minutes, the init-spock job stops with an error that names the node, and replication keeps its old settings. After upgrading with verification on, don't use helm rollback to go back to an earlier chart version: replication stops at the next reconnect. See the certificates docs for how to go back safely (#89)
- When provisionCerts is true, the chart now creates its CA with an ECDSA P-384 key, which signs with SHA-384, and gives the streaming_replica, pgedge, admin and app client certificates ECDSA P-384 keys instead of cert-manager's RSA-2048 default. Client certificates now get a new key each time cert-manager renews them. On upgrade, the client certificates are reissued with P-384 keys and the existing CA keeps its key and size; the new caKeySize value and the certificates documentation describe how to move an existing CA to P-384. Clients that load the client certificates must support ECDSA keys. If you deploy with helm template, set caKeySize to 256 for existing installs until you move the CA (#88)
- Nodes running a pgEdge Postgres image tagged 18 or later now offer hybrid post-quantum TLS key exchange: the chart sets ssl_groups to the new sslGroups value, ?X25519MLKEM768:X25519:prime256v1 by default. The ? makes the hybrid group optional, so older 18.x images without OpenSSL 3.5 still start and use X25519. Clients that offer X25519MLKEM768, such as the init-spock job, use it; others, including Spock replication between nodes until the images' crypto policy offers the hybrid group, keep using X25519. PostgreSQL 16 and 17 nodes, images given by digest, custom images, image catalogs, and nodes that set ssl_groups themselves are left unchanged. If you deploy with helm template, for example with Argo CD, set sslGroups to "" for each sync that changes a node's image from 16 or 17 to 18 or later, and remove it once that node's upgrade finishes; otherwise pg_upgrade can't start the old server. Set sslGroups to "" to turn this off (#87)

## v1.2.0 - 2026-12-01

### Added

- Added a `SECURITY.md` security policy to the repository describing how to report vulnerabilities privately, which releases receive security fixes, and where pgEdge publishes advisories (#67)
- Added support for Spock 5.0.14 (PostgreSQL 16.16, 17.12, and 18.7). The chart now sets `spock.failover_slots_database` to the Spock database by default, and documents that a standby should only be promoted once its Spock slot copies are permanent (#74)
- Added support for Spock 5.0.15, which fixes standby slot copies staying temporary on an idle primary, so new copies become permanent sooner and are less likely to be lost at promotion. A standby promoted before its copies exist and are permanent can still lose them, so check slot readiness before promoting as described in the standby docs. The chart needs no configuration changes; the `pg_log_standby_snapshot()` workaround is only needed on Spock 5.0.14 (#83)

### Fixed

- Fixed init-spock using the wrong replication slot names when node names are long, which made upgrades drop and recreate healthy subscriptions and left replication from existing nodes to a newly added node broken. init-spock now gets the slot names from Spock instead of working them out itself (#78)
- Fixed init-spock dropping Spock replication slots and origins that belong to other databases on the same server during upgrades and resets. It now only touches slots and origins of the database it manages (#77)
- Fixed init-spock leaving a subscription down when Postgres has invalidated its provider replication slot, for example after max_slot_wal_keep_size or idle_replication_slot_timeout. It now recreates the subscription and its slot, as it already did for a missing slot (#79)

### Security

- Updated Go and Go module dependencies in the init-spock job (pgedge-helm-utils image) to address security vulnerabilities (#71, #73)

## v1.1.0 - 2026-08-12

### Added

- Added a default for `postgresql.parameters.output_plugin_libraries` (`pgoutput, test_decoding, spock_output`) so Spock keeps replicating once a node is running PostgreSQL 16.15, 17.11, 18.6, or newer, which otherwise reject `spock_output` by default. Documented overriding it to `null` at the chart-wide level for clusters pinned to an older minor (#64)

## v1.0.0 - 2026-05-22

### Added

- Added support for zero-downtime node addition using a Spock populate pipeline. Writes can continue uninterrupted on existing nodes while a new node syncs via logical replication, replacing the previous behavior which required stopping writes during `helm upgrade` (#52)
- Added a guided walkthrough that progressively builds an active-active PostgreSQL deployment, available as documentation, an interactive terminal guide, and a one-click GitHub Codespaces environment (#48)
- Added the ability to configure the database name, owner, and admin role via Helm values (`initdb.database`, `initdb.owner`, `pgEdge.adminUser`). Also added documentation covering all managed users, their authentication methods, and how to create additional users or disable passwords (#54)

### Changed

- Rewrote the quickstart documentation for experienced Kubernetes users with a streamlined, copy-paste-and-go guide that assumes a working cluster (#46)
- Updated default Postgres image to 18, CloudNativePG to 1.29, and cert-manager to use the latest release (#51)
- Rewrote the init-spock job from Python to Go with a declarative resource engine that inspects actual state and converges toward desired state. Includes parallel execution within dependency phases and reduces the Docker image from ~150MB to ~15MB (#50)

### Fixed

- Fixed init-spock admin connection pool to honor internalHostname for cluster-local routing, matching the existing health check behavior

## v0.2.0 - 2026-02-11

### Added

- Added security context configuration for init-spock job, allowing customization of `runAsUser`, `runAsGroup`, `fsGroup`, and `runAsNonRoot` settings (thanks @kevinpthorne)
- Added `extraResources` field to deploy additional Kubernetes resources (NetworkPolicies, PodMonitors, ConfigMaps, etc.) alongside pgEdge with full Helm template evaluation
- Added `internalHostname` configuration option for nodes, allowing in-cluster connection checks while preserving the external hostname for spock configuration (useful when clusters prevent hairpinning)
- Added automated release workflow which manages release notes, builds/pushes Docker images, GPG-signs Helm charts, and creates GitHub releases with prerelease support
- Added pgEdge Helm Repository (https://pgedge.github.io/charts) providing official Helm charts for pgEdge, CloudNativePG, and Barman Cloud plugin with updated documentation recommending this as the primary installation method

### Changed

- init-spock job image now defaults to `ghcr.io/pgedge/pgedge-helm-utils:v<chart-version>` when `initSpockImageName` is not set, eliminating manual version updates during releases
- Improved Helm validation logic so `bootstrap.mode` is only required when `initSpock` is enabled

### Fixed

- Fixed duplicate `privateKey` key in client-ca Certificate resource
## v0.1.0 - 2025-12-19

### Added

- Exposed the ability to override the container image used in the init-spock job (thanks @marlenekoh)
- Added documentation describing how to load and configure extensions which are available in the [pgEdge Enterprise Postgres Standard image](https://github.com/pgEdge/postgres-images)

### Changed

- Moved the init-spock job to utilize the [pgedge-helm-utils](https://github.com/pgEdge/pgedge-helm/pkgs/container/pgedge-helm-utils) image instead of downloading python dependencies at runtime
  - The image uses a distroless base image and includes build revision support for versioned releases
  - This enables users to install this chart in on-premise environments, or environments where security controls may have blocked the python dependency installs
- Updated documentation and tests to utilize [CloudNativePG 1.28.0](https://cloudnative-pg.io/releases/cloudnative-pg-1-28.0-released/)

## v0.0.4 - 2025-11-04

### Added

- Added a quickstart to the docs

### Changed

- Updated CloudNativePG in docs / tests to use version [1.27.1](https://cloudnative-pg.io/releases/cloudnative-pg-1-27.1-released/)

## v0.0.3 - 2025-10-23

### Changed

This release moves pgedge-helm to leverage [CloudNativePG](https://cloudnative-pg.io/) to manage Postgres, providing flexible options for single-region and multi-region deployments.

### Added

- Postgres 16, 17, and 18 via [pgEdge Enterprise Postgres Images](https://github.com/pgEdge/postgres-images)
- Flexible deployment options for both single-region and multi-region deployments
  - Deploy pgEdge Enterprise Postgres in a single region with optional standby replicas
  - Deploy pgEdge Distributed Postgres across multiple regions with Spock active-active replication
- Configuring Spock replication configuration across all nodes during helm install and upgrade processes
- Best practice configuration defaults for deploying pgEdge Distributed Postgres in Kubernetes
- Extending / overriding configuration for CloudNativePG across all nodes, or on specific nodes
- Configuring standby instances with automatic failover, leveraging Spock's delayed feedback and failover slots worker to maintain active-active replication across failovers and promotions
- Adding pgEdge nodes using Spock or CloudNativePG's bootstrap capabilities to synchronize data from existing nodes or backups
- Performing Postgres major and minor version upgrades
- Client certificate authentication for managed users, including the pgedge replication user
- Configuration options to support deployments across multiple Kubernetes clusters
- Updated docs site accessible via `make docs`

## v0.0.2 - 2025-04-14

### Added

- Add support for AutoDDL
- Add example values file for AKS
- Add example ACE pod template

### Changed

- Utilize latest pgedge/pgedge images
- Set imagePullPolicy to Always when using latest images for easier testing

## v0.0.1 - 2025-04-14

### Added

- Initial release

