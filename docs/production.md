# 生产注意事项

本页汇总上线前需要确认的语义：并发模型、关闭顺序、投递保证、错误处理与容量规划。

## 并发模型

Router 本身**不串行化**对 Target 的调用：同一个 Router 被多个 goroutine 共用时，各 Target
的 `Handle` 会被并发调用。Router 自己没有共享可变状态——`With`/`WithGroup` 派生时创建新
副本，`Handle` 只读 `targets` 与 `ops`。

| 组件 | 共享状态 | 保护方式 | 后台协程 |
| --- | --- | --- | --- |
| `RouterHandler` | 无（派生创建新副本） | 不可变 | 无 |
| 文件 Target 的写状态 | 文件句柄、已写字节数、路径、日期、关闭标记 | 互斥锁 | 轮转后的压缩与清理 |
| `SyslogTarget` | 连接、关闭标记 | 互斥锁 | 无 |
| `SinkTarget` | 关闭标记、停止信号、队列 | 原子布尔；停止信号只关一次；队列从不关闭 | 刷写循环（`Close` 等待） |
| 自定义工厂注册表 | 注册表 | 读写锁 | 无 |
| `WriterTarget` / `HandlerTarget` | 无 | 由底层 handler / `io.Writer` 保证 | 无 |

结论：内置 Target 可以安全地并发使用。**自定义 Target 必须自行保证并发安全**——Router
不会替它加锁。

## 优雅关闭

Router 的 `Close` 是优雅关闭的入口：按 Target 声明顺序调用所有 `Closer`，返回第一个错误，
并继续关闭其余 Target。

各 Target 的关闭行为：

| Target | `Close` 行为 |
| --- | --- |
| `FileTarget` | 关闭当前文件，标记写状态关闭；之后的写入返回 `os.ErrClosed` |
| `SyslogTarget` | 关闭连接，标记关闭；之后的 `Handle` 返回 `os.ErrClosed` |
| `SinkTarget` / webhook | 停止接收、排空队列、刷写最后一批、等待后台协程退出 |
| `DiscardTarget` | 不是 `Closer`，跳过 |
| `WriterTarget` / `HandlerTarget` | 不是 `Closer`，跳过（写入端由调用方管理） |
| 自定义 Target | 若实现 `Closer` 则被调用 |

### 在任意派生 handler 上调用等价于关闭整个 Router

```go
router := slogrouter.New(fileTarget, webhookTarget)
logger := slog.New(router)

scoped := logger.With("component", "worker")

// 这一句关闭的是整个 Router：fileTarget 与 webhookTarget 都会被关闭。
_ = scoped.Handler().(*slogrouter.RouterHandler).Close()
```

原因：派生只创建新的 Target **副本**，而真正持有资源的实例或写状态在副本间共享。文件
Target 的派生副本共用同一个写状态；syslog 与汇聚目标则直接共用同一实例。因此无论从哪个
派生 handler 触发，关闭都是全局的、且每个 Target 只真正关闭一次（各自幂等）。

实践中建议：**只在应用退出路径上调用一次 `defer router.Close()`**，不要把它绑定到请求
作用域的 handler 上——那样会提前关掉全局目标。

### 关闭顺序与刷写

`Close` 严格按声明顺序执行，因此把汇聚目标放在列表末尾，它会在其他 Target 关闭之后再刷写
最后一批。顺序由此带来的实际影响是：先关闭的目标先释放资源，而返回的错误永远是**第一个**
失败的目标的错误。

汇聚目标的 `Close` 会等待刷写完成。如果进程还有未完成的业务，建议：

```mermaid
sequenceDiagram
    participant App as 应用
    participant R as Router
    participant F as 文件 Target
    participant W as webhook Target
    App->>R: Close()
    R->>F: Close()（关闭文件）
    F-->>R: nil
    R->>W: Close()（排空队列并刷写最后一批）
    W-->>R: nil（最长等待每次 5s）
    R-->>App: 返回第一个错误
```

## 投递语义：at-most-once

**汇聚目标（含 webhook）是 at-most-once**：每个批次最多发送一次，失败即丢弃。

| 情形 | 行为 |
| --- | --- |
| 队列未满 | 条目入队，`Handle` 返回 `nil`，不等待发送 |
| 队列满（1024 条） | 丢弃新条目，回调 `ErrQueueFull`，`Handle` 仍返回 `nil` |
| 发送失败 | 该批次丢弃，回调发送错误，**不重试** |
| 单次发送超时 | 5 秒超时，视为失败并丢弃 |

为什么这样设计：日志库的首要职责是不拖慢业务。失败重试会把故障放大（对端不可用时积压
更多数据），而投递保证应由对端的幂等与监控兜底。

要获得可观测性，务必注册 `ErrorHandler`：

```go
slogrouter.WithErrorHandler(func(err error) {
	if errors.Is(err, slogrouter.ErrQueueFull) {
		metrics.Inc("log_dropped_queue_full")
		return
	}
	metrics.Inc("log_send_failed")
	log.Printf("日志投递失败: %v", err)
})
```

回调是**同步**执行的：队列满时在日志调用方 goroutine 上，发送失败时在后台刷写 goroutine
上。因此它必须并发安全、足够快地返回，并且**绝不能调用 `Close()`**（会死锁）。

文件与 syslog 目标没有队列，是同步写入：`Handle` 返回时已尝试写入，错误直接返回给 Router
（Router 只保留第一个错误并继续分发）。

