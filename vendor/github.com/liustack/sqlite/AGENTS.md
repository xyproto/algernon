# liustack/sqlite (project notes for AI agents)

## Goal

`github.com/liustack/sqlite` is a SQLite driver for Go's `database/sql` that needs no cgo. SQLite's C (the amalgamation in `engine/`) is compiled by LLVM to Go assembly that is checked in, so building a program with it needs no C compiler. The driver will also merge the autocommit writes of many goroutines into one transaction (group commit), so that concurrent writers do not each pay for a commit. See [docs/architecture.md](docs/architecture.md).

## Priorities

Stability and safety first, speed second, memory third. A change that is faster or smaller but could lose a write, return a wrong result or weaken a commit is not taken.

## Hard constraints

- Pure Go, `CGO_ENABLED=0` for the user of the module: no cgo, no C compiler, no shared library. Targets are amd64 and arm64.
- SQLite's C is never edited. `engine/sqlite3.c` and `engine/sqlite3.h` are the amalgamation as released (`engine/vendor.sh --verify`). Compile options go in `engine/sqlite.c`, each with its reason. Anything SQLite needs from outside is given by `engine/libc` or by the Go host.
- The generated Go assembly is never edited by hand. It is always what `make gen` makes from `engine/` now, and a change to `engine/`, the generator or `scripts/gen-engine.sh` carries the files made again in the same commit (once the generated package is checked in).
- The driver registers itself as `sqlite`. modernc.org/sqlite and glebarez/go-sqlite use the same name, so a program that imports two of them panics. This is accepted.
- Group commit only merges autocommit DML on the main database, and only between connections of one connector that have not changed themselves since they opened (a PRAGMA that sets something, ATTACH, temp objects, read-only). Go functions, aggregates and collations are fixed per connector, and a connector with options of its own has a key of its own, so merged connections always have the same functions. A merged statement must give what it would give run alone on its own connection, except `changes()` and `total_changes()` (documented in docs/architecture.md). Each statement runs in its own SAVEPOINT so that one failure does not fail the others, each gets its own LastInsertId and RowsAffected, and a call returns only after the commit (durability is unchanged). A statement that ran never runs again: when a failure ends the whole transaction, the statements that ran before it get SQLITE_ABORT_ROLLBACK, and only those that never reached SQLite go back to the queue. The full rules are in docs/group-commit.md. A connector with an authorizer or a LimitVDBEOp never merges: its connections commit each write alone (other limits, defensive mode and an init still merge). User transactions, PRAGMA, ATTACH and temp tables are never merged. One database file has one writer inside the driver.

## Current state of the repository

The driver runs on linux, darwin and windows, amd64 and arm64. Other targets stop the build (`unsupported.go`). Group commit merges concurrent autocommit writes.

