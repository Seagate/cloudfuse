# Cloudfuse performance testing

This directory contains the performance system used for two distinct purposes:

1. Publish a small, stable set of block-cache throughput numbers for Cloudfuse users.
2. Detect performance regressions across filesystem and cache code paths for maintainers.

The two result sets intentionally have different workloads, retention, and presentation.

## Status in Cloudfuse

This harness comes from upstream blobfuse2. Cloudfuse does not run it on a schedule: there is no benchmark GitHub Actions workflow, no dedicated runner pool, and no published dashboard. Run the suites manually on a dedicated Linux VM as described below, and compare results locally. The harness currently targets Azure Storage (`azstorage`) accounts.

## Run on a standalone benchmark VM

Use a dedicated VM, storage account, and container. Keep the VM and storage account in the same Azure region, stop other workloads, and do not run two benchmarks against the same account/container concurrently.

Confirm the host before running:

```bash
nproc
lscpu | grep -E 'Architecture|CPU\(s\)|Model name|NUMA'
curl -fsS -H Metadata:true \
	'http://169.254.169.254/metadata/instance/compute?api-version=2021-02-01' | \
	jq '{vmSize, location}'
df -h
test -c /dev/fuse
sudo -v
sudo -n true
```

The runner records Azure VM SKU and region from Instance Metadata Service; set `AZURE_VM_SIZE` and `AZURE_REGION` only when IMDS is unavailable for a manual run.

The runner drops the kernel page cache before every mount using non-interactive `sudo`, so `sudo -n true` must succeed for the entire run. File-cache shutdown clears its dedicated local cache; the runner waits for the Cloudfuse daemon PID file to disappear before remounting or touching that directory, preventing cleanup races between trials. File-cache regression tests should use a local SSD path with at least 200 GiB free. Public tests use block cache only and need little local scratch space, but their persistent Azure fixtures consume 640 GiB in the benchmark container.

The block-cache benchmark template does not set `max-fuse-threads` or any `block_cache` options. Cloudfuse therefore resolves its runtime defaults for block size, memory pool, prefetch, worker parallelism, prefetch-on-open, and FUSE background requests on each measured host. The template still fixes component selection, authentication mode, error logging, `ignore-open-flags=true`, and a 7,200-second attribute-cache timeout. The secret-redacted generated-config hash is a history boundary, so default-config results are not compared with the earlier explicitly tuned profile.

The public aggregate case is fixed at four FIO jobs and does not scale with VM CPU count. It is a representative comparison point, not a statement that four streams are required to saturate the network. Any future concurrency change must use new workload IDs and a new fixture version rather than mixing different application-concurrency contracts in one history series.

A cached `sudo -v` ticket may expire during fixture creation. Configure the dedicated benchmark user for the required non-interactive cache-drop operation according to your VM security policy; do not weaken sudo policy on a shared machine.

Install the pinned tools and build Cloudfuse:

```bash
sudo apt-get update
sudo apt-get install -y fuse3 libfuse3-dev gcc jq python3 bc libaio-dev \
	build-essential curl git iproute2
./tools/install_fio.sh
fio --version # must be fio-3.36
./build.sh
./cloudfuse --version
ulimit -n 65536
```

Set credentials without putting the key directly in shell history:

```bash
read -r -p 'Storage account: ' AZURE_STORAGE_ACCOUNT
read -r -s -p 'Storage key: ' AZURE_STORAGE_ACCESS_KEY; echo
read -r -p 'Dedicated benchmark container: ' BENCH_CONTAINER
export AZURE_STORAGE_ACCOUNT AZURE_STORAGE_ACCESS_KEY BENCH_CONTAINER

ACCOUNT_TYPE=premium # or standard
RUN_ID="manual-$(date -u +%Y%m%dT%H%M%SZ)"
COMMIT="$(git rev-parse HEAD)"
REF="$(git symbolic-ref --short -q HEAD || git rev-parse --short HEAD)"
SCRATCH_ROOT=/mnt/localssd/cloudfuse-benchmark # required dedicated cloudfuse-* path
MOUNT_DIR="/mnt/cloudfuse-benchmark-${RUN_ID}"
CACHE_DIR="${SCRATCH_ROOT}/cache"
RESULT_ROOT="${SCRATCH_ROOT}/results/${RUN_ID}"
CONFIG="${SCRATCH_ROOT}/block-cache.yaml"
sudo mkdir -p "$SCRATCH_ROOT"
sudo chown "$(id -u):$(id -g)" "$SCRATCH_ROOT"
mkdir -p "$CACHE_DIR" "$RESULT_ROOT"
```

