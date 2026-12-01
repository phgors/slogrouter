# 文件 Target

文件 Target 把日志写入本地文件，按大小或按天轮转，归档后可按保留策略压缩与清理。

## 配置

YAML：

```yaml
targets:
  - type: file
    min_level: info
    categories: ["*"]
    file:
      dir: ./logs
      prefix: app
      daily: true
      max_size_mb: 100
      max_backups: 7
      max_age: 7
      compress: true
      json: false
```

代码：

```go
target, err := slogrouter.NewFileTarget(slogrouter.FileConfig{
	Dir:        "./logs",
	Prefix:     "app",
	Daily:      true,
	MaxBytes:   100 * 1024 * 1024,
	MaxBackups: 7,
	MaxAge:     7,
	Compress:   true,
	JSON:       false,
})
if err != nil {
	panic(err)
}
defer target.Close()
```

| 字段（YAML） | 字段（代码） | 默认值 | 说明 |
| --- | --- | --- | --- |
| `dir` | `Dir` | 必填 | 日志目录，构造时创建（`os.MkdirAll`，权限 `0o755`） |
| `prefix` | `Prefix` | 必填 | 文件名前缀，不得含 `/` 或 `\` |
| `daily` | `Daily` | `false` | 按天命名当前文件，跨天轮转 |
| `max_size_mb` | `MaxBytes` | `100` MiB（YAML 以 MiB 计） | 单个当前文件的大小上限；`<= 0` 取 `100 * 1024 * 1024` |
| `max_backups` | `MaxBackups` | `0`（不限） | 归档最多保留数量；`<= 0` 不限 |
| `max_age` | `MaxAge` | `0`（不限） | 归档最多保留天数；`<= 0` 不限 |
| `compress` | `Compress` | `false` | 归档是否 gzip 压缩 |
| `json` | `JSON` | `false` | JSON 或文本格式 |

## 构造校验与错误

| 情况 | 错误信息 |
| --- | --- |
| `Dir` 或 `Prefix` 为空 | `file: dir and prefix are required` |
| `Prefix` 含 `/` 或 `\` | `file: prefix must not contain path separators` |
| 创建目录失败 | `file: create dir <dir>: <原因>` |

从 YAML 加载时，前两条会先被配置层拦下，错误文本不带 `file: ` 前缀，而是
`file.dir and file.prefix are required` / `file.prefix must not contain path separators`，
并整体带 `targets[i] (type="file"): ` 前缀。

构造时**创建目录但不打开日志文件**：第一个 `Write` 到来时才打开。

## 当前文件命名

| `daily` | 当前文件路径 |
| --- | --- |
| `false` | `<dir>/<prefix>.log` |
| `true` | `<dir>/<prefix>-<YYYY-MM-DD>.log` |

日期按**本地时区**，格式 `2006-01-02`。所以 `daily: true` 时同一目录下每天一个文件，
且在跨天后的第一次写入时自动轮转。

## 何时轮转

每次 `Write` 在持锁状态下判断两件事：

1. **跨天**（仅 `daily: true`）：当前文件句柄的日期不是今天的日期。
2. **超大小**：`当前已写字节数 + 本次写入字节数 > MaxBytes`。

任一成立即先轮转再写入。大小判断是"写入后会超过上限"，所以轮转在写入之前发生：当前文件
的最终大小不会超过 `MaxBytes`，**唯一的例外是单条记录本身的编码长度就超过 `MaxBytes`**
（此时轮转后写入仍会超出），那样的大小上限应通过调大 `max_size_mb` 解决。

## 轮转与归档

轮转步骤（持锁）：

1. 关闭当前文件，已写字节数归零。
2. 若当前文件存在，重命名为归档名。
3. 后台协程按需压缩归档、执行保留策略。
4. 打开新的当前文件。

归档名格式：

```text
<当前文件路径>.<YYYYMMDD-HHMMSS.mmm>.bak
<当前文件路径>.<YYYYMMDD-HHMMSS.mmm>-1.bak    同一毫秒内第二次轮转
<当前文件路径>.<YYYYMMDD-HHMMSS.mmm>-2.bak    依次递增
```

不压缩时为 `.bak`，压缩后为 `.bak.gz`。举例：

```text
logs/app.log                                  // 当前文件（daily: false）
logs/app.log.20261201-101500.123.bak          // 归档
logs/app.log.20261201-101500.123.bak.gz       // 压缩后的归档