- `engine/`: the C tree. `sqlite3.c` and `sqlite3.h` (SQLite 3.54.1), `sqlite.c` (the compile options), `os.c` and `host.h` (the VFS and mutexes that call the Go host), `flags.sh` (the clang flags, which the generator reads), `vendor.sh`. It has no Go file.
- `engine/libc/`: the small libc SQLite is compiled against: headers, and musl's string and math functions (`vendor.sh` copies and checks them, and patches musl's `libm.h`). No stdio. The math functions are the ones SQLite calls (its SQL math functions, and `log` in FTS5), built without fused multiply-add so every target gives the same bits.
- `engine/pgo/`: the profile `make gen` compiles the C with (`profile.txt`), and what trains it: `train.sh`, the SQL it runs (`train.sql`), the C program that runs it as the driver would (`train.c`) and the host callbacks in C (`host.c`). The benchmarks of `bench/` never go into `train.sql`. See `engine/pgo/README.md`.
- `engine/native.sh`: compiles the engine and its libc for the machine as the generator compiles them, for `engine/pgo/train.sh` and `engine/diff/diff.sh`.
- `engine/diff/`: the C side of `TestDiffC`, which holds the engine in Go assembly to the same C compiled by clang, statement by statement, on the SQL of SQLite's fuzz cases (`diff.c`, built by `diff.sh`). See [docs/testing.md](docs/testing.md#the-same-c-compiled-by-clang).
- `internal/goasm/gen/`: the generator, from github.com/liustack/beastjs. It compiles C to IR, moves address-taken locals to a shadow stack (`pass/`, an LLVM plugin), runs llc and rewrites each function as Go assembly. Its README and parts of its code still describe the QuickJS tree it was written for.
- `internal/csqlite/`: the generated engine (`*_amd64.s`, `*_arm64.s`, `engine_*_<arch>.go`, never edited by hand) and the Go host beside it (`stack.go`, `malloc.go`, `mutex.go`, `hostvfs.go`) with the C API the driver calls (`api.go`).
- `internal/vfs/`: files, locks and shared memory for SQLite, pure Go: as os_unix on linux and darwin, as os_win on windows.
- `internal/powerloss/`: builds the files a power loss could leave, for the tests that play one (`powerloss_test.go`).
- `internal/goversion/`: stops the build on a Go newer than the one the engine was checked with (`-tags sqlite_anygo` builds anyway). Supported: Go 1.26.6 to 1.27, see docs/upstream.md.
- `internal/extapi/`: what the packages of `ext/` get from the driver and its users do not, such as a function that reads its BLOB arguments without a copy (`ext/vec`).
- The root package: the `database/sql` driver. A database opened with nothing but its name gets what the driver chooses (`sqlite.go`): WAL mode and `BEGIN IMMEDIATE`, unless the DSN names a journal mode or `_txlock`. The driver may choose when a call waits and where bytes go, never what a statement returns or whether a commit is on the disk. `sqlite.Open` and `sqlite.OptimizePool` (`open.go`) set up the pool of `database/sql`: 128 connections, kept when idle. Every example in the docs opens a database with `sqlite.Open("app.db")`. `sqlite.Stats` (`stats.go`) reports what the driver counts as it runs, for each file open: commits, lock waits, errors, the WAL, the queues and the replica, and SQLite's memory. It runs no SQL and takes no lock a write holds (docs/stats.md). `sqlite.TrackSQL`, `sqlite.SQLStats` and `sqlite.ResetSQLStats` (`sqlstats.go`) count each SQL text while turned on: calls, errors, rows, time, the wait for the write lock or a batch, and SQLite's own counts of the statement. Each statement writes a tracker of its own, linked to the entry of its text in a `sync.Map`. Folding and eviction run under a mutex no write or batch waits for, never on a connection that holds the write lock: a full list evicts only by TryLock from a statement outside the lock, and folds run in a goroutine of their own. Off it is one atomic load per call (docs/sql-stats.md). `WithAuthorizer`, `WithLimit`, `WithDefensive` and `WithInit` (`authorizer.go`, `init.go`) set SQLite's own interfaces on every connection of a connector, for SQL the program did not write. The driver promises nothing about security with them (docs/untrusted-sql.md).
- `replica`: the replicator. `Start(ctx, db, Store, ...Option)` runs right after the program opens the database, before it writes, and `db.Close` ends it (`Connector.Close`, `replhook.Bind`). It attaches the open file under its write lock (`replhook.AttachOpen`). The uploader sends the staged files to `<path>/0000/` in the bucket, each written once (If-None-Match). At start it decides from the database, the staged files, the replica's end and the mark of a restore (`decide` in `replica.go`): go on, restore the replica into a database that holds nothing (backup API, under the write lock), or fail with `ErrDiverged`. The database only goes forward: no earlier state of the replica becomes its state again. `RestoreFile(ctx, path, Store, ...RestoreOption)` copies a state, the latest or one at a TXID or a time, to a new file, checking every file, `Verify` checks that the replica restores, and `RemoveLocal` removes the local database, or moves it aside when the replica does not hold all of it. In the background the replicator merges level 0 into level 1 each minute and level 1 into level 2 each hour, uploads a snapshot (level 9, read from the database) every `Retention` or day, and deletes what `Retention` lets go. While the store is down, staging goes on up to `StagingLimit` and then stops while checkpoints go on, and a full copy follows once what is staged is uploaded. How to use it and what it guarantees: [docs/replication.md](docs/replication.md).
- `replica/internal/s3`: the S3 client of the replicator (SigV4, PUT, multipart upload, ranged GET, ListObjectsV2, DELETE, conditional PUT), no dependencies. See [docs/testing.md](docs/testing.md#the-s3-client-and-the-replica) for its tests.
- `replica/internal/capture`: stages each change of a database as an LTX file (github.com/superfly/ltx) in `<db>-replica/ltx/0/`, and runs its checkpoints. `internal/replhook` gives it what it needs of the driver: a file attached for replication (no automatic checkpoints, the PRAGMAs that checkpoint refused, a call after each write with the length of the WAL) and the file's write lock. See [docs/testing.md](docs/testing.md#capture).
- `queue`: a durable queue kept in two tables of the database (`_liustack_queue` and `_liustack_queue_subs` by default): `New` with its named `Subscriptions`, `Publish` and `PublishTx` (`publish.go`), and `Consume` (`consume.go`), which runs a handler on each message in workers, keeps the message held while it runs, retries with backoff and gives messages back at shutdown. Dead messages: `Dead`, `Requeue`, `Delete`, and `Consume` with `Dead()` (`dead.go`). `Stats` (`stats.go`), `Unsubscribe`, and the cleanup a process runs at most once a minute (`clean.go`). At least once, dead after `MaxAttempts` takes. It uses only `database/sql` and `internal/queuehook`: the signal of a database file that the driver fires when a write marked with `queuehook.Wake` gives the write lock back (`queuehook.go`, `release` in `writer.go`), which also holds the queues of the file and what their last round of cleanup counted, for `sqlite.Stats`. `queue/doc_example_test.go` runs each example of the docs. How to use it and what it guarantees: [docs/queue.md](docs/queue.md).
- `bench/`: benchmarks against other drivers, a module of its own (see `bench/README.md`).
- `bench/positions` and `bench/cmd/positions`: the protocol that times a change for speed across 16 layouts of the code: it builds the benchmarks with the sections of the engine moved by NOP that never runs, checks after linking that each binary landed where its layout says, times the binaries in turn and judges the result over the layouts ([docs/measuring.md](docs/measuring.md)). linux/amd64 only.
- `bench/queue/`: the benchmarks of `queue` run against RabbitMQ (`rabbitmq/`, Go), BullMQ on Redis (`bullmq/`, the one program in JavaScript, since BullMQ is a Node library) and honker (`honker/`, Go with cgo), each a module of its own with scripts that set it up in a work directory, and `median.sh`. Their outputs are in `bench/published/queue/` and their tables in docs/queue-compared.md. See `bench/queue/README.md`.
- `scripts/`: `gen-engine.sh` (`make gen`, `make pass`), `check-gen.sh` (`make check-gen`), `check-files.sh` (no large or binary file in the tree, part of `make check`), `go-versions.sh` (the tests with each supported Go), `docs-list.sh`, `llvm-bin.sh`, `llvm-get.sh` (downloads LLVM 22.1.8 on linux, for the weekly workflow), `fuzzdata.go` (downloads SQLite's fuzz cases for `TestFuzzData`, `go run scripts/fuzzdata.go`), `slt.sh` (clones SQL Logic Test for `TestSQLLogic`, needs fossil).

## Docs (`docs/`)

1. Every doc starts with front matter: `summary` (one sentence saying what question the doc answers), `read_when` (when to read it) and `audience` (`users` or `developers`, see 5). See the comment at the top of [scripts/docs-list.sh](scripts/docs-list.sh).
2. Before starting work, run `scripts/docs-list.sh` and read the docs whose Read when applies. Before committing, run `scripts/docs-list.sh --check`.
3. What each doc is for:
   - [docs/architecture.md](docs/architecture.md): the layers, the route from C to Go assembly, the decisions and the routes left out
   - [docs/database-is-locked.md](docs/database-is-locked.md): why SQLite says database is locked, how to write transactions that do not get it, and when it can still come
   - [docs/migrations.md](docs/migrations.md): which schema changes and backfills are instant, which hold the write lock as long as they run, and how to run each without locked errors
   - [docs/wal-growth.md](docs/wal-growth.md): why the WAL file can grow large, what the driver does about it, when it still grows, and how a program keeps it small
   - [docs/group-commit.md](docs/group-commit.md): the rules of group commit: what merges, how a batch runs, who gets what error when it fails
   - [docs/query-cache.md](docs/query-cache.md): the rules of the statements the driver keeps: which, until when, and which writes are kept and why only those
   - [docs/testing.md](docs/testing.md): the checks before a commit and the tests of the generator
   - [docs/measuring.md](docs/measuring.md): how to time a change for speed across 16 code layouts, so that where the code landed is not taken for the change, and how to judge the result
   - [docs/commit.md](docs/commit.md): commit rules
   - [docs/upstream.md](docs/upstream.md): where the code comes from and how to move to a new SQLite
   - [docs/benchmarks.md](docs/benchmarks.md): how fast the driver is against the other drivers, on linux/amd64 and darwin/arm64
   - [docs/replication.md](docs/replication.md): how to replicate a database to S3 and restore it, what it changes for the program, and its limits
   - [docs/queue.md](docs/queue.md): how to keep a queue of messages in the database, what happens to a message when a handler fails or the process dies, what the table holds, how fast it is, and its limits
   - [docs/queue-compared.md](docs/queue-compared.md): the queue beside RabbitMQ, BullMQ and honker on one machine: how safe each setting is, messages a second at the same safety, and where each is the better choice
   - [docs/busy-cores.md](docs/busy-cores.md): how long a call waits when goroutines outnumber cores, what the driver does about it, what a program can do, and what a change to a lock or a wake must keep
   - [docs/scaling.md](docs/scaling.md): what to do when one database file cannot keep up with the writes: what limits them, a faster machine first, several files only with FULL and enough writers each, measured writes a second for 1 to 8 files, how to choose what goes in which file, and what splitting costs
   - [docs/principles.md](docs/principles.md): what the driver promises a program, what it cannot, the order it chooses in, what it will not do even when faster, and how a change is judged
   - [docs/stats.md](docs/stats.md): what `sqlite.Stats` tells about the databases of a running program, what each number counts, how to read them, and what they leave out
   - [docs/sql-stats.md](docs/sql-stats.md): which SQL makes a running program slow: how to turn on the counts per SQL text (`sqlite.TrackSQL`), what each number counts, how to read them, what they cost on and off, and what they leave out
   - [docs/laravel-go.md](docs/laravel-go.md): how to run a Laravel for Go app on the driver: the db.Driver that replaces go.laravel.com/db/sqlite, Laravel's database queue on it, the queue package inside the web process, tests, how fast it is against the SQLite driver of Laravel, and limits
   - [docs/untrusted-sql.md](docs/untrusted-sql.md): how to open a database for SQL from an LLM, an agent or a user, what WithAuthorizer, WithLimit, WithDefensive and WithInit make SQLite do, what they leave open, what they cost, and what to put around them
4. Docs are written for readers: conclusions and how to do things, not reasoning or work logs. The README is a landing page and only links to the docs.
5. Docs are written in English. The docs for the people who use the driver are also in Chinese, in the same commit: README.md, and each doc whose front matter says `audience: users` (architecture, benchmarks, busy-cores, database-is-locked, group-commit, laravel-go, migrations, principles, query-cache, queue, queue-compared, replication, scaling, sql-stats, stats, untrusted-sql, upstream, wal-growth). The docs about working on the driver say `audience: developers` and stay in English only (commit.md, testing.md, measuring.md, and the READMEs of bench/, bench/queue/, engine/pgo/ and internal/goasm/gen/). The Chinese version is `<name>.zh-CN.md` beside the English, linked from the top of each side. Its front matter (or, with none, a first line `<!-- translatedFrom: <hex> -->`) has `translatedFrom:` the first 12 hex digits of the SHA-256 of the English file (`shasum -a 256 docs/<name>.md | cut -c1-12`). `scripts/docs-list.sh --check`, which `make check` and CI run, fails when a user doc has no Chinese version or the hash does not match: a change to the English changes the Chinese to match, and sets the new hash, in the same commit. The Chinese is written in the owner's style: no semicolons, no dashes as punctuation, everyday words, and each sentence with a negation or a condition read again against the English.
6. English: keep it short and direct, use everyday words, and do not invent terms. Both languages: do not use semicolons, and do not use dashes as punctuation.

## License headers

- A file written for this repository starts with this header, in the comment syntax of its language:

  ```go
  // Copyright (c) 2026 The liustack/sqlite Authors.
  // SPDX-License-Identifier: MIT
  // Use of this source code is governed by the MIT license in LICENSE at the
  // root of this repository.
  ```

- Code from a third party keeps its own header and license file, and gets a row in [NOTICE.md](NOTICE.md): SQLite (public domain), musl (MIT, `engine/libc/COPYRIGHT`).

## Draft folder

Plans, experiment notes and raw measurements go in the repository draft folder `.issues/<YYYY-MM-DD-topic>/`, the files of one task in one folder. `.issues/` is not checked in (add it to `.git/info/exclude` in a fresh clone), and checked-in code, docs and scripts never refer to it. Settled conclusions are written into `docs/`.

## Verification and commits

- `make check` before every commit (see [docs/testing.md](docs/testing.md)), and `make test-gen` after a change to the generator. Commit rules are in [docs/commit.md](docs/commit.md).
- For new behavior, write a failing test first. For a bug, find the root cause before changing code, and do not hide it with fallback values.
- Tools are Go programs or short shell scripts. Do not add Python.
- Once a branch is tested (`make check`) and reviewed, merge it into `main` and push. Ask the user before creating or pushing a tag.
