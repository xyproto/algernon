<h1 align="center"><img src="assets/brand/sqlite-banner.png" alt="SQLite driver for Go"></h1>

<p align="center"><b>The fastest cgo-free SQLite driver out there, fully compatible with Go's <code>database/sql</code>.<br>Real-time backup to Cloudflare R2 built in keeps your app stable and reliable on a single VPS.<br>Concurrent writes wait their turn, so <code>database is locked</code> means real overload, never bad luck.</b></p>

<p align="center">
  English · <a href="README.zh-CN.md">简体中文</a> ·
  <a href="docs/performance/benchmarks.md">Benchmarks</a> ·
  <a href="docs/how-it-works/architecture.md">How it works</a> ·
  <a href="docs/start/principles.md">Principles</a>
</p>

<p align="center">
  <a href="https://pkg.go.dev/github.com/liustack/sqlite"><img src="https://pkg.go.dev/badge/github.com/liustack/sqlite.svg" alt="Go Reference"></a>
  <a href="https://github.com/liustack/sqlite/actions/workflows/test.yml"><img src="https://github.com/liustack/sqlite/actions/workflows/test.yml/badge.svg?branch=main" alt="test"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue?style=flat-square" alt="License: MIT"></a>
  <a href="https://x.com/liustack"><img src="https://img.shields.io/badge/follow-%40liustack-black?style=flat-square&logo=x&logoColor=white" alt="Follow @liustack on X"></a>
  <img src="https://img.shields.io/badge/CGO-off-success?style=flat-square" alt="CGO off">
  <img src="https://img.shields.io/badge/Not%20backed%20by-Y%20Combinator-FF6600?style=flat-square&logo=ycombinator&logoColor=white" alt="Not backed by Y Combinator">
  <img src="https://img.shields.io/badge/users-unknown-lightgrey?style=flat-square" alt="Users unknown">
</p>

It is for Go programs that keep their data in SQLite and want to stay pure Go: one static binary, cross-compiled from any machine, no C compiler in the build or in the container. Until now that meant giving up speed. Here the cgo driver is the one that falls behind.

> liustack/sqlite is at v0.3. The APIs may still change before v1.

## What stops you from running SQLite on a server?

