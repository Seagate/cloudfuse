# Tiered Storage Design

> **Beta:** Tiered storage is available for testing but is not yet generally supported.

## Summary

`tiered_storage` extends local capacity by moving older files to cloud storage as local space fills. Local files are authoritative; open copies of cloud-owned files are temporary. The cloud location is not a complete copy or backup of the data.

The namespace belongs to one local storage path and the cloud location mounted with it. Accessing the same dataset through another mount or directly in cloud storage is not supported.

## Contents

- [Design principles](#design-principles)
- [Model and ownership](#model-and-ownership)
- [Capacity and eviction](#capacity-and-eviction)
- [Consistency and recovery](#consistency-and-recovery)
- [Operation semantics](#operation-semantics)
- [Appendix](#appendix)

## Design principles

- A file's location identifies its owner: `local/` is authoritative local data; `cache/` holds temporary copies of cloud-owned files.
- The component stores no ownership metadata or recovery journal. It derives state from the local and cloud copies.
- Local data takes precedence when a cloud object with the same name is stale or out of date.
- Keep local-owned data accessible when cloud storage is unavailable; operations that need cloud state may fail until it is reachable.

## Model and ownership

The tiered root contains two directories:

| Location | Purpose |
| --- | --- |
| `local/` | Authoritative local files and directories |
| `cache/` | Temporary copies of open cloud-owned files |

Each file's location determines ownership:

```mermaid
stateDiagram-v2
    state "local/" as Local
    state "cache/<br>(cloud-owned)" as Cache
    state "cloud only" as Cloud
    [*] --> Local: create
    Local --> Cloud: evict
    Cloud --> Local: overwrite
    Cloud --> Cache: open
    Cache --> Cloud: close
    Cache --> Local: modify
```

- New files are created in `local/`.
- When local usage exceeds the configured threshold, Cloudfuse moves the least recently used files to the cloud in the background (eviction).
- Opening an evicted file downloads it into `cache/`.
- Changing a cached copy moves it to `local/` and removes the cloud copy (promotion).
- Temporary files are deleted once they are closed.

## Capacity and eviction

Eviction runs only in the background. When usage exceeds `high-threshold`, closed local files that have not been touched for at least `min-age-sec` are uploaded to the cloud and removed locally until usage falls below `low-threshold`.

Thresholds are percentages of `max-size-mb`, but `max-size-mb` is not a hard limit. Writes and downloads can exceed it. The only hard limit is the local filesystem itself; a full disk returns `ENOSPC`.

## Consistency and recovery

The bucket or container is not a complete view of the data. Tiered storage does not back up local files or protect them from local disk loss. Directories are shared between the local and cloud namespaces; local entries take precedence when names conflict. Some failed cleanup can leave stale cloud objects masked by authoritative local data.

At startup, Cloudfuse clears `cache/` and scans all files in `local/` into the least-recently-used queue, by modification time.

There is no journal. After an interruption, ownership is reconstructed from the local and cloud copies:

| Interruption | State after restart |
| --- | --- |
| Download stops while writing to `cache/` | `cache/` is cleared; the cloud copy remains authoritative. |
| Promotion moves a file to `local/` before deleting its cloud copy | The local copy is authoritative; a stale cloud copy may remain masked. |
| Eviction uploads a file before removing it from `local/` | The local copy remains authoritative; eviction can be retried. |
| Cloud deletion completes before local deletion | The local copy remains visible and authoritative; deletion can be retried. |
| File or directory rename is interrupted during cloud changes | Local names remain authoritative, but stale or partially renamed cloud objects may remain. |

## Operation semantics

### File operations

- The first write or truncate of a cache copy promotes it to `local/` before the write is acknowledged.
- Closing a file deletes its copy in `cache/`, or if in `local/`, puts it on the end of the eviction queue.
- Delete checks and acts on cloud objects before deleting local files.
- Read and directory listings do not wait for eviction or take file locks.
- Chmod and chown are ignored; files use the mount's default mode.
- Symlinks are local-only and are never uploaded or followed by Cloudfuse's local operations.

### File rename behavior

The table describes the source's local copy and whether a local destination already exists. Cloud destination cleanup after a successful operation is best-effort.

| Source copy | Local destination exists | Local action | Cloud action | If a required cloud action fails |
|---|---|---|---|---|
| `local/` | Either | Rename source to `local/` | Delete cloud source if present; try to delete cloud destination | Return an error and attempt to restore the local source. A replaced local destination may not be restored. |
| `cache/` | Yes | Move source to `local/` (promotion) | Delete cloud source if present; try to delete cloud destination | Return an error and attempt to restore the cache source. A replaced local destination may not be restored. |
| `cache/` | No | Rename source to `cache/` | Rename cloud source to destination | Return an error and attempt to restore the cache source. |
| No local copy (cloud-owned) | Either | No local source move | Rename cloud source to destination | Return an error; there is no local source move to restore. |

Deleting a cloud source is required when the file is becoming local-owned. Failure causes the rename to fail. Removing a stale cloud destination is best-effort: failure is logged, while the local destination remains authoritative. After success, a replaced destination copy in the other local tree is removed; cleanup failures are logged.

### Directory operations

Directories have no separate ownership state. A directory exists if it appears in `local/` or in the cloud.

Creating a directory only adds the directory locally. Delete removes cloud and local copies. Directory listings merge contents across local and cloud. A directory is empty only when it has no entries in either location. When the attribute cache doesn't have a complete listing for a directory, and listing the cloud contents fails, an error is returned.

#### Renaming directories

Directory renames rely on filesystem path locking to block operations on the directory's contents. On Windows, renaming a directory may fail while files beneath it are open.

Cloud storage does not provide atomic directory renames. Each evicted file is renamed independently, so a failure can leave cloud objects split between the old and new names. The local namespace remains authoritative, but the component cannot roll back every completed cloud rename.

## Appendix

### Concurrency and platform assumptions

- Per-file locks serialize operations that mutate a file, including open, release, promotion, deletion, rename, and eviction. Operations that lock two files acquire the locks in lexical path order.
- Directory rename relies on the filesystem layer to serialize operations beneath the renamed path. The component depends on that behavior to keep file handles and in-memory state aligned with filesystem paths.
- On Windows, locally stored files that remain open can prevent their containing directory from being renamed.

### Deferred work

- Offline directory listings fail rather than return incomplete results that could hide evicted files.
- `max-size-mb` is not a hard local-space limit.
