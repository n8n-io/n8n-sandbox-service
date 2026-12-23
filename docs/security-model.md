# Security Model

What the sandbox service isolates, where each boundary is enforced, and what it
explicitly does not promise. Aimed at anyone reviewing the service or deciding
what it is safe to run on it.

## Trust boundaries

Five boundaries carry the guarantees. They are enforced by different components
and fail in different ways.

| Boundary | Enforced by | Protects against |
| --- | --- | --- |
| Client → API | API key auth and per-request tenant checks | One tenant reaching another tenant's sandboxes |
| API → Runner | mTLS on both listeners, plus a shared runner API key | Unauthorized control of sandbox lifecycles |
| Runner → API volume objects (`local` store) | mTLS on a listener of their own, plus a signed, expiring URL per object | A peer without a client certificate from the registration CA reading volume objects, and a runner reading objects it was not handed |
| Guest → host and network | Network namespaces, iptables, and the container or microVM boundary | Untrusted code escaping its sandbox or reaching other sandboxes |
| Build inputs → images and guest assets | Checksums on fetched binaries, digest-pinned releases, an optional manifest check | A substituted build input reaching every sandbox, for the inputs that are verified |

Everything trusts the layer above it. Sandboxes trust nothing.

## Client to API

The API is the only component that knows about tenants. Every other component
trusts it to have made the decision correctly.

Requests carry an `X-Api-Key` header, never a cookie. With `SANDBOX_API_ENABLE_CORS=true`
the API answers CORS preflights and allows every origin (`Access-Control-Allow-Origin: *`),
so a web origin can act only with a key it holds. There are five key classes:

- Admin keys, listed in `SANDBOX_API_KEYS`: full access.
- Provisioner keys, listed in `SANDBOX_API_PROVISIONER_KEYS`: tenant create,
  limit update and delete only, see below.
- Scaler keys, listed in `SANDBOX_API_SCALER_KEYS`: runner capacity listing
  and cordoning only, see below.
- Volume publisher keys, listed in `SANDBOX_API_VOLUME_PUBLISHER_KEYS`: shared
  volumes only, see below.
- Tenant keys, minted by an admin or returned on tenant create, stored only as
  a SHA-256 hash alongside an 8-character lookup prefix, so a database read
  does not yield usable credentials. Revocation sets `revoked_at`, which the
  lookup query filters on, after a short cache (see the non-guarantees).

### Provisioner keys

The class exists for automation that creates and tears down tenants without a
human in the path. Such automation needs a key with tenant-create rights, and
without this class the only one is an admin key, which would then be copied
into every deployment, config store and developer machine of that automation.
Credentials mostly leak by accident (a log line, a committed config file, a
laptop, an over-broad secret-store reader) and the odds grow with the number
of copies. The class makes those copies cheap to lose.

A provisioner key may `POST /admin/tenants` with `max_sandboxes` between `1`
and `SANDBOX_API_DEFAULT_MAX_SANDBOXES` (startup refuses the class when that
default is unlimited), `PATCH /admin/tenants/{id}` to set any tenant's
`max_sandboxes` within the same bounds, and `DELETE /admin/tenants/{id}` for a
tenant that owns no sandboxes (`409` otherwise; the key cannot delete
sandboxes). Everything else returns `403`: the middleware confines the key to
`/admin/tenants`, and every other handler there requires admin. Withholding
`POST /admin/tenants/{id}/keys` is what keeps existing tenants' sandboxes out
of reach: it returns a plaintext key for that tenant's sandboxes, and tenant
ids are not secrets. The two env sets must not overlap; startup fails if they do, because
admin keys are checked first and the key would silently be admin.

Two limits of that guarantee. It bounds what the key grants. Automation that
provisions tenants usually stores the tenant keys it receives, so whoever
fully compromises it holds those keys regardless; the class still keeps the
admin surface and the sandboxes of tenants that automation never created out
of reach. And the quota bounds each tenant; a leaked key can create any number
of tenants.

A consequence worth keeping in mind: any key on a tenant that was not created
together with the tenant was minted by an admin.

Authorization runs on every sandbox request through `canAccessSandbox` in
[internal/api/middleware_auth.go](../internal/api/middleware_auth.go):

- Read, delete and all proxied routes (exec, files and code tasks) load the
  sandbox record of the route's kind only, so a sandbox of another kind is
  not found, and compare its `tenant_id` against the caller's. An admin key passes this check
  for every sandbox, whoever owns it. A create whose id belongs to a sandbox
  of another kind gets `409`.
- Delete of code sandboxes by name looks up the name in the caller's tenant
  only. An admin key uses `__admin__`, so it cannot delete the sandboxes of a
  tenant by name. With a grace period, the store statement that makes the
  sandbox draining selects it by the caller's tenant and the name.
- Delete of code sandboxes by group selects the sandboxes by the caller's
  tenant and the group in each store statement. An admin key uses `__admin__`,
  so it cannot delete the sandboxes of a tenant by group. The answer is the
  same whether the group has sandboxes or not.
- Delete of a code sandbox by id with a grace period reads the record and
  checks it with `canAccessSandbox`, as the delete with no grace period does.
  Then it makes the sandbox draining with a store statement that selects the
  sandbox by its id only.
- List is scoped at the query level. It always filters by the route's kind.
  A tenant key lists only its own sandboxes; an admin key lists every tenant's
  unless it narrows the listing with the `tenant_id` query parameter. That
  parameter is refused with `403` for tenant keys, so it cannot be used to
  probe other tenants' ids. Every sandbox
  response names its owner in `tenant_id`; for a tenant that is always its own.
- Create sets `tenant_id` from the authenticated identity. A caller cannot
  assign a sandbox to another tenant. Create and list switch on the role
  explicitly and refuse anything but admin or tenant, so a new role can never
  fall through to the admin pseudo-tenant.
- Sandboxes owned by the admin pseudo-tenant are not visible to tenant keys.
- Admin routes under `/admin` require an admin key, except the three
  provisioner routes above and the scaler routes below.

Cross-tenant and non-existent sandboxes both return `404`, so a tenant cannot
use the status code to learn whether an ID exists.

Error bodies the API generates itself have runner-side sandbox paths stripped
before they are returned.

### Scaler keys

The class exists for the capacity autoscaler, which would otherwise need an
admin key. A scaler key may only call `GET /admin/runners`, which returns
runner ids, health, capacity and cordon owners but no addresses, and cordon
or uncordon a runner, which the API does with its own runner credentials. It
can't change a cordon an admin key set or one whose owner is unknown. A
leaked scaler key can still cordon every uncordoned runner and stop new
creates fleet-wide, and through that get stopped sandboxes deleted: the API
deletes a stopped sandbox on a cordoned runner instead of waking it. Startup
fails if a scaler key is also an admin or provisioner key.

`GET /admin/scaler` (admin only) relays the caller's `Authorization` header, never
`X-Api-Key`, to `SANDBOX_API_SCALER_URL`. It refuses redirects and answers `503` on
any failure.

### Volume publisher keys

