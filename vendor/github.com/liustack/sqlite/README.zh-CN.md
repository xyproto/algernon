<!-- translatedFrom: 7540efb02153 -->
<h1 align="center"><img src="assets/brand/sqlite-banner.png" alt="SQLite driver for Go"></h1>

<p align="center"><b>全网最快的 cgo-free SQLite 驱动，完全兼容 Go 的 <code>database/sql</code>。<br>自带数据实时备到 Cloudflare R2，让你的应用在单台 VPS 上也能稳定可靠。<br>并发写按顺序排队，<code>database is locked</code> 只代表真过载，不再是运气不好。</b></p>

<p align="center">
  <a href="README.md">English</a> · 简体中文 ·
  <a href="docs/performance/benchmarks.zh-CN.md">基准测试</a> ·
  <a href="docs/how-it-works/architecture.md">工作原理</a> ·
  <a href="docs/start/principles.zh-CN.md">原则</a>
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

给数据放在 SQLite 里、又想保持纯 Go 的 Go 程序用：一个静态二进制，在哪台机器上都能交叉编译，构建和容器里都不需要 C 编译器。以前这样做要牺牲速度，现在落在后面的反而是 cgo 驱动。

> liustack/sqlite 还在 v0.3，到 v1 之前 API 可能还会变。

## 还有什么拦着你在服务器上用 SQLite？