logs/app-2026-12-01.log                       // 当前文件（daily: true）
logs/app-2026-12-01.log.20261202-000001.000.bak.gz
```

同一毫秒内多次轮转时追加 `-1`、`-2`，不会互相覆盖。

## 轮转状态图

```mermaid
stateDiagram-v2
    [*] --> Closed
    Closed --> Open: Write 触发 ensureOpen 打开当前文件
    Open --> Open: 未超 MaxBytes 且未跨天
    Open --> Rotating: 写入后会超过 MaxBytes，或 daily 且日期变化
    Rotating --> Open: 关闭当前文件、重命名为归档、打开新文件
    Rotating --> Open: 后台 postRotate 压缩归档并按保留策略清理
    Open --> Closed: Close()
    Closed --> Closed: Write 返回 os.ErrClosed
```

## 压缩与保留策略

轮转后，实际的重命名已经完成，压缩与清理在**后台协程**里进行，不阻塞写入：

1. 若 `compress: true`，把归档 gzip 压缩为 `<归档名>.gz`。压缩成功后删除原 `.bak`；
   压缩失败时保留原归档（保留策略照常执行）。
2. 清理过期归档：
   - `max_age > 0`：删除修改时间早于 `now - max_age*24h` 的归档。
   - `max_backups > 0`：按文件名升序，删除最旧的 `总数 - max_backups` 个。

识别归档文件用严格正则，**只清理本 Target 前缀的归档**，不会碰目录里其他前缀的归档：

| 模式 | 识别规则 |
| --- | --- |
| `daily: true` | `^<prefix>-\d{4}-\d{2}-\d{2}\.log(\.\d{8}-\d{6}\.\d{3}(-\d+)?)?\.bak(\.gz)?$` |
| `daily: false` | `^<prefix>\.log(\.\d{8}-\d{6}\.\d{3}(-\d+)?)?\.bak(\.gz)?$` |

正则锚定了扩展名与时间戳结构，所以 `app` 的清理不会误删 `app-api.log...` 或
`application.log...` 这类相似前缀的文件。反过来说，**手工改过名的归档不在清理范围内**。

`max_age` 的"天"按固定 24 小时计算，不是自然日。

## 派生副本共享写状态

`logger.With(...)` 与 `logger.WithGroup(...)` 会为 handler 型 Target 生成派生副本。文件
Target 的派生副本共享同一份写状态（文件句柄、已写字节数、日期、关闭标记），因此：

- 多个子 Logger 并发写的是同一个文件句柄，不会互相覆盖。
- 大小上限按**总写入量**判断，而不是每个副本各自计数。
- 在任一派生副本上 `Close()` 等价于关闭整个 Router 的文件写状态。

这份共享状态由内部互斥锁保护，文件 Target 可以安全地被多个 goroutine 并发使用。

## 关闭后写入

`Close()` 之后的写入返回 `os.ErrClosed`，文件保持关闭，不会静默重开。`Close()` 是幂等的，
重复调用返回 `nil`。

由于 `slog` 的 `Handle` 把 Target 错误原样返回给调用方（`logger.Info` 会忽略它，但
`logger.Handler().Handle(...)` 能看到），关闭后的写入不会导致 panic，只是丢日志并返回错误。

## 自定义底层 handler

`FileTarget.WithCustomHandler(h slog.Handler)` 把底层 handler 换成 `h`，用于自定义格式
（例如改写时间字段、脱敏）。替换后 `Handle` 完全走 `h`：

```go
target, err := slogrouter.NewFileTarget(slogrouter.FileConfig{Dir: "./logs", Prefix: "app"})
if err != nil {
	panic(err)
}

var buf bytes.Buffer
target.WithCustomHandler(slog.NewJSONHandler(&buf, &slog.HandlerOptions{
	ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.String("ts", a.Value.Time().Format(time.RFC3339Nano))
		}
		return a
	},
}))
```

注意：

- 必须在**首次写入前**调用，它不是并发安全的。
- 传入的 handler 自行负责输出目标。上例替换后日志写进 `buf`，不再写
  `<dir>/<prefix>.log`，轮转、归档与保留策略也随之失效。
- `FileTarget` 本身不实现 `io.Writer`，不能把它直接传给 `slog.NewJSONHandler`。
  需要保留轮转能力时不要替换 handler。

## 与 lumberjack 的关系

若需要第三方轮转实现，可用 `NewLumberjackTarget(lj, jsonFormat, opts...)` 把
`*lumberjack.Logger` 包装成 Target：

```go
target := slogrouter.NewLumberjackTarget(&lumberjack.Logger{
	Filename:   "./logs/app.log",
	MaxSize:    100,
	MaxBackups: 7,
	MaxAge:     7,
	Compress:   true,
}, false)
```

它返回 `*WriterTarget`：轮转与保留策略由 lumberjack 负责，级别过滤仍由 Rule 负责。
`WriterTarget` 不是 `Closer`，关闭需自行处理 `lumberjack.Logger`。

## 相关页面

- 字段与校验总表：[配置参考](../configuration.md)
- 派生与传播语义：[路由与分发](../routing.md)
- 并发模型与关闭：[生产注意事项](../production.md)
