# 配置参考

YAML 是声明路由的主要方式。本页列出全部字段、默认值、解析规则与严格校验的错误信息；
所有内容对照源码 `config.go` 核对。

## 根结构

```yaml
targets:
  - type: console
    min_level: info
  - type: file
    categories: ["db."]
    file:
      dir: ./logs
      prefix: app
```

根结构只有 `targets` 一个键，其下的列表顺序就是**分发顺序**。每条目标由通用字段与一个
专属块组成。

解码器启用了 `KnownFields(true)`：根、每条 Target、每个专属块里的未知字段都会在加载阶段
报错，错误前缀为 `decode yaml log config: `。这能把拼写错误拦在启动期，而不是运行一段
时间后才发现日志去了错误的地方。

## 通用字段

每条 Target 都可使用以下字段：

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `type` | 字符串 | 必填 | Target 类型，去空白并转小写后比较，即大小写不敏感；`stdout` 是 `console` 的别名 |
| `enabled` | 布尔 | `true` | 为 `false` 时跳过该 Target，但配置仍会被完整校验 |
| `min_level` | 字符串 | `info` | 最低级别，写法见[级别写法](#级别写法) |
| `categories` | 字符串列表 | 空（匹配全部） | 包含模式，写法见[路由与分发](routing.md) |
| `except` | 字符串列表 | 空 | 排除模式，优先于包含模式 |
| `final` | 布尔 | `false` | 为 `true` 时命中后停止向后续 Target 分发 |

`type` 为空会报错 `type is required`；未注册的未知类型报 `unsupported target type %q`。

`targets` 缺失、为 `null` 或为空列表都会报 `targets: at least one target is required`；
但给出非空列表而全部 `enabled: false` 是允许的，得到一个丢弃一切日志的 Router。

## 专属块与类型

每条 Target 最多只能带一个专属块，且必须与 `type` 匹配：

| `type` | 允许的专属块 | 必填 |
| --- | --- | --- |
| `discard` | 无 | — |
| `console`、`stdout` | `console` | 可选（省略时用默认值） |
| `file` | `file` | 必填 |
| `syslog` | `syslog` | 可选（省略时全部使用默认值） |
| `webhook` | `webhook` | 必填 |
| 自定义类型 | 仅 `params` | 可选 |

出现与 `type` 不匹配的专属块时报 `unexpected %q section for type %q`，例如 `type: file`
下写 `webhook:` 会得到 `unexpected "webhook" section for type "file"`。内置类型不接受
`params`（会报 `unexpected "params" section for type "discard"`）。

## console 块

```yaml
targets:
  - type: console        # 或 type: stdout
    console:
      stream: stderr
      json: true
```

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `stream` | 字符串 | `stdout` | 取 `stdout` 或 `stderr`；空值按 `stdout` 处理 |
| `json` | 布尔 | `false` | 为 `true` 时输出 JSON，否则输出文本 |

`stream` 取其他值时报 `console.stream must be stdout or stderr, got %q`。console 目标底层
就是 `slog` 的文本或 JSON handler，写入 `os.Stdout` / `os.Stderr`。

## file 块

```yaml
targets:
  - type: file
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

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `dir` | 字符串 | 必填 | 日志目录，不存在时创建（权限 `0o755`） |
| `prefix` | 字符串 | 必填 | 当前文件名前缀，不得包含 `/` 或 `\` |
| `daily` | 布尔 | `false` | 按天命名当前文件，跨天时轮转 |
| `max_size_mb` | 整数 | `100` | 单个当前文件的大小上限（MiB） |
| `max_backups` | 整数 | `0`（不限） | 归档最多保留数量 |
| `max_age` | 整数 | `0`（不限） | 归档最多保留天数 |
| `compress` | 布尔 | `false` | 轮转后的归档是否 gzip 压缩为 `.gz` |
| `json` | 布尔 | `false` | 为 `true` 时输出 JSON，否则输出文本 |

`dir` 或 `prefix` 为空报 `file.dir and file.prefix are required`；`prefix` 含路径分隔符报
`file.prefix must not contain path separators`。轮转、归档与保留策略的完整行为见
[文件 Target](targets/file.md)。

## syslog 块

```yaml
targets:
  - type: syslog
    syslog:
      network: udp
      address: "127.0.0.1:514"
      facility: local0
      tag: my-service
      hostname: host-1
```

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `network` | 字符串 | `udp` | `udp`、`udp4`、`udp6`、`tcp`、`tcp4`、`tcp6`、`unix`、`unixgram`、`unixpacket` |
| `address` | 字符串 | `127.0.0.1:514` | syslog 服务地址 |
| `facility` | 字符串 | `local0` | 设施名，见下表；`kern` 保留给内核，不可选 |
| `tag` | 字符串 | 进程名 | 报文中的应用名 |
| `hostname` | 字符串 | 本机主机名 | 报文中的主机名 |

`network` 取其他值报 `syslog: unsupported network %q`（错误来自 Target 构造，仍会带上
`targets[下标] (type="syslog"): ` 前缀）。

设施名按标准全表**精确匹配、区分大小写**（`Local3` 会报错），可选值为：

| 设施 | 名称 |
| --- | --- |
| 用户与系统 | `user`、`mail`、`daemon`、`auth`、`syslog`、`lpr`、`news`、`uucp`、`cron`、`authpriv`、`ftp` |
| 本地用途 | `local0`、`local1`、`local2`、`local3`、`local4`、`local5`、`local6`、`local7` |

`kern` 会得到专门的错误：
`invalid syslog facility "kern": kern is reserved for the kernel`。未知设施名报
`invalid syslog facility %q`。

syslog 采用懒连接：构造时不建立任何连接。报文格式与重连行为见 [syslog Target](targets/syslog.md)。

## webhook 块

```yaml
targets:
  - type: webhook
    min_level: error
    webhook:
      url: https://logs.example.com/ingest
      headers:
        Authorization: Bearer <token>
      timeout: 5s
      batch_size: 50
      flush_interval: 1s
```

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `url` | 字符串 | 必填 | 必须以 `http://` 或 `https://` 开头 |
| `headers` | 字符串映射 | 空 | 附加请求头，可覆盖默认的 `Content-Type` |
| `timeout` | 时间间隔 | `5s` | 单次 HTTP 请求超时 |
| `batch_size` | 整数 | `50` | 每批的最大条目数，`<= 0` 时用默认值 |
| `flush_interval` | 时间间隔 | `1s` | 定时刷写周期，`<= 0` 时用默认值 |

`url` 缺失或为空报 `webhook.url is required`；协议不是 `http://` 或 `https://` 报
`webhook.url must start with http:// or https://`。

### Duration 字段必须带单位

`timeout` 与 `flush_interval` 的类型是 `time.Duration`，解析走 `time.ParseDuration`，
**必须带单位**，如 `5s`、`500ms`、`2m`。写纯数字（`timeout: 123`）会解码失败：

```text
decode yaml log config: yaml: unmarshal errors:
  line 5: cannot unmarshal !!int `123` into time.Duration
```

`"5"` 这种带引号的纯数字同样失败（`time.ParseDuration` 不接受无单位字符串）。

## 级别写法

`min_level` 先按内置别名解析（去空白、大小写不敏感）：

| 写法 | 结果 |
| --- | --- |
| 空 | `info` |
| `debug` | `DEBUG` |
| `info` | `INFO` |
| `warn`、`warning` | `WARN` |
| `error`、`err` | `ERROR` |

其余写法交给 `slog.Level.UnmarshalText`，支持带偏移的形式，如 `DEBUG+2`、`WARN-1`。
无法解析时错误形如：

```text
targets[0] (type="console"): invalid min_level "verbose": slog: level string "verbose": unknown name
```

注意 `UnmarshalText` 不接受裸数字（`3`、`-4`），必须使用名称加偏移。

## 严格校验总表

以下情况全部**报错**，不会静默容忍。除 `targets` 与 YAML 解码错误外，错误文本都带
`targets[下标] (type=类型): ` 前缀（下标从 0 开始，类型为归一化后的名字）。

| 情况 | 错误信息 |
| --- | --- |
| `targets` 缺失或为空列表 | `targets: at least one target is required` |
| `type` 为空 | `type is required` |
| 出现与 `type` 不匹配的专属块 | `unexpected %q section for type %q` |
| `console.stream` 非 `stdout`/`stderr`（空视为 `stdout`） | `console.stream must be stdout or stderr, got %q` |
| `file` 缺失或 `dir`/`prefix` 为空 | `file.dir and file.prefix are required` |
| `file.prefix` 含路径分隔符 | `file.prefix must not contain path separators` |
| `syslog` 设施未知 | `invalid syslog facility %q` |
| `syslog.facility: kern` | `invalid syslog facility "kern": kern is reserved for the kernel` |
| `webhook` 缺失或 `url` 为空 | `webhook.url is required` |
| `webhook.url` 非 `http://`/`https://` | `webhook.url must start with http:// or https://` |
| `min_level` 无法解析 | `invalid min_level %q: %w` |
| 未知 `type` 且无已注册工厂 | `unsupported target type %q` |
| 未知字段（任意层级） | `decode yaml log config: ... field ... not found` |
| `timeout`/`flush_interval` 无单位 | `decode yaml log config: ... cannot unmarshal ... into time.Duration` |
| YAML 输入为空 | `log config is empty` |
| 配置文件打不开 | `open log config %q: ...` |

校验顺序值得注意：`type`、`min_level`、专属块是否匹配、专属块取值都会在 `enabled: false`
判断**之前**执行。因此把一条写错的目标设成 `enabled: false` 仍会让启动失败——这正是
"配置错误在启动期暴露"的设计意图。

## 校验与构建流程

```mermaid
flowchart TD
    A["LoadFromFile / LoadFromReader"] --> B{"YAML 可解码？"}
    B -- 否 --> E1["decode yaml log config: ..."]
    B -- 是 --> C{"targets 非空？"}
    C -- 否 --> E2["targets: at least one target is required"]
    C -- 是 --> D["逐条构建 Target"]
    D --> F{"type 非空？"}
    F -- 否 --> E3["type is required"]
    F -- 是 --> G{"min_level 可解析？"}
    G -- 否 --> E4["invalid min_level ..."]
    G -- 是 --> H{"专属块与 type 匹配且取值合法？"}
    H -- 否 --> E5["unexpected section / 专属块校验错误"]
    H -- 是 --> I{"内置类型或已注册工厂？"}
    I -- 否 --> E6["unsupported target type ..."]
    I -- 是 --> J{"enabled 为 false？"}
    J -- 是 --> K["跳过该 Target"]
    J -- 否 --> L["构造 Target"]
    L --> M{"全部成功？"}
    M -- 否 --> N["关闭已构建的 Closer，返回 targets[i] 错误"]
    M -- 是 --> O["New(targets...)"]
```

## 构建失败时的回滚

任一 Target 构建失败时，此前已构建且实现 `Closer` 的 Target 会被逐个关闭，不会留下已
打开的文件句柄或后台刷写协程。例如第一条是 `file`、第二条是写错的 `webhook`，文件 Target
会被关闭，`LoadFromFile` 返回错误且 Router 为 `nil`。

## 自定义类型的 `params`

自定义类型只允许 `params` 块，内容由注册的工厂自行解析：

```yaml
targets:
  - type: kafka
    min_level: warn
    params:
      brokers: ["127.0.0.1:9092"]
      topic: app-logs
```

`params` 缺失时，工厂收到的 `tc.Params` 是零值 `yaml.Node`，`Decode` 不报错并得到零值
结构体。注册方式与示例见[自定义 Target](custom-target.md)。