| 你担心的 | 实测 |
| :-- | :-- |
| `database is locked` | 256 个 goroutine 连写 30 秒，0 次 locked，mattn 269 次（[怎么做到的](docs/guides/database-is-locked.zh-CN.md)） |
| 一次只能一个写入者 | 64 个 goroutine、`synchronous=FULL`，每秒 54,149 次写，mattn 804 次（[合并提交](docs/how-it-works/group-commit.zh-CN.md)） |
| 数据只在一台机器上 | 每次提交约一秒后就在 R2 里。换台机器从旧机器停下的地方接着跑，上线删错了数据，一个调用就能拿到删之前的一份拷贝（[复制](docs/backup/replication.zh-CN.md)） |
| 后台任务得上 Redis 或 RabbitMQ | 每条消息落盘后调用才返回：64 个 goroutine 每秒发布 31,785 条，RabbitMQ 仲裁队列 17,809 条，取走 15,458 条，它是 18,976 条（[队列](docs/performance/queue-compared.zh-CN.md)） |
| PostgreSQL 更快 | 按主键读一行 3.8 µs，通过 pgx 连的 PostgreSQL 51 µs。调用返回前已落盘的写基本打平，64 个 goroutine 时每秒 48,700 次对 29,500 次（[对比](docs/performance/postgres.zh-CN.md)） |
| cgo | 不用 cgo，不用 C 编译器，按主键读一行 3.83 µs，mattn（cgo）7.36 µs（[基准测试](#基准测试)） |

数字测自 linux/amd64，AMD EPYC 7B13，4 核。剩下的就是你的业务了。

## 为什么有它

做 [Tifa](https://github.com/liustack/tifa) 的时候，我想让每个应用都打成一个 Go 二进制，拷到一台小 VPS 上就能跑。数据要放在 SQLite 里，CGO 又必须关掉，不然交叉编译和 `scratch` 镜像就都没了。

现有的纯 Go 驱动为此付出了速度。modernc 把 SQLite 的 C 翻译成 Go，ncruces 把它当 WebAssembly 跑，两个都比 cgo 驱动慢。所以我让 LLVM 把 SQLite 原本的 C 直接编译成 Go 汇编，一直磨到落在后面的变成 cgo 驱动。

## 基准测试

每次操作的耗时，越低越好，取 6 轮的中位数。每行最好的那个，95% 置信区间和别的驱动都不重叠时才加粗。全部用 WAL、`synchronous=NORMAL`，每个驱动的设置都核对过一致。

<!-- bench:readme-linux-amd64 -->
**linux/amd64**（AMD EPYC 7B13，Go 1.27.4，提交 `1a16efb`）：

| 场景 | liustack/sqlite | [mattn](https://github.com/mattn/go-sqlite3)（cgo） | [modernc](https://gitlab.com/cznic/sqlite) | [ncruces](https://github.com/ncruces/go-sqlite3) |
| :-- | --: | --: | --: | --: |
| 插入一行 | 23.0 µs | 22.7 µs | 25.7 µs | 23.6 µs |
| 一个事务插入 1000 行 | **1.44 ms** | 1.60 ms | 2.13 ms | 1.81 ms |
| 按主键读一行 | **3.86 µs** | 7.34 µs | 9.24 µs | 7.02 µs |
| 读 10 万行 | **34.5 ms** | 82.4 ms | 76.4 ms | 54.0 ms |
| 连表加分组 | 2.84 ms | 2.83 ms | 4.77 ms | 4.75 ms |
| 查一个用户和他的 400 条评论 | **471 µs** | 859 µs | 1.10 ms | 821 µs |
| 读 100 行 200 KB 的文本 | 8.93 ms | 8.15 ms | 9.09 ms | 9.11 ms |
| 按主键读，4 线程 | **1.33 µs** | 2.03 µs | 3.44 µs | 2.05 µs |
| 8 个 goroutine 同时插入 | **9.80 µs** | 21.8 µs | 25.6 µs | 23.1 µs |
| 64 个 goroutine 同时插入 | **3.25 µs** | 22.2 µs | 28.6 µs | 27.4 µs |
| 64 个 goroutine 同时插入，`synchronous=FULL` | **28.3 µs** | 3.87 ms | 9.18 ms | 1.34 ms |
<!-- /bench:readme-linux-amd64 -->

<!-- bench:readme-darwin-arm64 -->
**darwin/arm64**（Apple M4，Go 1.27.5，提交 `3c2a8c7`）：

| 场景 | liustack/sqlite | [mattn](https://github.com/mattn/go-sqlite3)（cgo） | [modernc](https://gitlab.com/cznic/sqlite) | [ncruces](https://github.com/ncruces/go-sqlite3) |
| :-- | --: | --: | --: | --: |
| 插入一行 | 6.11 µs | 5.89 µs | 7.22 µs | 6.94 µs |
| 一个事务插入 1000 行 | **473 µs** | 546 µs | 731 µs | 560 µs |
| 按主键读一行 | **1.10 µs** | 1.94 µs | 2.78 µs | 2.04 µs |
| 读 10 万行 | **13.8 ms** | 29.5 ms | 29.7 ms | 20.4 ms |
| 连表加分组 | 1.26 ms | **1.12 ms** | 2.61 ms | 1.84 ms |
| 查一个用户和他的 400 条评论 | **203 µs** | 366 µs | 556 µs | 340 µs |
| 读 100 行 200 KB 的文本 | 3.54 ms | **3.34 ms** | 3.76 ms | 3.61 ms |
| 按主键读，10 线程 | **1.10 µs** | 1.47 µs | 1.70 µs | 2.32 µs |
| 8 个 goroutine 同时插入 | **3.07 µs** | 6.67 µs | 7.85 µs | 40.5 µs |
| 64 个 goroutine 同时插入 | **1.16 µs** | 9.48 µs | 4.83 ms | 80.7 µs |
<!-- /bench:readme-darwin-arm64 -->

和 C 写的 SQLite 在同一台机器上比：SQLite(C) 是直接调用 SQLite 的 C 程序，liustack/sqlite(直接调用) 不经过 `database/sql` 直接调驱动，两列 `database/sql` 像普通程序一样读写。多个写者同时写时更快，是因为驱动把它们的提交合成一次。

<!-- bench:readme-through-linux-amd64 -->
**linux/amd64**（AMD EPYC 7B13，Go 1.27.4，提交 `e6b1daf`）：

**吞吐量**：所有线程加起来每秒完成多少次读或写，文件是 WAL 模式、10 万行，越高越好：

| 基准 | SQLite(C) | liustack/sqlite(直接调用) | liustack/sqlite(database/sql) | mattn(database/sql) |
| :-- | --: | --: | --: | --: |
| 1 个线程，每次按主键读一行 | 194k reads/s ±1% | **389k reads/s** ±1% | 298k reads/s ±1% | 107k reads/s ±1% |
| 8 个线程，每次按主键读一行 | 1294k reads/s ±11% | 1341k reads/s ±5% | 1060k reads/s ±10% | 492k reads/s ±8% |
| 64 个线程，每次按主键读一行 | 1117k reads/s ±10% | **1368k reads/s** ±6% | 980k reads/s ±4% | 495k reads/s ±7% |
| 1 个线程，每次按主键读一行，整个文件在缓存里 | 246k reads/s ±2% | **828k reads/s** ±4% | 523k reads/s ±3% | 122k reads/s ±1% |
| 8 个线程，每次按主键读一行，整个文件在缓存里 | 1776k reads/s ±1% | **2536k reads/s** ±6% | 1463k reads/s ±15% | 530k reads/s ±7% |
| 64 个线程，每次按主键读一行，整个文件在缓存里 | 1496k reads/s ±10% | **2239k reads/s** ±8% | 1431k reads/s ±12% | 370k reads/s ±5% |
| 8 个线程照上面读，同时另有 8 个线程在写 | 1243k reads/s ±11% | 1135k reads/s ±8% | 714k reads/s ±10% | 176k reads/s ±4% |
| 8 个线程，每次插入一行，同时另有 8 个线程在读 | 2290 writes/s ±23% | 16661 writes/s ±10% | **29007 writes/s** ±10% | 16224 writes/s ±6% |
| 64 个线程，每次插入一行，`synchronous=FULL` | 886 writes/s ±6% | 59754 writes/s ±2% | 59569 writes/s ±3% | 905 writes/s ±8% |

<!-- /bench:readme-through-linux-amd64 -->

别的驱动还赢的地方：全在 SQLite 内部算的活（连表），本驱动跑的是同一份 C，只是变成了 Go 汇编，还有读大文本。读和多写为什么更快、各驱动的版本、怎么自己再跑一遍，见 [docs/performance/benchmarks.zh-CN.md](docs/performance/benchmarks.zh-CN.md)。

## 并发写不再报 `database is locked`

SQLite 同一时刻只让一个连接写。别的驱动里，其余连接在 SQLite 的忙等里抢锁，一直抢不到的那个等满 `busy_timeout` 就报 `database is locked`，而同样的负载下别的连接只等几毫秒。这里同一个进程的写者按到达顺序排队，一次写只有在排在它前面的写加起来超过 busy timeout（默认 5 秒）时才会报 `database is locked`，也就是写入速度真的超过了磁盘能提交的速度。

打开数据库，要设的就这一行：

```go
db, err := sqlite.Open("app.db")
```

驱动把文件设成 WAL 模式（读和写互不等待），事务用 `BEGIN IMMEDIATE` 开始。

- **单独一句写**（用 `db.Exec` 执行 `INSERT`、`UPDATE` 或 `DELETE`）不用再做什么。同时到达的写会一起提交。
- **先读后写的事务**在 `BEGIN` 时先排队拿到写锁，所以不会写到一半失败：

  ```go
  func buy(ctx context.Context, db *sql.DB, item, qty int) error {
  	tx, err := db.BeginTx(ctx, nil) // 在这里排队拿写锁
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

  SQLite 自己是把事务当成读者开始的。到第一句写时，只要别的连接正拿着写锁，或者在它读之后提交过，就会马上报 `database is locked`。把超时调长也没用。想要回这种行为，在数据库的名字里写 `_txlock=deferred`。
- **提示：只读的事务标一下只读。** `db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})` 不拿写锁，也不用等任何写者。不在事务里的读（`db.Query`）什么都不用做。普通的 `db.Begin()` 在 `BEGIN` 时就会拿写锁，即使后面只读：它结束之前，所有写者都等它，别的这样开始的事务也等它。一个跑得久的（比如报表）会让它们等满 `busy_timeout`（默认 5 秒）后拿到 `database is locked`。

什么情况下还会碰上，碰上了怎么办：见 [database is locked](docs/guides/database-is-locked.zh-CN.md)。

<!-- bench:readme-contention-linux-amd64 -->
**linux/amd64**（AMD EPYC 7B13，Go 1.27.4，提交 `1a16efb`）：

**最慢的一次写**（一个事务，或一条自动提交的语句），以及每项 30 秒里有多少次写报 `database is locked`：

| 负载 | liustack/sqlite | [mattn](https://github.com/mattn/go-sqlite3) (cgo) | [modernc](https://gitlab.com/cznic/sqlite) | [ncruces](https://github.com/ncruces/go-sqlite3) |
| :-- | --: | --: | --: | --: |
| 64 个 goroutine 同时各插入一行 | 19.3 ms | 4.77 s | 4.23 s | 81.1 ms |
| 事务，64 个 goroutine，`_txlock=immediate` | 20.8 ms | 4.73 s | 3.23 s | 174 ms |
| 事务，64 个 goroutine，immediate，每个事务里做 2 ms 的事 | 159 ms | 5.01 s，42 次锁错误 | 5.01 s，91 次锁错误 | 1.74 s |
| 事务，64 个 goroutine，immediate，`synchronous=FULL` | 90.3 ms | 5.01 s，272 次锁错误 | 5.01 s，258 次锁错误 | 4.24 s |
| 事务，256 个 goroutine，immediate，每个事务里做 1 ms 的事 | 316 ms | 5.01 s，254 次锁错误 | 5.07 s，207 次锁错误 | 4.54 s，1 次锁错误 |

<!-- /bench:readme-contention-linux-amd64 -->

这里的事务先读两行再改它们，事务里做的事拿着写锁。各项场景、中位数和每秒写入数见 [docs/performance/benchmarks.zh-CN.md](docs/performance/benchmarks.zh-CN.md#很多写者同时写)。

## 实时备份到 S3

你的数据比机器活得久。每次提交约一秒后就在 R2 里，所以 VPS 没了，新机器从它停下的地方接着跑，上线时误删了数据，一个调用就能拿到删之前的一份拷贝。用 R2 的话，通常在免费额度内。

打开数据库，在它上面启动复制，之后每次提交约一秒就传到 S3、Cloudflare R2 或 MinIO：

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

用 `sql.Open("sqlite", "app.db")` 打开的库也一样复制。在任何东西写库之前调用 `Start`，`db.Close()` 结束复制。换一台新机器，同样这几行就把数据库带回来：`Start` 发现库是空的，把副本恢复进去。上线出了问题，一个调用就能把之前某个时间的库拷成一个单独的文件，默认至少能回到一天前，再用新的写入把要的数据要回来：

```go
p, err := replica.RestoreFile(ctx, "before.db", replica.Store{URL: url}, replica.At(t))
```

- **写入从不等上传。** 存储慢了或者连不上，写入不会变慢，也不会失败。改动先存在数据库旁边的磁盘上，存储一恢复就传上去。
- **不用多部署任何东西。** 它就是你程序里的一个包，部署的还是那一个二进制，旁边不用再跑别的进程。
- **恢复时每个文件都核对**，再跑一遍 `PRAGMA integrity_check`，已经在那里的数据库从不被覆盖。
- **`replica.SyncCommit()` 让每次写都等到进了存储再返回**，给那些写入必须先存好才能回复的程序用。

怎么配置、怎么看之前的状态和换机器、副本落后多少、有哪些限制：[复制](docs/backup/replication.zh-CN.md)。

## 后台任务就放在你的 SQLite 文件里

请求返回之后再发邮件、调 webhook，失败了自动重试，进程死了也一条不丢。消息就是你数据库里的行，所以不用跑 Redis 或 RabbitMQ，它们和你的数据在同一份备份、同一份副本里。

```go
q, err := queue.New(ctx, db, "emails")
if err != nil {
	return err
}

// 在某个请求里：
if err := q.Publish(ctx, []byte("ada@example.com")); err != nil {
	return err
}

// 在一个和程序同寿命的 goroutine 里：
err = q.Consume(ctx, func(ctx context.Context, m *queue.Message) error {
	return send(ctx, string(m.Body)) // nil：处理完了。error 或 panic：过一会儿再来
})
```

- **和你自己的写入一起发布。** `q.PublishTx(ctx, tx, body)` 把消息放进你的事务里提交：订单和它的邮件要么都在，要么都不在。消息中间件做不到这一点。
- **崩溃不丢东西。** 发布了的消息和任何一次提交一样牢靠。处理函数失败或 panic，过一会儿再跑一遍，试满 20 次的消息成为死信，`Dead` 列出来，`Requeue` 放回去。一个进程死了，下一个进程在 30 秒内接手它的消息。
- **同样安全时和 RabbitMQ 一个速度级别，不是处处更快。** 单条发布更多，消费者少的时候取走的差不多。两边每个消费者都拿着 100 条时，RabbitMQ 清积压的速度是这个队列的 1.4 到 4 倍，而处理持续的流量，这个队列的速度是 RabbitMQ 的 1.4 到 2.2 倍（[对比](docs/performance/queue-compared.zh-CN.md)）。
- **只在一台机器上。** 队列是一个文件里的一张表。程序跑在多台机器上，就得用消息中间件。

订阅、死信、队列留什么、有哪些限制：[放在数据库里的队列](docs/queue-and-changes/queue.zh-CN.md)。

## 安装

```sh
go get github.com/liustack/sqlite
```

支持 Go 1.26.6 以及 Go 1.27 的所有补丁版本。不需要 cgo，也不用 C 编译器，`CGO_ENABLED=0` 就能构建，和普通 Go 代码一样交叉编译。

Go 的补丁版本出来当天就能用，也是当天就测。只有 Go 的新小版本（下一个是 Go 1.28，Go 每年 2 月和 8 月各发一个）在核对完之前会挡住构建。核对从它的第一个候选版开始，Go 正式发布后 1 到 2 天内，驱动会发补丁版放开。等不及的话，加 `-tags sqlite_anygo` 照样能构建，风险自担。原因见 [Go 版本](docs/reference/upstream.zh-CN.md#go-versions)。

支持 linux、darwin、windows 的 amd64 和 arm64。在其他平台上构建会在编译时停下，错误里写明支持的平台。

## 使用

```go
import "github.com/liustack/sqlite"

db, err := sqlite.Open("app.db")
```

`db` 就是 `database/sql` 的 `*sql.DB`，服务器上要用的设置已经选好了：

- **WAL 模式**，读和写互不等待。这个模式记在文件里，最新的提交在旁边的 `app.db-wal` 里：只拷 `app.db` 可能漏掉它们，备份请用 `VACUUM INTO` 或[内置的备份](#实时备份到-s3)。转不了的文件（比如所在目录不可写）按它原来的模式打开。打开这个文件的程序必须都在同一台机器上，所以 WAL 不适合网络盘上的文件：`_pragma=journal_mode(delete)` 保留 SQLite 的回滚日志。
- **`BEGIN IMMEDIATE`**，事务先排队拿到写锁（见[并发写不再报 `database is locked`](#并发写不再报-database-is-locked)）。只读的事务用 `sql.TxOptions{ReadOnly: true}` 开。
- **`busy_timeout` 是 5 秒**：调用等锁超过这么久才报 `database is locked`。`_pragma=busy_timeout(10000)` 把它改成 10 秒。
- **`synchronous=FULL`**，SQLite 自己的设置：提交同步到磁盘以后调用才返回。在 macOS 上，同步不会让硬盘把缓存写出去，要它写出去用 `_pragma=fullfsync(1)`。
- **最多 128 个连接的连接池**，空闲时留着，空闲满 5 分钟才关。`database/sql` 自己只留 2 个，也不设上限，所以 goroutine 一多它就不停地关连接再开，一阵突发的请求会各开一个连接，每个带着最多 2 MB 的页缓存。

按 `database/sql` 平常的写法，打开的也是同一个数据库，设置一样：

```go
import (
	"database/sql"

	"github.com/liustack/sqlite"
)

db, err := sql.Open("sqlite", "app.db")
if err != nil {
	return err
}
err = sqlite.OptimizePool(db) // 上面说的连接池
```

不调 `OptimizePool`，连接池就是 `database/sql` 自己的。`OptimizePool` 还会先连一次，打不开的名字在这里就报错，和 `sqlite.Open` 一样，`sqlite.Open` 就是把这几行合成一行。`*sql.DB` 是某个库替你打开的话，`sqlite.OptimizePool(db)` 也给它配上同样的连接池。

名字可以是文件名、`:memory:` 或 [SQLite URI](https://sqlite.org/uri.html)。想选别的，就在名字里写：`_pragma=name(value)` 在每个新连接上执行一条 PRAGMA（`file:app.db?_pragma=synchronous(NORMAL)`，或者用 `_pragma=journal_mode(delete)` 要回滚日志），`_txlock=deferred` 让事务像 SQLite 那样开始。之后在 `db` 上设的也算数：同时到达的写要各有一个连接才会一起提交，所以同时写的 goroutine 超过 128 个的程序，把连接池调大（`db.SetMaxOpenConns(256)` 和 `db.SetMaxIdleConns(256)`）能写得更多，代价是每个读过数据的连接多占 2 MB。其余见 [pkg.go.dev](https://pkg.go.dev/github.com/liustack/sqlite)。

SQLite 靠统计信息决定一条查询怎么执行。统计信息只有 `ANALYZE` 会收集，数据变了它也不会自己更新。交给 `PRAGMA optimize` 维护就行：程序启动时跑一次 `db.Exec("PRAGMA optimize=0x10002")`，之后定期跑 `db.Exec("PRAGMA optimize")`（比如每天一次，以及 `CREATE INDEX` 之后）。它只分析需要的表，每个索引只抽样读一部分，期间占着写锁，所以一个从没有过统计信息的大库，第一次跑可能让写入等上几秒。完整的 `ANALYZE` 统计最准，但要在写锁下读完整个库，适合在没有写入的时候跑。`_pragma=optimize` 会被拒绝，因为它会在每个连接打开时运行。

SQLite 给的错误是 `*sqlite.Error`。用 `errors.As` 取出来，`Code()` 和 `ExtendedCode()` 给出它的[错误码](https://sqlite.org/rescode.html)，比如 `sqlite.BUSY`、`sqlite.CONSTRAINT_UNIQUE`。

Go 写的 SQL 函数、聚合函数、窗口函数、排序规则和虚拟表在打开数据库时给出，这样连接池里的每个连接都有：

```go
db, err := sqlite.Open("app.db",
	sqlite.WithFunction("reverse", 1, reverse, sqlite.Deterministic),
	sqlite.WithAggregate("mode", 1, newMode),
	sqlite.WithCollation("fold", fold),
	sqlite.WithModule("files", connectFiles))
```

`sqlite.Register` 把它们交给之后打开的每个数据库，用 `sql.Open` 打开的也算。函数或虚拟表出错、panic 只让它所在的语句失败，连接不受影响。

常用函数在 `ext/` 下的包里现成可用：[`regexp`](https://pkg.go.dev/github.com/liustack/sqlite/ext/regexp)（`REGEXP` 运算符、`regexp_like`、`regexp_substr`、`regexp_replace`）、[`uuid`](https://pkg.go.dev/github.com/liustack/sqlite/ext/uuid)、[`hash`](https://pkg.go.dev/github.com/liustack/sqlite/ext/hash)（md5、sha1、sha256、sha512、crc32）、[`stats`](https://pkg.go.dev/github.com/liustack/sqlite/ext/stats)（方差和标准差）、[`unicode`](https://pkg.go.dev/github.com/liustack/sqlite/ext/unicode)（任何文字的大小写转换，和不分大小写的排序规则）、[`csv`](https://pkg.go.dev/github.com/liustack/sqlite/ext/csv)（把 CSV 文件当表查）、[`series`](https://pkg.go.dev/github.com/liustack/sqlite/ext/series)（`generate_series`）和 [`vec`](https://pkg.go.dev/github.com/liustack/sqlite/ext/vec)（向量距离，找出和一个 embedding 最近的行）。每个包是一个 option，`sqlite.Join` 能把几个合成一个交出去：

```go
sqlite.Register(sqlite.Join(regexp.Option(), uuid.Option()))
```

全文检索（[FTS5](https://sqlite.org/fts5.html)，带适用于各种语言的分词器 `multilingual1`、用词典切中文的 `chinese1` 和 [`search`](docs/guides/full-text-search.zh-CN.md) 包）、空间索引（[R*Tree](https://sqlite.org/rtree.html)）、[数学函数](https://sqlite.org/lang_mathfunc.html)，以及 `median` 和 `percentile`（[percentile](https://sqlite.org/percentile.html)）都已编进来，不用导入什么。数学函数在每个平台上算出的位都一样。

驱动注册的名字是 `sqlite`，和 modernc.org/sqlite、glebarez/go-sqlite 一样，所以同时导入其中一个的程序启动时会 panic。

### 给一条连接跑的 SQL 定规则

程序没写过的 SQL（LLM、agent 或用户写的），就把文件再打开一次，带上 SQLite 自己的几个开关，它们都是 option：`sqlite.WithLimit`（比如不许 `ATTACH`）、`sqlite.WithAuthorizer`、`sqlite.WithDefensive`，还有在它们生效之前跑你自己设置的 `sqlite.WithInit`。它们是 SQLite 的接口，驱动不借它们承诺任何安全。[运行 LLM 或用户写的 SQL](docs/guides/untrusted-sql.zh-CN.md) 讲怎么设、每个 option 做什么、代价是什么、SQLite 留着哪些口子，以及外面还要加什么。

## 对你有什么不同

- **全程没有 C。** 在 Mac 上 `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build` 就行，出来的二进制能直接跑在 `scratch` 镜像里。
- **多个写入方不再互相等。** 几个 goroutine 同时写时，驱动把它们自动提交的 `INSERT`、`UPDATE`、`DELETE` 放进一个事务，只提交一次。每次调用照样拿到自己的错误、`LastInsertId` 和 `RowsAffected`，并且提交完才返回，持久性一点不打折。某条语句的失败让 SQLite 回滚了整个事务时（IO 错误、`ON CONFLICT ROLLBACK`、执行中 context 结束），排在它前面合并的语句一起失败，拿到 `ABORT_ROLLBACK`，没有哪条会跑第二遍。你自己开的事务从不合并。[规则](docs/how-it-works/group-commit.zh-CN.md)
- **写入方排队，不再动不动报 `database is locked`。** 驱动里同一个文件同一时刻只有你程序的一个连接在写，其余的排队等（最多等 `busy_timeout`），不在 SQLite 的忙等里睡。先读后写的事务，如果中间有别人写过，还是会失败，所以驱动用 `BEGIN IMMEDIATE` 开始事务，除非写了 `_txlock=deferred`。别的进程照样遵守 SQLite 自己的锁。
- **读更省。** 调 SQLite 就是一次普通的 Go 函数调用，在 Go 1.27 上把数字读进你的变量不分配内存（字符串只分配它自己那一次）。
- **自带实时备份。** 每次提交约一秒后就到了 S3、R2 或 MinIO，在你的程序里完成。见[实时备份到 S3](#实时备份到-s3)。

## 凭什么信它

- **Tifa 建在它上面。** 用 `tifa new` 新建的应用都用这个驱动存数据（[Tifa](https://github.com/liustack/tifa) 是全栈 Go 框架）。
- **稳定和安全第一，速度第二，内存第三。** 更快但可能丢写入、返回错结果或削弱提交的改动，一律不做。合并提交给每条合并的语句都包一个 SAVEPOINT，就是这个原因，哪怕它拖慢速度。
- **C 是 SQLite 原版，一个字没改。** `engine/` 放的是 3.54.1 发布版的合并源码，按哈希核对（`engine/vendor.sh --verify`）。编译选项集中在一个文件里，每条都写了理由。
- **Go 汇编是生成的，从不手写。** LLVM 编译 C，生成器把 LLVM 的输出改写成 Go 汇编。遇到没有规则的东西就停下，还会核对链接后的二进制。仓库里的汇编和生成器按 `engine/` 现在生成的不一致时，`make check-gen` 会失败。
- **数字里留着输掉的地方。** 上面的表保留了别的驱动更快的行，[docs/performance/benchmarks.zh-CN.md](docs/performance/benchmarks.zh-CN.md) 写明了每次怎么测的、测的时候机器上还跑着什么。
- **每次推送都测**，linux/amd64、linux/arm64、darwin/arm64、windows/amd64、windows/arm64（除 windows 外开着竞态检测），还测 sqlite3 命令行同时写同一个库，以及写到一半杀掉进程。

## 有意不做的

- 没有可加载扩展：SQLite 编译时去掉了 `load_extension`，因为引擎是 Go 汇编，没有能装进 C 库的地方。内置的有：JSON、FTS5（全文检索，带适用于各种语言的分词器和一个用词典切中文的分词器）、R*Tree、数学函数，以及 `median` 和 `percentile`，都编进了引擎。`ext/` 下的包另外提供 regexp、uuid、hash、stats、unicode、csv、series 和 vec，自己的函数用 `sqlite.WithFunction` 拿 Go 写（[使用](#使用)）。
- 没有共享缓存：`cache=shared` 会报错。SQLite 官方说共享缓存已经过时，建议改用 WAL。共用一份缓存的连接会按表互相加锁，报 `database table is locked`，而且编译时去掉它，SQLite 会更快。想让池里所有连接看到同一个内存数据库，用 `file:/name?vfs=memdb`。
- 双引号只表示标识符（`SQLITE_DQS=0`，SQLite 官方的建议）：字符串字面量请用单引号。从 mattn/go-sqlite3 或 modernc.org/sqlite 迁过来的 SQL，写了 `WHERE name = "bob"` 的会报 `no such column: "bob"`。那两个驱动在找不到叫 bob 的列时把 `"bob"` 当成字符串，于是列名拼错也会变成字符串，查询不报错，只是结果错了。
- 其他平台（freebsd、32 位、riscv64 等）构建不了：构建会报错，错误里写着支持哪些平台。

## 文档

| 文档 | 什么时候读 |
| :-- | :-- |
| [概览](docs/start/overview.zh-CN.md) | 第一次接触这个驱动，想知道它是什么、怎样打开数据库、先读哪一篇文档 |
| [在生产环境跑 SQLite：这个驱动保证什么](docs/start/principles.zh-CN.md) | 想知道驱动保证什么、保证不了什么、哪些东西不拿来换速度 |
| [Go SQLite 驱动基准测试：mattn、modernc、ncruces](docs/performance/benchmarks.zh-CN.md) | 想看完整数据，或者在自己机器上跑一遍 |
| [SQLite 和 PostgreSQL 性能对比：从 Go 实测](docs/performance/postgres.zh-CN.md) | 正在给 Go 程序在 SQLite 和 PostgreSQL 之间做选择，想知道在你的负载下哪个更快 |
| [不用 cgo 的纯 Go SQLite：这个驱动是怎么做的](docs/how-it-works/architecture.zh-CN.md) | 想知道 C 怎么变成 Go 汇编，或者合并提交怎么工作 |
| [database is locked](docs/guides/database-is-locked.zh-CN.md) | 有写操作报了 `database is locked`，或者想知道事务怎么写才不会碰上 |
| [改表结构，写入不报 locked](docs/guides/migrations.zh-CN.md) | 你要给一个正在被服务使用的数据库改表结构或回填数据，想知道什么会占着写锁、占多久 |
| [SQLite 全文检索：中文、日文、韩文和其他语言](docs/guides/full-text-search.zh-CN.md) | 想要一个搜索框，不管用户打什么语言都找得到 |
| [从命令行打开 SQLite 数据库](docs/guides/shell.zh-CN.md) | 想查看或修一修正在运行的服务的数据库，用 sqlite3 的命令，不报 "database is locked"，副本照常保留 |
| [一个 SQLite 文件写不动了怎么办](docs/guides/scaling.zh-CN.md) | 写入量快到一个文件的上限，想知道是什么在限制它，拆成多个文件有没有用 |
| [SQLite 的 -wal 文件越涨越大：原因和让它变小的办法](docs/guides/wal-growth.zh-CN.md) | `-wal` 文件很大或一直在涨，或者程序会长时间开着读 |
| [Go 里并发写 SQLite：合并提交](docs/how-it-works/group-commit.zh-CN.md) | 想知道并发写入哪些会合并、失败时各自拿到什么错误 |
| [语句缓存](docs/how-it-works/query-cache.zh-CN.md) | 想知道驱动替你留下哪些语句，以及留下的语句为什么不会读到旧东西 |
| [用 Go 程序把 SQLite 备份到 S3 或 Cloudflare R2，并恢复](docs/backup/replication.zh-CN.md) | 想把数据库复制到 S3、R2 或 MinIO，或者从副本恢复 |
| [Go 里用 SQLite 做任务队列：不用 Redis 的后台任务](docs/queue-and-changes/queue.zh-CN.md) | 想在后台发邮件、调 webhook，失败了自动重试，进程死了也一条不丢 |
| [队列和 RabbitMQ、BullMQ、honker 对比](docs/performance/queue-compared.zh-CN.md) | 想知道不上 RabbitMQ、不上 Redis，只用数据库里的队列够不够 |
| [用 SQLite 做实时更新和变化通知](docs/queue-and-changes/realtime.zh-CN.md) | 一行提交了，页面、看板或缓存马上跟着变，别的进程和 sqlite3 命令行写的也算 |
| [让搜索索引或缓存跟一张表保持一致](docs/queue-and-changes/cdc.zh-CN.md) | 每个提交了的改动都会交给你的代码，别的进程和 sqlite3 命令行写的也算，程序停着时也不丢 |
| [Laravel for Go](docs/guides/laravel-go.zh-CN.md) | 用 SQLite 做 Laravel for Go 应用，想在里面用这个驱动和它的队列 |
| [所有核都忙的时候](docs/performance/busy-cores.zh-CN.md) | 读或写偶尔要等几十毫秒以上，或者只在一两个核上跑 |
| [运行 LLM 或用户写的 SQL](docs/guides/untrusted-sql.zh-CN.md) | 程序要跑 LLM、agent 或用户写的 SQL，或者要打开用户上传的文件 |
| [在 Go 程序里监控 SQLite](docs/reference/stats.zh-CN.md) | 想在状态页或监控里看数据库过得怎么样：提交、等待、错误、WAL、内存、队列和副本 |
| [找出 Go SQLite 程序里的慢 SQL 查询](docs/reference/sql-stats.zh-CN.md) | 程序慢了，想知道是哪条 SQL 拖慢的，它是自己在干活还是在等别人 |
| [上游](docs/reference/upstream.zh-CN.md) | 想知道用的是哪个 SQLite，或者怎么升级到新版 |
| [更新记录](CHANGELOG.md)（英文） | 升级前想知道这一版改了什么 |
| [Testing](docs/internals/testing.md)、[Commits](docs/internals/commit.md)（英文） | 准备改代码 |

## 联系我们

随时欢迎提 issue：[新建一个](https://github.com/liustack/sqlite/issues/new/choose)。用它做了什么、哪里不好用、下一步该做什么，都可以说。推荐你关注公众号 liustack，也欢迎你来 X 上聊：**[@liustack](https://x.com/liustack)**。驱动有什么变化、接下来做什么，都会在公众号和 X 同步更新。

关注微信公众号「liustack」：AI 创业机会、独立开发见解、AI 实战与工具，第一时间推送。微信扫码，或搜一搜「liustack」：

<p align="center">
  <img src="https://raw.githubusercontent.com/liustack/sqlite/main/assets/wechat-qrcode.png" width="420" alt="微信公众号 liustack" />
</p>

## 参与

liustack/sqlite 不接受 pull request。这里改一处，可能从 SQLite 的 C 一路牵动到生成器、合并提交和复制，做对需要大量上下文，所以每一行都由作者一个人写和审。可以这样帮忙：

- **[提 issue](https://github.com/liustack/sqlite/issues/new/choose)。** bug、结果不对、查询慢、看不懂的报错、写得不清楚的文档、想法。一个能复现的小程序比一个补丁更有用，issue 决定接下来做什么。
- **fork 它。** 按 MIT 许可，你的副本随你改、随你发布。在 fork 上开发的说明见 [CONTRIBUTING.md](CONTRIBUTING.md)。

安全问题请私下报告，不要提公开 issue，见 [SECURITY.md](SECURITY.md)。

## Star History

<a href="https://www.star-history.com/#liustack/sqlite&Date">
 <picture>
   <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=liustack/sqlite&type=Date&theme=dark" />
   <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=liustack/sqlite&type=Date" />
   <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=liustack/sqlite&type=Date" />
 </picture>
</a>

## 致谢

感谢 D. Richard Hipp 和 SQLite 的开发者写了 SQLite，感谢 musl 提供引擎链接的字符串函数。感谢 mattn/go-sqlite3、modernc.org/sqlite、ncruces/go-sqlite3 的作者，他们探出了 SQLite 在 Go 里的几条路，本驱动也是拿它们来比的。

## 许可

本仓库的代码用 MIT 许可。SQLite 属于公有领域，musl 的代码保留它的 MIT 许可。哪个路径归哪个许可，见 [NOTICE.md](NOTICE.md)。

SQLite 是 Hipp, Wyrick & Company, Inc. 的注册商标，本项目与其没有关联。横幅里的地鼠是重新绘制的 [Go gopher](https://go.dev/blog/gopher)，原作者 Renee French，按 [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/) 授权使用。
