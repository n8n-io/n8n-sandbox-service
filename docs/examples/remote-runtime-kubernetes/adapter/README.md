# Remote runtime adapter for Kubernetes

A reference implementation of the [remote runtime contract](../../../remote-runtime.md) for a Kubernetes cluster with [agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox) and [gVisor](https://gvisor.dev). `runner-remote` calls it over gRPC to create, stop, start and delete sandboxes. Each sandbox is a `Sandbox` object of agent-sandbox (a pod, a headless Service and a state volume) with a network policy of its own.

It is an example, not a product: it has no image, no Deployment, no metrics and one replica. The module has its own `go.mod`, so the main module does not take its dependencies. Its module path is below the path of the main module and a `replace` points to the repository root, because the generated bindings of the contract are in an `internal` package of the main module. If you copy the adapter out of the repository, generate your own bindings from the proto file.

## What each call does

| RPC | Kubernetes |
| --- | --- |
| `GetInfo` | `stop_keeps` is `FILES`. It fails with `UNAVAILABLE` unless the `Sandbox` resource is served and the two network policies of [`deploy/namespace.yaml`](deploy/namespace.yaml) exist |
| `CreateSandbox` | Creates the `Sandbox` `sbx-<sandbox_id>`, then its egress policy, and waits for the readiness probe of the daemon. A repeat finds the `Sandbox` and waits the same way. No node with room for the pod for `ADAPTER_UNSCHEDULABLE_GRACE` is `RESOURCE_EXHAUSTED` (`CAPACITY_EXHAUSTED`), after the adapter deleted what it made; a repeat is never refused. A volume that the registry lacks is `FAILED_PRECONDITION` (`VOLUMES_MISSING`) |
| `GetSandbox` | `RUNNING` with the name of the Service, `STOPPED` when suspended, `GONE` when unknown or ended by itself |
| `StopSandbox` | Suspends the `Sandbox` and waits until the controller deleted the pod. The state volume stays |
| `StartSandbox` | Resumes the `Sandbox` and waits for the daemon. `kept` is `FILES` until the next stop, `MEMORY` for a sandbox that was never stopped |
| `DeleteSandbox` | Deletes the `Sandbox` and returns when the object is gone. An unknown ID succeeds |
| `ListSandboxes` | A label selector on the `Sandbox` objects of this adapter |
| `PutVolume` | Checks the SHA-256, the size and the counts, rewrites the headers of the tar (owner root, directories and executables `0755`, other files `0644`, no setuid, setgid or sticky bit), and pushes it as an image with one layer to `ADAPTER_VOLUME_REPOSITORY:sha256-<sha256>`. A create mounts the image by its digest, read-only, as an image volume |

What a sandbox gets:

- The image of the request by its digest, with its own entrypoint, user and group 1000, no capabilities, `allowPrivilegeEscalation: false`, and the limits of the request. `restartPolicy` is `Never`: a container that ends does not start again in the same pod, so a sandbox that ended is `GONE`, and the adapter deletes it.
- `/home/user`, `/work` and `/tmp` on one state volume, so a stop keeps them. An init container copies the `/home/user` of the image into it at the first start.
- `EGRESS_NONE`: a network policy without rules. `EGRESS_PUBLIC`: `0.0.0.0/0` except `blocked_cidrs`, and the public resolvers of `ADAPTER_DNS_SERVERS` instead of the cluster DNS. The policies of the namespace deny all other egress, and let only the runner reach port 8081.
- `labels` as labels of the `Sandbox` with the prefix `label.sandbox.n8n.io/`. They must be valid Kubernetes labels.
- The daemon at `http://<name of the Service>:8081`, which stays the same when a stop and a start give the pod a new IP.

## Run it

You need a cluster with Kubernetes 1.35 or later (image volumes), containerd 2.1 or later, a RuntimeClass for gVisor, a network plugin that enforces `NetworkPolicy` with `ipBlock` and `except`, an IPv4-only cluster, and [agent-sandbox v1.0.14](https://github.com/kubernetes-sigs/agent-sandbox/releases/tag/v1.0.14).

```sh
kubectl --context <context> apply -f deploy/namespace.yaml -f deploy/rbac.yaml
go build -o adapter ./cmd/adapter

ADAPTER_KUBECONFIG=<kubeconfig> ADAPTER_TLS_CERT_FILE=server.pem ADAPTER_TLS_KEY_FILE=server-key.pem \
  ADAPTER_TOKEN=<token> ./adapter
```

In a cluster, leave `ADAPTER_KUBECONFIG` out: the adapter uses the service account `remote-runtime-adapter`. It never reads a default kubeconfig, so it cannot change a cluster by accident. It logs the API server and the namespace that it works on.

Point `runner-remote` at it with `SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR`, `SANDBOX_RUNNER_REMOTE_ADAPTER_TOKEN` and `SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE` (the CA of the server certificate). The runner must run in the namespace of the sandboxes, with the label `sandbox.n8n.io/role=runner`, so that it can resolve the name of a Service and pass the ingress policy.

To bound the number of sandboxes in the cluster, add a quota. The adapter reports a refused create as `CAPACITY_EXHAUSTED`:

```yaml
apiVersion: v1
kind: ResourceQuota
metadata: {name: sandboxes, namespace: n8n-sandboxes}
spec: {hard: {count/sandboxes.agents.x-k8s.io: "50"}}
```

For volumes, set `ADAPTER_VOLUME_REPOSITORY` to a repository that the adapter can push to and the nodes can pull from. The registry client uses the Docker configuration (`DOCKER_CONFIG`) and Google application default credentials. A registry on `localhost` is reached over http, any other over https.

The [`Dockerfile`](Dockerfile) builds the adapter image; its build context is the root of the repository, because of the `replace` in `go.mod`. [`live-test/`](live-test/README.md) runs the adapter and `runner-remote` together in a cluster.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `ADAPTER_LISTEN_ADDRESS` | `:8443` | Address of the gRPC server |
| `ADAPTER_TLS_CERT_FILE`, `ADAPTER_TLS_KEY_FILE` | required | Server certificate. The server needs TLS 1.3, as the runner does |
| `ADAPTER_TLS_CLIENT_CA_FILE` | none | A CA turns on mutual TLS |
| `ADAPTER_TOKEN` | required | The bearer token that the runner sends |
| `ADAPTER_KUBECONFIG` | none | A kubeconfig file. Without it, the service account of the pod |
| `ADAPTER_NAMESPACE` | `n8n-sandboxes` | The namespace of the sandboxes |
| `ADAPTER_RUNTIME_CLASS` | `gvisor` | The RuntimeClass of the sandbox pods |
| `ADAPTER_STORAGE_CLASS` | the cluster default | The StorageClass of the state volumes |
| `ADAPTER_STATE_SIZE` | `2Gi` | Size of the state volume when the request has no `disk_bytes`. The home directory of the image takes 195 MiB of it |
| `ADAPTER_EPHEMERAL_STORAGE` | `1Gi` | Ephemeral-storage limit of a sandbox. A pod that passes it is ended, not failed on write |
| `ADAPTER_DNS_SERVERS` | `1.1.1.1,8.8.8.8` | Resolvers of a sandbox |
| `ADAPTER_CAPACITY_TOTAL` | `0` | `capacity_total` of `GetInfo`: the most sandboxes for one runner, 0 for the limit of the runner |
| `ADAPTER_UNSCHEDULABLE_GRACE` | `20s` | How long no node may have room for a new pod before the create is refused. It must be shorter than the 60 s of a create attempt. `0` never refuses: with a cluster autoscaler the pod waits for the new node |
| `ADAPTER_VOLUME_REPOSITORY` | none | Registry repository for volumes. Without it `mounts_volumes` is false |
| `ADAPTER_VOLUME_PLATFORM` | `linux/amd64` | Platform in the config of a volume image. containerd refuses an image of another platform than the node |

## Limits

- `unshare` and `bubblewrap` do not work in a gVisor sandbox: user and mount namespaces are refused.
- IPv6 cannot be disabled in a gVisor sandbox. Use a cluster with IPv4 only; the sandbox still has a loopback and a link-local IPv6 address. The adapter does not check the cluster.
- A sandbox cannot read the limits of its cgroup (`memory.max`, `cpu.max`, `pids.max`).
- `pids_limit` is ignored: a pod has no limit of its own for processes.
- `disk_bytes` sizes the state volume. It must be more than the home directory of the image (195 MiB).
- Many small files are slow in gVisor: a spike read 100,000 files of 512 bytes in 40 s, on a volume of any kind.
- Egress is only as good as the network plugin: the adapter checks that the policies exist, not that the plugin enforces them.
- `env` values are written to the `Sandbox` object, so everyone who may read `sandboxes` sees them.
- A pod that cannot start (a wrong image, a pull that fails) is not detected: the create ends at its deadline.
- Code sandboxes are not supported: `code_sandboxes` is false.
- The files of a volume get the owner and the modes of `PutVolume`, whatever the tar says. Symbolic links stay as they are, whatever their target. A volume with a hard link, a device, an absolute path, a `..`, a name that starts with `.wh.` or an entry inside a symbolic link is refused.
- Run one replica: a delete and a create of the same ID are ordered by a lock in the process.
- `PutVolume` for a volume that the registry already has succeeds without reading the bytes, so it never returns `DATA_LOSS` for it. A volume that is not there yet is read and checked in full.
