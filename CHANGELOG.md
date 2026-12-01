# 变更记录

本文件记录 slogrouter 的版本变更，格式遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，
版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

## [0.1.0] - 2026-12-01

首个版本：受 Yii2 `yii\log\Target` 启发的 `log/slog` 多目标路由类库。

### 新增

- 路由核心：`RouterHandler` 实现 `slog.Handler`，持有有序 Target 列表，按声明顺序分发；
  `WithAttrs` / `WithGroup` 派生；`Close` 依次关闭实现 `Closer` 的 Target 并返回第一个错误。
- 路由规则：`Rule`（最低级别、包含模式、排除模式、独占）与选项
  `WithMinLevel` / `WithCategories` / `WithExcept` / `WithFinal`。
- 分类路由：`CategoryKey`、`DefaultCategory`、`WithCategory`、`CategoryFromContext`；
  分类来源优先级为调用点属性 -> 顶层预设属性 -> context -> 默认分类，来自 context 或默认
  值且记录中无 `category` 键时注入分类。
- 分类模式匹配：`*` 匹配全部、以 `.` 结尾为前缀匹配、其余匹配精确分类及其子级；排除模式
  优先于包含模式。
- 传播差异：handler 型 Target（console、file、`HandlerTarget`、`WriterTarget`）在派生时
  把预设属性与分组原生回放到下层 `slog.Handler`；非 handler 型 Target（syslog、汇聚目标、
  discard、自定义）收到折叠记录，分组属性展开为 `g.a` 形式的扁平键。
- `DiscardTarget`：丢弃匹配日志，常配合 `WithFinal(true)` 过滤噪音。
- `HandlerTarget`：把任意 `slog.Handler` 包装成 Target。
- `WriterTarget` 与 `NewLumberjackTarget`：把任意 `io.Writer` 或 `lumberjack.Logger` 包装
  成 Target；内置 handler 的最低级别设为 `DEBUG`，级别过滤交给 Rule。
- `FileTarget`：按大小或按天轮转，当前文件名 `prefix.log` / `prefix-YYYY-MM-DD.log`，
  归档名带毫秒时间戳（同一毫秒内追加 `-1`、`-2` 去重），可选 gzip 压缩，按 `MaxBackups`
  与 `MaxAge` 清理；写状态下沉到派生副本共享；`Close` 后写入返回 `os.ErrClosed`。
- `SyslogTarget`：RFC 5424 风格报文（PRI、UTC RFC3339Nano 时间戳、主机名、应用名、PID、
  分类作为 MSGID、属性和消息），severity 四档映射，设施全表（kern 零值按 local0 处理），
  懒连接，写失败后重连一次并重发，关闭后返回 `os.ErrClosed`。
- `SinkTarget`：按批次大小或刷写间隔异步发送，队列容量 1024 条，非阻塞入队，队列满丢弃
  新条目并回调 `ErrQueueFull`；发送失败回调错误且不重试（at-most-once）；`Close` 排空
  队列、刷写最后一批并等待后台协程退出。
- `WebhookTarget`（`NewWebhookTarget`）：把批次序列化为 JSON 数组 POST 到 HTTP 地址，
  默认 `Content-Type: application/json` 可由 `Headers` 覆盖，状态码 `>= 300` 视为失败，
  响应体排空以复用连接，错误信息不包含 URL。
- YAML 配置：`LoadFromFile` / `LoadFromReader` / `BuildRouter`，`Config`、`TargetConfig`
  与各专属块结构；未知字段拒绝（`KnownFields(true)`）；空输入报 `log config is empty`。
- 内置目标类型：`console`（别名 `stdout`）、`file`、`syslog`、`webhook`、`discard`，
  类型名大小写不敏感。
- 严格校验：`targets` 缺失或为空、`type` 缺失、专属块与类型不匹配、`console.stream`
  非法、`file.dir`/`file.prefix` 缺失或前缀含路径分隔符、`syslog` 设施未知或为 `kern`、
  `webhook.url` 缺失或协议非法、`min_level` 无法解析、未知类型，全部在构建阶段报错，
  错误带 `targets[下标] (type=类型): ` 前缀。
- 构建失败回滚：单个 Target 构建失败时关闭此前已构建的 `Closer`。
- 自定义 Target：`RegisterTargetFactory` 注册工厂（内置类型不可覆盖），自定义类型通过
  `params` 节点传参，`params` 缺失时得到零值 `yaml.Node`。
- 中文使用文档（`docs/`）：快速开始、配置参考、路由与分发、文件 / syslog / webhook、
  自定义 Target、Go API、生产注意事项，含 Mermaid 图。
- 文档自检：`doclinks_test.go` 校验 README 与 `docs/**/*.md` 的相对链接与锚点、README
  目录树与仓库结构一致、`docs/README.md` 链接到 `docs/` 下每一页。

[0.1.0]: https://github.com/phgors/slogrouter/releases/tag/v0.1.0