The runner recursively clears `--cache-dir` between mounts. It rejects filesystem roots, shallow paths, paths without a dedicated `cloudfuse-` component, and paths overlapping the mount, output, repository, current working directory, binary, or config. Never reuse a directory containing unrelated data.

Generate the normal-mount block-cache configuration. Mount-wide direct I/O must remain absent:

```bash
./cloudfuse gen-test-config \
	--config-file=azure_block_benchmark.yaml \
	--container-name="$BENCH_CONTAINER" \
	--output-file="$CONFIG"
! grep -q 'direct-io:' "$CONFIG"
```

Before transferring data, append `--validate-only` to a runner command to check the binary, config, FIO jobs, network interface, and direct-I/O contract without mounting or performing Azure I/O. Use `--prepare-only` instead to create or validate persistent read fixtures without producing `summary.json`. A normal run automatically prepares missing fixtures, so both stages are optional.

If you invoke the public read FIO files directly instead of using `run_benchmark.py`, prepare their immutable files once in the same directory that will be passed to the read jobs:

```bash
FIXTURE_DIR="${MOUNT_DIR}/.cloudfuse-benchmark-fixtures/v4"
mkdir -p "$FIXTURE_DIR"

fio --directory="$FIXTURE_DIR" \
	perf_testing/config/benchmark/setup/public_single_read.fio
fio --directory="$FIXTURE_DIR" \
	perf_testing/config/benchmark/setup/public_multi_read.fio

test "$(stat -c %s "$FIXTURE_DIR/public-single-read.data")" -eq $((320 * 1024 * 1024 * 1024))
test "$(find "$FIXTURE_DIR" -maxdepth 1 -type f -name 'public-multi-read.*' | wc -l)" -eq 4
test -z "$(find "$FIXTURE_DIR" -maxdepth 1 -type f -name 'public-multi-read.*' \
	! -size $((80 * 1024 * 1024 * 1024))c -print -quit)"
```

After fixture creation completes, unmount Cloudfuse, clear kernel and local cache state, remount, and run the reads against that same directory:

```bash
./cloudfuse unmount "$MOUNT_DIR"
sudo -n sh -c 'sync; echo 3 > /proc/sys/vm/drop_caches'
find "${CACHE_DIR:?}" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
./cloudfuse mount "$MOUNT_DIR" --config-file="$CONFIG"

fio --directory="$FIXTURE_DIR" \
	perf_testing/config/benchmark/public/seq_read_single.fio
fio --directory="$FIXTURE_DIR" \
	perf_testing/config/benchmark/public/seq_read_multi.fio
```

The expected fixture names are `public-single-read.data` at 320 GiB and `public-multi-read.0` through `public-multi-read.3` at 80 GiB each. Do not remove `allow_file_create=0` from the read jobs and do not recreate fixtures inside the measured read command. The benchmark runner performs this preparation, validation, unmount, cache clearing, and remount sequence automatically.

Run a one-trial public smoke test first. Fixture creation is automatic; the first public run uploads 640 GiB of persistent read fixtures:

```bash
python3 perf_testing/scripts/run_benchmark.py \
	--binary ./cloudfuse --config "$CONFIG" --suite public \
	--mount-dir "$MOUNT_DIR" --cache-dir "$CACHE_DIR" \
	--output-dir "$RESULT_ROOT/smoke-public" \
	--run-id "$RUN_ID" --label manual --commit "$COMMIT" --ref "$REF" \
	--architecture X86 --account-type "$ACCOUNT_TYPE" --cache-mode block_cache \
	--trials 1
```

