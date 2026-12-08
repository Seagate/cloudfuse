# Cloudfuse - An S3 and Azure Storage FUSE driver

[![License][license-badge]][license-url]
[![Release][release-badge]][release-url]
[![GitHub Releases Stats of cloudfuse][stats-badge]][stats-url]
[![Go Report Card][go-report-badge]][go-report-url]
[![OpenSSF Best Practices][best-practice-badge]][best-practice-url]
[![OpenSSF Scorecard][openssf-badge]][openssf-url]

[license-badge]: https://img.shields.io/github/license/Seagate/cloudfuse
[license-url]: https://github.com/Seagate/cloudfuse/blob/main/LICENSE
[release-badge]: https://img.shields.io/github/release/Seagate/cloudfuse.svg
[release-url]: https://github.com/Seagate/cloudfuse/releases/latest
[stats-badge]: https://img.shields.io/github/downloads/Seagate/cloudfuse/total.svg?logo=github
[stats-url]: https://somsubhra.github.io/github-release-stats/?username=Seagate&repository=cloudfuse
[go-report-badge]: https://goreportcard.com/badge/github.com/Seagate/cloudfuse
[go-report-url]: https://goreportcard.com/report/github.com/Seagate/cloudfuse
[best-practice-badge]: https://www.bestpractices.dev/projects/12540/badge
[best-practice-url]: https://www.bestpractices.dev/projects/12540
[openssf-badge]: https://img.shields.io/ossf-scorecard/github.com/Seagate/cloudfuse?label=openssf%20scorecard
[openssf-url]: https://scorecard.dev/viewer/?uri=github.com/Seagate/cloudfuse

