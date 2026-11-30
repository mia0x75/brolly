# Decision record: SQLite driver and release pipeline

!!! info "Status"

    **Accepted** — the query log keeps the native SQLite driver and the
    release pipeline is built around it.

    | | |
    |---|---|
    | **Date** | 2026-12-01 |
    | **Decision** | Keep `github.com/mattn/go-sqlite3` (CGO), cross-compile with a Zig `cc` wrapper, build macOS on a macOS runner |
    | **Alternatives** | `modernc.org/sqlite` (pure Go), `ncruces/go-sqlite3` (WASM) |
    | **Supersedes** | The inherited upstream configuration, which built every target with `CGO_ENABLED=0` |

## Context

Brolly stores its query log in an embedded SQLite database through the native
(CGO) driver `github.com/mattn/go-sqlite3`. The inherited upstream release
configuration built every target with `CGO_ENABLED=0`:

```yaml
# .goreleaser.yml (before)
env:
  - CGO_ENABLED=0
```

That worked for the upstream's pure-Go `modernc.org/sqlite` driver. With
Brolly's native driver, it produces a binary that compiles,
starts and even looks healthy — but the SQLite store is a non-functional stub:

```text
Binary was compiled with 'CGO_ENABLED=0', go-sqlite3 requires cgo to work.
This is a stub
```

After logging retry warnings and an initialization error, query logging falls
back to the console writer. The server can start without a usable SQLite store.
The release pipeline therefore had to enable CGO or change drivers.

Two questions were open:

1. **Which driver should Brolly use?** The native driver requires CGO and a
   target C toolchain for cross-compilation.
2. **Can the native driver be cross-compiled for the complete release
   matrix?** If not, the release matrix has to shrink or the release has to
   be produced on several platforms.

## Benchmark method

!!! note "Measurement history"
    The measurements and cross-compilation results record source-branch experiments and were not rerun for this branch.
    Their workload and DSN predate the current storage implementation; they do not measure current dashboard performance.

The comparison used an uncommitted harness outside this repository. Its complete
source and exact driver versions are not available here, so the tables alone
are insufficient to reproduce the experiment.

### Harness layout

```text
run-all.sh              runs both benchmarks
run-drivers.sh          driver comparison only
drivers/                one Go module per driver
  benchcore/            shared workload, schema, cleanup and reporting
  mattn/                CGO driver, uses the production DSN from that experiment
  modernc/              pure-Go transpiled driver
  ncruces/              pure-Go WASM driver
zigcc/
  cc-zig.sh             GOOS/GOARCH -> Zig triple wrapper
  matrix.sh             cross-compiles the probe for every release target
  probe/                minimal CGO program importing mattn/go-sqlite3
  shim/                 stub libresolv archives for the macOS probe
data/                   resulting database files (recreated per run)
```

The drivers cannot share one binary: `mattn` and `ncruces` both register the
`sqlite3` driver name, so each driver is a separate Go module with its own
`main.go` and its own DSN syntax.

| driver | driver name | busy timeout / WAL / sync syntax |
|---------|-------------|----------------------------------|
| `mattn` | `sqlite3` | `?_busy_timeout=5000&_journal_mode=WAL&...` |
| `modernc` | `sqlite` | `?_pragma=busy_timeout(5000)&_pragma=...` |
| `ncruces` | `sqlite3` | `?_pragma=busy_timeout(5000)&_pragma=...` |

The historical `mattn` DSN used `journal_mode=WAL`, `synchronous=NORMAL`,
`txlock=immediate`, `cache_size=-65536` and `mmap_size=256MiB`. Its 5000 ms busy
timeout differs from the current 25 ms timeout in `storage/db.go`.

### Workload

The historical workload used:

1. one transaction with a prepared `INSERT` into `query_logs`,
2. followed by a `COUNT(*)` over a client prefix.

Each iteration created a fresh database, inserted **500,000 rows** and read
them back. Current writes resolve dictionary entries and use multi-row inserts;
dashboard Top-N queries read aggregated metrics. The harness did not measure
those paths.

### Measurement rules