The runner deletes each transient write trial immediately after collecting its metrics. Budget approximately 960 GiB peak container usage for 640 GiB of persistent fixtures plus one 320 GiB write trial, excluding developer fixtures, deletion lag, or old fixture versions. `--keep-data` disables this cleanup and requires substantially more capacity.

If the smoke test succeeds, run the publishable five-trial public suite by omitting `--trials`:

```bash
python3 perf_testing/scripts/run_benchmark.py \
	--binary ./cloudfuse --config "$CONFIG" --suite public \
	--mount-dir "$MOUNT_DIR" --cache-dir "$CACHE_DIR" \
	--output-dir "$RESULT_ROOT/publish/public" \
	--run-id "$RUN_ID" --label manual --commit "$COMMIT" --ref "$REF" \
	--architecture X86 --account-type "$ACCOUNT_TYPE" --cache-mode block_cache
```

Run the developer regression suite with block cache in the same way:

```bash
python3 perf_testing/scripts/run_benchmark.py \
	--binary ./cloudfuse --config "$CONFIG" --suite regression \
	--mount-dir "$MOUNT_DIR" --cache-dir "$CACHE_DIR" \
	--output-dir "$RESULT_ROOT/publish/regression-block" \
	--run-id "$RUN_ID" --label manual --commit "$COMMIT" --ref "$REF" \
	--architecture X86 --account-type "$ACCOUNT_TYPE" --cache-mode block_cache
```

To exercise developer file-cache coverage, create a separate dedicated cache directory and config. Never point `FILE_CACHE_DIR` at a directory containing other data:

```bash
FILE_CACHE_DIR="${SCRATCH_ROOT}/file-cache"
FILE_CONFIG="${SCRATCH_ROOT}/file-cache.yaml"
mkdir -p "$FILE_CACHE_DIR"
./cloudfuse gen-test-config \
	--config-file=azure_file_benchmark.yaml \
	--container-name="$BENCH_CONTAINER" \
	--temp-path="$FILE_CACHE_DIR" \
	--output-file="$FILE_CONFIG"
! grep -q 'direct-io:' "$FILE_CONFIG"

python3 perf_testing/scripts/run_benchmark.py \
	--binary ./cloudfuse --config "$FILE_CONFIG" --suite regression \
	--mount-dir "$MOUNT_DIR" --cache-dir "$FILE_CACHE_DIR" \
	--output-dir "$RESULT_ROOT/publish/regression-file" \
	--run-id "$RUN_ID" --label manual --commit "$COMMIT" --ref "$REF" \
	--architecture X86 --account-type "$ACCOUNT_TYPE" --cache-mode file_cache
```

Each output directory contains `cloudfuse.log`; successful runs also contain `summary.json` and a `raw/` tree with per-trial FIO JSON. A failed invocation writes `failure.json`. The original generated config, including its account key, is deleted and is never archived. Print the primary medians and MAD values with:

Private ZIP uploads and downloads mount the `results` container through Cloudfuse file cache. Each transfer uses an isolated cache below a mode-0700 temporary directory, enables `sync-to-flush`, waits for Cloudfuse to stop, and then removes the temporary cache and credential-bearing config.

```bash
jq -r '.benchmarks[] | . as $b | [
	$b.name,
	$b.primary_metric,
	($b.metrics[$b.primary_metric].median | tostring),
	($b.metrics[$b.primary_metric].mad | tostring)
] | @tsv' "$RESULT_ROOT/publish/public/summary.json" | column -t -s $'\t'
```

Render the same public and developer pages locally from only the full results. Use a new temporary site directory, not a checkout of the `benchmarks` branch:

```bash
SITE_DIR=/tmp/cloudfuse-benchmark-site
rm -rf "$SITE_DIR"
python3 perf_testing/scripts/publish_benchmarks.py \
	--results-dir "$RESULT_ROOT/publish" \
	--site-dir "$SITE_DIR"
python3 -m http.server 8000 --directory "$SITE_DIR"
```

Open `http://localhost:8000/` for the public results and `http://localhost:8000/developer/` for the developer results. Use SSH or VS Code port forwarding instead of exposing port 8000 through the VM network security group.

