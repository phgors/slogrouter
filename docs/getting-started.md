# 快速开始

本页给出安装、最小可运行示例与两条常见接入路径：从 YAML 配置文件加载，以及在代码里直接
组装 Router。

## 环境要求

| 项 | 要求 |
| --- | --- |
| Go | 1.22 及以上 |
| module path | `github.com/phgors/slogrouter` |
| 依赖 | `gopkg.in/yaml.v3`、`gopkg.in/natefinch/lumberjack.v2`（由类库自带，无需手动引入） |

## 安装

```shell
go get github.com/phgors/slogrouter
```

## 最小可运行示例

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
}
```

配套的 `log.yaml`：

```yaml
targets:
  - type: console
    min_level: info
```

运行后标准输出出现类似一行：

```text
time=2026-12-01T10:00:00.000+08:00 level=INFO msg=服务启动 port=8080 category=application
```

末尾的 `category=application` 是**分类注入**的结果：本条日志没有指定分类，Router 把默认
分类 `application` 追加为 `category` 属性，让每个 Target 都能看到分类。详见
[路由与分发](routing.md)。

注意 YAML 里显式写了 `categories: ["*"]` 与留空是等价的（都匹配全部分类）；这里写出来只是
为了提示还有这个字段。

## 两条接入路径

`slogrouter` 只做一件事：把一个 `slog.Handler` 实现交给 `slog.New`。Router 的来源有两种。

```mermaid
flowchart LR
    Y["YAML 文本或文件"] --> L["LoadFromReader / LoadFromFile"]
    C["Config 结构体"] --> B["BuildRouter"]
    L --> R["*RouterHandler（实现 slog.Handler）"]
    B --> R
    N["代码直接 New(targets...)"] --> R
    R --> S["slog.New(router)"]
    S --> A["应用日志调用"]
```

### 路径一：从 YAML 加载

```go
// 从文件加载；打开失败时错误形如 open log config "log.yaml": ...
router, err := slogrouter.LoadFromFile("log.yaml")

// 也可以从任意 io.Reader 加载，便于测试或从配置中心读取
router, err = slogrouter.LoadFromReader(strings.NewReader(yamlText))
```

YAML 的解码器拒绝未知字段，拼写错误会在启动阶段直接报错。完整的字段、默认值与错误信息见
[配置参考](configuration.md)。

### 路径二：在代码里直接构造

```go
package main

import (
	"log/slog"

	"github.com/phgors/slogrouter"
)

func main() {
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
		// health.* 日志命中这个独占 Target 后丢弃，不再向后分发。
		slogrouter.NewDiscardTarget(
			slogrouter.WithCategories("health."),
			slogrouter.WithFinal(true),
		),
	)
	defer router.Close()

	logger := slog.New(router)
	logger.Info("服务启动")
	logger.With(slog.String("category", "health.check")).Warn("健康检查")
}
```

注意 Target 的顺序就是分发顺序：上例里 `DiscardTarget` 排在文件 Target 之后，所以
`health.*` 日志已经先写进文件，再被丢弃。要拦截噪音，应把 `DiscardTarget` 放在前面。

## 分类怎么给

分类（Category）是键为 `category` 的字符串属性，用 `.` 分隔层级，如 `db.mysql.query`。
三种常见写法：

```go
logger.Info("…", slog.String("category", "db.mysql"))    // 调用点属性，优先级最高
logger.With(slog.String("category", "db.mysql")).Warn("…") // 预设属性（子 Logger）
logger.InfoContext(slogrouter.WithCategory(ctx, "db.mysql"), "…") // 从 context 取，需传 ctx
```

最后一个必须走 `InfoContext` / `WarnContext` 一类带 `context.Context` 的方法，因为 Router
从 `Handle` 的 `ctx` 参数里读取分类。优先级与注入规则见[路由与分发](routing.md)。

## 关闭

Router 实现了 `Close()`：按 Target 声明顺序调用每个实现 `Closer` 的 Target 的 `Close`，
释放文件句柄、停止后台刷写协程。部署时应保证进程退出前调用一次：

```go
defer router.Close()
```

各 Target 的 `Close` 都是幂等的，且在任意派生 handler（`logger.With(...)` 得到的 handler）
上调用都等价于关闭整个 Router。细节见[生产注意事项](production.md)。

## 下一步

- 跑一遍完整示例：[examples/](../examples/) 下 `yaml`、`programmatic`、`custom-target` 三份可运行代码
- 配齐全部字段：[配置参考](configuration.md)
- 弄清路由语义：[路由与分发](routing.md)
- 选具体 Target：[文件](targets/file.md)、[syslog](targets/syslog.md)、[webhook](targets/webhook.md)
