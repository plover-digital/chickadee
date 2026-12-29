# Worker health and journal lifecycle

Status: phase 1 and offline keyless QEMU rotation are implemented. Phase 2 remains a design.

A keyless worker can stop accepting work while it still looks healthy. Its
process runs, its listener answers and its inventory validates. Until #66, low
disk and a full journal latched the engine into `draining` with no log line.
The broker counted the worker as online, and the only visible symptom was that
its runners disappeared from GitHub. This update makes admission state
observable, gives operators warning before limits are reached, and replaces
the fixed lifetime journal with operator-controlled generation rotation.

## Original failure modes

1. **Admission state is not observable.** Inventory exposes one `draining`
   boolean. It cannot tell an operator drain from a fatal latch or a temporary
   capacity refusal, and it carries no reason. Broker telemetry counts every
   worker with a valid inventory as `workers_online`, so a fleet where every
   worker refuses work can still report full coverage.
2. **Limits give no warning.** The journal holds 1024 records for the
   lifetime of a worker generation (#29). Free disk must cover the full growth
   reservation (`max_vms * (largest disk_gib + 1) + 2 GiB`, and at least
   `min_free_disk_gib`). Neither headroom is reported, so the first signal is
   the refusal itself.
3. **The journal limit is a lifetime limit.** A busy worker reaches 1024
   assignments in weeks. Terminal records are the replay fence and drive
   diagnostic retention, so they cannot be expired (#29). Today the only safe
   recovery is a new worker generation.
4. **Inventory grows with the journal.** Inventory returns every record, and
   responses are limited to 1 MiB. A full journal is already about 0.7 MiB, so
   raising `MaxRecords` without rotation would break inventory first.
5. **Shared host storage.** The disk reservation counts all free space on the
   state filesystem, so unrelated host activity (build scratch, caches) can
   push a worker below its reservation. This is an operator concern, but the
   worker should say clearly when it happens.

## Phase 1: worker health endpoint (this repository)

Add a read-only `POST /v1/health` route to worker API v1. It uses the same
mTLS, identity and strict-JSON rules as the other routes and has no extra
request fields. It returns:

```json
{
  "version": 1,
  "health": {
    "admission": "open",
    "reasons": [],
    "journal": {"records": 254, "max_records": 1024},
    "disk": {"available_bytes": 184683593728, "required_bytes": 159987531776}
  }
}
```

- `admission` is `open`, `refusing` or `stopped`:
  - `refusing`: free disk is below the reservation, so new boots are refused.
    Ready warm VMs can still be reserved. It clears once space returns and
    any boot backoff (up to 30 seconds) ends. A state filesystem that cannot
    be measured also reports `refusing`, with `disk` omitted.
  - `stopped`: drained, latched, or journal full; needs operator action. A
    `stopped` worker also reports `draining` in inventory, so older brokers
    skip it too.
- `reasons` lists fixed codes only, never free text, paths or guest output:
  `drain_requested`, `fatal`, `disk_reserve` and `journal_full`.
- `journal.records` counts active inventory records, including recent terminal records. Archived history is excluded.
  After a journal persistence failure, health still answers `stopped` with
  `fatal`, while inventory and other routes return `unavailable`.
- `disk` reports the same figures the admission check uses, so an operator
  can see the margin before boots are refused. During a per-profile boot
  backoff, `refusing` can briefly show `available_bytes >= required_bytes`.

**Compatibility.** The client decoder rejects unknown fields, so adding fields
to inventory would break older brokers. A new route avoids that in both
directions. Older brokers never call it, and an older worker answers a new
broker with 404 `invalid`, which the client reports as `ErrUnsupported`. So
does any backend that does not implement the route, including the native
macOS worker today. The broker then treats health as unknown and keeps using
`draining`. Admission values and reason codes are closed sets that clients
validate strictly, so adding one needs a new route or protocol version. Worker and
broker can be upgraded in either order. Inventory, journal format and the
existing routes are unchanged.

## Phase 2: broker use (Chickadee Roost)

These items belong in the Roost repository. They are listed here so the
contract is reviewed with its consumer.

- Poll `/v1/health` alongside inventory and keep the last result per worker.
- Report `workers_admitting` next to `workers_online`. Count capacity on
  `stopped` workers separately from usable capacity, and count only ready
  VMs (no new boots) on `refusing` workers.
- Flag a worker whose admission is not `open`, whose journal is at 80% or more
  of `max_records`, or whose disk margin falls below one largest VM disk.
- Flag queues with demand and no ready or booting VM for longer than a
  configured interval, such as 15 minutes.
- Skip `stopped` workers when placing work. Place on a `refusing` worker only
  where it has a compatible ready VM, since it cannot boot a new one. Either
  way the broker learns this before reserving, not through a failed `Reserve`.

## Automatic terminal history for keyless QEMU workers

With a compatible broker, opt in with `"terminal_archive": {"keep": []}`
in the worker configuration. Configuration and worker API stay at v1.
Inventory now contains a window of records. Require a broker that looks up
individual outstanding assignments by Status and fences missing reservations.
Before enabling, drain, confirm cleanup and back up the private state and
configuration. Include IDs of any terminal assignments still required in
inventory in `keep` (up to 64). This is especially important if reconciliation
is blocked. Missing pins fail startup. Keep unresolved broker history intact.
Standalone and Landlock modes are excluded.

At 960 records the worker moves the oldest eligible terminal records into
a private, digest-linked segment, targeting 480 active records. It retains
pinned records, nonterminal executions and the most recent ten minutes.
At capacity it stops admission and retries after the guard. Each segment
is synced before replacing the active state. An orphan file after interruption
is ignored. Status and replay protection cover both active and archived records.
Archiving makes no assertion about external registration cleanup.

The first split commits local journal v3. Keep the entire directory together.
Missing or corrupt linked segments prevent startup. Monitor disk space and
memory as retained history grows. No segment expiry is implemented.
Before conversion, rollback requires the original unchanged state. After
conversion recover forward with a v3-capable worker, same identity and archive
enabled. Never restore a stale snapshot, run an older binary or use the v1
offline receipt against a partial inventory. Verify authenticated health,
READY profiles and normal job completion on one host before upgrading another.

## Phase 3 — offline keyless QEMU rotation (#29)

Rotate before the journal fills. This is an operator command, never a remote
worker endpoint. The worker API and configuration stay at version 1. Standalone
GitHub, Landlock and native workers need separate registration and cleanup
procedures. Do not use this operation for those modes.

1. Drain the worker. Stop placement and wait for all in-flight operations,
   confirmed QEMU exits, disk cleanup, terminal records and broker registration
   reconciliation. Keep the old generation fenced from new work. Resolve any
   unbound intent or uncertain registration first. Stop the worker service
   and verify the runtime directory is empty. Keep other workers serving.
2. From a trusted broker snapshot, produce a private version 1 receipt listing
   every completed assignment and VM pair for this exact identity. Refuse
   outstanding or uncertain work and wait past the late-registration guard
   (at least ten minutes after completion). The receipt is trusted operator
   input. Do not source it from the worker journal itself, a job or an API client.

   ```json
   {"version":1,"identity":{"worker_id":"worker","broker_id":"broker","generation":1},
    "completed":[{"assignment_id":"assignment","vm_id":"0123456789abcdef"}]}
   ```

3. Install the rotation-capable binary. Use the current configuration and
   service account to run
   `chickadee-worker -config /path/to/config.json -rotate-journal < receipt.json`.
   The command locks the journal and checks exact membership, identity, VM IDs,
   terminal timestamps, the ten-minute guard and local cleanup. It removes
   only matching terminal diagnostics and syncs the log directory before
   atomically committing an empty version 2 journal with generation advanced
   by one. Unrelated logs stay protected. Back up needed diagnostics privately
   before rotation. An interruption before commit may leave fewer diagnostics.
4. On any ambiguous error, keep admission stopped and inspect the durable
   generation. Retry only against the unchanged old journal. Never roll back
   a committed fence. Older binaries reject journal v2. A host without a
   local ownership claim needs a separate offline migration to fresh owned
   state before rotation.
5. Advance the worker configuration to the committed generation, start the
   worker, and verify authenticated inventory, old-generation rejection and
   READY capacity. Update the matching broker identity and restart the single
   broker under the deployment runbook. Never run parallel listeners. Check
   that the broker sees the new generation and that admission is open.

## Operator guidance

- Keep `state_dir` on storage that unrelated jobs do not fill, or give it its
  own volume or quota. The reservation is only as reliable as the filesystem
  it measures.
- Watch the worker log for `Worker stopped admission` (latched, needs a
  restart once resolved), `VM boot deferred` (low disk, recovers on its own)
  and `Reservation refused; worker journal full`.
- Never edit the journal by hand. Removing terminal records weakens the replay
  fence and leaves their diagnostics unprunable (#29).
