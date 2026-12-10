# Code runtime volume

A code sandbox starts from the code base image. The base image holds the code daemon only. The runtime that runs the tasks comes from a [shared volume](API.md#shared-volumes), the runtime volume. This page is the contract between the service and the publisher of a runtime volume.

## Name

The service finds the runtime volume by its name. The publisher must publish it under that name.

```
code-runtime-{runtime}-{version}
```

- `runtime` is the `runtime` of the create request, for example `n8n-js`.
- `version` is the `runtimeVersion` of the create request in lower case, with each `+` replaced by `_`.

Example: `runtimeVersion` `2.42.0-RC.1+build5` gives `code-runtime-n8n-js-2.42.0-rc.1_build5`.

Two versions that differ only in case give the same name. The publisher and the caller must not use such versions.

## CPU architecture

The name does not hold the CPU architecture. All the runners of one deployment must have the same CPU architecture: `amd64` or `arm64`. The publisher must publish the tar for that architecture. The service does not check the architecture of a volume.

A name has one volume. To replace a volume of the wrong architecture, delete it with `DELETE /shared-volumes/sha256:{hex}`, then publish the correct tar.

## Mount

The service mounts the volume read-only at `/mnt/code-runtime`. The caller of `POST /code/sandboxes` picks the volume through `runtime` and `runtimeVersion`. It does not send the volume name. If the volume is not published, the create fails with `422` ([errors](API.md#post-codesandboxes)).

## Layout

The layout of an `n8n-js` volume:

```
/mnt/code-runtime/
  runtimes.json
  bin/node
  snapshot.blob
```

| Path | Content |
| --- | --- |
| `runtimes.json` | The runtime registry. The code daemon reads it. |
| `bin/node` | The Node.js binary, for Linux and the CPU architecture of the runners. Executable. |
| `snapshot.blob` | The V8 startup snapshot of the runtime. It holds the runtime bundle and sets the main function with `v8.startupSnapshot.setDeserializeMainFunction`, so the volume holds no bundle file. `bin/node` must be the binary that built it. |

The volume can hold more files. The code daemon reads only `runtimes.json`.

## Runtime registry

`runtimes.json` maps the runtime name to its start command. The volume owns the start command, because the command depends on the files in the volume.

```json
{
  "n8n-js": { "command": ["/mnt/code-runtime/bin/node", "--snapshot-blob", "/mnt/code-runtime/snapshot.blob"] }
}
```

- The key is the `runtime` in the volume name.
- `command` is the executable and its arguments. Use absolute paths below `/mnt/code-runtime`.
- The command gets the control socket of the code daemon on file descriptor 3.

## What the base image gives

- Debian with `glibc` and `libstdc++6`. The official Node.js binaries for Linux need them.
- User `1000:1000`, home `/home/user`, work directory `/work`.
- No Node.js and no runtime.

## Tar

- One tar for each runtime, version and CPU architecture.
- The paths in the tar are relative to the mount path, for example `bin/node`.
- The tar must obey the [shared volume rules](API.md#put-shared-volumessha256hex) and [limits](limits.md#shared-volumes).
- Make the tar deterministic: sorted entries, fixed times, fixed owner. If you gzip it, use `gzip -n`. One build input then gives one digest, and a second publish gets `200`.