| The worry | Measured |
| :-- | :-- |
| `database is locked` | 256 goroutines writing for 30 s: 0 locked, mattn 269 ([how](docs/guides/database-is-locked.md)) |
| One writer at a time | 64 goroutines, `synchronous=FULL`: 54,149 writes/s, mattn 804 ([group commit](docs/how-it-works/group-commit.md)) |
| Data on one machine | Every commit is in R2 about a second later. A new machine goes on where the old one stopped, and if a deploy deletes the wrong rows, a copy from just before it is one call away ([replication](docs/backup/replication.md)) |
| Background jobs need Redis or RabbitMQ | Every message on the disk before the call returns: 64 goroutines publish 31,785 a second, a RabbitMQ quorum queue 17,809, and take 15,458 against its 18,976 ([queue](docs/performance/queue-compared.md)) |
| PostgreSQL is faster | Reading one row by key: 3.8 µs, PostgreSQL through pgx 51 µs. Writes on the disk before the call returns are about even, 48,700 a second against 29,500 with 64 goroutines ([compared](docs/performance/postgres.md)) |
| cgo | No cgo, no C compiler, and reading one row by key takes 3.83 µs, mattn (cgo) 7.36 µs ([benchmarks](#benchmarks)) |

Measured on linux/amd64, AMD EPYC 7B13, 4 cores. What is left is your app.

## Why it exists

While building [Tifa](https://github.com/liustack/tifa), I wanted every app to deploy as one Go binary copied to a small VPS. The data had to live in SQLite, and CGO had to stay off, or there goes cross-compiling and the `scratch` image.

The pure Go drivers paid for that in speed. modernc translates SQLite's C into Go and ncruces runs it as WebAssembly, and both trailed the cgo driver. So I had LLVM compile SQLite's own C straight into Go assembly, and kept at it until the cgo driver was the one falling behind.

## Benchmarks

Time per operation, lower is better, the median of 6 runs. The best of a row is in bold when its 95% confidence interval overlaps no other driver's. WAL, `synchronous=NORMAL`, the same settings checked on every driver.

<!-- bench:readme-linux-amd64 -->
**linux/amd64** (AMD EPYC 7B13, Go 1.27.4, commit `1a16efb`):

| Workload | liustack/sqlite | [mattn](https://github.com/mattn/go-sqlite3) (cgo) | [modernc](https://gitlab.com/cznic/sqlite) | [ncruces](https://github.com/ncruces/go-sqlite3) |
| :-- | --: | --: | --: | --: |
| Insert one row | 23.0 µs | 22.7 µs | 25.7 µs | 23.6 µs |
| Insert 1000 rows in a transaction | **1.44 ms** | 1.60 ms | 2.13 ms | 1.81 ms |
| Read one row by key | **3.86 µs** | 7.34 µs | 9.24 µs | 7.02 µs |
| Read 100k rows | **34.5 ms** | 82.4 ms | 76.4 ms | 54.0 ms |
| Join and group | 2.84 ms | 2.83 ms | 4.77 ms | 4.75 ms |
| Find a user with 400 comments | **471 µs** | 859 µs | 1.10 ms | 821 µs |
| Read 100 rows of 200 KB text | 8.93 ms | 8.15 ms | 9.09 ms | 9.11 ms |
| Read by key, 4 threads | **1.33 µs** | 2.03 µs | 3.44 µs | 2.05 µs |
| Insert, 8 goroutines at once | **9.80 µs** | 21.8 µs | 25.6 µs | 23.1 µs |
| Insert, 64 goroutines at once | **3.25 µs** | 22.2 µs | 28.6 µs | 27.4 µs |
| Insert, 64 goroutines, `synchronous=FULL` | **28.3 µs** | 3.87 ms | 9.18 ms | 1.34 ms |
<!-- /bench:readme-linux-amd64 -->

<!-- bench:readme-darwin-arm64 -->
**darwin/arm64** (Apple M4, Go 1.27.5, commit `3c2a8c7`):

| Workload | liustack/sqlite | [mattn](https://github.com/mattn/go-sqlite3) (cgo) | [modernc](https://gitlab.com/cznic/sqlite) | [ncruces](https://github.com/ncruces/go-sqlite3) |
| :-- | --: | --: | --: | --: |
| Insert one row | 6.11 µs | 5.89 µs | 7.22 µs | 6.94 µs |
| Insert 1000 rows in a transaction | **473 µs** | 546 µs | 731 µs | 560 µs |
| Read one row by key | **1.10 µs** | 1.94 µs | 2.78 µs | 2.04 µs |
| Read 100k rows | **13.8 ms** | 29.5 ms | 29.7 ms | 20.4 ms |
| Join and group | 1.26 ms | **1.12 ms** | 2.61 ms | 1.84 ms |
| Find a user with 400 comments | **203 µs** | 366 µs | 556 µs | 340 µs |
| Read 100 rows of 200 KB text | 3.54 ms | **3.34 ms** | 3.76 ms | 3.61 ms |
| Read by key, 10 threads | **1.10 µs** | 1.47 µs | 1.70 µs | 2.32 µs |
| Insert, 8 goroutines at once | **3.07 µs** | 6.67 µs | 7.85 µs | 40.5 µs |
| Insert, 64 goroutines at once | **1.16 µs** | 9.48 µs | 4.83 ms | 80.7 µs |
<!-- /bench:readme-darwin-arm64 -->

Against SQLite in C on the same machine: SQLite(C) is a C program calling SQLite itself, liustack/sqlite(direct) calls the driver without `database/sql`, and the two `database/sql` columns read and write as a program would. Many writers at once go faster because the driver merges their commits into one.

<!-- bench:readme-through-linux-amd64 -->
**linux/amd64** (AMD EPYC 7B13, Go 1.27.4, commit `e6b1daf`):

**Throughput.** Reads or writes done per second by all threads together, on a file of 100k rows in WAL mode, higher is better:

| Benchmark | SQLite(C) | liustack/sqlite(direct) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 thread, each reads one row by key | 194k reads/s ±1% | **389k reads/s** ±1% | 298k reads/s ±1% | 107k reads/s ±1% |
| 8 threads, each reads one row by key | 1294k reads/s ±11% | 1341k reads/s ±5% | 1060k reads/s ±10% | 492k reads/s ±8% |
| 64 threads, each reads one row by key | 1117k reads/s ±10% | **1368k reads/s** ±6% | 980k reads/s ±4% | 495k reads/s ±7% |
| 1 thread, each reads one row by key, whole file in cache | 246k reads/s ±2% | **828k reads/s** ±4% | 523k reads/s ±3% | 122k reads/s ±1% |
| 8 threads, each reads one row by key, whole file in cache | 1776k reads/s ±1% | **2536k reads/s** ±6% | 1463k reads/s ±15% | 530k reads/s ±7% |
| 64 threads, each reads one row by key, whole file in cache | 1496k reads/s ±10% | **2239k reads/s** ±8% | 1431k reads/s ±12% | 370k reads/s ±5% |
| 8 threads read as above while 8 others write | 1243k reads/s ±11% | 1135k reads/s ±8% | 714k reads/s ±10% | 176k reads/s ±4% |
| 8 threads, each inserts one row, while 8 others read | 2290 writes/s ±23% | 16661 writes/s ±10% | **29007 writes/s** ±10% | 16224 writes/s ±6% |
| 64 threads, each inserts one row, `synchronous=FULL` | 886 writes/s ±6% | 59754 writes/s ±2% | 59569 writes/s ±3% | 905 writes/s ±8% |

<!-- /bench:readme-through-linux-amd64 -->

Where another driver still wins: work that stays inside SQLite (the join), where this driver runs the same C but as Go assembly, and reading large text values. Why reads and many writers are faster, the versions of each driver, and how to run it all again are in [docs/performance/benchmarks.md](docs/performance/benchmarks.md).

## Concurrent writes without `database is locked`

SQLite lets one connection write at a time. With other drivers the rest race for the lock in SQLite's busy handler, and one that keeps losing gives up with `database is locked` after `busy_timeout`, at a load where the others wait a few milliseconds. Here the writers of one process wait their turn in order, so a write gets `database is locked` only when the writes queued ahead of it take longer than the busy timeout (5 s by default), that is, only when writes come faster than the disk can commit them.

Open the database, and that is all there is to set:

```go
db, err := sqlite.Open("app.db")
```

The driver puts the file in WAL mode, where readers and the writer do not wait for each other, and starts a transaction with `BEGIN IMMEDIATE`.

- **A write on its own** (`db.Exec` of an `INSERT`, `UPDATE` or `DELETE`) needs nothing more. Writes that come at the same time are committed together.
- **A transaction that reads and then writes** waits its turn for the write lock at `BEGIN`, so it never fails halfway:

  ```go
  func buy(ctx context.Context, db *sql.DB, item, qty int) error {
  	tx, err := db.BeginTx(ctx, nil) // waits here for the write lock
  	if err != nil {
  		return err
  	}
  	defer tx.Rollback()
  	var stock int
  	if err := tx.QueryRowContext(ctx, `SELECT stock FROM items WHERE id = ?`, item).Scan(&stock); err != nil {
  		return err
  	}
  	if stock < qty {
  		return errSoldOut
  	}
  	if _, err := tx.ExecContext(ctx, `UPDATE items SET stock = stock - ? WHERE id = ?`, qty, item); err != nil {
  		return err
  	}
  	return tx.Commit()
  }
  ```

  SQLite on its own starts a transaction as a reader, and its first write fails at once with `database is locked` when another connection holds the write lock or has committed since it read. A longer timeout does not help. `_txlock=deferred` in the name of the database gives that back.
- **Tip: mark a transaction that only reads.** `db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})` takes no write lock and waits for no writer. Reads outside a transaction (`db.Query`) need nothing. A plain `db.Begin()` takes the write lock at `BEGIN`, even if it then only reads: until it ends, every writer waits for it, and so does every other transaction started that way. A long one, as a report, makes them fail with `database is locked` once they have waited `busy_timeout` (5 s by default).

When it can still come, and what to do then: [database is locked](docs/guides/database-is-locked.md).

<!-- bench:readme-contention-linux-amd64 -->
**linux/amd64** (AMD EPYC 7B13, Go 1.27.4, commit `1a16efb`):

**The slowest write** (a transaction, or an autocommit statement), and how many writes got `database is locked`, in 30 s of each:

| Workload | liustack/sqlite | [mattn](https://github.com/mattn/go-sqlite3) (cgo) | [modernc](https://gitlab.com/cznic/sqlite) | [ncruces](https://github.com/ncruces/go-sqlite3) |
| :-- | --: | --: | --: | --: |
| Insert one row, 64 goroutines at once | 19.3 ms | 4.77 s | 4.23 s | 81.1 ms |
| Transactions, 64 goroutines, `_txlock=immediate` | 20.8 ms | 4.73 s | 3.23 s | 174 ms |
| Transactions, 64 goroutines, immediate, 2 ms of work in each | 159 ms | 5.01 s, 42 locked | 5.01 s, 91 locked | 1.74 s |
| Transactions, 64 goroutines, immediate, `synchronous=FULL` | 90.3 ms | 5.01 s, 272 locked | 5.01 s, 258 locked | 4.24 s |
| Transactions, 256 goroutines, immediate, 1 ms of work in each | 316 ms | 5.01 s, 254 locked | 5.07 s, 207 locked | 4.54 s, 1 locked |

<!-- /bench:readme-contention-linux-amd64 -->

A transaction here reads two rows and updates them, and the work inside it holds the write lock. The cases, the median and the writes per second are in [docs/performance/benchmarks.md](docs/performance/benchmarks.md#many-writers-at-once).

## Real-time backup to S3

Your data outlives the machine. Every commit is in R2 about a second later, so if the VPS disappears, a new one is back where it stopped, and if a deploy deletes the wrong rows, a copy from just before it is one call away. On R2 it usually stays in the free tier.

Open the database, start replication on it, and every commit goes to S3, Cloudflare R2 or MinIO about a second later:

```go
db, err := sqlite.Open("app.db")
if err != nil {
	return err
}
defer db.Close()
err = replica.Start(ctx, db, replica.Store{
	URL: "s3://my-bucket/app.db?endpoint=https://<account>.r2.cloudflarestorage.com&region=auto",
})
```

A database opened with `sql.Open("sqlite", "app.db")` is replicated the same way. Call `Start` before anything writes to the database, and `db.Close()` ends replication. On a new machine the same lines bring the database back: `Start` finds it empty and restores the replica into it. After a bad deploy, one call copies the database as it was at an earlier time into a file of its own, at least a day back by default, to take back what you need with new writes:

```go
p, err := replica.RestoreFile(ctx, "before.db", replica.Store{URL: url}, replica.At(t))
```

- **Writes never wait for the upload.** A slow or unreachable store never slows a write or makes it fail. Changes wait on disk next to the database and go up once the store answers.
- **Nothing else to deploy.** It is a package in your program, so the deploy stays one binary, with no other process beside it.
- **Every file is checked on restore**, then `PRAGMA integrity_check` runs, and a database already there is never written over.
- **`replica.SyncCommit()` makes each write wait until it is in the store**, for programs whose writes must be safe before they answer.

Settings, earlier states, moving to another machine, how far behind the copy is, and its limits: [Replication](docs/backup/replication.md).

## Background jobs in your SQLite file

Send the email and call the webhook after the request has returned, try again when they fail, and lose none when the process dies. The messages are rows in your database, so there is no Redis or RabbitMQ to run, and they are in the same backup and the same replica as your data.

```go
q, err := queue.New(ctx, db, "emails")
if err != nil {
	return err
}

// In a request:
if err := q.Publish(ctx, []byte("ada@example.com")); err != nil {
	return err
}

// For the life of the program, in a goroutine of its own:
err = q.Consume(ctx, func(ctx context.Context, m *queue.Message) error {
	return send(ctx, string(m.Body)) // nil: handled. An error or a panic: again later
})
```

- **Published with your own write.** `q.PublishTx(ctx, tx, body)` commits the message in your transaction: the order and its email are both there, or neither is. A broker cannot do that.
- **A crash loses nothing.** A published message is as durable as any commit. A handler that fails or panics runs again later, and after 20 tries the message is kept as dead, for `Dead` to list and `Requeue` to give back. When a process dies, the next one picks up its messages within 30 seconds.
- **RabbitMQ's speed at the same safety, not faster everywhere.** More single publishes, and about as many takes with few consumers. With 100 messages held per consumer on both sides, RabbitMQ empties a backlog 1.4 to 4 times as fast, and this queue moves a steady flow 1.4 to 2.2 times as fast ([compared](docs/performance/queue-compared.md)).
- **One machine.** The queue is a table in one file. Programs on many machines need a broker.

Subscriptions, dead messages, what the queue keeps and its limits: [A queue in the database](docs/queue-and-changes/queue.md).

## Install

```sh
go get github.com/liustack/sqlite
```

Works with Go 1.26.6 and every Go 1.27 patch release. No cgo and no C compiler: it builds with `CGO_ENABLED=0` and cross-compiles like ordinary Go code.

A patch release of Go works the day it comes out, and it is tested that day. Only a new minor release (Go 1.28 next, Go ships one in February and one in August) stops the build until it is checked. Checking starts at its first release candidate, and a patch release of the driver lets it build within 1 to 2 days of Go's release. To build before then, `-tags sqlite_anygo` builds anyway, at your own risk. See [Go versions](docs/reference/upstream.md#go-versions) for why.

linux, darwin and windows, on amd64 and arm64. A build for any other target stops at compile time with an error that names them.


## Use

```go
import "github.com/liustack/sqlite"

db, err := sqlite.Open("app.db")
```

`db` is a `*sql.DB` of `database/sql`, and what a server needs is already chosen:

- **WAL mode**, so readers and the writer do not wait for each other. The mode stays in the file, and the latest commits are in `app.db-wal` beside it: a copy of `app.db` alone can miss them, so back up with `VACUUM INTO` or the [backup built in](#real-time-backup-to-s3). A file that cannot be converted, as one in a directory that cannot be written, opens in the mode it has. Every program that opens the file must run on the same machine, so WAL is not for a file on a network disk: `_pragma=journal_mode(delete)` keeps SQLite's rollback journal.
- **`BEGIN IMMEDIATE`**, so a transaction waits its turn for the write lock (see [Concurrent writes without `database is locked`](#concurrent-writes-without-database-is-locked)). Start a transaction that only reads with `sql.TxOptions{ReadOnly: true}`.
- **A `busy_timeout` of 5 seconds**: how long a call waits for a lock before `database is locked`. `_pragma=busy_timeout(10000)` makes it 10 s.
- **`synchronous=FULL`**, SQLite's own setting: a commit is synced to the disk before the call returns. On macOS a sync does not make the drive write out its cache, which `_pragma=fullfsync(1)` does.
- **A pool of up to 128 connections**, kept when idle and closed after 5 idle minutes. `database/sql` on its own keeps 2 and has no limit, so with more goroutines it closes and opens connections all the time, and a burst of requests opens a connection each, with a page cache of up to 2 MB each.

The usual `database/sql` way opens the same database with the same settings:

```go
import (
	"database/sql"

	"github.com/liustack/sqlite"
)

db, err := sql.Open("sqlite", "app.db")
if err != nil {
	return err
}
err = sqlite.OptimizePool(db) // the pool above
```

Without `OptimizePool`, the pool is the one of `database/sql`. `OptimizePool` also connects once, so a name that cannot be opened fails there, as it does in `sqlite.Open`, which is these lines in one. When a library opens the `*sql.DB` for you, `sqlite.OptimizePool(db)` gives it the same pool.

The name is a file, `:memory:` or a [SQLite URI](https://sqlite.org/uri.html). To choose otherwise, say so in the name: `_pragma=name(value)` runs a PRAGMA on every new connection (`file:app.db?_pragma=synchronous(NORMAL)`, or `_pragma=journal_mode(delete)` for a rollback journal), and `_txlock=deferred` starts transactions as SQLite does. What you set on `db` afterwards holds too: writes that come at the same time are committed together only when each has a connection, so a program with more than 128 goroutines writing at once writes more with a larger pool (`db.SetMaxOpenConns(256)` and `db.SetMaxIdleConns(256)`), at 2 MB more for each connection that reads. The rest is on [pkg.go.dev](https://pkg.go.dev/github.com/liustack/sqlite).

SQLite picks how to run a query from statistics that only `ANALYZE` gathers, and it does not update them as the data changes. Let `PRAGMA optimize` keep them: run `db.Exec("PRAGMA optimize=0x10002")` once at start, and `db.Exec("PRAGMA optimize")` now and then (once a day, and after `CREATE INDEX`). It analyzes only the tables that need it, from a sample of each index, and holds the write lock while it does, so its first run on a large database that never had statistics can keep writes waiting for seconds. A full `ANALYZE` gives the best statistics and reads the whole database under the write lock: run it when nothing writes. `_pragma=optimize` is refused, as it would run each time a connection opens.

An error from SQLite is a `*sqlite.Error`. `errors.As` gets it, and `Code()` and `ExtendedCode()` give its [result code](https://sqlite.org/rescode.html), as `sqlite.BUSY` or `sqlite.CONSTRAINT_UNIQUE`.

SQL functions, aggregates, window functions, collations and virtual tables written in Go are given as the database is opened, so that every connection of the pool has them:

```go
db, err := sqlite.Open("app.db",
	sqlite.WithFunction("reverse", 1, reverse, sqlite.Deterministic),
	sqlite.WithAggregate("mode", 1, newMode),
	sqlite.WithCollation("fold", fold),
	sqlite.WithModule("files", connectFiles))
```

`sqlite.Register` gives them to every database opened after it, with `sql.Open` too. An error or a panic in a function or a virtual table fails its statement, not the connection.

Common functions come ready in packages under `ext/`: [`regexp`](https://pkg.go.dev/github.com/liustack/sqlite/ext/regexp) (the `REGEXP` operator, `regexp_like`, `regexp_substr`, `regexp_replace`), [`uuid`](https://pkg.go.dev/github.com/liustack/sqlite/ext/uuid), [`hash`](https://pkg.go.dev/github.com/liustack/sqlite/ext/hash) (md5, sha1, sha256, sha512, crc32), [`stats`](https://pkg.go.dev/github.com/liustack/sqlite/ext/stats) (variance and standard deviation), [`unicode`](https://pkg.go.dev/github.com/liustack/sqlite/ext/unicode) (upper and lower case and a case-blind collation for every script), [`csv`](https://pkg.go.dev/github.com/liustack/sqlite/ext/csv) (a CSV file as a table), [`series`](https://pkg.go.dev/github.com/liustack/sqlite/ext/series) (`generate_series`) and [`vec`](https://pkg.go.dev/github.com/liustack/sqlite/ext/vec) (vector distances, to find the rows nearest to an embedding). Each is one option, and `sqlite.Join` hands several over as one:

```go
sqlite.Register(sqlite.Join(regexp.Option(), uuid.Option()))
```

Full-text search ([FTS5](https://sqlite.org/fts5.html), with the tokenizer `multilingual1` for every language, `chinese1` for Chinese cut into words with a dictionary, and package [`search`](docs/guides/full-text-search.md)), the spatial index ([R*Tree](https://sqlite.org/rtree.html)), the [math functions](https://sqlite.org/lang_mathfunc.html) and `median` and `percentile` ([percentile](https://sqlite.org/percentile.html)) are built in, with nothing to import. The math functions give the same bits on every target.

The driver registers as `sqlite`, as modernc.org/sqlite and glebarez/go-sqlite do, so a program that imports one of them as well panics at start.

### Rules for the SQL a connection runs

For SQL your program did not write, from an LLM, an agent or a user, open the file a second time with SQLite's own controls as options: `sqlite.WithLimit` (no `ATTACH`, for one), `sqlite.WithAuthorizer`, `sqlite.WithDefensive`, and `sqlite.WithInit` for your setup before they hold. They are SQLite's interfaces, and the driver promises nothing about security with them. [Running SQL from an LLM or a user](docs/guides/untrusted-sql.md) shows the setup, what each option does and costs, what SQLite leaves open, and what to put around it.

## What changes for you

- **No C anywhere.** `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build` from a Mac works, and the binary runs in a `scratch` image.
- **Many writers stop waiting on each other.** When goroutines write at the same time, the driver runs their autocommit `INSERT`, `UPDATE` and `DELETE` statements as one transaction and commits once. Each call still gets its own error, `LastInsertId` and `RowsAffected`, and returns only after the commit, so nothing is less durable. When one statement fails so badly that SQLite rolls back the whole transaction (an IO error, `ON CONFLICT ROLLBACK`, a context that ends while it runs), the statements merged before it fail with `ABORT_ROLLBACK`, and none runs twice. Transactions you open yourself are never merged. [The rules](docs/how-it-works/group-commit.md)
- **Writers queue instead of failing with `database is locked`.** Inside the driver one connection of your program writes a file at a time, and the others queue for it, up to `busy_timeout`, instead of sleeping in SQLite's busy handler. A transaction that reads first and writes later can still fail when another wrote in between, which is why the driver starts a transaction with `BEGIN IMMEDIATE` unless `_txlock=deferred` says otherwise. Other processes still meet SQLite's own locks.
- **Reads cost less.** A call into SQLite is a plain Go call, and on Go 1.27 scanning a number into your variable allocates nothing (a string costs one allocation, its own).
- **Real-time backup is built in.** Every commit reaches S3, R2 or MinIO about a second later, from inside your program. See [Real-time backup to S3](#real-time-backup-to-s3).

## Why you can trust it

- **Tifa builds on it.** Apps made with `tifa new`, from [Tifa](https://github.com/liustack/tifa), the full-stack Go framework, keep their data in this driver.
- **Safety comes first, speed second, memory third.** A change that is faster but could lose a write, return a wrong result or weaken a commit is not taken. Group commit keeps a SAVEPOINT around every merged statement for this reason, though it costs speed.
- **The C is SQLite's, unchanged.** `engine/` holds the 3.54.1 amalgamation as released, checked against its hash (`engine/vendor.sh --verify`). The compile options sit in one file, each with its reason.
- **The Go assembly is made, never written.** LLVM compiles the C, and a generator turns what LLVM writes into Go assembly. It stops on anything it has no rule for, and checks the linked binary. `make check-gen` fails when the checked-in assembly is not what the generator makes from `engine/` today.
- **The numbers show where it loses.** The tables above keep the rows where another driver is faster, and [docs/performance/benchmarks.md](docs/performance/benchmarks.md) says how each run was taken and what else ran on the machine.
- **Every push is tested** on linux/amd64, linux/arm64, darwin/arm64, windows/amd64 and windows/arm64 (with the race detector, except on windows), with the sqlite3 shell writing the same database at the same time, and with processes killed while they write.

## Left out on purpose

- No loadable extensions: SQLite is built without `load_extension`, as the engine is Go assembly with nothing to load a C library into. Built in instead: JSON, FTS5 (full-text search, with a tokenizer for every language and one for Chinese with a dictionary), R*Tree, the math functions and `median` and `percentile`, all compiled into the engine. The packages of `ext/` add regexp, uuid, hash, stats, unicode, csv, series and vec, and `sqlite.WithFunction` adds functions of your own in Go ([Use](#use)).
- No shared cache: `cache=shared` gives an error. SQLite calls shared cache obsolete and advises WAL in its place. Connections that share a cache lock each other at the level of tables and get `database table is locked`, and leaving it out of the build makes SQLite faster. For a memory database that all connections of a pool see, use `file:/name?vfs=memdb`.
- Double-quoted strings are identifiers only (`SQLITE_DQS=0`, as SQLite advises): write string literals in single quotes. SQL moved from mattn/go-sqlite3 or modernc.org/sqlite that writes `WHERE name = "bob"` gets `no such column: "bob"`. Those drivers read `"bob"` as text when no column has that name, so a column name spelled wrong turns into a string, and the query gives a wrong result with no error.
- Other targets (freebsd, 32-bit, riscv64, ...) do not build: the build stops with an error that names the supported ones.

## Documentation

| Doc | Read it when |
| :-- | :-- |
| [Overview](docs/start/overview.md) | You are new to the driver and want to know what it is, how to open a database and which doc to read first |
| [Running SQLite in production: what this driver promises](docs/start/principles.md) | You want to know what the driver promises, what it cannot, and what it will not trade for speed |
| [Go SQLite driver benchmarks: mattn, modernc, ncruces](docs/performance/benchmarks.md) | You want the full numbers, or to run them on your machine |
| [SQLite vs PostgreSQL performance, measured from Go](docs/performance/postgres.md) | You are choosing between SQLite and PostgreSQL for a Go program and want to know which is faster for your workload |
| [Pure Go SQLite without cgo: how this driver is built](docs/how-it-works/architecture.md) | You want to know how C becomes Go assembly, or how group commit works |
| [database is locked](docs/guides/database-is-locked.md) | A write got `database is locked`, or you want to know how to write transactions so that none does |
| [Migrations without locked errors](docs/guides/migrations.md) | You are about to change the schema or backfill data of a database a server is using, and want to know what holds the write lock and for how long |
| [SQLite full-text search in Chinese, Japanese, Korean and other languages](docs/guides/full-text-search.md) | You want a search box that finds what people type, in any language |
| [Open a SQLite database from the command line](docs/guides/shell.md) | You want to look at or fix the database of a running server, with sqlite3's commands, no "database is locked" and the replica kept |
| [When one SQLite file can't keep up with your writes](docs/guides/scaling.md) | Your writes are getting close to what one file takes, and you want to know what limits them and whether more files would help |
| [SQLite -wal file keeps growing: why, and how to keep it small](docs/guides/wal-growth.md) | The `-wal` file is large or keeps growing, or your program holds reads open for long |
| [Concurrent writes to SQLite in Go: group commit](docs/how-it-works/group-commit.md) | You want to know which concurrent writes merge, and what error each gets when one fails |
| [Statement cache](docs/how-it-works/query-cache.md) | You want to know which statements the driver keeps for you, and why a kept one never reads something stale |
| [Back up SQLite to S3 or Cloudflare R2 from a Go program, and restore it](docs/backup/replication.md) | You want a copy of the database in S3, R2 or MinIO, or to restore one |
| [A job queue in SQLite for Go: background jobs without Redis](docs/queue-and-changes/queue.md) | You want emails and webhooks sent in the background, tried again when they fail, and none lost when the process dies |
| [The queue beside RabbitMQ, BullMQ and honker](docs/performance/queue-compared.md) | You want to know whether a queue in the database is enough, with no RabbitMQ and no Redis |
| [Realtime updates and change notifications with SQLite](docs/queue-and-changes/realtime.md) | A page, a dashboard or a cache should change the moment a row is committed, also when another process or the sqlite3 shell wrote it |
| [Keep a search index or cache in step with a table](docs/queue-and-changes/cdc.md) | Each committed change reaches your code, also from other processes and the sqlite3 shell, and none is lost while your program is down |
| [Laravel for Go](docs/guides/laravel-go.md) | You build a Laravel for Go app on SQLite and want this driver and its queue in it |
| [When every core is busy](docs/performance/busy-cores.md) | A read or a write waits tens of milliseconds or more now and then, or you run on one core or two |
| [Running SQL from an LLM or a user](docs/guides/untrusted-sql.md) | Your program runs SQL that an LLM, an agent or a user wrote, or opens a file a user uploaded |
| [Monitor SQLite in a Go program](docs/reference/stats.md) | You want a status page or metrics that show how the database is doing: commits, waits, errors, the WAL, memory, queues and the replica |
| [Find the slow SQL queries in a Go SQLite program](docs/reference/sql-stats.md) | Your program is slow and you want to know which SQL makes it slow, and whether that SQL works or waits |
| [Upstream](docs/reference/upstream.md) | You want to know which SQLite it is, or how it moves to a new one |
| [Changelog](CHANGELOG.md) | You want to know what a release changed before you upgrade |
| [Testing](docs/internals/testing.md), [Commits](docs/internals/commit.md) | You are about to change the code |

## Talk to us

Issues are welcome any time: [open one](https://github.com/liustack/sqlite/issues/new/choose). Tell us what you built, where it hurt, and what should come next. What changes in the driver and what comes next are shared on X: **[@liustack](https://x.com/liustack)**.

## Contributing

liustack/sqlite does not accept pull requests. A change here can reach from SQLite's C, through the generator, to group commit and the replicator, and getting it right takes a lot of context, so every line is written and reviewed by one author. Two ways to help:

- **[Open an issue](https://github.com/liustack/sqlite/issues/new/choose).** Bugs, wrong results, slow queries, confusing errors, unclear docs, ideas. A small program that reproduces it helps more than a patch, and issues shape what gets built next.
- **Fork it.** Under MIT your copy is yours to change and publish. [CONTRIBUTING.md](CONTRIBUTING.md) has the notes for working on a fork.

Security issues go through a private report, not an issue: see [SECURITY.md](SECURITY.md).

## Star History

<a href="https://www.star-history.com/#liustack/sqlite&Date">
 <picture>
   <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=liustack/sqlite&type=Date&theme=dark" />
   <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=liustack/sqlite&type=Date" />
   <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=liustack/sqlite&type=Date" />
 </picture>
</a>

## Thanks

To D. Richard Hipp and the SQLite developers for SQLite, and to musl for the string functions the engine links. To the authors of mattn/go-sqlite3, modernc.org/sqlite and ncruces/go-sqlite3, who showed the ways SQLite can live in Go and whose drivers this one is measured against.

## License

MIT for the code of this repository. SQLite is in the public domain, and musl's code keeps its MIT license. [NOTICE.md](NOTICE.md) says which license covers which path.

SQLite is a registered trademark of Hipp, Wyrick & Company, Inc., and this project is not affiliated with it. The gopher in the banner is a redrawn [Go gopher](https://go.dev/blog/gopher), originally designed by Renee French and used under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
