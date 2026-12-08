# Tiered Storage (Beta)

> **Beta:** Tiered storage is available for testing but is not yet generally supported.

`tiered_storage` keeps data on local storage and uses cloud storage for overflow. It is intended for on-premises-first workflows, where applications use the local filesystem while Cloudfuse evicts older files to the cloud as local capacity fills.

Evicted files remain visible and accessible. Opening an evicted file downloads a temporary copy. Making changes promotes the file back to local storage.

> **Limit:** The namespace created by `tiered_storage` is tied to a specific local storage path (`tiered_storage.path`), and the cloud storage location it was mounted with. Accessing the same dataset by other means is not supported.

## How it works

The tiered root is configured with `tiered_storage.path`. It contains two directories:

| Location | Purpose |
|---|---|
| `local/` | Authoritative local files and directories |
| `cache/` | Temporary copies of open cloud-owned files |

Each file's location determines ownership:

```mermaid
stateDiagram-v2
    state "local/" as Local
    state "cache/<br>(cloud-owned)" as Cache
    state "cloud only" as Cloud
    [*] --> Local: create
    Cloud --> Cache: open
    Cache --> Cloud: close
    Cloud --> Local: overwrite
    Cache --> Local: modify
    Local --> Cloud: evict
```

- New files are created in `local/`.
- When local usage exceeds the configured threshold, Cloudfuse moves the least recently used files to the cloud in the background (eviction).
- Opening an evicted file downloads it into `cache/`.
- Changing a cached copy moves it to `local/` and removes the cloud copy (promotion).
- Temporary files are deleted once they are closed.

## Eviction and capacity

Eviction runs only in the background. When usage exceeds `high-threshold`, closed local files are uploaded to the cloud and removed locally until usage falls below `low-threshold`.

Thresholds are percentages of `max-size-mb`, but `max-size-mb` is not a hard limit. Writes and downloads can exceed it. The only hard limit is the local filesystem itself; a full disk returns `ENOSPC`.

## Local and cloud data

`tiered_storage` is designed to expand storage capacity while keeping cloud storage cost to a minimum. As a result, the bucket or container is not a complete view of the data. `tiered_storage` does not keep metadata tables or back up file data. `tiered_storage`:

- does not protect local data from disk loss.
- does apply deletes and renames carefully, ensuring a consistent local view before reporting success.
- prioritizes availability, so it may leave stale cloud data which is masked by updated local data.
- allows access to local files even if it can't reach the cloud, but operations that could expose stale cloud data fail.

Directories are shared between the local and cloud namespaces. If there is a conflict, local data takes precedence.

## Startup and recovery

At startup, Cloudfuse clears `cache/` and scans all files in `local/` into the least-recently-used queue, by modification time.

`tired_storage` does not store its state on shutdown or keep a journal. Operations interrupted by a crash are resolved from the local and cloud copies themselves:

- A partial download is removed and the cloud copy remains authoritative.
- A promoted file left in `local/` remains authoritative even if the cloud delete was interrupted.
- A file left in `local/` after eviction remains authoritative (eviction will be retried).
- A file renamed in `local/` remains authoritative despite some cloud operations being interrupted, possibly exposing a cloud file with the old name (in some special cases).
- A directory renamed in `local/` remains authoritative despite a failed or partial rename in cloud storage.

## Details

### File operations

- The first write or truncate of a cache copy promotes it to `local/` before the write is acknowledged.
- Closing a file deletes its copy in `cache/`, or if in `local/`, puts it on the end of the eviction queue.
- Delete checks and acts on cloud objects before deleting local files.
- Read and directory listings do not wait for eviction or take file locks.
- Chmod and chown are ignored; files use the mount's default mode.
- Symlinks are local-only and are never uploaded or followed by Cloudfuse's local operations.

### Directory operations

Directories have no separate ownership state. A directory exists if it appears in `local/` or in the cloud.

Creating a directory only adds the directory locally. Delete removes cloud and local copies. Directory listings merge contents across local and cloud. A directory is empty only when it has no entries in either location. When the attribute cache doesn't have a complete listing for a directory, and listing the cloud contents fails, an error is returned.

#### Renaming Directories

Directory renames rely on filesystem path locking which blocks operations on the directory's contents during a rename. On Windows, if locally-stored files inside a directory are open, renaming it may fail (cleanly).
To lower the risk of messy failures, the cloud connection is verified, and then directories are renamed locally to check for any local errors. The riskier, non-atomic cloud renames are attempted last, allowing a quick local revert on failure.

> **Renaming directories with large numbers of evicted files carries a big risk to data consistency.** Cloud storage does not provide atomic directory renames, so the risk of causing data inconsistency while renaming a directory grows with every additional evicted file inside. Evicted (cloud-owned) files are renamed independently of one another, so any interruptions or errors encountered in the process may leave the directory in a partially moved state in cloud storage, with some objects renamed, while others are left unchanged. `tiered_storage` takes some basic precautions to avoid predictable failures and reverts the rename locally after any unexpected cloud failure, but it does not engage in heroics to ensure local and cloud data stay consistent (e.g. it does not revert partial renames in cloud storage). Please be aware of this limitation. If you must rename a directory which might contain large numbers of evicted files, please back up important data beforehand.

### Configuration

Examples and options are documented in [README.md](../../README.md#tiered-storage-beta) and `setup/baseConfig.yaml`.

### Deferred work

* Mounting offline causes directory listings to fail. This prevents incomplete directory listings, which make evicted files "disappear," but it's also the biggest barrier to offline access. If users request it, a feature could be added to allow incomplete directory listings while offline.
* An option to treat `max-size-mb` as a hard limit is not currently available.