!!! warning "Run this on an otherwise idle machine"

    The numbers vary by a factor of three or more when other services are
    competing for disk and CPU. The harness reports the best *and* the
    median of N iterations so that a noisy run is at least visible, but the
    ordering of the drivers can flip on a loaded host.

The final run was taken on an idle host (load average 1.0 on 16 cores, no
competing workloads, 25 GiB of free memory):

* CPU: AMD Ryzen 7 5700U
* Go: go1.26.10 linux/amd64
* 10 iterations per driver, 500,000 rows per iteration

## Results

### Driver comparison (500k rows, 10 iterations, idle host)

| driver | median rows/s | best rows/s | spread | median read |
|--------|---------------|-------------|--------|-------------|
| mattn (CGO) | 180226 | 205917 | 1.28x | 47 ms |
| ncruces (WASM) | 159452 | 163708 | 1.11x | 191 ms |
| modernc (pure Go) | 59312 | 62496 | 1.14x | 113 ms |

Relative to the median:

| driver | vs. modernc | vs. mattn |
|--------|-------------|-----------|
| mattn (CGO) | 3.04x | 1.00x |
| ncruces (WASM) | 2.69x | 0.88x |
| modernc (pure Go) | 1.00x | 0.33x |

The experiment reported that all three drivers wrote the same 500,000 rows,
returned the same 244,000 matching rows for the client-prefix count and produced
byte-identical database files (28,610,560 bytes). The reported worst/best spread
stayed below 1.3x for every driver. These observations have not been revalidated
and do not establish the ranking for current production queries.

### What the numbers mean

* **mattn (CGO) was the fastest in this experiment**, including reads
  (47 ms vs. 113 ms / 191 ms for the count query).
* **ncruces was about 12 % behind mattn on writes**, with a roughly 4x slower
  count query. This does not establish its cost for dashboard range scans or Top-N queries.
* **modernc was 3x slower than mattn** on this workload. The inherited upstream
  used this pure-Go driver with `CGO_ENABLED=0`.

Brolly writes query logs in batches at the configured size threshold or flush
interval (30 s by default). The difference between 180k and 59k rows/s in this
harness does not establish a production bottleneck; dashboard access frequency
and the current storage workload were not measured.

### Driver sizes (static binaries, `-w -s`)

| build | size |
|-------|------|
| mattn (CGO) | 3.6 MiB |
| modernc (pure Go) | 5.4 MiB |
| ncruces (pure Go) | ~6 MiB |

The native driver produced the *smallest* probe binary in this experiment.
These sizes are not Brolly release binary sizes.

## Cross-compilation matrix

The second experiment cross-compiled a CGO probe importing
`github.com/mattn/go-sqlite3` for the release target pairs below, using a
temporary Zig wrapper:

```text
linux/amd64       OK      windows/amd64     OK
linux/arm         OK      freebsd/amd64     OK
linux/arm64       OK      freebsd/arm       OK
linux/mipsle      OK      freebsd/arm64     OK
linux/mips        OK      netbsd/amd64      OK
linux/mips64le    OK      netbsd/arm        OK
linux/mips64      OK      netbsd/arm64      OK
openbsd/amd64     OK      darwin/amd64      linked*
openbsd/arm       OK      darwin/arm64      linked*
openbsd/arm64     OK

all targets built
```

\* The two macOS rows only *link* in the harness, and they needed two extra
hacks that are not part of the shipped wrapper — see "Why macOS is built on a
macOS runner" below.

The experiment reported static Linux (musl) probe binaries and a Windows
(mingw) probe using the Universal CRT shipped with Windows 10 and later.
Runtime dependencies were not revalidated for this branch. BSD library names
vary by platform; `libc.so.7` is a FreeBSD name, not a shared BSD SONAME.

The wrapper `scripts/zigcc/cc-zig.sh` translates
`GOOS`/`GOARCH`/`GOARM`/`GOMIPS` into the matching Zig target triple and
forwards the invocation to `zig cc`. It rejects macOS targets outright, so a
cross build can never silently produce an unusable macOS binary.

### What the wrapper has to work around

