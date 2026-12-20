# Working inside a cluster

Once a cluster is active, the controller can show you what runs in it and deploy to it. All endpoints live under `/api/v1/clusters/{id}` and use the controller's login.

| Endpoint | Role | What it does |
| --- | --- | --- |
| `GET /kubeconfig` | admin | Downloads the cluster's admin kubeconfig (full control, keep it safe). It points at the first server's address, so use it from the same network. |
| `GET /k8s/namespaces`, `/k8s/pods`, `/k8s/workloads`, `/k8s/services` | viewer | Browse the cluster. `?namespace=` filters; leave it out for all namespaces. |
| `GET /k8s/pods/{ns}/{name}/logs?container=&tail=` | operator | Last `tail` log lines (default 200, max 5000) as plain text. |
| `DELETE /k8s/pods/{ns}/{name}` | operator | Deletes a pod; its Deployment or DaemonSet starts a new one (a restart). |
| `POST /k8s/apply` | admin | Body `{"manifest": "<yaml>", "namespace": "default"}`. Server-side apply of one or many objects, like `kubectl apply --server-side`. |
| `DELETE /k8s/namespaces/{name}` | admin | Removes a namespace along with everything in it, but only one labelled `pi-controller.io/project`, which is how projects mark the namespaces they create. Answers 202; the namespace shows as Terminating until it is empty. Any other namespace is refused with 400. |
| `GET/POST /helm/releases`, `DELETE /helm/releases/{name}` | viewer / admin | Lists, installs or upgrades, and removes Helm charts. |

Helm charts are installed through K3s's built-in helm-controller: the controller creates a `HelmChart` object in `kube-system` and K3s runs `helm install` in a Job. The controller needs no Helm binary, and the release keeps being reconciled by the cluster. A chart needs `name`, `chart`, and `repo` (unless `chart` is an `oci://` or `https://` URL); `version`, `namespace`, `create_namespace` and `values` (YAML) are optional. Install answers 202 and the status moves from `installing` to `deployed`, or to `failed` with a `message` saying why (for example that the chart was not found); K3s keeps retrying a failed install, so fix the values or remove the release. Only charts installed through the controller are listed or removable: K3s's own charts (traefik) are left alone. This does not work if K3s was started with `--disable-helm-controller`.

A manifest is applied object by object. If one fails, the ones before it stay applied and the error names them. Wrong-typed values answer 422.

If the first server of a multi-server cluster is down, the other servers are tried.
