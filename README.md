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

YAML 配置加载由后续工单补齐。

## 文档

- [设计规格](dev-docs/design.md)：实现的权威规格。
- [术语表](CONTEXT.md)：Target、Rule、Category 等概念的统一说法。
- [偏离记录](dev-docs/adr/0001-deviations-from-source-spec.md)：与原始需求文档的差异及原因。
- [Agent 约定](AGENTS.md)：分支、提交、编码与测试规范。

## 许可

[MIT](LICENSE)
