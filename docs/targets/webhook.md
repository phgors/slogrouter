# webhook Target（汇聚目标）

webhook Target 把日志先缓冲到内存，再按批次以 JSON 数组 POST 到 HTTP 地址。它是汇聚
目标（Sink）的内置实现，投递语义是 **at-most-once**：日志调用方永不阻塞，发送失败的批次
丢弃并通过错误回调报告，不重试。

## 配置

YAML：

```yaml
targets:
  - type: webhook
    min_level: error
    categories: ["db."]
    webhook:
      url: https://logs.example.com/ingest
      headers:
        Authorization: Bearer <token>
      timeout: 5s
      batch_size: 50
      flush_interval: 1s
```

代码：

```go
webhook := slogrouter.NewWebhookTarget(
	slogrouter.WebhookConfig{
		URL:     "https://logs.example.com/ingest",
		Headers: map[string]string{"Authorization": "Bearer <token>"},
		Timeout: 5 * time.Second,
	},
	slogrouter.WithBatchSize(50),
	slogrouter.WithFlushInterval(time.Second),
	slogrouter.WithErrorHandler(func(err error) {
		// 投递失败或队列满时调用；在此接入监控或指标。
		log.Println("webhook 投递失败:", err)
	}),
)
defer webhook.Close()
```

`NewWebhookTarget` 返回 `*SinkTarget`，选项同时接受路由选项（`Option`）与汇聚选项
（`SinkOption`），其他类型被忽略。

| 字段（YAML） | 字段（代码） | 默认值 | 说明 |
| --- | --- | --- | --- |
| `url` | `URL` | 必填 | 必须以 `http://` 或 `https://` 开头（YAML 层校验） |
| `headers` | `Headers` | 空 | 附加请求头，可覆盖默认的 `Content-Type` |
| `timeout` | `Timeout` | `5s` | 单次 HTTP 请求超时；`<= 0` 取 5s |
| `batch_size` | `WithBatchSize(n)` | `50` | 每批最大条目数；`n <= 0` 忽略 |
| `flush_interval` | `WithFlushInterval(d)` | `1s` | 定时刷写周期；`d <= 0` 忽略 |

YAML 层的 `url` 校验只在加载配置时执行。直接用代码构造时，URL 合法性**不在构造时校验**，
错误在首次发送时经 `ErrorHandler` 报告（非法地址得到 `webhook: invalid url`）。

## 队列与刷写

```mermaid
sequenceDiagram
    participant C as 日志调用方 goroutine
    participant S as SinkTarget
    participant Q as 后台 loop goroutine
    participant F as 发送函数 / HTTP
    C->>S: Handle(record)
    S->>S: closed? -> 返回 os.ErrClosed
    S-->>C: 非阻塞入队；满 -> onErr(ErrQueueFull) 并丢弃
    Q->>F: len(buf) >= batchSize -> flush
    Q->>F: ticker 到期 -> flush
    F-->>Q: 失败 -> onErr(err)，批次丢弃不重试
    C->>S: Close()
    S->>Q: close(stopCh)
    Q->>Q: 非阻塞排空队列
    Q->>F: flush 剩余条目
    Q-->>S: wg.Done
```

### 入队

`Handle` 把记录转换为条目后**非阻塞**入队。队列容量固定 1024 条，满了就丢弃新条目并回调
`ErrQueueFull`，`Handle` 仍然返回 `nil`。

也就是说：**日志调用方不会因为对端变慢而被阻塞**。代价是队列满时新日志静默丢失（除非装了
错误回调）。

### 触发刷写的三个条件

1. 缓冲条目数达到 `batch_size`。
2. 刷写间隔 `flush_interval` 到期（ticker）。
3. `Close()`：停止接收后非阻塞排空队列，把剩余条目作为最后一批送出。

每次刷写以 `context.WithTimeout(5s)` 调用发送函数。缓冲为空或发送函数为 `nil` 时直接
返回。

## 载荷格式

批次序列化为 JSON 数组，每项是 `Entry` 的 JSON 形式（`Entry` 没有 json tag，字段名即 Go
字段名）：

```json
[
  {
    "Time": "2026-12-01T10:00:00Z",
    "Level": "ERROR",
    "Category": "db.mysql",
    "Message": "连接池耗尽",
    "Attrs": {
      "category": "db.mysql",
      "user": "alice",
      "g.a": "1"
    }
  }
]
```

| 字段 | 说明 |
| --- | --- |
| `Time` | 记录时间，RFC 3339（`time.Time` 默认序列化）；记录时间为零值时取转为条目的时刻 |
| `Level` | 级别文本，如 `"DEBUG"`、`"INFO"`、`"WARN"`、`"ERROR"`；带偏移的自定义级别也输出为文本 |
| `Category` | 记录里的 `category` 属性；缺失时取默认分类 `application` |
| `Message` | 日志消息 |
| `Attrs` | 扁平化的属性键值对象，分组键用 `.` 连接（如 `g.a`）；值为原生的 JSON 类型（数字仍是数字） |