## Public benchmark

The public page is generated from the `public` suite and accepts only these dimensions:

- Cache: block cache
- Accounts: standard and premium, without HNS
- Architectures: X86 and ARM64
- Workloads: single-file and multi-file sequential read and durable write

| Operation | FIO jobs | Files | Size per file | Total data | FIO block size |
| --- | ---: | ---: | ---: | ---: | ---: |
| Sequential read | 1 | 1 | 320 GiB | 320 GiB | 10 MiB |
| Sequential read | 4 | 4 | 80 GiB | 320 GiB | 10 MiB |
| Durable sequential write | 1 | 1 | 320 GiB | 320 GiB | 10 MiB |
| Durable sequential write | 4 | 4 | 80 GiB | 320 GiB | 10 MiB |

Every measured FIO job uses `direct=1`, so FIO requests `O_DIRECT` when it opens each benchmark file. The mount configuration deliberately does **not** enable mount-wide `libfuse.direct-io`; normal mount behavior is retained so the kernel can schedule concurrent FUSE requests. In FIO's default unit mode, `bs=10M` means a 10 MiB **application I/O unit**. The kernel and FUSE protocol may split that unit into smaller requests before Cloudfuse receives it. The dashboard consistently reports MiB/s and GiB.

All four cases use FIO's synchronous engine. The single-file cases therefore have one FIO job with one application I/O in flight. The aggregate cases have four independent FIO jobs, each with one application I/O in flight against its own file. “Single stream” describes the application workload; it does not disable Cloudfuse prefetching, Azure SDK concurrency, or other internal parallelism.

The public read fixtures are remounted with local and kernel cache state cleared before every measured trial. Application direct I/O bypasses buffered application access, while Cloudfuse block cache remains the component under test. The network-transfer invariant ensures a supposedly cold read did not become a local-cache result.

Reads use immutable pre-created objects and reject a trial when received network bytes are unexpectedly low. Writes use `end_fsync=1` and reject a trial when transmitted network bytes are unexpectedly low. File-cache profiles require `file_cache.sync-to-flush: true`, so that final fsync uploads the current file; block cache likewise completes pending block uploads and commits the block list on sync.

`end_to_end_throughput_mib_s` is total completed FIO bytes divided by the parent harness timer. The timer starts immediately before launching FIO and stops only after the FIO process exits, so it includes process startup, file open, I/O, final fsync, file close, and process exit. It deliberately excludes Cloudfuse mount time, immutable fixture creation, and inter-trial cleanup. `throughput_mib_s` remains an identical compatibility key and the regression primary metric, while `fio_throughput_mib_s` preserves FIO's internal transfer-only rate for diagnostics; FIO's rate is not used for throughput regression decisions. Each result is the median of five isolated trials, with MAD shown as the run-to-run variability signal.

Interpret the single-file result as sustained throughput for one application stream over one file. Interpret the four-file result as aggregate throughput when four independent application streams access four independent files concurrently. The ratio between them shows scaling for this fixed benchmark setup; it neither specifies the concurrency required to saturate a network nor guarantees performance for every VM, network path, cache configuration, or workload.

The public page records the exact Cloudfuse version, FIO version, kernel, CPU model, CPU count, memory size, Azure VM SKU and region, architecture, account tier, trial count, and a secret-redacted mount-configuration hash with every run. VM SKU, region, configuration, and trial count are history boundaries: D192 is not compared with D96, and five-trial runs are not compared with three-trial runs. Storage-account region, network configuration, and account limits should also be recorded in repository or runner documentation because they can cap throughput independently of Cloudfuse.

Do not add diagnostic or narrow microbenchmarks to the public suite. Public series should remain small, understandable, and comparable across releases.

## Developer regression benchmark

The `regression` suite covers:

- Cold and warm sequential reads
- 4 KiB and 64 KiB random reads
- A time-bounded 64-stream shared-set contention workload
- Durable sequential and random writes
- Mixed 70/30 random read/write
- Parallel create, stat, and delete operations
- Block cache on X86 and ARM64
- File cache on the canonical X86 runner
- Standard, premium, standard HNS, and premium HNS accounts on X86