| problem | workaround |
|---------|------------|
| Zig needs an explicit `-target` | `cc-zig.sh` maps `GOOS`/`GOARCH`/`GOARM`/`GOMIPS` to a Zig triple |
| Zig rejects `-fno-PIC` on the mips64 N64 ABI | `-Wno-error=option-ignored` |
| LLD rejects `-Wl,-nopie` and `-Wl,--no-execute-only` on BSD | both flags are filtered out |
| Go probes the linker with `-fuse-ld=bfd` on some targets and requires the output to contain `GNU ld` | the probe is answered with a GNU ld version string and the flag is dropped from the real link |

### Why macOS is built on a macOS runner

The two macOS rows are the reason the macOS cross builds were **not**
accepted as a solution. In the harness they only linked, and only with two
additional hacks: a stub `libresolv` archive had to be linked in, because
Go's darwin runtime always links `-lresolv`, and `-framework CoreFoundation`
had to be dropped, because Zig ships no macOS SDK. The resulting binary was
never run on a real Mac, so the "OK" would have meant nothing more than "the
linker did not complain".

The shipped wrapper rejects macOS targets. This project builds macOS binaries
on a macOS runner with the native Apple compiler and system libraries, including
`libresolv`. The release workflow merges their archives into the release created
by the Linux job. The failed scratch setup does not establish that other
toolchain and SDK arrangements cannot cross-compile macOS binaries.

## Decision

**Keep `github.com/mattn/go-sqlite3` (CGO).**

1. It was the fastest driver for both paths in the historical workload.
2. `CGO_ENABLED=0` produces a non-functional SQLite stub with mattn
   (`Binary was compiled with 'CGO_ENABLED=0', go-sqlite3 requires cgo to
   work. This is a stub`), so the inherited release configuration had to change.
   Initialization logs the failure before falling back to console query logging.
3. The configured release matrix uses the Zig `cc` wrapper for non-macOS targets
   and native macOS runners for macOS targets.

### Consequences

The release pipeline is built around the native driver:

* `.goreleaser.yml` builds with `CGO_ENABLED=1`. The compiler comes from the
  `CC` environment variable, because GoReleaser has no dedicated `cc` field.
* The release configuration contains two build groups that are selected with
  the `BROLLY_TARGET` environment variable:
  * `cross` (the default) — Linux, Windows and the BSDs, built through
    `scripts/zigcc/cc-zig.sh`.
  * `darwin` — macOS on Intel and Apple Silicon, built with the native
    `clang` on a macOS runner.
* `.github/workflows/release.yml` builds the dashboard and runs unit tests
  first, then runs the Ubuntu cross build, the `macos-latest` build and the
  Docker build in parallel. Both GoReleaser jobs reuse the prepared dashboard
  and compile concurrently up to the runner's CPU count. Each smoke-test
  matrix waits only for its own build. Once all builds and tests pass, the
  final job promotes the tested Docker image, uploads the macOS archives and
  merged checksums, and publishes the draft release created by the Linux job.
  A subsequent job updates the stable Docker channel. Build artifacts expire
  after one day.
* The container image is compiled on the target platform, because the
  SQLite driver needs the target's C toolchain. The non-native platforms
  are therefore emulated, which is why the release workflow sets up QEMU.
* `scripts/smoke-test.sh` was added to prove that a release binary really
  talks to SQLite. It starts the server, resolves a name that is answered
  from the custom DNS mapping and reads the entry back through the API. A
  binary built without CGO fails this test, so the release matrix cannot
  silently regress into stub binaries again. The release workflow runs it on
  Linux amd64, arm64 and armv7, Windows amd64, and macOS amd64 and arm64, so a
  failed smoke test prevents automatic release finalization.
  ARMv6 is still built and published, but its smoke test is disabled because
  QEMU 10.2 exits with `SIGILL` before the server starts.

### Alternatives considered

The original fallback candidate was `github.com/ncruces/go-sqlite3`: it is pure
Go and needs no C toolchain. In the historical harness it cost about 12 % on
writes and its count query was about 4x slower. Its DSN syntax differs from
mattn's (`?_pragma=...` instead of `?_journal_mode=...`). Adopting it would require
new measurements of the current storage and dashboard paths.

`modernc.org/sqlite` was rejected after measuring it as 3x slower than mattn in
that harness. Either driver change would require adapting `storage/db.go`;
these were evaluated alternatives, not supported driver-selection options.