The class is for the job that publishes [shared volumes](API.md#shared-volumes),
so that job needs no admin key. A volume publisher key reaches only
`/shared-volumes` and the paths below it. Every other path answers `403`, and
so does a path that is not in clean form (`.`, `..`, `//` or a trailing `/`).
`GET` and `HEAD` on the probes `/healthz` and `/metrics` need no key. Admin keys reach the shared volume
routes too. Tenant, provisioner and scaler keys get `403` on every shared
volume route, reads included. Startup fails if a volume publisher key is also
an admin, provisioner or scaler key.

What a leaked volume publisher key can do:

- Publish a tar. The API stores it only if it holds directories, regular
  files and symbolic links within the limits, under relative paths without
  `..`. It does not unpack the tar. It reads the tar once, with the tar reader
  the runners use, while it streams the tar to the store. If the tar breaks a
  rule, the API ends the stream with an error, so the store does not commit
  it. Messages and logs hold no name from a tar.
- With `SANDBOX_API_VOLUME_BUILD=firecracker`, have runners build an image
  of each tar, one at a time per runner, within the 5 GiB image limit and the
  runner's build timeout. The API trusts the runner for the image's content,
  checks its size and sha256, and logs which runner built it.
- Delete shared volumes, and so change what later sandboxes get under a name:
  delete the volume, then publish other content under the name. A sandbox
  keeps the version it was created with.
- Keep up to 1,000 volumes of up to 4 GiB each, ready or being published, each with an
  image of up to 5 GiB when `SANDBOX_API_VOLUME_BUILD` is set.
  What a delete or a failed cleanup leaves in the store does not count
  against that limit, but takes store space until a sweep removes it: no
  sooner than 20 minutes after a delete.
  With `SANDBOX_API_VOLUME_STORE=local`, the store is in `SANDBOX_API_VOLUME_LOCAL_DIR`,
  by default a directory in the API's data directory, which with
  `SANDBOX_API_STORE=sqlite` (the default) also holds the database. Put the
  store on its own volume, so that a full store does not fill the disk of the
  database.

Names never move silently: publishing another digest under a taken name is
refused, so repointing a name takes a visible `DELETE` and then a publish. The
API logs each publish that stores a volume with the key's role, the digest,
the name and the sizes, and each naming of a volume and each delete with the
role, the digest and the name. It records the role on the volume and counts
publishes in `sandbox_shared_volume_publishes_total`. To contain a leaked key,
remove it from `SANDBOX_API_VOLUME_PUBLISHER_KEYS` and restart the API (env
keys are not cached), then delete what it published since the leak.

Publishes have their own concurrency and upload time limits, and count against
no tenant's requests in progress ([limits.md](limits.md#shared-volumes)).

### Sandbox volumes

A create may name up to 8 shared volumes for the sandbox, by name or digest
([API.md](API.md#post-sandboxes)). Every tenant and admin key may attach any
of them, so a tenant learns which shared volumes exist and their digests;
tenant keys still get `403` on `/shared-volumes`. The API sends the runner the
scope, digest and size of the ready volume it found, and from the request only
the mount path and `optional`, so a request can't make a runner fetch another
object. The runner gets one read URL per object, valid for 10 minutes, in the
create RPC only: no log line, response, row or metric holds one. The runner
echoes what it attached, and a sandbox whose echo differs from what was sent
is deleted again. Mount paths are below `/mnt/` only.

A deleted shared volume's objects stay in the store for at least 20 minutes,
so that a create that found the volume before the delete can still download
it. Runners keep their copy while one of their sandboxes uses it.

The volumes of a sandbox count against no tenant limit. A tenant may hold up
to 10 GiB of a runner's volume cache per sandbox, stopped ones included, so a
tenant with many sandboxes can fill the caches of runners: a create with a
required volume is then refused there, and answered `503` when every runner
tried is full.

### Concurrency limits

A request that runs a command or reads a file stays open through the API, the
runner and the sandbox until it finishes, and every open request uses memory
and connections on machines all tenants share. Without a bound, one tenant
could open thousands of them and exhaust those machines for everyone. So by
default the API caps the requests a tenant can have in progress at once, the
runner caps them per sandbox, and the runner caps how long a command can run.
Over a request limit the answer is `429`
([API.md](API.md#http-429--too-many-requests-in-progress)). The limits refuse a
request before it reaches the sandbox, so the SDK retries a `429` whatever the
method. A sandbox can also answer `429` after acting on a request; the retries
then repeat it in that sandbox only.
The sizes are in [configuration.md](configuration.md), where setting one to `0`
turns it off.

## API to runner

Runners do not know about tenants. A runner authenticates its caller and then
executes what it is asked to do, on the assumption that the API has already
decided the caller is entitled to it.

Runners register by opening a long-lived gRPC stream to the API, secured with
mTLS plus a bearer token, and advertise their ID, HTTP base URL and capacity.
The API checks that the certificate chains to its CA and that the token
matches; it does not bind the advertised ID to the certificate, so the ID is
taken as given and becomes the key under which that runner receives placements
and lifecycle calls. Lifecycle calls go the other way, over the runner's
`SandboxControl` gRPC listener, which also requires mTLS with a client
certificate signed by the configured CA, plus an API key in the call metadata.

Runners download volume objects over `https` only and follow no redirects. A
URL on the host of `SANDBOX_RUNNER_API_GRPC_ADDR`, on any port, is fetched with
the registration certificate, verified against the registration CA like the
registration stream, and never through a proxy. Any other URL, such as cloud
storage, gets the system's CAs, the proxy from the environment and no client
certificate, so the registration identity goes to the API's host alone. The
host is compared by name: a URL that names the API by an address or another
name gets no certificate. Every object is checked against the size and sha256
the API recorded before the runner keeps it, or, on Docker, unpacks it
([Docker volumes](#docker-volumes)).

Exec and file traffic is proxied over the runner's HTTP listener, which requires
the same two things. It serves TLS using the certificate configured for the
control gRPC listener, so both channels to a runner share one identity and one
rotation path, and the API presents its control-plane client certificate on the
proxy transport. Because Kubernetes probes cannot present a client certificate,
the listener negotiates with `VerifyClientCertIfGiven` rather than rejecting an
unauthenticated peer during the handshake, and `AuthMiddleware` in
[internal/runner/middleware_auth.go](../internal/runner/middleware_auth.go)
requires a verified certificate on every route except the health and metrics
endpoints. A leaked runner API key is therefore not by itself enough to drive
a runner: the caller also needs a key pair the CA has signed. Neither listener
looks further than the chain, though. Any client certificate the CA issued
satisfies them, and a runner's own registration certificate is one such
certificate when the same CA issues both, as it does in the chart's
cert-manager mode. Runner credentials are fleet-wide rather than per-runner, so
what one runner holds drives every runner.

The proxy replaces the caller's `X-Api-Key` with the runner API key before
forwarding, so tenant and admin keys never reach a runner, and it forwards the
trace context it established rather than the caller's header. Responses are
relayed to the client as the runner returned them, except a 3xx, which is
refused with `502` so a runner cannot redirect a client, and the API key it
holds, to another host.

The API keeps the TLS guarantee from being negotiated away by the runner. A
runner names its own address in heartbeats, and Go applies a transport's
`TLSClientConfig` only to `https` URLs, so a runner advertising an `http://`
base would receive proxied traffic, including the runner API key, in plaintext.
The API therefore refuses a non-https base twice: at registration, so such a
runner never enters the registry, and again before proxying a stored sandbox
record, which catches rows written before this rule existed.

For the same reason the proxy transport sets no `ServerName`. One transport
reaches every runner, and Go derives the verification name from the host it
dialled only while that field is empty, so a fixed name would be checked in
place of the host each runner advertises. Every runner able to present a
certificate for that one name could then answer for any other. Runners must
advertise a host their own certificate covers, so per-host verification is what
the deployment already promises. `SANDBOX_API_RUNNER_CONTROL_GRPC_TLS_SERVER_NAME`
therefore applies to the control gRPC channel alone, whose dial address may
legitimately be an address the certificate does not name.

A runner only acts on sandbox IDs present in its own state, an in-memory map
for the Firecracker runtime and a Docker label filter for the Sysbox runtime.
An ID hosted by a different runner returns `404`. Routing is keyed entirely on
the `{id}` path segment; no request body, header or query parameter can
redirect a call to a different sandbox.

With `SANDBOX_API_VOLUME_STORE=local`, the API serves volume objects on a
listener of its own (`SANDBOX_API_VOLUME_LOCAL_LISTEN_ADDR`), which serves
`GET /volume-objects/…` and nothing else; the public listener has no such
route. It speaks TLS 1.3 with the registration listener's certificate and
requires a client certificate signed by that listener's CA, so a peer without
one gets no connection. It takes no API key. A request also needs a URL the
API signed for that one object, an HMAC-SHA256 over method, path and an expiry
at most an hour ahead; a missing, altered or expired signature gets `403`. Any
client certificate the CA signed opens a connection, so the signature is what
limits a runner to the objects it was handed. The access log of both listeners
redacts the signature.

The signature is an HMAC with a key only API instances hold. Without
`SANDBOX_API_VOLUME_LOCAL_SIGNING_KEY`, each API process draws a random key at
startup and keeps it in memory. With it, every instance holds the same key,
from a secret the operator provides; the chart reads it from a Secret, never
from a ConfigMap. Whoever holds the key can sign a URL to any object of any
scope, though using one still takes a runner's client certificate. The API
never logs the key or repeats it in an error. An instance with another key, or
without one, refuses with `403` the URLs the others sign. To rotate, put the
current key in `SANDBOX_API_VOLUME_LOCAL_PREVIOUS_SIGNING_KEY`, which verifies
but never signs, and the new key in `SANDBOX_API_VOLUME_LOCAL_SIGNING_KEY`,
restart every instance, and remove the previous key an hour later, when the
URLs it signed have expired. Instances not yet restarted refuse URLs signed
with the new key; rolling the new key out as the previous key first avoids
that. After a leak, replace the key without keeping it as the previous one, so
every URL it signed stops working at once.

Anyone who can read the store's directory can read every scope's objects, and
anyone who can write to it can change them. For a shared volume that is anyone
who can mount it or reach its NFS export, so mount it in the API pods only and
limit who reaches the export. Runners check every object against the sha256
handed to them with its URL, so a changed object fails its download, provided
that digest comes from the API's records and not from the store. With
`remote`, the
[store helper](volume-store-helper.md) holds the storage credentials and issues
the read URLs; it serves gRPC on its socket without TLS and authenticates
nobody, so only the API may reach it.

## Guest to host and network

Sandbox contents are untrusted. Both runtimes block egress to the same list of
IPv4 destinations, defined once in
[internal/runner/runtime/netpolicy/private_ranges.go](../internal/runner/runtime/netpolicy/private_ranges.go):
RFC1918, loopback, link-local (including the instance metadata service),
carrier-grade NAT, benchmarking, reserved and multicast space, and Azure's
platform address `168.63.129.16` (WireServer and platform DNS), which is public
but serves only the VM it is reached from. That is egress `public`, the
default. Egress `none` drops every forwarded packet
from the sandbox's interface instead, DNS included. The mode is fixed at
creation and re-applied on every wake; a reconnect by id that names another
mode is refused. The runner echoes the mode it applied; on a mismatch the API
fails the create and asks the runner, best effort, to remove the sandbox, so a
runner from before egress modes cannot hand out a public sandbox recorded as
`none`.

Firecracker runner hosts run with nested KVM off (`nested=0` on `kvm_intel` and
`kvm_amd`), so sandboxes cannot run a hypervisor. `install-runner-host.sh` fails
while the module reports otherwise; guests then lack VMX/SVM in CPUID (e2e
nested-KVM check).

The Firecracker runtime gives every slot its own network namespace with a
dedicated TAP device and veth uplink. The guest subnet is identical in every
namespace, and there is no bridge between them, so guests have no layer-2 path
to each other. The blocked ranges are dropped by iptables FORWARD rules inside
each namespace, which also covers the uplink addresses of other slots and the
runner's own addresses. Egress `none` is a `FORWARD` drop on the TAP inserted
ahead of those rules at activation; it goes with the namespace at teardown, so
it never carries over to the next sandbox on the slot. Guest kernels boot with
IPv6 disabled.

Guests also boot with `pci=off`, and the runner never passes `--enable-pci` to
Firecracker, so every virtio device is on the MMIO transport. That is a
deliberate choice, not an omission: the PCI transport carried CVE-2026-5747, a
guest-root out-of-bounds write in Firecracker 1.13.0 to 1.14.3 and 1.15.0.
Turning PCI on for throughput has to be weighed against that history; the two
places it would be added are the `boot_args` in
[scripts/firecracker.ee/create-golden-snapshot.sh](../scripts/firecracker.ee/create-golden-snapshot.sh)
and the jailer arguments in
[internal/runner/runtime/firecracker.ee/runtime.go](../internal/runner/runtime/firecracker.ee/runtime.go).

The runner reaches each sandbox's daemon through a proxy on a loopback port of
its host. Before a proxy listens, the runner writes an `iptables` rule that lets
only the runner's user connect to these ports. The rule is in the runner's own
chain, `FC-PROXY-PORTS`, which `OUTPUT` jumps to. When the port range changes,
the runner replaces the chain as a whole, so no rule stays for the old range. If
the rule can't be set, the sandbox is not started.

Jailer runs each microVM under its own uid and gid: a sandbox under 70002 plus
its network slot, the golden snapshot build under 70000 and the volume builder
under 70001. Keep host accounts off 70000 to 86385. A sandbox's files are `0600`
and belong to its user only while it holds the slot, so a process that escapes
Firecracker can't open another sandbox's files or TAP, or signal its processes.
The runner assumes a microVM's processes end with it, and at startup kills any
that an earlier run left.

A jail holds its sandbox's own rootfs and memory snapshot, and one file every
sandbox on the host shares: the guest kernel. That file is root-owned with mode
`0444` and bind-mounted read-only, so a Firecracker process cannot change the
kernel later sandboxes boot. Admission, every cold boot and every volume build
fail unless that file is owned by root, readable by all and writable by no other
user.

Volume images are shared the same way: every jail that attaches an image binds
the one file in the runner's cache. Read-only rests on that file and its bind,
not on the drive's `is_read_only`, which sits in the per-sandbox snapshot state
Firecracker's uid can write. The cache, run by the runner as root, writes each
image `0444` in a `0700` directory, and the runner refuses to bind one that
isn't root-owned and unwritable. It binds each image read-only over a
placeholder it has just renamed into place, before jailer starts, so the bind
reaches Firecracker's mount namespace read-only. It never chowns a bind target.
A jailed Firecracker therefore can't write an image (file mode for its user,
read-only mount for root), can't replace what a drive path points at (a mount
point can't be renamed or removed), and sees no other sandbox's images. Binds
are unmounted before a jail is removed, skipping a path that is a symlink. A
sandbox pins its images until it is deleted, so the cache doesn't evict an image
its jail binds. The one exception is a failed create whose cleanup fails too:
its pins go with its slot, and an image the cache then evicts stays on disk,
unchanged, while the leaked jail binds it.

The Sysbox runtime puts sandboxes on one of two Docker bridges: `runner-bridge`
for `public`, and `runner-no-egress` (a Docker internal network; bridge device
`br-no-egress`) for `none`. Two chains cover every container on a bridge, both
matching on the bridge interface rather than on the address the runner
assigned, so the policy does not depend on sandboxes lacking `CAP_NET_ADMIN`.
The one in `DOCKER-USER` filters forwarded traffic. On the public bridge it
first drops traffic for another sandbox, meaning anything leaving on the bridge
it arrived on, then the blocked ranges; Docker's own inter-container block runs
after this chain's final accept, so it never sees that traffic. On the
no-egress bridge it drops everything, with Docker's internal-network isolation
behind it as defense in depth. The one in `INPUT` drops connections a container
opens to the runner host, which are delivered locally and never reach
`DOCKER-USER`. A per-container chain drops connections to the container's daemon
port; the runner's own are locally generated and never pass through it, and its
exception for the gateway address applies only to packets that did not arrive
on the bridge. The shared chains are rebuilt from empty at runner startup,
before any sandbox exists, so an upgrade never swaps rules under a running
container.

Containers are created with IPv6 disabled; on a host booted with
`ipv6.disable=1` (`/sys/module/ipv6/parameters/disable` reads `1`, checked at
runner startup) they have none to disable. If IPv6 is a kernel module that is
not loaded, sandboxes fail to start until it is.

The bridge rules apply to bridged traffic only on a host running
`br_netfilter` with `bridge-nf-call-iptables` enabled. The runner refuses to start unless the sysctl reads `1` in its own
network namespace, where the bridges are; it does not notice the sysctl being
turned off afterwards. Before kernel 5.3 the sysctl is host-wide and exists
only in the host network namespace. When it is absent from the runner's, the
runner cannot check it: it refuses to start unless
`SANDBOX_RUNNER_DOCKER_ACK_BR_NETFILTER_IS_LOADED=true`, and then trusts the
operator that the host has the module loaded and the sysctl at `1`.
[scripts/setup-sysbox.sh](../scripts/setup-sysbox.sh) loads the module, and the
kernel enables the sysctl by default once it is loaded.

The runner drops all Linux capabilities from every sandbox container and
restores none. The container runs as uid 1000, so no process holds an effective
capability, and the empty bounding set stops one being gained.

That alone would not close the path to root. A setuid-root binary still makes
its caller uid 0, and uid 0 owns `/usr/local` whatever capabilities it holds.
Two things close it: the runner sets `no-new-privileges`, which makes every
setuid binary inert, and the image ships no `sudo` and no setuid binary at all,
because the Firecracker runtime has no equivalent flag. Setgid bits are left in
place; a setgid binary can change its group, never its user.

Neither runtime lets a sandbox create a user namespace, which would give uid
1000 every capability inside it and with them kernel interfaces such as
netfilter. Docker's default seccomp profile refuses `unshare` and namespace
flags on `clone` without `CAP_SYS_ADMIN` (the runner sets no profile of its
own); Firecracker guests boot with `sysctl.user.max_user_namespaces=0`.

A Firecracker guest has root only until the sandbox is handed out. Its daemon
starts as root and serves nothing but `/healthz` and `POST /volumes/mount`.
The first `POST /volumes/mount` can only mount the volume drives `/dev/vdb` to
`/dev/vdp` read-only, `nodev` and `nosuid`, below `/mnt/`, refusing a symlink,
or a directory that root doesn't own or that group or others can write, on the
path. It mounts by path, which is safe only because
no other process runs in the guest while the daemon holds root. It mounts each
volume on its own and answers with each drive and whether it mounted, with one
of three reasons if not; nothing else from the guest. After it, whatever the
outcome, the daemon drops to uid 1000, or exits if it cannot, and only then
serves its other routes; later requests to the route get `409`. The runner
sends that request, with the sandbox's volumes or none, on every create and
cold boot, before any client request reaches the sandbox, and rolls the
activation back if it fails or a required volume did not mount. It takes
nothing from the answer but its shape: a bounded body, parsed strictly, naming
exactly the drives it asked for, once each, with allowlisted reasons; no text
from the guest reaches its logs, metrics or errors. Neither the API nor the
runner proxies the route. On Docker the daemon starts as uid 1000 and answers
it with `501`.

A sandbox therefore has no root by the time it runs anything, and no
`apt-get`. Packages install unprivileged, under `/home/user`: `pip` runs from a
virtual environment at `/home/user/venv`, and `npm install -g` writes to
`/home/user/.npm-global`.
[internal/daemon/exec.go](../internal/daemon/exec.go) puts both first on the
`PATH` every command gets. The image also carries a compiler and the Python
headers, because a source build could not otherwise install.

The policy holds in every environment. Sysbox isolation and privileged local
DinD apply to the runner container, not the sandbox container. A sandbox
container is never privileged, because Docker then ignores `--cap-drop` and the
policy has no effect.

Within a sandbox, the daemon serves exec and file requests as uid 1000. File
operations resolve every path against the sandbox's root filesystem, so the
containment is the sandbox itself and the daemon's uid, not a workspace
directory: whatever uid 1000 can read or write in the guest is reachable
through the file API. The daemon authenticates nobody, so reachability is the
whole boundary in front of its exec and file APIs, on every runtime. On Docker
and Firecracker the runner's network rules provide it. On the remote runtime the
adapter must: only the runner may reach port 8081 of a sandbox. A remote runner
can also present a client certificate to a gateway in front of the daemons
(`SANDBOX_RUNNER_REMOTE_DAEMON_*`, [Remote runtime](remote-runtime.md)); that
protects the connection, and reachability stays the boundary.

The runner treats the daemon as part of the guest. Of a proxied request's
headers it passes on only `Content-Type`, so the fleet `X-Api-Key` and every
other header a caller set stay out of the guest. It never follows a daemon
redirect, and its proxies answer one with `502`. They also strip
`X-Sandbox-Gone` and `X-Sandbox-Restarted` from daemon responses, and the API
drops a sandbox's row on that header alone, never on a response body.

### Volume builder

A Firecracker runner turns a tar into an ext4 volume image inside a builder
microVM, so the host never unpacks tenant files and never mounts or parses an
image. The API reaches it through the runner's `SandboxControl.BuildVolume`,
with the credentials of every other call; no public route asks for a build.

The builder is a cold boot of the template rootfs with no network interface
and an empty network namespace. Its init is the sandbox daemon in build mode,
which serves nothing and runs no tenant code: only its own tar reader touches
the tar. That reader ([internal/safetar](../internal/safetar/safetar.go))
takes directories, regular files and symbolic links, refuses hard links,
devices and paths that leave the tree, applies no owner, mode bit beyond
exec, or extended attribute from the tar, and writes through an `os.Root` at
the image's mount point, so a link in the tar is never followed. It stops at
the entry count, content bytes and decompressed length the caller counted, so
a small gzip tar cannot make it inflate more than that, and refuses a path or
link target longer than 4095 bytes. The image is mounted `nodev`, `nosuid`
and `noexec` while it is filled. The daemon enters build mode only as PID 1
and root with build parameters in its environment, which only a kernel
command line gives it: a sandbox user who starts the binary that way gets an
error.

The builder is root in its guest, and the runner trusts two things from it:

- A status record of 4 KiB, parsed strictly: a known version, `ok` or one of
  seven fixed failure reasons, and counts, byte for byte as the builder
  writes them. Nothing else in it is read, and no text from the tar is in it.
  Only the reason becomes a metric label or reaches the API.
- The image, as opaque bytes of the size the runner created the drive with.

Firecracker cannot write the tar or the builder's rootfs: both are root-owned,
mode `0440` with the builder's group, and bound read-only into the jail before
jailer starts. The rootfs is this build's own clone of the template; the
template kernel is bound read-only. The runner ends a builder at
`SANDBOX_RUNNER_FIRECRACKER_VOLUME_BUILD_TIMEOUT` or when the caller goes away,
runs one at a time, and removes the jail, its binds and the build's files on
every way out and at startup.

### Docker volumes

A Docker runner has no builder: it unpacks a volume's tar itself, once per
runner, into its volume cache, and binds the tree into each sandbox that
attaches it. It unpacks only bytes it downloaded by the sha256 the API
recorded, and the same reader as the builder ([internal/safetar](../internal/safetar/safetar.go))
holds the tar to the same rules again, through an `os.Root` in the cache's
`0700` directory, and to the entry count, content bytes and decompressed
length the API counted and sent with the volume. What else bounds the work:

- The cache sets room aside for the tar and the most its tree can take before
  it downloads, in its budget and above a floor of 5% of the disk's bytes and
  inodes, and refuses the fetch like a full runner otherwise.
- At most two unpacks run at once, and the download, the wait for an unpack
  slot and the unpack share `SANDBOX_RUNNER_VOLUME_FETCH_TIMEOUT`.
- A tar that breaks a rule or its counts fails that volume. A failed or cut-off
  unpack leaves nothing on disk, and the tar is deleted either way.

The tar is parsed by the runner process, root in its container: a flaw in the
reader would be the runner's. Unpacking in a container of its own, so that the
runner never reads a tenant tar, was considered and not chosen.

The cache never follows a link in a tree, whatever its target: measuring a
tree, evicting it and the startup wipe work on the links themselves, and
neither errors nor log lines carry a name from a tar. A tree's directories are
`0755`, its files `0644` or `0755`, without setuid, setgid or sticky bits, all
owned by the runner. Before the first bind, the runner bind-mounts the cache
dir onto itself and remounts it `nosuid,nodev`, keeping its other flags,
because Docker can't set either flag on a bind mount but a bind copies those of
the mount its source is on; it refuses to bind a tree that isn't a
runner-owned `0755` directory on such a mount. Each tree is bound with
`--mount type=bind,readonly`, never `noexec`, below `/mnt/`, where the image's
`/mnt` and every mount target Docker creates are root-owned, so a sandbox can
read and run its volumes, write nothing in them, and put no link on a mount
path before a wake. Cache entries are keyed by scope and digest, so a sandbox
sees only trees of its own tenant or `shared`. `no-new-privileges`, the
dropped capabilities and Docker's device rules would stand in for `nosuid` and
`nodev` if a bind lost them.

A sandbox pins its trees until its container is gone, through stops and wakes.
At startup the runner removes every sandbox container before the cache wipes
its dir, and refuses to start while a container with volumes survives.

### Sandbox DNS

| Runtime | Lookups go to | A sandbox can resolve |
| --- | --- | --- |
| Firecracker | `8.8.8.8` and `1.1.1.1`, seeded into the rootfs, through the egress rules | Public names |
| Sysbox, `SANDBOX_RUNNER_DOCKER_DNS_SERVERS` unset (default) | The runner's own resolver, from the runner's namespace, so the egress rules do not apply | Everything the runner can resolve, internal names included, with the runner's search domains |
| Sysbox, `SANDBOX_RUNNER_DOCKER_DNS_SERVERS` set | Those servers, through the egress rules; one in a blocked range is refused at startup | Whatever those servers answer, with no search domains |

Firecracker and a configured Sysbox runner need outbound DNS to their servers.
On Sysbox, Docker's embedded DNS also answers the names of the other sandbox
containers on the bridge, in both modes. A resolved address is reachable only
outside the blocked ranges, so an internal service on a private address stays
unreachable whatever the sandbox can resolve. Egress `none` resolves no outside names.

## Build inputs

The service images, the sandbox image and the Firecracker guest assets are
built from inputs fetched at build time, and a substituted input would reach
every sandbox built from it. What is verified today:

- The Firecracker release is pinned once, in
  [scripts/firecracker.ee/firecracker-release.sh](../scripts/firecracker.ee/firecracker-release.sh):
  the runner image, the host installer, the e2e VM and the golden-build bundle
  all install that version and check the tarball against that upstream
  SHA-256; any other version needs `FIRECRACKER_TARBALL_SHA256`. The weekly
  [firecracker-upstream](../.github/workflows/firecracker-upstream.yml)
  workflow opens a PR when a newer patch of the pinned line exists and opens or
  updates an issue when a published advisory has no fix at or below the pin, or
  when the pinned line has left upstream's patch window; a run that clears
  closes the issue. Rolling a bump
  restarts the runner, which drops stopped sandboxes (they are never reattached
  after a restart); the golden snapshot is rebuilt in the order
  [BUNDLE.md](../BUNDLE.md) gives and admission canaries it before the runner
  reports healthy.
- The Firecracker guest kernel is pinned in
  [scripts/firecracker.ee/firecracker-ci-assets.sh](../scripts/firecracker.ee/firecracker-ci-assets.sh)
  to one `vmlinux` from Firecracker's weekly CI builds, by kernel version, path
  and SHA-256. Firecracker publishes no checksum for it, so the SHA-256
  freezes the artifact as first downloaded rather than proving its origin. The
  weekly [bump-firecracker-kernel](../.github/workflows/bump-firecracker-kernel.yml)
  workflow opens a PR when a newer kernel of the pinned line appears.
- The Node.js tarball in the sandbox image is checked against the SHA-256
  values recorded in [Dockerfile.sandbox](../Dockerfile.sandbox).
- The Python packages in the sandbox's virtual environment, pip and setuptools
  among them, are installed as wheels in hash-checking mode, from the versions
  and SHA-256 values in
  [sandbox-venv/requirements.txt](../sandbox-venv/requirements.txt).
- Service images are published by version. The release workflow mirrors each
  version into the deployment registry by digest and refuses to replace a
  version that is already there.
- The SDK is published to npm through trusted publishing, with provenance.
- The Firecracker runner can check its guest assets against a release manifest.
  Setting `SANDBOX_RUNNER_FIRECRACKER_MANIFEST_PATH` alone makes it refuse to
  start if the daemon binary's SHA-256 differs from the one in the manifest;
  adding `SANDBOX_RUNNER_FIRECRACKER_EXPECTED_GIT_SHA` also pins the manifest's
  `git_sha`. Neither is set by default.

## Non-guarantees

These are known and accepted. Do not read the section above as implying any of
them.

**Egress is `public` or `none`.** A `public` sandbox can reach any address
outside the blocked ranges, which are not a definition of what is internal.
Per-sandbox allowlists are not implemented.

**The runner does not enforce tenancy.** It has no tenant concept at all. Anyone
holding a runner API key and a client certificate the CA has signed can operate
on any sandbox any runner hosts, because the runner does not know who owns any
of them and its credentials are shared across the fleet rather than issued per
runner or per tenant; one leaked pair is a fleet-wide leak. Sandboxes
themselves cannot reach that listener: on Firecracker its addresses sit inside
the blocked ranges, and on Sysbox the bridge's `INPUT` chain drops connections
to the host. The chart can restrict the runner's listeners to the API's pods
with a NetworkPolicy (`networkPolicy.enabled`), off by default because many
clusters manage network policy elsewhere. Who else can reach a runner is a
property of the deployment, not of the service.

**Client-supplied sandbox IDs leak existence.** Creating a sandbox with an ID
that already belongs to another tenant returns `409` rather than `404`, so a
caller can learn that an ID is taken. This is deliberate, so that a client can
reconnect to its own deterministic IDs. Since IDs are UUIDs, it confirms an ID
the caller already holds and does not help discover new ones.

**A revoked tenant key, or the key of a deleted tenant, keeps working on other
API replicas for up to `SANDBOX_API_KEY_CACHE_TTL`** (default `15s`), and open
exec streams survive the revoke. To contain a leaked key, revoke it and retry
until that returns `204` (after an error the key may still be valid on every
replica), wait out that TTL, then delete the tenant's sandboxes.

**A burst of creates spread over API pods briefly exceeds a tenant's quota on
runners.** Before the runner call, each API pod counts a tenant's creates in
progress in its own memory, so on one pod no create past `max_sandboxes`
reaches a runner while the quota stays the same. Across pods each one can let
creates up to the quota through at once, and a quota lowered during a create
does not stop it. `max_sandboxes` is checked again when a sandbox is saved,
where a tenant's creates are counted one at a time, so a sandbox is only saved
while the tenant holds fewer than its quota; the ones refused there are deleted
on their runner again before their `403`. If that delete fails, the sandbox
stays on the runner untracked, and the API logs it.

**Tenant request limits are per API replica.** Each replica counts a tenant's
requests in its own memory, so across replicas a tenant can hold up to
`SANDBOX_API_MAX_INFLIGHT_PER_TENANT`, plus its execution `DELETE` limit
([API.md](API.md#http-429--too-many-requests-in-progress)), on each.

**Per-sandbox disk usage is not bounded by default.** On the Sysbox runtime a
per-sandbox disk quota applies only when `SANDBOX_RUNNER_DEFAULT_DISK_QUOTA_MB`
is non-zero and the runner's entrypoint managed to mount its quota pool at
startup; it defaults to `0`, and sandboxes then share the runner's storage with
no per-sandbox limit. The Firecracker runtime gives each sandbox a fixed-size
root filesystem image, but all sandboxes on a runner share its data volume, so
one tenant's sandboxes can fill it for every sandbox on that runner
([details](../internal/runner/runtime/firecracker.ee/README.md#data-volume)).

**Health and metrics endpoints are unauthenticated.** `GET` and `HEAD` on
`/healthz` and `/metrics` bypass auth and the access log on both the API and the
runner, as do the runner's `/livez` and `/readyz`; other methods never reach
their handlers. The endpoints expose fleet-level
counters — sandbox and runner counts, capacity, request and operation rates —
plus the file path and expiry of each TLS certificate the process presents,
and carry no tenant or sandbox identifiers. Sandboxes cannot reach the runner's,
per the section above; the API serves its own on the public HTTP port by default,
so a deployment that enables ingress publishes them. Set
`SANDBOX_API_METRICS_LISTEN_ADDR` to move the API's `/metrics` to a port of its
own, which an ingress does not publish and a NetworkPolicy can restrict on its
own terms. `/healthz` stays on the public port either way. Restrict both to the
monitoring system.

**The database connection is encrypted but not verified by default.**
`SANDBOX_API_POSTGRES_SSLMODE` defaults to `require`, which encrypts the
connection without checking the server's certificate. Set `verify-full` to
check it against the API's trusted roots.

**A sandbox escape is a runner compromise.** If code escapes its sandbox, treat
every sandbox on that runner, and every credential mounted into it, as
compromised. Since those credentials are fleet-wide, so is the reach they give:
the runner's API key is the fleet's, and its certificate satisfies every
listener that trusts the CA which issued it. The Firecracker runtime's boundary
is a microVM, which is why it is the target runtime for multi-tenant workloads.
The macOS development setup runs runners privileged and is not an isolation
boundary at all.

**Sandboxes do not survive their runner.** If a runner is lost, its sandboxes
are lost with it. A restart counts: every runtime removes the sandboxes of the
runner that it finds at startup and rebuilds nothing, so a runner upgrade or
crash ends every sandbox it hosted.

## Verification

The boundaries above are covered by tests rather than asserted on paper.

| Boundary | Tests |
| --- | --- |
| Cross-tenant read, list, delete, exec, files | [internal/api/handlers_tenants_test.go](../internal/api/handlers_tenants_test.go), [internal/api/handlers_proxy_tenant_test.go](../internal/api/handlers_proxy_tenant_test.go), [e2e/tests/sandbox-api.spec.ts](../e2e/tests/sandbox-api.spec.ts) |
| Code sandbox deletes by group: only the sandboxes of the caller's tenant | [internal/api/handlers_code_delete_group_test.go](../internal/api/handlers_code_delete_group_test.go), [internal/api/store/sandboxes_test.go](../internal/api/store/sandboxes_test.go), [internal/api/store/postgres_integration_test.go](../internal/api/store/postgres_integration_test.go) |
| Code sandbox deletes by id with a grace period: only a sandbox that the caller can access | [internal/api/handlers_code_delete_grace_period_test.go](../internal/api/handlers_code_delete_grace_period_test.go) |
| Code sandbox deletes by name with a grace period: only the sandboxes of the caller's tenant | [internal/api/handlers_code_delete_grace_period_test.go](../internal/api/handlers_code_delete_grace_period_test.go), [internal/api/store/sandboxes_test.go](../internal/api/store/sandboxes_test.go), [internal/api/store/postgres_integration_test.go](../internal/api/store/postgres_integration_test.go) |
| Client-supplied ID conflicts | [internal/api/handlers_create_sandbox_test.go](../internal/api/handlers_create_sandbox_test.go) |
| Tenant quota under concurrent creates, on one API pod and on two | [internal/api/handlers_create_sandbox_test.go](../internal/api/handlers_create_sandbox_test.go), [internal/api/tenant_quota_test.go](../internal/api/tenant_quota_test.go), [internal/api/store/tenants_test.go](../internal/api/store/tenants_test.go), [internal/api/store/postgres_integration_test.go](../internal/api/store/postgres_integration_test.go), [e2e/tests/sandbox-api.spec.ts](../e2e/tests/sandbox-api.spec.ts), [e2e/tests/multi-pod-api.spec.ts](../e2e/tests/multi-pod-api.spec.ts) |
| Admin route gating and key revocation | [internal/api/handlers_tenants_test.go](../internal/api/handlers_tenants_test.go) |
| Provisioner keys: the three allowed routes, `403` on every other route, quota bounds, no fall-through to the admin pseudo-tenant | [internal/api/handlers_provisioner_test.go](../internal/api/handlers_provisioner_test.go), [internal/api/config/config_test.go](../internal/api/config/config_test.go), [e2e/tests/provisioner-key.spec.ts](../e2e/tests/provisioner-key.spec.ts) |
| Scaler keys: `GET /admin/runners` and runner cordon only, `403` on every other path, no overlap with the other key sets, no change to a cordon the key didn't set | [internal/api/handlers_runners_test.go](../internal/api/handlers_runners_test.go), [internal/api/config/config_test.go](../internal/api/config/config_test.go), [e2e/tests/admin-runners.spec.ts](../e2e/tests/admin-runners.spec.ts), [e2e/tests/runner-cordon.spec.ts](../e2e/tests/runner-cordon.spec.ts) |
| Route access: every registered route has an access class, and no key kind outside it gets in (`401` without a valid key, `403` for a wrong role, `404` identical to a missing id for another tenant's resource); no denied request reaches a runner | [internal/api/route_access_test.go](../internal/api/route_access_test.go) |
| Concurrency limits: per tenant (creates included) and per sandbox, the execution `DELETE` limits and timeout, the `timeout_ms` cap | [internal/api/middleware_limits_test.go](../internal/api/middleware_limits_test.go), [internal/runner/middleware_limits_test.go](../internal/runner/middleware_limits_test.go), [internal/limits/limits_test.go](../internal/limits/limits_test.go), [e2e/tests/request-limits.spec.ts](../e2e/tests/request-limits.spec.ts) |
| Runner listeners require a CA-signed client certificate; the API verifies each runner's host name and refuses a non-https base | [internal/runner/mtls_test.go](../internal/runner/mtls_test.go), [internal/api/runnertls_test.go](../internal/api/runnertls_test.go), [internal/api/registry/validate_test.go](../internal/api/registry/validate_test.go) |
| `local` volume objects: only on their own listener, which refuses a connection without a client certificate, with one from another CA or below TLS 1.3, and serves an object only with its signature; the public listener has no such route; signatures stay out of both access logs; `http` URLs refused; a URL verifies on every instance with the signing key and on none with another or a random key, a previous key verifies but never signs; short or malformed keys refused at startup; keys in no log line or error | [cmd/api/volume_objects_server_test.go](../cmd/api/volume_objects_server_test.go), [cmd/api/main_test.go](../cmd/api/main_test.go), [internal/api/handlers_volume_objects_test.go](../internal/api/handlers_volume_objects_test.go), [internal/api/volumestore/local_test.go](../internal/api/volumestore/local_test.go), [internal/api/config/config_test.go](../internal/api/config/config_test.go) |
| Runner volume downloads: `https` only, no redirects followed; the registration certificate and CA, and no proxy, on the API's host alone; size and sha256 checked | [internal/runner/volumecache/transport_test.go](../internal/runner/volumecache/transport_test.go), [internal/runner/volumecache/cache_test.go](../internal/runner/volumecache/cache_test.go) |
| No caller-set header but `Content-Type` passed on to the daemon; daemon redirects refused; daemon signal headers stripped, sandbox-gone body ignored | [internal/runner/proxy_test.go](../internal/runner/proxy_test.go), [internal/api/handlers_reap_test.go](../internal/api/handlers_reap_test.go), [e2e/tests/runner-restart.spec.ts](../e2e/tests/runner-restart.spec.ts) |
| Remote runtime daemon endpoint: client certificate presented and only the configured CA trusted, a plain `http` endpoint refused before any request, no proxy from the environment | [internal/runner/runtime/remote/daemon_tls_test.go](../internal/runner/runtime/remote/daemon_tls_test.go), [internal/runner/daemon_transport_test.go](../internal/runner/daemon_transport_test.go) |
| Sandbox-to-sandbox (unicast and multicast), blocked-range egress and guest DNS; egress `none` across stop/wake and slot reuse | [e2e/tests/network-isolation.spec.ts](../e2e/tests/network-isolation.spec.ts) |
| Docker capability policy, absence of a root path, and denied network administration; no user namespaces on either runtime | [e2e/tests/sandbox-capabilities.spec.ts](../e2e/tests/sandbox-capabilities.spec.ts) |
| Firecracker daemon root: only the volume mount request is served while it holds root, dropped after that request, sent on every create and cold boot, never proxied | [internal/daemon/volume_mount_test.go](../internal/daemon/volume_mount_test.go), [internal/runner/runtime/firecracker.ee/volume_mount_test.go](../internal/runner/runtime/firecracker.ee/volume_mount_test.go), [internal/runner/server_test.go](../internal/runner/server_test.go), [internal/api/gateway_test.go](../internal/api/gateway_test.go), [e2e/tests/sandbox-capabilities.spec.ts](../e2e/tests/sandbox-capabilities.spec.ts), [e2e/tests/sandbox-crash-recovery.spec.ts](../e2e/tests/sandbox-crash-recovery.spec.ts) |
| Firecracker microVM users: a uid and gid of its own for each running sandbox, the golden snapshot build and the volume build; sandbox files handed to the slot's user on activation and back to root on stop; one sandbox's user can't read or write another's rootfs or memory | [internal/runner/runtime/firecracker.ee/jail_user_test.go](../internal/runner/runtime/firecracker.ee/jail_user_test.go), [internal/runner/runtime/firecracker.ee/golden_snapshot_script_test.go](../internal/runner/runtime/firecracker.ee/golden_snapshot_script_test.go), [internal/runner/runtime/firecracker.ee/volume_build_test.go](../internal/runner/runtime/firecracker.ee/volume_build_test.go), [e2e/tests/jail-users.spec.ts](../e2e/tests/jail-users.spec.ts) |
| Firecracker volumes: images bound read-only before jailer starts, never chowned, unwritable by the jailed Firecracker as its own user and as root, drive paths not replaceable; mounted `ro,nodev,nosuid`; unmounted and unpinned on every path that ends a sandbox; the daemon's answer trusted only for its shape; read URLs in no error, log line or echo | [internal/runner/runtime/firecracker.ee/volume_attach_test.go](../internal/runner/runtime/firecracker.ee/volume_attach_test.go), [internal/runner/runtime/firecracker.ee/volume_mount_test.go](../internal/runner/runtime/firecracker.ee/volume_mount_test.go), [internal/daemon/volume_mount_test.go](../internal/daemon/volume_mount_test.go), [internal/daemon/volumedrives/volumedrives_test.go](../internal/daemon/volumedrives/volumedrives_test.go), [internal/runner/runtime/volume_test.go](../internal/runner/runtime/volume_test.go), [internal/runner/grpc_control_test.go](../internal/runner/grpc_control_test.go), [e2e/tests/volume-attach.spec.ts](../e2e/tests/volume-attach.spec.ts) |
| Docker volumes: unpack held to the API's counts and the tar rules, nothing left after a failure, no link followed by measuring, eviction or the wipe, trees runner-owned and readable but not writable by the sandbox, bound `ro,nosuid,nodev` without `noexec`, the cache dir remount keeping its flags, pins released only once the container is gone, startup refused while a container with volumes survives, no read URL or tar name in an error or log | [internal/runner/volumecache/unpack_test.go](../internal/runner/volumecache/unpack_test.go), [internal/volume/tarcounts_test.go](../internal/volume/tarcounts_test.go), [internal/runner/runtime/docker/volumes_test.go](../internal/runner/runtime/docker/volumes_test.go), [internal/runner/runtime/docker/volumes_linux_test.go](../internal/runner/runtime/docker/volumes_linux_test.go), [e2e/tests/volume-attach-docker.spec.ts](../e2e/tests/volume-attach-docker.spec.ts) |
| Volume builder: build mode only as PID 1 and root, the tar policy, the status record against hostile input, read-only tar and rootfs, cleanup on every way out | [internal/daemon/volumebuild/build_test.go](../internal/daemon/volumebuild/build_test.go), [internal/daemon/volumebuild/build_linux_test.go](../internal/daemon/volumebuild/build_linux_test.go), [internal/daemon/volumebuild/contract_test.go](../internal/daemon/volumebuild/contract_test.go), [cmd/daemon/main_test.go](../cmd/daemon/main_test.go), [internal/runner/runtime/firecracker.ee/volume_build_test.go](../internal/runner/runtime/firecracker.ee/volume_build_test.go), [internal/runner/grpc_volume_build_test.go](../internal/runner/grpc_volume_build_test.go), [e2e/tests/volume-build.spec.ts](../e2e/tests/volume-build.spec.ts) |
| Sandbox volumes: found among the ready shared volumes only, the object sent to the runner taken from the volume found, a runner's echo checked and the sandbox of a mismatch deleted | [internal/api/volumes/attach_test.go](../internal/api/volumes/attach_test.go), [internal/api/handlers_volume_attach_test.go](../internal/api/handlers_volume_attach_test.go), [e2e/tests/sandbox-volumes.spec.ts](../e2e/tests/sandbox-volumes.spec.ts) |
| Shared volume images: built only from the stored, checked tar; stored under the size and sha256 the API computed; nothing kept after a failed build; only the runner's reason in an answer | [internal/api/volumes/build_test.go](../internal/api/volumes/build_test.go), [internal/api/handlers_volume_shared_test.go](../internal/api/handlers_volume_shared_test.go), [e2e/tests/sandbox-volumes.spec.ts](../e2e/tests/sandbox-volumes.spec.ts) |
| Shared volume sweep: removes only failed and deleted versions, never a ready or publishing one | [internal/api/volumes/sweep_test.go](../internal/api/volumes/sweep_test.go), [internal/api/store/shared_volumes_test.go](../internal/api/store/shared_volumes_test.go) |
| Unprivileged npm and PyPI installation, and the build toolchain | [e2e/tests/sandbox-packages.spec.ts](../e2e/tests/sandbox-packages.spec.ts) |
| Firecracker proxy ports: only the runner's user connects | [internal/runner/runtime/firecracker.ee/network/proxy_access_test.go](../internal/runner/runtime/firecracker.ee/network/proxy_access_test.go), [internal/runner/runtime/firecracker.ee/runtime_test.go](../internal/runner/runtime/firecracker.ee/runtime_test.go), [e2e/tests/daemon-proxy-access.spec.ts](../e2e/tests/daemon-proxy-access.spec.ts) |
| Blocked list and egress rule generation | [internal/runner/runtime/netpolicy/private_ranges_test.go](../internal/runner/runtime/netpolicy/private_ranges_test.go), [internal/runner/runtime/docker/netrules/netrules_test.go](../internal/runner/runtime/docker/netrules/netrules_test.go), [internal/runner/runtime/firecracker.ee/network/egress_test.go](../internal/runner/runtime/firecracker.ee/network/egress_test.go) |
| Firecracker: creates refused below 5% free disk, no sandbox deleted to make room | [internal/runner/runtime/firecracker.ee/disk_test.go](../internal/runner/runtime/firecracker.ee/disk_test.go), [internal/runner/runtime/firecracker.ee/stop_wake_test.go](../internal/runner/runtime/firecracker.ee/stop_wake_test.go) |
| Egress mode: API to runner to network and rules, refused when the runner does not confirm it | [internal/api/handlers_create_sandbox_test.go](../internal/api/handlers_create_sandbox_test.go), [internal/runner/grpc_control_test.go](../internal/runner/grpc_control_test.go), [internal/runner/runtime/docker/runtime_test.go](../internal/runner/runtime/docker/runtime_test.go), [internal/runner/runtime/firecracker.ee/network_wirer_test.go](../internal/runner/runtime/firecracker.ee/network_wirer_test.go) |

The network isolation suite runs against both the Sysbox and the Firecracker
runner, apart from the checks tagged for one of them. Its blocked-range tests
probe one address per listed range except loopback, which the guest routes to
itself so it never reaches the rules. They show the rules are applied, not that
the list is complete. The capability suite is Docker-only apart from the user
namespace and volume mount checks: the setuid clearing it depends on is
a property of the image both runtimes share, but no Firecracker test asserts
it, and `no-new-privileges` has no Firecracker counterpart to test.