## 错误处理

### Router 的错误策略

- `Enabled`：任一 Target 的 `Enabled` 为 `true` 即返回 `true`；无 Target 时为 `false`。
- `Handle`：遍历全部匹配 Target，记录**第一个**错误，其余错误丢弃，最终返回它。
- 一条 Target 失败**不会**中断后续分发（除非该 Target `final: true` 且命中）。
- `slog.Logger.Info` 一类方法忽略 `Handle` 的返回值；需要感知失败时用
  `logger.Handler().Handle(ctx, record)` 或依赖 Target 自身的错误回调。

### 关闭后的写入

| Target | 关闭后 `Handle` 返回 |
| --- | --- |
| 文件 Target | `os.ErrClosed` |
| `SyslogTarget` | `os.ErrClosed` |
| `SinkTarget` | `os.ErrClosed` |

都不会 panic，也不会静默重开资源。

### 错误判定

可判定的错误都是哨兵或包装了标准错误，用 `errors.Is` 判断：

```go
errors.Is(err, slogrouter.ErrQueueFull) // 队列满
errors.Is(err, os.ErrClosed)            // 目标已关闭
```

## 日志次序与丢失点

一条日志从产生到落地，可能在这里丢失或变形：

```mermaid
flowchart LR
    A["业务调用 logger.Info"] --> B{"Router.Enabled 为 true？"}
    B -- 否 --> Z1["slog 直接短路，不构造记录"]
    B -- 是 --> C["匹配 Target"]
    C --> D1["文件：同步写入"]
    C --> D2["syslog：同步写入，失败重连一次"]
    C --> D3["汇聚：非阻塞入队"]
    D3 --> E{"队列满？"}
    E -- 是 --> Z2["丢弃 + ErrQueueFull"]
    E -- 否 --> F["后台刷写"]
    F --> G{"发送成功？"}
    G -- 否 --> Z3["丢弃 + ErrorHandler，不重试"]
    G -- 是 --> H["到达对端"]
```

已知的限制：

- 汇聚目标异步发送，但刷写在单个后台协程里**同步串行**执行，所以成功送达的批次之间保持
  产生顺序；某一批失败被丢弃后，后续批次仍按序发送。
- syslog 的 UDP 网络本身不保证顺序与送达；TCP 下同一连接内的写入顺序即调用顺序。
- 文件写入由互斥锁串行，顺序与 `Handle` 调用顺序一致。

## 资源与容量规划

| 资源 | 数值 | 调整方式 |
| --- | --- | --- |
| 汇聚队列容量 | 1024 条（固定） | 不可配置；用 `batch_size` 与 `flush_interval` 控制积压速度 |
| 单批最大条目 | 默认 50 | `WithBatchSize(n)` / `batch_size` |
| 刷写周期 | 默认 1s | `WithFlushInterval(d)` / `flush_interval` |
| 单次刷写超时 | 5s（固定） | 不可配置 |
| webhook 请求超时 | 默认 5s | `WebhookConfig.Timeout` / `timeout` |
| syslog 拨号超时 | 3s（固定） | 不可配置 |
| 文件大小上限 | 默认 100 MiB | `MaxBytes` / `max_size_mb` |
| 文件归档数量/天数 | 默认不限 | `MaxBackups` / `MaxAge` |

### 磁盘

- `max_backups` 与 `max_age` 都为 0 时归档**永不被清理**。生产环境至少设置其中一个。
- 启用 `compress: true` 可显著缩小归档；压缩在后台进行，不阻塞写入。
- 轮转发生在写入之前，单个当前文件的最终大小通常不超过 `max_size_mb`；只有单条记录本身
  的编码长度超过上限时才会超出，此时应调大 `max_size_mb`。

### syslog

- 默认 UDP，不保证送达与顺序。需要可靠性时切 `tcp`，并确认接收端按 `\n` 分帧。
- UDP 单报文有大小限制（典型 8 KB 以内安全），属性很多的长日志可能被截断或丢弃；这类
  日志应走文件或 webhook。

### webhook

- 队列满意味着对端持续失败或流量超出规划。`ErrQueueFull` 是扩容量或降级通道的信号。
- `batch_size` 要匹配接收端的单请求体上限。
- `flush_interval` 越大越省请求，但低流量时日志延迟相应增加。

## 上线检查清单

- [ ] 进程退出路径上有一次 `router.Close()`（`defer` 或信号处理里）。
- [ ] 汇聚目标注册了 `ErrorHandler`，`ErrQueueFull` 与发送失败都接了监控。
- [ ] 文件目标设置了 `max_backups` 或 `max_age`，磁盘有监控。
- [ ] syslog 的 `network`/`address` 与目标环境一致，接收端已按 `\n` 分帧。
- [ ] webhook 地址、鉴权头与接收端单请求体上限匹配。
- [ ] 自定义 Target 已做并发安全处理，并在需要时实现幂等的 `Close`。
- [ ] 配置在启动阶段加载失败会让进程退出（而不是带着空 Router 继续跑）。
- [ ] `min_level` 与 `categories` 的组合已在预发验证：没有日志该去文件却只进了控制台。

## 相关页面

- 路由与分发细节：[路由与分发](routing.md)
- 各 Target 的行为：[文件](targets/file.md)、[syslog](targets/syslog.md)、
  [webhook](targets/webhook.md)
- 自定义 Target 的并发责任：[自定义 Target](custom-target.md)
