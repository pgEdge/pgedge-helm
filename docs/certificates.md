# Certificate Management

This chart leverages `cert-manager` to create a self-signed CA and issue client certificates for a set of managed users on each node:

- `app`: a user for application connections
- `admin`: a superuser for administrative purposes
- `pgedge`: used for multi-active replication connections between nodes
- `streaming_replica`: used for physical replication connections between nodes

When server certificates are verified (see [When server certificates are verified](#when-server-certificates-are-verified)), the same CA also issues a server certificate for each node, stored in the `<appName>-<node>-server-cert` secret (for example, `pgedge-n1-server-cert`). It covers the node's `hostname`, its `internalHostname`, the CloudNativePG `-rw`, `-r` and `-ro` service names, and any names in `certificates.serverAltDNSNames`.

Spock replication and the init-spock job then verify each node's server certificate and hostname (`sslmode=verify-full`) against the CA, and require TLS 1.3. They read the CA certificate from the `ca.crt` key of the client CA secret (`certificates.clientCASecret`, `client-ca-key-pair` by default), which cert-manager updates when it renews the CA. For this reason, `ssl_max_protocol_version` can't be set below `TLSv1.3` while verification is on.

## Keys and renewal

On new installs, the CA has an ECDSA P-384 key and signs with SHA-384. The client certificates also have ECDSA P-384 keys. cert-manager renews each certificate before it expires; by default, certificates last 90 days and are renewed 30 days before they expire. Client certificates get a new key each time they're renewed. The CA keeps its key, because a new CA key would stop the certificates it already signed from verifying until each one is reissued.

The `ca.crt` in each client and server certificate secret is a copy of the CA certificate from when that certificate was issued. cert-manager doesn't update it when the CA renews, so it can expire before the certificate itself is renewed. Trust the `ca.crt` of the client CA secret instead, as Spock and the init-spock job do. Mount only its `ca.crt` key, as shown in [Connecting with client certificate authentication](usage/connecting.md#connecting-with-client-certificate-authentication): the secret also holds the CA's private key.

### Upgrading from an earlier chart version

Earlier versions of the chart created a P-256 CA and RSA-2048 client certificates. When you upgrade, cert-manager reissues the client certificates with P-384 keys, signed by your existing CA, and CloudNativePG loads them without restarting the pods. The CA keeps its P-256 key: the chart reads the key size of the CA in the existing `client-ca-key-pair` secret and keeps it, because cert-manager won't change the key of a CA that keeps its key on renewal. The same applies when you reinstall the chart in a namespace where `helm uninstall` left the secret behind.

If you deploy with `helm template`, for example with Argo CD, the chart can't read the existing secret and uses 384. Set `pgEdge.caKeySize: 256` for existing installs until you move the CA to P-384. Otherwise, the `client-ca` Certificate stays not ready, and cert-manager can't renew the CA before it expires.

### Moving an existing CA to P-384

Moving the CA to a new key means reissuing every certificate it signed. Connections that are already open keep working, but new connections can fail until the pods have the reissued certificates, usually for less than a minute, so plan for a short maintenance window. You'll need [cmctl](https://cert-manager.io/docs/reference/cmctl/). Replace `<namespace>` with the release's namespace:

1. Set the CA's key size, then delete its secret, so that cert-manager creates a new P-384 CA:

    ```shell
    kubectl -n <namespace> patch certificate client-ca --type merge -p '{"spec":{"privateKey":{"size":384}}}'
    kubectl -n <namespace> delete secret client-ca-key-pair
    ```

    If you deploy with `helm template`, for example with Argo CD, don't run the `kubectl patch` command, because your next sync would restore the old size. Instead, set `pgEdge.caKeySize: 384` in the values that your deployment uses, sync, and then delete the secret.

2. Reissue every certificate that the CA signed, so that they're signed by the new CA. That's the client certificates and, if the chart issues them, the nodes' server certificates, including those for `externalNodes`. Spock verifies the servers against the new CA once the client certificates are reissued, so the server certificates must move too. The list picks the Certificates issued by the chart's `client-ca-issuer`, so other certificates in the namespace are left alone:

    ```shell
    certs() { kubectl -n <namespace> get certificates -o jsonpath='{range .items[?(@.spec.issuerRef.name=="client-ca-issuer")]}{.metadata.name}{" "}{end}'; }
    cmctl renew $(certs) -n <namespace>
    ```

    `cmctl renew` only starts the reissue. Check that each certificate is now signed by the new CA, and repeat until every line ends with `OK`. If a certificate still doesn't end with `OK` after a minute, it was being reissued when you replaced the CA: run `cmctl renew <certificate> -n <namespace>` with the name the check printed, and check again. The check reads the secrets; the pods pick up the reissued certificates within about a minute after it passes.

    ```shell
    kubectl -n <namespace> get secret client-ca-key-pair -o jsonpath='{.data.tls\.crt}' | base64 -d > new-ca.crt
    for s in $(certs); do
      echo "$s: $(kubectl -n <namespace> get secret $s -o jsonpath='{.data.tls\.crt}' | base64 -d | openssl verify -CAfile new-ca.crt 2>&1 | tail -1)"
    done
    ```

3. Set `pgEdge.caKeySize: 384` in your values, and run `helm upgrade`. If you deploy with `helm template`, you already set it in step 1.

4. For multi-cluster deployments, once the check in step 2 passes, copy the new `client-ca-key-pair` secret, the client certificate secrets and the server certificate secrets of the other clusters' nodes to those clusters again, as described in [Multi-cluster Deployments](multicluster.md).

5. If an application connects with a copy of `app-client-cert` or `admin-client-cert`, for example in another namespace or outside Kubernetes, give it the reissued certificate and key once the check in step 2 passes, and restart or reload it. Copies signed by the old CA no longer authenticate.

## Using your own CA

Using a self-signed certificate makes it easier to get started with pgEdge, but you may want to use your own CA when you move to production. To use a managed certificate, disable the self-signed CA creation and certificate issuance by setting `pgEdge.provisionCerts` to false, and issue certificates with cert-manager or a similar tool.

These can then be plugged into your clusterSpec accordingly. With `provisionCerts` set to false, server certificates aren't verified unless you set `pgEdge.verifyServerCerts` to true. To verify them, also provide a server certificate for each node:

- Store it in a `kubernetes.io/tls` secret, and set `certificates.serverTLSSecret` and `certificates.serverCASecret` in the node's `clusterSpec`. The chart doesn't set these for you when `provisionCerts` is false.
- Sign it with the CA in the `ca.crt` of the client CA secret (`certificates.clientCASecret`), since Spock and the init-spock job verify servers against that CA.
- Include the node's `hostname` and `internalHostname` in its DNS names, or IP addresses if those are IPs.
- Add the `cnpg.io/reload` label to the secret, so that CloudNativePG loads the new certificate when you renew it. Without the label, Postgres keeps serving the old certificate until you run `kubectl cnpg reload`, and replication stops when that certificate expires. The chart adds this label to the certificates it issues.

The same applies when `provisionCerts` is true but you set `certificates.serverTLSSecret` yourself, for example to serve applications a certificate from a public or company CA. Server certificates aren't verified then, unless you set `verifyServerCerts` to true. If you do, every server certificate must be signed by the CA in the client CA secret's `ca.crt`.

```yaml
pgEdge:
  appName: pgedge
  provisionCerts: false
  verifyServerCerts: true
  nodes:
    - name: n1
      hostname: pgedge-n1-rw
      clusterSpec:
        certificates:
          serverTLSSecret: <secret-containing-n1-server-cert>
          serverCASecret: <secret-containing-client-ca>
    - name: n2
      hostname: pgedge-n2-rw
      clusterSpec:
        certificates:
          serverTLSSecret: <secret-containing-n2-server-cert>
          serverCASecret: <secret-containing-client-ca>
  clusterSpec:
    storage:
      size: 1Gi
    certificates:
        clientCASecret: <secret-containing-client-ca>
        replicationTLSSecret: <secret-containing-replication-tls-cert>
```

## When server certificates are verified

`pgEdge.verifyServerCerts` decides whether Spock and the init-spock job verify server certificates. If you don't set it, they verify only when the chart issues every node's server certificate:

- `provisionCerts` is true,
- no node sets `certificates.serverTLSSecret` or `certificates.serverCASecret` in its `clusterSpec`, and
- there are no `externalNodes`.

Otherwise they connect with `sslmode=require`, as earlier chart versions did: the connection is encrypted, but the server certificate isn't checked. This keeps upgrades working for setups where the chart doesn't control the server certificates. The chart then doesn't issue server certificates or set `serverTLSSecret`, and `ssl_max_protocol_version` can be set below `TLSv1.3`.

Set it to true to verify in those setups too, once every node serves a certificate signed by the CA in the client CA secret's `ca.crt`. See [Using your own CA](#using-your-own-ca) and [Multi-cluster Deployments](multicluster.md). Set it to false to turn verification off.

```yaml
pgEdge:
  verifyServerCerts: true
```

The init-spock job moves existing subscriptions to the matching settings whenever the result changes, so you can turn verification on or off with another `helm upgrade`. When the value isn't set, this also happens when you add `externalNodes` or set `serverTLSSecret` on a node. In a multi-cluster deployment, use the same value in every cluster.

If a node's server certificate keeps failing verification for 2 minutes, the init-spock job stops with an error that names the node, and `helm upgrade` fails. The job checks every node before it changes anything, so replication keeps its old settings and keeps working.

## Going back to an earlier chart version

This applies when server certificates are verified. Earlier chart versions don't set a server certificate on the nodes, so Postgres serves CloudNativePG's own certificate again, while Spock keeps verifying the chart's. Don't use `helm rollback` right after you upgrade to this version. Replication keeps working until the next reconnect, for example a pod restart, failover or network interruption. Then every subscription goes `down`, and the Postgres logs show `could not accept SSL connection: tlsv1 alert unknown ca`.

To go back safely, first run `helm upgrade` with this version and `pgEdge.verifyServerCerts` set to false, and wait for the init-spock job to finish. It moves the subscriptions back to `sslmode=require`. Then roll back to the revision from before your upgrade (find it with `helm history`), or run `helm upgrade` with the earlier chart version.

Alternatively, run `helm upgrade` with the earlier chart version, and keep each node's server certificate in its `clusterSpec`:

```yaml
pgEdge:
  nodes:
    - name: n1
      hostname: pgedge-n1-rw
      clusterSpec:
        certificates:
          serverTLSSecret: pgedge-n1-server-cert
          serverCASecret: client-ca-key-pair
```

Use your own secret names if you set `provisionCerts` to false or changed `clientCASecret`. The earlier chart doesn't renew these certificates, so upgrade to this version again before they expire, and remove these settings when you do. While they are set, this chart treats the server certificates as yours and doesn't issue or renew them. Check the expiry date with:

```shell
kubectl get secret pgedge-n1-server-cert -o jsonpath='{.data.tls\.crt}' | base64 -d | openssl x509 -noout -enddate
```

If you already rolled back and replication stopped, either apply these settings or upgrade to this version again. Replication then resumes from where it stopped.
