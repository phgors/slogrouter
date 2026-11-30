# ADR-0001：偏离原始需求文档的决策

- 状态：已接受
- 日期：2026-12-01

## 背景

实现依据一份外部需求文档（README 草稿 + 完整源码清单）。该文档的代码无法直接编译（`target_syslog.go` 使用了 `filepathBase` 却未导入 `path/filepath`），逐行核对后还发现多处真实缺陷：

1. 子 Logger 的分类失效：`slog.With(slog.String("category", "db.mysql"))` 的值存在 handler 的预设属性里，分类解析只查日志记录，结果被路由成 `application`，且输出里出现两个 `category`。
2. 预设属性重复输出：底层 handler 已通过 `WithAttrs` 预格式化一次，`Handle` 又把同一批属性追加进记录。
3. 分组嵌套翻倍：`WithGroup` 在派生时已对底层 handler 调用一次，`Handle` 里又调用一次，输出变成 `g.g`。
4. `FileTarget` 派生副本数据竞争：`withHandler` 浅拷贝整个 Target，互斥锁与已写字节数各自独立，两个副本并发写同一个文件句柄。
5. `SinkTarget` 关闭后 panic：后台协程 `close` 了通道，此后任何写入都是 send on closed channel；队列满时回调的错误是 `context.DeadlineExceeded`，语义误导。
6. `facility: kern` 被静默替换为 `local0`（数值 0 被当作"未设置"），且缺少 `mail`、`syslog`、`cron` 等标准设施。
7. 热路径分配：每条日志对每个 Target 调一次 `applyHandlerContext`。
8. webhook 响应体未排空即关闭，连接无法复用。

处理原则：保持文档的公开 API、文件布局与行为契约，修复全部缺陷；设计层面的取舍记录于本 ADR，具体规格见 [design.md](../design.md)。

## 决策

### D1 预设属性与分组走"原生回放"，非 handler 型 Target 折叠进记录

Router 记录有序的 `With`/`WithGroup` 操作序列。handler 型 Target（console、file、`HandlerTarget`、`WriterTarget`）在派生时把操作按序回放到底层 `slog.Handler`，记录本身不重复追加；非 handler 型 Target（syslog、sink、discard、自定义 Target）在分发时把预设属性折叠进记录，键带分组前缀（`g.a`）。

备选方案是全部折叠进记录，实现更简单，但 JSON 输出里的分组会退化为扁平键。console 与 file 是最主要的 Target，用户期望 `WithGroup` 产生真正的嵌套对象，因此选择原生回放。

代价：`FileTarget` 的写状态（锁、文件句柄、已写字节数）下沉到派生副本共享的 `fileSink`，不再随 Target 拷贝。

### D2 分类解析优先级：调用点 > 预设属性 > context > 默认值

多个来源并存时，越靠近调用点越优先：调用点属性 > 子 Logger 的预设属性（多个时后者覆盖）> `WithCategory` 写入的 context > 默认分类 `application`。位于 `WithGroup` 之后的预设属性属于分组内（键为 `g.category`），不参与分类解析。

### D3 syslog 懒连接

构造时不做任何网络 I/O；首次写入时连接，写失败则关闭连接、重连一次并重发。原始文档在构造时立刻拨号，TCP 场景下 syslog 服务未启动会让整个应用的配置加载失败，与"日志目标不应拖垮应用启动"的预期相悖。`NewSyslogTarget` 保留 `(target, error)` 签名，错误只用于参数校验。

### D4 Sink / Webhook 采用 at-most-once，新增 `ErrQueueFull`

发送失败的批次丢弃并通过 `ErrorHandler` 回调，不重试、不阻塞日志调用方；队列满时丢弃新条目并回调导出的哨兵错误 `ErrQueueFull`。`Close` 后停止接收、把已缓冲的条目刷完，且不再关闭通道，彻底消除 send on closed channel。

不重试的理由：日志库的首要职责是不拖慢业务；重试会放大故障（对端不可用时积压），投递保证应由对端系统的幂等与监控兜底。

### D5 YAML 配置严格校验

以下情况报错而非静默容忍：`targets` 缺失或为空列表（全部 `enabled: false` 则允许，视为显式意图）；出现与 `type` 不匹配的专属块（如 `type: file` 下出现 `webhook:`）；`console.stream` 不是 `stdout`/`stderr`；`webhook.url` 非 http/https。严格校验把拼写错误和配置漂移拦在启动阶段，而不是运行一段时间后才发现日志去了错误的地方。

### D6 设施全表，`kern` 不可选

补齐 RFC 5424 的全部标准设施；`SyslogFacility` 的零值仍是 `kern`，因此构造时把零值当作"未设置"替换为 `local0`，YAML 层显式拒绝 `kern`（保留给内核）。

## 后果

- 实现与原始文档的代码清单不再逐行一致，公开 API、文件布局与行为契约保持一致。
- 关闭任意派生 handler 等价于关闭整个 Router（Target 实例或写状态在派生副本间共享）。
- 自定义 Target 若未内嵌 `HandlerTarget`，收到的是折叠后的记录（分组为扁平键），文档需说明这一点。
- 汇聚目标的投递保证是 at-most-once，文档需明确说明并引导用户通过 `ErrorHandler` 接入监控。