Metadata workloads use operation rate rather than data throughput. Create and delete each perform 2,000 unique operations per trial (250 files per worker at eight-way concurrency). Warm stat performs 100,000 measured operations by repeating stat 100 times over 1,000 files. FIO creates the stat and delete files during unmeasured setup, which still consumes workflow wall time. Every trial must complete its declared operation count and report a positive rate before it can be summarized.

The metadata primary metric is `operations_per_second`, displayed as ops/s. `operation_duration_seconds` records measured operation time separately from FIO process/setup wall time. FIO's `filecreate`, `filestat`, and `filedelete` engines do not emit operation latency samples, so the metadata jobs deliberately omit percentile settings and are not p99-gated. The `metadata-create-2k`, `metadata-stat-100k`, and `metadata-delete-2k` IDs start new history series rather than mixing these samples with the former 1,000-operation workloads.

Each benchmark publishes its median, median absolute deviation, minimum, maximum, p99 latency, sync latency when present, network traffic, and workload parameters. Raw per-trial FIO JSON, Cloudfuse logs, and redacted configs remain in private ZIPs in the results account and are not copied to GitHub Pages.

Before publication, each new result is compared with the last five matching `main` runs. This includes the weekly public sustained-throughput suite. At least three historical runs are required. The default gate is 10% for throughput, IOPS, or operation rate and 20% for p99 latency when that metric exists, widened to three times observed MAD when necessary.

## Compare a branch before a PR

Run the same suite (for example `quick`) with the baseline and candidate binaries on the same host and storage account, alternating which runs first, then compare the two `summary.json` files:

```bash
python3 perf_testing/scripts/compare_benchmarks.py \
	--baseline "$RESULT_ROOT/baseline/summary.json" \
	--candidate "$RESULT_ROOT/candidate/summary.json" \
	--output-dir "$RESULT_ROOT/comparison"
```

The comparison defaults to a 10% throughput, IOPS, or operation-rate threshold and a 20% p99-latency threshold when available. A metric's effective threshold expands to three times the observed median absolute deviation to avoid classifying noisy samples as regressions.

## Adding or changing a workload

Workload definitions live in `config/benchmark/suites.json`; FIO jobs live below `config/benchmark/`.

Follow these rules:

1. Give every workload a stable ID, explicit primary metric, comparison direction, cache state, block size, concurrency, and working-set description.
2. Read workloads must use an immutable fixture and `allow_file_create=0`.
3. Cold workloads must remount between trials. Warm workloads must declare `warmup: true`.
4. Durable writes must use `end_fsync=1`; keep sync latency separate from I/O latency. File-cache profiles must set `file_cache.sync-to-flush: true` so end fsync includes the upload.
5. Use `group_reporting=1` for cloned FIO jobs and unique files or explicit offsets when workers must not overlap.
6. Public data-path jobs must use FIO `direct=1`; benchmark mount profiles must not enable mount-wide `libfuse.direct-io`.
7. Keep five trials in scheduled suites and publish median plus MAD rather than a single result or best run.
8. Bump `fixture_version` when fixture names, sizes, or content assumptions change.
9. Start a new workload ID when semantics change. Reusing an ID for a different workload creates a misleading historical series.

Validate local changes without Azure I/O:

```bash
find perf_testing/config/benchmark -name '*.fio' -exec fio --parse-only {} \;
jq empty perf_testing/config/benchmark/suites.json
python3 -m py_compile perf_testing/scripts/*.py
```

## Result lifecycle

- Public compact history: 730 days
- Developer compact history: 400 days
- Raw scheduled and comparison ZIPs: private `results` container; configure Azure lifecycle management to delete blobs below `benchmark-runs/` and `benchmark-comparisons/` after 30 days
- Persistent fixtures: versioned under `.cloudfuse-benchmark-fixtures/` in the reserved benchmark container
- Per-run writes and metadata: removed after each suite

Environment metadata includes the kernel, CPU model, memory, FIO version, Cloudfuse version, and a secret-redacted configuration hash. Treat an environment change as a possible series boundary when investigating a trend.
