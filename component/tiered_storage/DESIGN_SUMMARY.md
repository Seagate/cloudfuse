# Tiered Storage (Beta)

> **Beta:** Tiered storage is available for testing but is not yet generally supported.

Adds the `tiered_storage` component, which keeps data on local storage without backing it up to the cloud. When local usage gets high, the least recently used files are uploaded and deleted locally (evicted). Evicted files stay accessible: opening one downloads a temporary copy, which is discarded on close.

Full design: [DESIGN.md][design]. The "details" links below go to its sections.

## Principles

- **Simplicity over perfect correctness.** A small state machine; rare failures are logged, not recovered.
- **One authority per file, encoded in the on-disk layout.** No persisted metadata, so crash recovery needs none.
- A local file may mask a stale cloud object without a visible inconsistency. Deletes and renames return failure when cloud errors could expose that stale object.
- **Fail early.** Cheap checks run before any change, and the hardest-to-undo step (the cloud) runs last.

Non-goals: protecting local-owned data from local disk loss, and sharing a bucket between mounts. ([details][non-goals])

## Layout and ownership

```text
<tiered_root>/local/   authoritative local files
<tiered_root>/cache/   disposable copies of open cloud files
```

A file is in at most one tree, and its location alone decides which copy is authoritative.

```mermaid
stateDiagram-v2
    state "local/ (local-owned)" as Local
    state "cache/ (cloud-owned, open)" as Cache
    state "cloud only (closed)" as Cloud
    [*] --> Local: create
    Cloud --> Cache: open (download)
    Cloud --> Local: overwrite (e.g. O_TRUNC) (delete cloud)
    Cache --> Local: first write (rename, delete cloud)
    Cache --> Cloud: last close (delete copy)
    Local --> Cloud: eviction (upload, delete)
```

- Promotion renames the cached file and deletes the cloud object before the write is acknowledged. On cloud-delete failure, the local rename is reverted and the write fails. ([details][file-ops])
- Startup deletes `cache/` and loads `local/` into the LRU by mtime. ([startup][startup], [crash recovery][crash])
- In-memory state is per-file locks, the LRU, a size tracker, and per-handle cache-copy marks.

## Eviction and capacity

- Eviction runs only in the background: the LRU policy evicts from `high-threshold` down to `low-threshold`. Writes never wait for it. ([details][eviction])
- Closing a promoted file leaves it local-owned; it is evicted only by the background policy.
- There is no space reservation. `max-size-mb` only sets the thresholds; the hard limit is local free space, and `ENOSPC` is returned unchanged. ([details][capacity])

## Operations

- Delete, rename, and promotion check `CloudConnected()` after taking locks and before changing anything, so they fail fast when offline. ([details][connectivity])
- Deletes change local state only after the cloud delete succeeds (or returns `ENOENT`).
- `RenameFile` and `RenameDir` rename locally first, then in the cloud; cloud failures return an error and trigger a local revert. ([file][renamefile], [dir][renamedir])
- Permissions are not tracked: chmod and chown are ignored, and everything uses the default mode set at mount. ([details][permissions])
- Symlinks are local-only and never uploaded. ([details][dir-ops])

## Concurrency and platforms

- Per-file locks serialize open, release, promotion, delete, rename, and eviction. `RenameDir` relies on libfuse/WinFsp path locking for atomicity against operations beneath it. ([details][locking])
- On Windows, files are opened with `FILE_SHARE_DELETE`, so promotion and delete-while-open behave as on Linux with one code path. ([details][windows])

See also: [per-operation details][file-ops], [test plan][tests], [backlog][backlog].

[design]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md
[non-goals]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#assumptions-and-non-goals
[startup]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#startup
[crash]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#crash-recovery
[eviction]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#eviction
[capacity]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#capacity-accounting
[connectivity]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#cloud-connectivity-rule
[renamefile]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#renamefile
[renamedir]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#renamedir
[dir-ops]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#directory-operations
[permissions]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#permissions
[locking]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#locking
[windows]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#windows-semantics
[file-ops]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#file-operations
[tests]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#required-tests
[backlog]: https://github.com/Seagate/cloudfuse/blob/feature/tiered_storage/component/tiered_storage/DESIGN.md#backlog---do-not-implement