`Attrs` 里通常也保留 `category` 键：非 handler 型 Target 收到的折叠记录带分类，转换条目时
不会把它剔除。所以分类在两处出现，`Category` 字段是便利字段，`Attrs` 是完整属性集合。

## HTTP 请求

- 方法 `POST`，请求体是上面的 JSON 数组。
- `Content-Type: application/json` 先设置，然后逐条叠加 `headers`，因此 `headers` 里的
  `Content-Type` 会覆盖默认值。
- 每个 Target 创建一个 `http.Client` 并复用，连接复用依赖响应体被完整排空——实现里先
  `io.Copy(io.Discard, resp.Body)` 再关闭。
- 响应状态码 `>= 300` 视为失败，错误为
  `webhook: unexpected status <code>`。
- 请求错误不包含 URL（地址里可能带凭据），只报网络层原因，如 `webhook: post: ...`。

## 投递语义与错误

### at-most-once

每个批次**最多发送一次**。发送失败时批次丢弃，通过错误回调报告一次，不重试。

选这个语义的原因：日志库的首要职责是不拖慢业务。失败重试会把故障放大（对端不可用时积压
更多数据），投递保证应由对端的幂等与监控兜底。需要更强保证时，把 webhook 指向支持
幂等写入的接收端，并在应用侧另建可靠的审计通道。

### ErrQueueFull

队列满时回调的哨兵错误：

```go
var ErrQueueFull = errors.New("slogrouter: sink queue full")
```

用 `errors.Is(err, slogrouter.ErrQueueFull)` 判定。它表示"本批日志被丢弃，因为缓冲区已满"，
通常意味着对端持续不可用或流量超出容量规划。

### ErrorHandler 的调用线程

`WithErrorHandler(fn)` 注册的回调会在两种线程上**同步**执行：

| 触发场景 | 执行线程 |
| --- | --- |
| 队列满 | 日志调用方 goroutine（`Handle` 内） |
| 发送失败 | 后台刷写 goroutine |

因此回调必须并发安全且**不阻塞**。它也不能调用 `Close()`：`Close()` 会等待后台协程退出，
而发送失败时后台协程正在回调里，形成死锁。

## Close 与容量

`Close()` 的保证：

1. 停止接收新条目（此后的 `Handle` 返回 `os.ErrClosed`）。
2. 非阻塞排空队列中已入队的条目。
3. 把剩余条目组成最后一批送出，然后等待后台协程退出。

因此 `Close()` 返回时，**已入队的条目都已尝试发送完毕**。排空后的全部剩余条目合并成
**一个批次**送出（不是按 `batch_size` 拆成多批），所以对端持续无响应时 `Close()` 最长
等待约为两个刷写窗口（关闭调用时正在进行的刷写 + 排空后的最后一批），即约 10 秒量级。

`Close()` 幂等，重复调用返回 `nil`。

关停顺序建议：先 `Close()` Router 触发各 Target 关闭，再退出进程，让最后一批日志有
机会送达。

容量规划：

| 参数 | 含义 | 建议 |
| --- | --- | --- |
| 队列容量 1024 条 | 固定值，由 `batch_size` 与调用速率共同决定积压上限 | 高峰期每秒日志数 × 容忍的抖动秒数应小于 1024 |
| `batch_size` | 单批最大条目数 | 与接收端单次请求体上限匹配，50–500 常见 |
| `flush_interval` | 定时刷写周期 | 越大越省请求，但低流量时日志延迟相应增加 |

队列满不是错误状态，是设计内的降级：日志被丢弃，`ErrQueueFull` 通过回调告知调用方。

## 自定义汇聚目标

`SinkTarget` 也可以直接接收自定义发送函数，不只是 webhook：

```go
target := slogrouter.NewSinkTarget(
	func(ctx context.Context, entries []slogrouter.Entry) error {
		// 投递到 Kafka、对象存储或任意外部系统；返回错误表示本批失败。
		return client.Send(ctx, entries)
	},
	slogrouter.WithBatchSize(100),
	slogrouter.WithErrorHandler(func(err error) { metrics.Inc(err) }),
)
```

发送函数收到的是内部缓冲的**拷贝**，可以安全保留或修改。它不得调用目标的 `Close()`，否则
死锁。

## 相关页面

- 字段与校验总表：[配置参考](../configuration.md)
- 折叠记录与传播语义：[路由与分发](../routing.md)
- 并发与关闭：[生产注意事项](../production.md)
