# Certificate Management

This chart leverages `cert-manager` to create a self-signed CA and issue client certificates for a set of managed users on each node:

- `app`: a user for application connections
- `admin`: a superuser for administrative purposes
- `pgedge`: used for multi-active replication connections between nodes
- `streaming_replica`: used for physical replication connections between nodes

The same CA also issues a server certificate for each node, stored in the `<appName>-<node>-server-cert` secret (for example, `pgedge-n1-server-cert`). It covers the node's `hostname`, its `internalHostname`, and the CloudNativePG `-rw`, `-r` and `-ro` service names.

Spock replication and the init-spock job verify each node's server certificate and hostname (`sslmode=verify-full`) against the CA, and require TLS 1.3. For this reason, `ssl_max_protocol_version` can't be set below `TLSv1.3`.

Using a self-signed certificate makes it easier to get started with pgEdge, but you may want to use your own CA when you move to production. To use a managed certificate, disable the self-signed CA creation and certificate issuance by setting `pgEdge.provisionCerts` to false, and issue certificates with cert-manager or a similar tool.

These can then be plugged into your clusterSpec accordingly. With `provisionCerts` set to false, you must also provide a server certificate for each node:

- Store it in a `kubernetes.io/tls` secret named `<appName>-<node>-server-cert`, or set `certificates.serverTLSSecret` and `certificates.serverCASecret` in the node's `clusterSpec`.
- Sign it with the CA in the `ca.crt` of the `pgedge-client-cert` and `admin-client-cert` secrets, since Spock and the init-spock job verify servers against that CA.
- Include the node's `hostname` and `internalHostname` in its DNS names, or IP addresses if those are IPs.

```yaml
pgEdge:
  appName: pgedge
  provisionCerts: false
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
    certificates:
        clientCASecret: <secret-containing-client-ca>
        replicationTLSSecret: <secret-containing-replication-tls-cert>
```