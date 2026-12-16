# Certificate Management

This chart leverages `cert-manager` to create a self-signed CA and issue client certificates for a set of managed users on each node:

- `app`: a user for application connections
- `admin`: a superuser for administrative purposes
- `pgedge`: used for multi-active replication connections between nodes
- `streaming_replica`: used for physical replication connections between nodes

## Keys and renewal

On new installs, the CA has an ECDSA P-384 key and signs with SHA-384. The client certificates also have ECDSA P-384 keys. cert-manager renews each certificate before it expires; by default, certificates last 90 days and are renewed 30 days before they expire. Client certificates get a new key each time they're renewed. The CA keeps its key, because a new CA key would stop the certificates it already signed from verifying until each one is reissued.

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

These can then be plugged into your clusterSpec accordingly:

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