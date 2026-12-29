# Runtime configs

## JuiceFS volume driver

[`juicefs-volume-driver.yml`](juicefs-volume-driver.yml) is the default runtime-config
for upstream `cf-deployment`. It installs the JuiceFS volume driver on Diego
cells by adding the `juicefs-volume-driver` job to the `diego-cell` instance
group in deployment `cf`, enabling cells to mount
the service-instance directories provisioned by the JuiceFS broker. Adjust the
addon's `include` filters if your CF deployment or cell group has another name.

The driver consumes the shared `juicefs_mount` link from deployment `juicefs`.
That link supplies the filesystem name, backend configuration, credentials, and
trust roots; the cell driver does not need independent backend settings. Deploy
JuiceFS first so this link is available.

Apply the runtime-config with the explicit uploaded JuiceFS release version:

```sh
bosh update-config --type=runtime --name=juicefs -n \
  deployment/runtime-configs/juicefs-volume-driver.yml \
  -v juicefs_release_version="$release_version"
bosh deploy -n -d cf <(bosh manifest -d cf)
```

Updating the runtime-config records the configuration on the director;
redeploying CF installs or updates the addon jobs on the cells.

### Local read cache

Each mounted volume on a Diego cell has its own local disk cache. To change its
size, set `properties` on the `juicefs-volume-driver` **job** in the runtime-config.
For example, to allow 4 GiB per volume:

```yaml
properties:
  juicefs:
    driver:
      cache_size_mib: 4096
```

The default is `1024` MiB; `0` disables the local disk cache. Budget cell disk
space across all volumes mounted there. The setting takes effect when the driver
mounts a volume and does not change the broker mount or service plan quotas.

### Singleton worktrees

Set `juicefs.driver.worktree_repositories` on the cell job to an alias-to-HTTPS
URL mapping. Bind a dedicated service instance with `{"mount":"/workspace",
"worktree":true}`. The cell publishes `/workspace/mcp.sock`; `checkout` takes
an allowed alias, a workspace name, and a full commit SHA. `worktreed` keeps a
local base checkout and puts the writable overlay and revision record on the
bound JuiceFS volume. Use one active app per instance, stop it before moving
cells, and leave writeback disabled for these bindings. The driver rejects a
second mount on the same cell; cross-cell exclusion requires orderly handoff.

The feature uses the `ubuntu-noble` amd64 worktreed package. Private HTTPS
repositories use the one-shot credential socket returned by the MCP skill;
the app stack needs Git and OpenBSD netcat to run the skill command. The local
seed is cell-local; the first checkout on a cell fetches from upstream.

### Metadata cache

Set these properties on the `juicefs-volume-driver` **job** in the
runtime-config. They apply when the driver mounts a volume on a Diego cell.
Omit a property to use the JuiceFS default, or set a quoted, non-negative
duration such as `"500ms"`, `"5s"`, or `"0s"` (disabled).

| Property under `juicefs.driver` | JuiceFS flag | Default | Caches |
| --- | --- | --- | --- |
| `attr_cache` | `--attr-cache` | `1s` | File attributes such as size and modification time |
| `entry_cache` | `--entry-cache` | `1s` | File name lookups |
| `dir_entry_cache` | `--dir-entry-cache` | `1s` | Directory name lookups (not directory listings) |
| `negative_entry_cache` | `--negative-entry-cache` | `0s` | Lookups of missing files and directories |
| `open_cache` | `--open-cache` | `0s` | File metadata reused on open |

For example, to benchmark repeated reads of a read-only checkout:

```yaml
properties:
  juicefs:
    driver:
      attr_cache: "5s"
      entry_cache: "5s"
      dir_entry_cache: "5s"
      open_cache: "0s"
```

These settings can reduce repeated metadata lookups, but they do not remove
the metadata writes required to create files during a fresh checkout. Longer
TTLs can delay visibility of changes from other mounts. Keep the defaults for
shared writable workspaces; a positive `open_cache` TTL relaxes close-to-open
consistency. For a singleton workspace whose writes all go through the same
mount, try `"60s"` for the three positive TTLs and `"120s"` for
`negative_entry_cache`. A positive negative-lookup TTL can hide files created
from another mount until it expires. Stop the old writer before moving a
workspace to another cell.

### Writeback for small-file workloads

Set `juicefs.driver.writeback: true` on the `juicefs-volume-driver` job to
stage writes on the cell and upload them asynchronously. It defaults to `false`
and requires a positive `juicefs.driver.cache_size_mib`. Budget additional
space for staged writes: the read-cache setting is not a staging quota.

After Diego stops the app and releases the final reference on the cell, the
driver waits for the staged blocks to upload, then performs a regular unmount.
During BOSH drain, the driver stays available for Diego's evacuation and waits
for the cell's volume mounts and staging files to disappear. Set
`juicefs.driver.writeback_timeout_seconds` (default `300`) to bound each wait.
A timeout or a busy mount fails the unmount or drain; the driver does not force
an unmount. An orderly driver stop also waits for Diego's unmount requests.
Stop apps or evacuate the cell before manually stopping the driver.

Writeback can improve write-heavy checkouts but does not reduce metadata
round trips. A new app on another cell can start before the old cell's final
unmount; use application-level coordination if it must read the old app's last
writes immediately. Sudden cell loss can lose staged data. If a drain reports
pending writes, keep the cell and its cache, check backend availability, and
retry after the client has uploaded the backlog. If the mount client has exited
and no writers remain, remount with writeback and the same cache directory to
let JuiceFS replay staging before retrying. Do not remove the cache to clear a
failed drain.

### Azure managed identities

Apply [`operations/use-azure-managed-identities.yml`](operations/use-azure-managed-identities.yml)
to the runtime-config to colocate the Azure PostgreSQL authentication proxy on
each targeted cell and connect the driver's local proxy link. BPM must already
be present on those cells. See [Azure managed identities](../../docs/azure-managed-identities.md)
for backend configuration, required variables, and deployment commands.

## BOSH DNS prerequisite

Install BOSH DNS through the upstream
[`bosh-deployment/runtime-configs/dns.yml`](https://github.com/cloudfoundry/bosh-deployment/blob/main/runtime-configs/dns.yml).
This is separate from the JuiceFS volume-driver runtime-config.

For instant-bosh development environments, DNS is currently embedded only in CF.
Apply [`../operations/misc/ibosh-bosh-dns-fix.yml`](../operations/misc/ibosh-bosh-dns-fix.yml)
to JuiceFS to reuse CF's global DNS certificates. Omit this workaround when the
director already supplies DNS through a runtime-config.

## Standard cf-deployment and instant-bosh

The default runtime-config and CF operations target upstream `cf-deployment`
groups. For instant-bosh's consolidated manifest, use the matching files under
`instant-bosh/`; its `api`, `cc-worker`, and `scheduler` groups are combined as
`control`, while `diego-cell` becomes `compute`. Acceptance and Devbox scripts
select the instant-bosh variants.

Run `scripts/test-deployment` from the repository root to check deployment
operations and runtime-config targets against the checked-in standard CF and
instant-bosh fixtures.
