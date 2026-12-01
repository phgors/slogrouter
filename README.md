# slogrouter

[![CI](https://github.com/phgors/slogrouter/actions/workflows/ci.yml/badge.svg)](https://github.com/phgors/slogrouter/actions/workflows/ci.yml)

slogrouter 是受 Yii2 `yii\log\Target` 启发的 Go `log/slog` 多目标路由类库。一个 `slog.Handler`（Router）持有有序的 Target 列表；每条日志按各 Target 自带的 Rule（最低级别、包含模式、排除模式、是否独占）匹配后依次分发。

- 一个 Logger 同时面向控制台、文件、syslog、HTTP webhook 等多个 Target。
- 用 Category（如 `db.mysql.query`）做分级路由，各 Target 只接收自己关心的日志。
- Target 独占（`final`）命中后停止向后分发；关闭 Router 时逐个优雅关闭 Target。
- 同一份路由既能用 YAML 配置声明，也能在代码里直接构建。

各目录职责见[目录结构](#目录结构)。

## 快速开始

安装：

```shell
go get github.com/phgors/slogrouter
```

用 YAML 声明路由：

```yaml
targets:
  # 控制台输出 info 及以上级别的全部日志
  - type: console
    min_level: info
    categories: ["*"]
  # 文件只收集 db. 前缀的 warn 及以上日志，按天轮转并压缩归档
  - type: file
    min_level: warn
    categories: ["db."]
    file:
      dir: ./logs
      prefix: app
      daily: true
      max_age: 7
      compress: true
  # 批次异步投递到 webhook，失败经错误回调报告且不重试
  - type: webhook
    min_level: error
    webhook:
      url: https://logs.example.com/ingest
      batch_size: 100
      flush_interval: 2s
```

加载配置并把 Router 交给 `slog`：

```go
package main

import (
	"log/slog"

	"github.com/phgors/slogrouter"
)

func main() {
	router, err := slogrouter.LoadFromFile("log.yaml")
	if err != nil {
		panic(err)
	}
	defer router.Close()

	logger := slog.New(router)
	logger.Info("服务启动", "port", 8080)

	// 预设属性里的 category 决定路由目标
	logger.With(slog.String("category", "db.mysql")).Warn("连接池接近上限")
}
```

配置也可以来自任意 `io.Reader`：`slogrouter.LoadFromReader(r)`；或者直接构造 `Config` 交给
`slogrouter.BuildRouter(cfg)`。

不用配置文件时，直接构建 Target：

```go
file, err := slogrouter.NewFileTarget(slogrouter.FileConfig{
	Dir:    "./logs",
	Prefix: "app",
	Daily:  true,
})
if err != nil {
	panic(err)
}

router := slogrouter.New(
	file,
	slogrouter.NewDiscardTarget(slogrouter.WithCategories("health.")),
)
```

也可以把日志汇聚后异步批量投递到外部系统。`SinkTarget` 接收自定义发送函数，`WebhookTarget`
把批次以 JSON 数组 POST 到 webhook 地址：

```go
webhook := slogrouter.NewWebhookTarget(
	slogrouter.WebhookConfig{
		URL:     "https://logs.example.com/ingest",
		Headers: map[string]string{"Authorization": "Bearer <token>"},
	},
	slogrouter.WithBatchSize(100),
	slogrouter.WithFlushInterval(2*time.Second),
	slogrouter.WithErrorHandler(func(err error) {
		// 投递失败或队列满时同步回调；在此接入监控或指标。
		log.Println("webhook 投递失败:", err)
	}),
)
defer webhook.Close()
```

汇聚目标采用 at-most-once 语义：日志调用方永不阻塞；发送失败的批次丢弃后经错误回调报告，
不重试；队列满时丢弃新条目并回调 `ErrQueueFull`；`Close` 把缓冲刷写完毕后停止后台协程。

## 配置参考

YAML 的根结构只有 `targets`，顺序即分发顺序。解码器拒绝未知字段，拼写错误会在启动阶段
直接报错。

### 通用字段

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `type` | 字符串 | 必填 | Target 类型，大小写不敏感；`stdout` 是 `console` 的别名 |
| `enabled` | 布尔 | `true` | 为 `false` 时跳过该 Target（配置仍会被完整校验） |
| `min_level` | 字符串 | `info` | 最低级别，见[级别写法](#级别写法) |
| `categories` | 字符串列表 | 空（匹配全部） | 包含模式：`*` 匹配全部，`db.` 为前缀匹配，`db.mysql` 匹配精确分类及子级 |
| `except` | 字符串列表 | 空 | 排除模式，优先于包含模式 |
| `final` | 布尔 | `false` | 命中后停止分发到后续 Target |

`targets` 缺失或为空列表会报错；给出 `targets` 但全部 `enabled: false` 是允许的，得到一个
丢弃一切日志的 Router。

### 专属块与类型

| `type` | 允许的专属块 | 必填 |
| --- | --- | --- |
| `discard` | 无 | — |
| `console`、`stdout` | `console` | 可选 |
| `file` | `file` | 必填 |
| `syslog` | `syslog` | 可选（省略时全部使用默认值） |
| `webhook` | `webhook` | 必填 |
| 自定义类型 | 仅 `params` | 可选 |

出现与 `type` 不匹配的专属块（例如 `type: file` 下写 `webhook:`）会报错。

### console 块

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `stream` | 字符串 | `stdout` | 取 `stdout` 或 `stderr` |
| `json` | 布尔 | `false` | 为 `true` 时输出 JSON，否则输出文本 |

### file 块

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `dir` | 字符串 | 必填 | 日志目录，不存在会被创建 |
| `prefix` | 字符串 | 必填 | 当前文件名前缀，不得包含路径分隔符 |
| `daily` | 布尔 | `false` | 按天命名当前文件，跨天时轮转 |
| `max_size_mb` | 整数 | `100` | 单个当前文件的大小上限（MiB） |
| `max_backups` | 整数 | `0`（不限） | 归档最多保留数量 |
| `max_age` | 整数 | `0`（不限） | 归档最多保留天数 |
| `compress` | 布尔 | `false` | 轮转后的归档是否 gzip 压缩 |
| `json` | 布尔 | `false` | 为 `true` 时输出 JSON，否则输出文本 |

### syslog 块

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `network` | 字符串 | `udp` | `udp`、`udp4`、`udp6`、`tcp`、`tcp4`、`tcp6`、`unix`、`unixgram`、`unixpacket` |
| `address` | 字符串 | `127.0.0.1:514` | syslog 服务地址 |
| `facility` | 字符串 | `local0` | 取 `local0`–`local7`、`user`、`mail`、`daemon`、`auth`、`syslog`、`lpr`、`news`、`uucp`、`cron`、`authpriv`、`ftp`；`kern` 保留给内核，不可选 |
| `tag` | 字符串 | 进程名 | 报文中的应用名 |
| `hostname` | 字符串 | 本机主机名 | 报文中的主机名 |

syslog 目标采用懒连接：构造时不建立连接，首次写入时才连接；服务未启动不会拖垮应用启动。

### webhook 块

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `url` | 字符串 | 必填 | 必须以 `http://` 或 `https://` 开头 |
| `headers` | 字符串映射 | 空 | 附加请求头，可覆盖默认的 `Content-Type` |
| `timeout` | 时间间隔 | `5s` | 单次请求超时 |
| `batch_size` | 整数 | `50` | 每批的最大条目数 |
| `flush_interval` | 时间间隔 | `1s` | 定时刷写周期 |

`timeout` 与 `flush_interval` 必须带单位（如 `5s`、`500ms`）；不带单位的纯数字无法解析，
加载配置时会直接报错。

### 级别写法

`min_level` 大小写不敏感，支持 `debug`、`info`、`warn`、`warning`、`error`、`err`，也支持
`slog` 的带偏移写法（如 `DEBUG+2`）。

### 严格校验

以下情况在构建 Router 时报错，而不是静默容忍；`BuildRouter` 为每条错误加上
`targets[下标] (type=类型): ` 前缀。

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
| YAML 输入为空 | `log config is empty` |

构建过程中任一 Target 失败时，此前已构建且实现 `Closer` 的 Target 会被逐个关闭，不会留下
已打开的文件句柄或后台协程。

## 自定义 Target

通过 `RegisterTargetFactory` 把自定义类型接入 YAML。工厂收到 `TargetConfig`（含 `params`
参数节点）与已按通用字段解析好的 Rule 选项；把选项应用到自建 Rule 上，再用 `tc.Params`
解析专属参数：

```go
type kafkaConfig struct {
	Brokers []string `yaml:"brokers"`
	Topic   string   `yaml:"topic"`
}

func init() {
	slogrouter.RegisterTargetFactory("kafka", func(tc slogrouter.TargetConfig, ruleOpts []slogrouter.Option) (slogrouter.Target, error) {
		var cfg kafkaConfig
		if err := tc.Params.Decode(&cfg); err != nil {
			return nil, fmt.Errorf("kafka: decode params: %w", err)
		}
		// 自定义 Target 自行使用 cfg.Brokers / cfg.Topic。
		return newKafkaTarget(cfg, ruleOpts...), nil
	})
}
```

对应的 YAML：

```yaml
targets:
  - type: kafka
    min_level: warn
    categories: ["db."]
    params:
      brokers: ["127.0.0.1:9092"]
      topic: app-logs
```

约定与限制：

- 类型名去空白并转小写后作为注册键；内置类型名（`discard`、`console`、`stdout`、`file`、
  `syslog`、`webhook`）不可被工厂覆盖，对它们的注册会被忽略。
- `params` 缺失时 `tc.Params` 是零值 `yaml.Node`，`Decode` 不报错并得到零值结构体；工厂
  可以据此判断参数是否省略。
- 自定义类型只允许 `params` 块，出现其他专属块会报错。
- 自定义 Target 若不内嵌或包装 `HandlerTarget`，属于非 handler 型：它收到的是折叠后的
  记录，预设属性与分组被展开为扁平键（如 `g.a`），且记录中总是含有 `category` 属性。
  需要 `With`/`WithGroup` 的原生呈现（JSON 嵌套对象）时，应包装 `HandlerTarget`。
- 工厂返回错误会使构建失败，并触发回滚——此前已构建的 `Closer` Target 会被关闭。

## 目录结构

```text
slogrouter/
├── .github/
│   └── workflows/
│       └── ci.yml
├── dev-docs/
│   ├── adr/
│   │   └── 0001-deviations-from-source-spec.md
│   ├── agents/
│   │   ├── domain.md
│   │   ├── issue-tracker.md
│   │   └── triage-labels.md
│   └── design.md
├── .gitignore
├── .golangci.yml
├── AGENTS.md
├── CONTEXT.md
├── LICENSE
├── README.md
├── config.go
├── config_test.go
├── doclinks_test.go
├── example_test.go
├── go.mod
├── go.sum
├── options.go
├── router.go
├── router_test.go
├── target_discard.go
├── target_file.go
├── target_file_test.go
├── target_handler.go
├── target_sink.go
├── target_sink_test.go
├── target_syslog.go
└── target_syslog_test.go
```

## 文档

- [设计规格](dev-docs/design.md)：实现的权威规格。
- [术语表](CONTEXT.md)：Target、Rule、Category 等概念的统一说法。
- [偏离记录](dev-docs/adr/0001-deviations-from-source-spec.md)：与原始需求文档的差异及原因。
- [Agent 约定](AGENTS.md)：分支、提交、编码与测试规范。

## 许可

[MIT](LICENSE)