Cloudfuse provides the ability to mount a cloud bucket in your local filesystem on Linux and Windows.
With Cloudfuse you can easily read and write to the cloud, and connect programs on your computer to the cloud even if they're not cloud-aware.
Cloudfuse can run in two modes: caching, where the cloud is the source of truth and local disk holds a temporary copy for speed, or tiered storage (Beta), where local disk is the primary copy and the cloud is overflow for data that no longer fits locally.
Cloudfuse is a fork of [blobfuse2](https://github.com/Azure/azure-storage-fuse), and adds S3 support and Windows support.
Cloudfuse supports clouds with an S3 or Azure interface.

## Table of Contents

- [Installation](#installation)
  - [Windows](#windows)
  - [Linux](#linux)
  - [From Archive](#from-archive)
  - [From Source](#from-source)
- [Basic Use](#basic-use)
- [Health Monitor](#health-monitor)
- [Offline Access (New)](#offline-access-new)
- [Tiered Storage (Beta)](#tiered-storage-beta)
- [Command Line Interface](#command-line-interface)
- [Limitations](#limitations)
- [License](#license)
- [Support](#support)
- [Contributing](#contributing)

## Installation

### Windows

Download and run the .exe installer from our latest release [here](https://github.com/Seagate/cloudfuse/releases). Uncheck the "Launch Cloudfuse" upon finishing the installation. Run the CLI after the install completes.

### Linux

> Note: Packages from our APT/DNF repositories are built for FUSE 3 only. If your system only supports FUSE 2, install Cloudfuse manually from GitHub Releases.

#### FUSE Compatibility

- FUSE 3:
  - Ubuntu 20.04 and newer
  - Debian 11 (Bullseye) and newer
  - RHEL 8 and newer
- FUSE 2:
  - Ubuntu 18.04 or older
  - Debian 10 (Buster) or older
  - RHEL 7 or older

#### Debian /Ubuntu

##### Using Release on GitHub

Download the .deb file from our latest release [here](https://github.com/Seagate/cloudfuse/releases) and run the following command in your terminal:

`sudo apt-get install ./cloudfuse*.deb`

##### Using APT Repository

1. **Add the GPG key for the repository:**

   ```bash
   sudo apt-get update
   sudo apt-get install -y curl gpg
   curl -fsSL https://seagate.github.io/cloudfuse/public.key | sudo gpg --dearmor -o /usr/share/keyrings/cloudfuse-archive-keyring.gpg
   ```

2. **Add the repository to your APT sources:**

   ```bash
   echo "deb [signed-by=/usr/share/keyrings/cloudfuse-archive-keyring.gpg] https://seagate.github.io/cloudfuse stable main" | sudo tee /etc/apt/sources.list.d/cloudfuse.list > /dev/null
   ```

3. **Install `cloudfuse`:**

   ```bash
   sudo apt-get update
   sudo apt-get install cloudfuse
   ```

> Note: The Cloudfuse APT repository provides only the FUSE 3 build.

#### Fedora / RHEL

##### Using Release on GitHub

Download the .rpm file from our latest release [here](https://github.com/Seagate/cloudfuse/releases) and run the following command in your terminal:

`sudo rpm -i ./cloudfuse*.rpm`

##### Using YUM/DNF Repository

1. **Add the `cloudfuse` repository:**

   ```bash
   sudo tee /etc/yum.repos.d/cloudfuse.repo <<EOF
   [cloudfuse]
   name=cloudfuse Repository
   baseurl=https://seagate.github.io/cloudfuse/rpm-repo/
   enabled=1
   gpgcheck=1
   gpgkey=https://seagate.github.io/cloudfuse/public.key
   EOF
   ```

2. **Install `cloudfuse`:**

   ```bash
   sudo dnf install cloudfuse
   ```

> Note: The Cloudfuse DNF repository provides only the FUSE 3 build.

#### Enable Running With Systemd

To enable Cloudfuse to run using systemd, see [Setup for systemd instructions](setup/readme.md)

### From Archive

Download the archive for your platform and architecture from the latest release [here](https://github.com/Seagate/cloudfuse/releases).
On Windows, you will need to install WinFsp to use Cloudfuse. See [this](https://winfsp.dev/rel/) to install WinFSP.

### From Source

Please refer to the [Installation from source](https://github.com/Seagate/cloudfuse/wiki/Installation-From-Source) to
manually install Cloudfuse.

## Basic Use

## Basic Use

The following describes how to use the Cloudfuse CLI.

1. Create a basic configuration file (TUI):
   If you would like an easy way to get started with cloudfuse, run the following to launch a TUI to configure cloudfuse. The TUI does not currently support tiering. If you prefer to configure manually, checkout how to write a config file: <https://github.com/Seagate/cloudfuse/wiki/Config-File>

   ```bash
   cloudfuse config
   ```

   The interactive TUI prompts for:
   - Cloud type (S3 / Azure)
   - Bucket / container name
   - Credentials
   - Caching or streaming mode

   It writes an encrypted config file (default: ./config.aes) and asks you for a passphrase. Keep this passphrase safe.

2. Mount using an encrypted (TUI) config:
   You must provide the same passphrase you used when creating the config, either:
   - Passphrase flag:

     ```bash
     cloudfuse mount <mount-path> --config-file /path/to/config.aes --passphrase "your-passphrase"
     ```

   - Environment variable (preferred for scripts/systemd):

     ```bash
     export CLOUDFUSE_SECURE_CONFIG_PASSPHRASE="your-passphrase"
     cloudfuse mount <mount-path> --config-file /path/to/config.aes
     ```

3. Prepare a mount point:
   - Linux: directory must already exist.

     ```bash
     mkdir -p /mnt/mybucket
     ```

   - Windows: the mount directory must NOT already exist; it will be created.

4. Mount examples:
   Encrypted (env variable):

   ```bash
   export CLOUDFUSE_SECURE_CONFIG_PASSPHRASE="your-passphrase"
   cloudfuse mount /mnt/mybucket --config-file /path/to/config.aes
   ```

   Encrypted (flag):

   ```bash
   cloudfuse mount /mnt/mybucket --config-file /path/to/config.aes --passphrase "your-passphrase"
   ```

   Unencrypted:

   ```bash
   cloudfuse mount /mnt/mybucket --config-file /path/to/config.yaml
   ```

   Common flags:
   - --foreground (stay in foreground)
   - --read-only (prevent writes)
   - --lazy-write (defer writes until handle close)

5. Verify:

   ```bash
   cloudfuse mount list
   ```

   Or list files:

   ```bash
   ls /mnt/mybucket
   ```

6. Unmount:

   ```bash
   cloudfuse unmount /mnt/mybucket
   ```

   If busy:

   ```bash
   cloudfuse unmount --lazy /mnt/mybucket
   ```

Notes:

- Losing the passphrase makes the encrypted config unusable.
- Prefer CLOUDFUSE_SECURE_CONFIG_PASSPHRASE over putting the passphrase directly in scripts.
- Windows persistent remount requires service commands (see later section).

## Command Line Interface

The general format of the Cloudfuse Linux commands is:

`cloudfuse [command] [arguments] --[flag-name]=[flag-value]`

Available commands:

- `help [command]` - Displays general help, or help for the specified command
- `config` - Displays a TUI to easily configure cloudfuse
- `mount` - Mounts a cloud storage container as a filesystem
  Example: `cloudfuse mount <mount path> --config-file=<config file>`
  Supported container types:
  - [S3 Bucket Storage](https://aws.amazon.com/s3/)
  - [Azure Blob Storage](https://docs.microsoft.com/en-us/azure/storage/blobs/storage-blobs-introduction)
  - [Azure Datalake Storage Gen2](https://docs.microsoft.com/en-us/azure/storage/blobs/data-lake-storage-introduction)
- `mount all` - Mounts all the containers in an S3 Account or Azure account supported by mount
  Example: `cloudfuse mount all <mount path> --config-file=<config file>`
  On Windows, mounted containers will be remounted on login after a restart.
- `mount list` - Lists all Cloudfuse filesystems
  Example: `cloudfuse mount list`
- `unmount` - Unmounts the Cloudfuse filesystem
  Add `--lazy` (or `-z`) flag to use lazy unmount (prevents busy errors).
  Example: `cloudfuse unmount --lazy <mount path>`
  On Windows, unmounting a container also stops it from being automatically remounted at login.
- `unmount all` - Unmounts all Cloudfuse filesystems
  Add `--lazy` (or `-z`) flag to use lazy unmount (prevents busy errors) - Linux only.
  Example: `cloudfuse unmount all --lazy`

### Remount on Startup (Windows Only)

- `cloudfuse service install` - Installs the startup process for Cloudfuse which remounts containers on login after a restart.
- `cloudfuse service uninstall` - Uninstalls the startup process for Cloudfuse and prevents containers from being remounted on login.

### Secure Options

To use security options the general format for cloudfuse commands is:

`cloudfuse [command] [arguments] --[flag-name]=[flag-value]`

- `secure decrypt` - Decrypts a config file
- `secure encrypt` - Encrypts a config file
- `secure get` - Gets value of a config parameter from an encrypted config file
- `secure set` - Updates value of a config parameter

### Find help from your command prompt

To see a list of commands, type `cloudfuse -h`.
To learn about a specific command, just include the name of the command (For example: `cloudfuse mount -h`).

### Verifying Authenticity

Cloudfuse releases are signed keylessly using Cosign. To verify that the checksum file is genuine, use the following command where {tag} is the version of cloudfuse.

```bash
cosign verify-blob ./checksums_sha256.txt --bundle ./checksums_sha256.txt.bundle --certificate-identity https://github.com/Seagate/cloudfuse/.github/workflows/publish-release.yml@refs/tags/{tag} --certificate-oidc-is
suer https://token.actions.githubusercontent.com
```

This command should then print out "Verified OK" is the checksum file is valid. You can then use these checksums to verify that the cloudfuse version downloaded matches the expected checksum.

### Health Monitor

Cloudfuse also supports a health monitor.
The health monitor allows customers to gain more insight into how their Cloudfuse instance is behaving with the rest of their machine.
Visit [here](https://github.com/Seagate/cloudfuse/wiki/Health-Monitor) to set it up.

## Offline Access (New)

Cloudfuse now supports offline access through the `file_cache` component. When cloud storage is unreachable, reads and writes continue against the local cache and are flushed to cloud storage once connectivity is restored. The feature is **enabled by default** and can be disabled via the `block-offline-access` flag.

> **Note:** Cloudfuse uses eventual consistency with last-writer-wins semantics. Offline access can extend the consistency window indefinitely and **increases the risk of data conflicts in multi-client setups!** See [component/file_cache/OfflineAccess.md](component/file_cache/OfflineAccess.md) for full details and configuration guidance.

## Tiered Storage (Beta)

> **Beta:** Tiered storage is available for testing but is not yet generally supported.

Use `tiered_storage` for on-prem-first configurations, when you want cloud storage to expand existing local storage. To minimize cloud storage costs, `tiered_storage` keeps only one copy of each file: files stay on local disk until local storage fills up, and then the least recently used files are moved to the cloud.

> **Note:** With `tiered_storage`, your bucket does **not** hold a complete copy of your data. New and recently used files stay only on local disk, and they move to the cloud only when local storage fills up. If you browse the bucket directly or mount it from another machine, you will see only the files that have overflowed, and your newest data will be missing. Don't use `tiered_storage` for remote access, sharing between machines, or backup.

See [sampleTieredStorageConfigS3.yaml](sample_configs/sampleTieredStorageConfigS3.yaml) and [baseConfig.yaml](setup/baseConfig.yaml) for configuration, and [DESIGN.md](component/tiered_storage/DESIGN.md) for details.

### How Tiered Storage Works

The `tiered_storage` `path` is a directory that only Cloudfuse uses. Local data is organized into two directories:

| Location | Contents |
|---|---|
| `<path>/local` | Local-only. This is the only copy of each file. |
| `<path>/cache` | Working copies of cloud files currently in use. Cleared at every mount. |

- New files are created in `local`.
- When storage utilization rises above `high-threshold` percent of `max-size-mb`, Cloudfuse uploads the least recently used files to the cloud and deletes their local copies, until usage is below `low-threshold` percent.
- Opening an uploaded file downloads a temporary copy into `cache`. The copy is deleted when the file is closed.
- Cloudfuse will fail to start if `path` contains anything other than `local` and `cache`.
- `max-size-mb` is not a hard limit. Eviction runs in the background, so usage can exceed it briefly. If the disk itself fills up, writes fail with a "no space" error. `max-size-mb` defaults to 80% of free disk space.

### Migrating Existing Local Storage to Tiered Storage

To add cloud capacity to existing local storage, move the existing data into `<path>/local`, then mount Cloudfuse where the data used to be. This allows applications to keep using the same storage location, and Cloudfuse moves older files to the cloud as local storage fills up.
See the [Windows example](#windows-example) below.

Tips:

- **Use a dedicated container or prefix** for each tiered mount. If a local file has the same name as an existing cloud object, it will overwrite the cloud object when it is uploaded.
- **Put `path` on the same volume as the existing data**, so that moving data into it is a fast rename instead of a copy.
- **`path` can be the root of a drive or filesystem.** Move everything else at that root into `<path>/local` first.
- **Stop applications before migrating and mounting**

#### Windows Example

To expand drive `D:`:

1. Stop all applications that use `D:`.
2. In Disk Management, change the drive letter of the existing volume from `D:` to `E:`.
3. Create the folder `E:\local`, and move everything else in `E:\` into it. If hidden files are visible, leave the system folders where they are.
4. In your configuration file, set:

   ```yaml
   tiered_storage:
     path: E:\
   ```

5. Mount Cloudfuse as `D:`:

   ```bash
   cloudfuse mount D: --config-file=<configuration file> --enable-remount-system
   ```

6. Check that your files appear in `D:`, then start your applications.

#### Linux Example - Dedicated Disk

To expand a dedicated filesystem mounted at `/mnt/myDrive`:

1. Stop all applications accessing `/mnt/myDrive`.
2. Permanently change the filesystem's mount location. For example:
  ```bash
  sudo umount /mnt/myDrive # unmount
  sudo mkdir /mnt/myPhysicalDrive # create the new mount path
  sudo cp /etc/fstab ~/fstab_backup # back up fstab just in case
  sudoedit /etc/fstab # *manual edit:* find the mount entry and change /mnt/myDrive to /mnt/myPhysicalDrive
  sudo findmnt --verify # check fstab for errors before continuing (*correct any errors before continuing!*)
  sudo systemctl daemon-reload # load fstab's new contents into memory (on systemd systems)
  sudo mount /mnt/myPhysicalDrive # mount at the new location
  findmnt --mountpoint /mnt/myPhysicalDrive # verify mount
  ```
3. Move existing data into `local`:
  ```bash
  cd /mnt/myPhysicalDrive
  sudo mkdir local
  sudo find . -mindepth 1 -maxdepth 1 ! -name local ! -name lost+found -exec mv -t local {} +
  ```
4. Set `tiered_storage` `path` to `/mnt/myPhysicalDisk`, and mount Cloudfuse at `/mnt/myDisk`:
  ```yaml
  tiered_storage:
    path: /mnt/myPhysicalDisk
  ```
  ```bash
  cloudfuse mount /mnt/myDrive --config-file=<config_file_path> --enable-remount-system --remount-system-user <mount_owner>
  ```
5. Check that your files appear in `/mnt/myDrive`, then start your applications.

#### Linux Example - Normal Directory

To expand the capacity of a regular directory with path `/data`:

1. Stop all applications accessing `/data`.
2. Choose a path for `tiered_storage` `path` (e.g. `/data-tiered`). Create the path on the same drive as the existing data, and move the data into place with a simple rename:
  ```bash
  sudo mkdir /data-tiered
  sudo mv /data /data-tiered/local
  sudo mkdir /data
  ```
3. Set `tiered_storage` `path` to `/data-tiered`, and mount Cloudfuse at `/data`:
  ```yaml
  tiered_storage:
    path: /data-tiered
  ```
  ```bash
  cloudfuse mount /data --config-file=<config_file_path> --enable-remount-system --remount-system-user <mount_owner>
  ```
4. Check that your files appear in `/data`, then start your applications.

#### After Migrating

**Only access your data through the Cloudfuse mount.** Do not read, write, or clean up `path` directly. Cloudfuse uploads and deletes files in `local` during eviction, and deletes everything in `cache` at every mount, so other programs that use `path` directly can lose data or find files missing. If possible, exclude `path` from antivirus scans and search indexing, because programs that keep files open there can delay eviction.

To stop using tiered storage, copy your data out through the mount to a location with enough space for all of it. Reading through the mount downloads evicted files from the cloud.

## Limitations

### NOTICE

- We have seen some customer issues around files getting corrupted when `streaming` is used in write mode.
  Kindly avoid using this feature for write while we investigate and resolve it.

### Un-Supported File system operations

- mkfifo : fifo creation is not supported by cloudfuse and this will result in
  "function not implemented" error
- chown : Change of ownership is not supported by Azure Storage hence Cloudfuse
  does not support this.
- Creation of device files or pipes is not supported by Cloudfuse.
- Cloudfuse does not support extended-attributes (x-attrs) operations
- Cloudfuse does not support lseek() operation on directory handles.
  No error is thrown but it will not work as expected.

### Un-Supported Scenarios

- Cloudfuse does not support overlapping mount paths. While running multiple
  instances of Cloudfuse make sure each instance has a unique and
  non-overlapping mount point.
- Cloudfuse does not support co-existence with NFS on same mount path. Behavior
  in this case is undefined.
- For Azure block blob accounts, where data is uploaded through other means,
  Cloudfuse expects special directory marker files to exist in container. In
  absence of this few file operations might not work. For e.g. if you have a
  blob 'A/B/c.txt' then special marker files shall exists for 'A' and 'A/B',
  otherwise opening of 'A/B/c.txt' will fail. Once a 'ls' operation is done on
  these directories 'A' and 'A/B' you will be able to open 'A/B/c.txt' as well.
  Possible workaround to resolve this from your container is to either

  create the directory marker files manually through portal or run 'mkdir'
  command for 'A' and 'A/B' from cloudfuse. Refer
  [here](https://github.com/Azure/azure-storage-fuse/issues/866) for details on
  this.

### Other Limitations

- In case of Azure BlockBlob accounts, ACLs are not supported by Azure Storage
  so Cloudfuse will by default return success for 'chmod' operation. However it
  will work fine for Gen2 (DataLake) accounts. ACLs are not currently supported
  for S3 accounts.
- When Cloudfuse is mounted on a docker container, SYS_ADMIN privileges are required
  for it to interact with the fuse driver. If container is created without the
  privilege, mount will fail. Sample command to spawn a docker container is

  `docker run -it --rm --cap-add=SYS_ADMIN --device=/dev/fuse --security-opt
apparmor:unconfined <environment variables> <docker image>`

## License

The Cloudfuse project is licensed under MIT.

### Third-Party Notices

See [notices](./NOTICE) for third party license notices.

WinFSP is licensed under the GPLv3 license with a special exception for Free/Libre and Open Source Software,
which is available [here](https://github.com/winfsp/winfsp/blob/master/License.txt).

### Attribution

WinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos - [link](https://github.com/winfsp/winfsp)

## Support

### Contact Us

We welcome your questions and feedback!
Email us: [cloudfuse@seagate.com](mailto:cloudfuse@seagate.com).

### Frequently Asked Questions

A list of FAQs can be found [here](https://github.com/Seagate/cloudfuse/wiki/Frequently-Asked-Questions).

### Report Issues and Request Features

Please submit [issues and requests here](https://github.com/Seagate/cloudfuse/issues).

## Contributing

This project welcomes contributions and suggestions.

This project is governed by the [code of conduct](CODE_OF_CONDUCT.md).
You are expected to follow this as you contribute to the project.
Please report all unacceptable behavior to [opensource@seagate.com](mailto:opensource@seagate.com)
