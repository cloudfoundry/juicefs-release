# Acceptance testing

The [acceptance workflow](../.github/workflows/acceptance.yml) runs a disposable
Cloud Foundry environment to check that the JuiceFS volume service works end to
end.

It provisions and binds a volume to an app, writes a random value to a file,
restarts the app, and verifies the value is still available. This exercises the
service broker, volume driver, and persistence across app restarts.

CI also enables a tiny, read-only Git smart HTTP fixture on the existing blobstore
with `deployment/operations/misc/enable-git-credential-fixture.yml`. The fixture
has its own Basic Auth credential. The errand passes that credential to the
bound app as `TEST_GIT_PASSWORD`, along with the fixture URL and CA.
The cell job uses its regular repository allowlist with the lab's existing
`blobstore.service.juicefs.internal` BOSH DNS alias for the fixture URL.
NGINX authenticates requests and proxies them over a local Unix socket to
`git http-backend`. The backend accepts upload-pack discovery and fetch only;
pushes and static repository reads are disabled. The cell daemon fetches and
checks out with go-git, without a native Git executable on the cell.

The app binds a second JuiceFS instance at `/workspace` with `worktree: true`.
The cell driver starts the packaged `worktreed` daemon and exposes its Unix
socket in that binding. The app calls `checkout`, reads the auth skill, and
executes the returned command unchanged. The command pipes `git credential
fill` into a one-shot socket using OpenBSD netcat. A tiny Git helper in the
app supplies the fixture password. The app verifies the pinned commit, file
contents, and removal of the credential socket. It does not print the helper's
output. The acceptance stack (`cflinuxfs4`) supplies Git and OpenBSD netcat.
GitHub-hosted CI opts into a test-app-only Perl shim for `nc -N -U` because
the runner's `nc.openbsd` AppArmor profile rejects the mounted inbox. The
test still executes the MCP command unchanged and verifies the same checkout
and recovery flow. The daemon and ordinary deployments keep using OpenBSD netcat.
The errand binds a temporary running security group to the test space for the
fixture's IP and port only.

This covers credential delivery, real Git checkout, and visibility of the
resulting overlay inside a running CF app. The app writes through the overlay,
then resumes it through MCP after restart and reads the persisted edit. The
original `/data` binding still tests ordinary volume persistence across restart.
The daemon's Ginkgo suite uses a Counterfeiter
checkout fake; `internal/testapp` also exercises the real Git pipeline against
a local TLS-protected copy of the smart HTTP fixture.

The workflow can also be run locally from a disposable environment. Its commands
are in [`scripts/acceptance/run`](../scripts/acceptance/run).

On failure, download the acceptance artifact from the GitHub Actions run summary
for test results and diagnostic logs.

CI disables all runner swap for the current memory-pressure experiment. It
samples host memory, swap activity, CPU/I/O/memory pressure and container usage
throughout the workflow in `resource-timeline.log`. Diagnostics also save kernel
messages in `host-kernel.log` and container state (including `OOMKilled`) in
`docker-container-state.log`.

On a spec failure, the errand writes recent application/staging logs from CF
Log Cache to `GinkgoWriter` first, then collects build state and web-process stats, before
deleting the application. These diagnostics appear in the failed spec's output;
collection is best-effort and uses a separate timeout so cleanup still runs if
the spec context has expired or Log Cache is unavailable.
Git-auth app logs include progress, timing, socket ownership, and credential
pipeline exit codes. The app classifies subprocess errors locally without
printing credentials, the generated command, or raw subprocess output.
