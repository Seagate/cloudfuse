# Tiered Storage (Beta)

> **Beta:** Tiered storage is available for testing but is not yet generally supported.

Use `tiered_storage` when you want cloud storage to extend local capacity. New files are created locally. As local storage fills, Cloudfuse moves older files to the cloud. Opening an evicted file downloads a temporary local copy; changing it moves it back to local storage.

> **Important:** The bucket or container is not a complete copy of your data. New and recently used files may exist only on local storage. Do not use tiered storage for backup, remote access, or sharing data between machines.

For configuration options, see [baseConfig.yaml](../../setup/baseConfig.yaml) and the [S3 sample](../../sample_configs/sampleTieredStorageConfigS3.yaml). For implementation details, see [DESIGN.md](DESIGN.md).

## How It Works

The configured `tiered_storage.path` is reserved for Cloudfuse. It contains two directories:

| Location | Purpose |
|---|---|
| `<path>/local` | Local files and directories. |
| `<path>/cache` | Temporary copies of cloud files that are in use. This directory is cleared at each mount. |

- New files are created in `local`.
- When usage rises above `high-threshold` percent of `max-size-mb`, Cloudfuse uploads the least recently used eligible files and removes their local copies. Eviction continues until usage falls below `low-threshold` percent.
- Opening an evicted file downloads a temporary copy into `cache`. Cloudfuse removes that copy when the file is closed.
- `path` must contain only the `local` and `cache` directories; otherwise, Cloudfuse will not start.
- `max-size-mb` is not a hard limit. Eviction runs in the background, so usage can exceed it. If the filesystem itself runs out of space, writes fail with a "no space" error. By default, `max-size-mb` is 80% of the available disk space.

## Migrating Existing Local Storage

To extend existing local storage, move its data into `<path>/local`, then mount Cloudfuse at the original location. Applications can continue to use that mount while Cloudfuse moves older files to the cloud as local space fills.

Before migrating:

- Stop applications that use the data.
- Use a dedicated container or prefix for each tiered mount. A local file can overwrite a cloud object with the same name when it is uploaded.
- Put `path` on the same volume as the existing data so the move can be a rename instead of a copy.
- `path` can be the root of a drive or filesystem. Move the other data at that root into `<path>/local` first.

### Windows Example

To expand drive `D:`:

1. Stop all applications that use `D:`.
2. In Disk Management, change the existing volume's drive letter from `D:` to `E:`.
3. Create `E:\local` and move the data from `E:\` into it. If hidden files are visible, leave the system folders where they are.
4. Set the following in your configuration file:

   ```yaml
   tiered_storage:
     path: E:\
   ```

5. Mount Cloudfuse as `D:`:

   ```bash
   cloudfuse mount D: --config-file=<configuration file> --enable-remount-system
   ```

6. Check that your files appear in `D:`, then start your applications.

### Linux Example: Dedicated Disk

To expand a dedicated filesystem mounted at `/mnt/myDrive`:

1. Stop all applications that access `/mnt/myDrive`.
2. Change the filesystem's mount location. For example:

   ```bash
   sudo umount /mnt/myDrive
   sudo mkdir /mnt/myPhysicalDrive
   sudo cp /etc/fstab ~/fstab_backup
   sudoedit /etc/fstab
   sudo findmnt --verify
   sudo systemctl daemon-reload
   sudo mount /mnt/myPhysicalDrive
   findmnt --mountpoint /mnt/myPhysicalDrive
   ```

   In `/etc/fstab`, update the mount entry from `/mnt/myDrive` to `/mnt/myPhysicalDrive`. Verify the file before mounting.

3. Move the existing data into `local`:

   ```bash
   cd /mnt/myPhysicalDrive
   sudo mkdir local
   sudo find . -mindepth 1 -maxdepth 1 ! -name local ! -name lost+found -exec mv -t local {} +
   ```

4. Set the tiered storage path and mount Cloudfuse:

   ```yaml
   tiered_storage:
     path: /mnt/myPhysicalDrive
   ```

   ```bash
   cloudfuse mount /mnt/myDrive --config-file=<config_file_path> --enable-remount-system --remount-system-user <mount_owner>
   ```

5. Check that your files appear in `/mnt/myDrive`, then start your applications.

### Linux Example: Regular Directory

To extend a regular directory at `/data`:

1. Stop all applications that access `/data`.
2. Choose a `tiered_storage.path`, such as `/data-tiered`, on the same filesystem as `/data`. Move the data into it:

   ```bash
   sudo mkdir /data-tiered
   sudo mv /data /data-tiered/local
   sudo mkdir /data
   ```

3. Set the tiered storage path and mount Cloudfuse at `/data`:

   ```yaml
   tiered_storage:
     path: /data-tiered
   ```

   ```bash
   cloudfuse mount /data --config-file=<config_file_path> --enable-remount-system --remount-system-user <mount_owner>
   ```

4. Check that your files appear in `/data`, then start your applications.

## After Migrating

Access your data only through the Cloudfuse mount. Do not read, write, or clean up `path` directly. Cloudfuse moves and removes files in `local` during eviction and clears `cache` at each mount. Other programs that use `path` directly may lose data or see files disappear. If possible, exclude `path` from antivirus scans and search indexing; programs that keep files open there can delay eviction.

To stop using tiered storage, copy your data through the Cloudfuse mount to a location with enough space for all of it. Reading through the mount downloads evicted files from the cloud.