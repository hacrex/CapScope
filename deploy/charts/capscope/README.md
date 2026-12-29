# CapScope Helm chart

Chart 0.2.0 deploys one CapScope instance per namespace. The default uses the Kubernetes API, a namespaced Role and a persistent SQLite volume. It has no Docker socket, cluster role or ingress. See [collector settings and limits](../../../docs/KUBERNETES.md).

## Install

Use a Kubernetes cluster with a default StorageClass and an existing workload namespace. Load the [v1.0.0 AMD64 image archive](https://github.com/hacrex/CapScope/releases/tag/v1.0.0) on the nodes or set the repository and tag to an image you made available to the cluster. The release includes an offline archive. The chart does not upload it to a registry.

```bash
ns=shop
read -rsp 'New CapScope admin password: ' password
echo
printf '%s' "$password" | kubectl -n "$ns" create secret generic capscope-auth --from-file=password=/dev/stdin
unset password
helm upgrade --install capscope ./deploy/charts/capscope \
  --namespace "$ns" \
  --set-string image.repository="${CAPSCOPE_IMAGE_REPOSITORY:-ghcr.io/hacrex/capscope}" \
  --set-string image.tag="${CAPSCOPE_IMAGE_TAG:-v1.0.0}" \
  --wait
kubectl -n "$ns" port-forward service/capscope 8080:8080
```

Sign in at [localhost](http://127.0.0.1:8080) as `admin`. The Secret seeds the first user in a fresh database. Existing accounts retain their stored passwords. Keep credentials out of Helm values and command arguments.

## Values

| Setting | Default | Behavior |
| --- | --- | --- |
| `image.tag` | Empty | Use the chart appVersion. The release uses `v1.0.0` and preview packages select the matching preview tag |
| `runtime` | `kubernetes` | Use the local release namespace. Explicit `docker` mode mounts the host engine socket |
| `existingSecret` | `<fullname>-auth` | Required key `password` for local auth |
| `kubernetes.labelSelector` | `app.kubernetes.io/name!=capscope` | Skip the observer itself. Set an application selector to narrow collection |
| `kubernetes.pollInterval` | `10s` | Delay between completed pod list cycles |
| `kubernetes.backoffEvents` | `false` | Grant `list` on namespace Events and check for restart warnings on failed containers |
| `kubernetes.metrics` | `false` | Add permission for pod resource readings and enable CPU and memory collection |
| `rbac.enabled` | `true` | Set false only if you provide the same namespaced Role and binding |
| `rbac.serviceAccount.name` | Release full name | Dedicated service account created by the chart |
| `persistence.enabled` | `true` | Use a 5 GiB ReadWriteOnce PVC. If false, data resides in a temporary emptyDir |
| `service.type` | `ClusterIP` | Exposes the authenticated dashboard on port 8080 within the cluster |

By default the Role grants `get` and `list` on pods and `get` on pod logs. A label selector does not restrict service-account privileges within that namespace. The container runs as a non-root user with a read-only root filesystem. A Recreate deployment keeps a single SQLite writer during upgrades.

## Upgrade from chart 0.1

Back up the PVC consistently before upgrading. Review `helm template` output for changes in runtime, account name and permissions. Use a separate volume for a new data source. If intentionally retaining a Docker-based install, set `runtime=docker`. That mode requires an accessible Docker socket on the node and disables Kubernetes permissions and token mounting. A read-only volume mount still grants the engine API capabilities of the socket owner.

The [disposable integration suite](../../../tests/integration/README.md) builds and installs a local image without publishing it.
