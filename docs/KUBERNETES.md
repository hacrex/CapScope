# Kubernetes pod investigations

This collector runs in `serve` mode. It reads one namespace through the Kubernetes HTTPS API. It does not use a Docker socket, kubeconfig or cluster-wide role. Use a separate CapScope database for each cluster. Keep the dashboard behind authentication.

## Install from source

Follow the [Helm chart guide](../deploy/charts/capscope/README.md). Chart 0.2.0 selects the Kubernetes collector and uses a namespace Role by default. The standalone Go binary still defaults to Docker. Use the v1.0.0 image archive on AMD64 nodes or build for your target architecture from the same tag.

## Configuration

- Set `CONTAINER_RUNTIME=kubernetes` and `K8S_NAMESPACE` explicitly. The default is Docker. Set `K8S_LABEL_SELECTOR` to restrict the pod list, for example `app=checkout`. The selector is a collection filter. The service account still has namespace-level access.
- The default `K8S_API_URL` is `https://kubernetes.default.svc`. The default `K8S_CA_FILE` and `K8S_TOKEN_FILE` are `ca.crt` and `token` in `/var/run/secrets/kubernetes.io/serviceaccount/`. The client verifies the server with this CA, refuses redirects and reads the token again on each request to support rotation. Never put token contents in a URL.
- Grant `get` and `list` on `pods` and `get` on `pods/log` in the selected namespace. No secrets, writes, exec or node access are needed. Use a dedicated service account. See the [Kubernetes service account guide](https://kubernetes.io/docs/tasks/run-application/access-api-from-pod/) and [RBAC reference](https://kubernetes.io/docs/reference/access-authn-authz/rbac/).
- CapScope checks the `CrashLoopBackOff` waiting state with the default permissions. To also detect restart warnings between status updates, set `K8S_BACKOFF_EVENTS=true` and grant `list` on core `events` in the same namespace. This permission covers all Events in the namespace. CapScope requests up to 100 matching warnings per affected pod per poll and checks the pod UID, container, message and occurrence time. Snapshots record the evidence source (`waiting` or `event`). Raw Event messages are discarded. Expired or unavailable warnings may be missed.
- Set `K8S_METRICS=true` only with Metrics Server or an equivalent resource metrics provider. Grant `get` on `pods` in the `metrics.k8s.io` group. The collector tries v1 and falls back to v1beta1 on a 404. CPU is percent of one core and memory is bytes. Unavailable readings stay absent. `STATS_INTERVAL=0` disables sampling.
- `K8S_POLL_INTERVAL` defaults to 10 seconds between completed polls. The supported range is 2 seconds to 5 minutes. Select a modest number of pods. Requests run sequentially. The client lists in pages of 100 and rejects incomplete results after 100 pages.

## Investigate a restart

Open **Crashes**. Apps are named `k8s/<namespace>/<pod>` and each container is shown as `<namespace>/<pod>/<container>`. Viewer permissions use the complete app name. Pod names can be reused. Verify the pod UID under **Container details** when comparing deployments.

Check the termination reason, restart count, log source and any observed `CrashLoopBackOff` state. A positive `OOMKilled` reason is evidence of memory pressure. An isolated exit 137 leaves the cause unknown. The recorder ties evidence to a pod UID, container name and execution identity. It handles both regular and init containers. A new execution gets a separate recording. Deploy markers still use the app name.

The Kubernetes log endpoint returns a combined stream. CapScope labels it `combined` and redacts text before storage even if Docker redaction was turned off. The current execution and its most recent termination are read separately. After a log request, the collector checks that the pod and execution still match. Missing logs leave a snapshot with an explicit evidence gap. The collector never stores raw pod specs, termination messages or service account credentials in snapshots.

## Limits

This is a bounded polling collector. It can miss a short-lived pod deleted between polls, intermediate restarts or lines rotated before the next read. Each log request takes a bounded tail, at most 5,000 lines and 8 MiB. The configured initial tail, snapshot line count and ring budget determine the request. Restart counts are runtime observations. The restart window counts only distinct deaths CapScope saved. A Kubernetes status timestamp may have lower resolution than a log timestamp.

Docker management, Kubernetes agent forwarding, ephemeral containers and Kubernetes Events API watches are outside this mode. The dashboard continues serving stored history during API outages. Check the CapScope process logs for collection errors.
