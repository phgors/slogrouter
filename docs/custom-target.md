# 自定义 Target

把自有类型接入 YAML 配置需要两步：实现 `Target` 接口，然后用 `RegisterTargetFactory`
注册一个构造工厂。

## 实现 Target 接口

`Target` 有四个方法：

```go
type Target interface {
	Enabled(ctx context.Context, level slog.Level) bool
	MatchCategory(category string) bool
	Exclusive() bool
	Handle(ctx context.Context, r slog.Record) error
}
```

最省事的做法是内嵌 `slogrouter.Rule`，它已经实现了前三个方法（`Enabled` 比较最低级别、
`MatchCategory` 做模式匹配、`Exclusive` 返回 `Final`），只需自己写 `Handle`：

```go
package kafka

import (
	"context"
	"log/slog"

	"github.com/phgors/slogrouter"
)

// kafkaTarget 把日志转发到 Kafka 主题。
type kafkaTarget struct {
	slogrouter.Rule

	brokers []string
	topic   string
	client  *kafka.Client
}

// Handle 投递一条日志记录。
func (t *kafkaTarget) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	return t.client.Produce(t.topic, r.Message, attrs)
}

// Close 释放 Kafka 客户端，幂等。
func (t *kafkaTarget) Close() error {
	return t.client.Close()
}
```

### Handle 契约

- **不得修改**传入记录的属性切片。
- **不得在返回后继续持有**该记录（需要异步处理时先把数据拷走，例如转成自己的结构体）。
- 返回错误表示本条投递失败。Router 记录下第一个错误并继续分发给后续 Target。

### 关闭

若自定义 Target 持有需要释放的资源（连接、后台协程、文件句柄），实现 `Close() error`
即可被 Router 优雅关闭。`Close` 必须幂等。Router 的 `Close` 按 Target 声明顺序依次调用
所有 `Closer`，返回第一个错误。

## 注册工厂

```go
type TargetFactory func(tc slogrouter.TargetConfig, ruleOpts []slogrouter.Option) (slogrouter.Target, error)
```

在 `init` 里注册，让配置加载前工厂已就绪：

```go
func init() {
	slogrouter.RegisterTargetFactory("kafka", func(tc slogrouter.TargetConfig, ruleOpts []slogrouter.Option) (slogrouter.Target, error) {
		var cfg struct {
			Brokers []string `yaml:"brokers"`
			Topic   string   `yaml:"topic"`
		}
		if !tc.Params.IsZero() {
			if err := tc.Params.Decode(&cfg); err != nil {
				return nil, fmt.Errorf("kafka: decode params: %w", err)
			}
		}
		if len(cfg.Brokers) == 0 || cfg.Topic == "" {
			return nil, errors.New("kafka: brokers and topic are required")
		}

		rule := slogrouter.Rule{MinLevel: slog.LevelInfo}
		for _, opt := range ruleOpts {
			opt(&rule)
		}

		client, err := kafka.Dial(cfg.Brokers)
		if err != nil {
			return nil, fmt.Errorf("kafka: dial: %w", err)
		}
		return &kafkaTarget{Rule: rule, brokers: cfg.Brokers, topic: cfg.Topic, client: client}, nil
	})
}
```

对应的 YAML：

```yaml
targets:
  - type: kafka
    min_level: warn
    categories: ["db."]
    except: ["db.audit"]
    final: false
    params:
      brokers: ["127.0.0.1:9092"]
      topic: app-logs
```

## 注册与参数规则

| 规则 | 行为 |
| --- | --- |
| 类型名归一化 | 注册键与 `type` 都做去空白 + 转小写，因此 `Kafka` 与 `kafka` 等价 |
| 空名或 nil 工厂 | 注册被静默忽略 |
| 内置类型名 | `discard`、`console`、`stdout`、`file`、`syslog`、`webhook` 不可被覆盖，对它们的注册被忽略 |
| 重复注册 | 后注册的工厂覆盖先前的（同名自定义类型） |
| 专属块 | 自定义类型只允许 `params`；写其他专属块报 `unexpected %q section for type %q` |
| `params` 缺失 | 工厂收到零值 `yaml.Node`，`IsZero()` 为真；`Decode` 不报错并得到零值结构体 |
| 工厂返回错误 | 构建失败，错误带 `targets[下标] (type=类型): ` 前缀，并关闭此前已构建的 `Closer` |
| `enabled: false` | 配置仍被完整校验，但**工厂不会被调用** |

`ruleOpts` 的内容固定：总是先有 `WithMinLevel` 与 `WithFinal`，`categories` / `except`
非空时再各追加一个选项。工厂负责把选项应用到自己的 Rule 上——上面示例用
`rule := slogrouter.Rule{MinLevel: slog.LevelInfo}` 做初始值，逐个 `opt(&rule)`。

`TargetConfig` 里除了 `Params`，还能读到 `Type`、`Enabled`、`MinLevel`、`Categories`、
`Except`、`Final` 等原始字段，需要时可直接使用。

## 非 handler 型：扁平键

自己实现 `Target`（没有内嵌 `HandlerTarget`）的类型属于**非 handler 型**：Router 分发时
给它的是**折叠记录**。

| 现象 | 说明 |
| --- | --- |
| 预设属性出现在记录里 | `logger.With("k", "v")` 的值会作为普通属性追加进记录 |
| 分组变扁平键 | `logger.WithGroup("g").With("a", 1)` 的属性键是 `g.a`，不是嵌套结构 |
| 记录含 `category` | 分类来自 context 或默认值时由 Router 注入；来自调用点或预设属性时由折叠带入（例外：调用方自带一个值为空的 `category` 属性时，键存在但值为空） |

这是刻意的取舍：非 handler 型 Target 没有底层 `slog.Handler` 可以回放，折叠保证了它能看到
所有属性。代价是丢掉了分组结构。

```go
// 非 handler 型自定义 Target 收到的记录形如：
// msg="..." k="v" g.a="1" category="db.mysql"
```

## 内嵌 HandlerTarget：原生回放与其限制

若希望 `With` / `WithGroup` 以原生方式回放到底层 `slog.Handler`（JSON 输出为嵌套对象），
可以内嵌 `*slogrouter.HandlerTarget`：

```go
type jsonFileTarget struct {
	*slogrouter.HandlerTarget
	path string
}

func newJSONFileTarget(path string, ruleOpts ...slogrouter.Option) *jsonFileTarget {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		panic(err)
	}
	return &jsonFileTarget{
		HandlerTarget: slogrouter.NewHandlerTarget(slog.NewJSONHandler(f, nil), ruleOpts...),
		path:          path,
	}
}
```

由于 `HandlerTarget` 的方法被提升，这个类型会被 Router 识别为 handler 型：派生时把
`With`/`WithGroup` 回放到底层 handler，输出为嵌套 JSON。

内嵌方式有一个必须知道的限制：**派生时 Router 调用的是被提升的 `withHandler`，它返回的
是普通的 `*HandlerTarget` 副本，外层自定义类型及其额外方法会被丢掉。** 也就是说：

- 只依赖内嵌 handler 完成输出、外层不重写 `Handle`：行为符合预期。
- 在外层重写 `Handle` 做额外加工：**根 logger 会调用你的 `Handle`，但
  `logger.With(...)` / `logger.WithGroup(...)` 得到的子 logger 不会**，那些调用直接进入
  被提升的 `HandlerTarget.Handle`。

需要"每条记录都经过自定义逻辑"时，不要内嵌 `HandlerTarget`，直接用非 handler 型实现
`Target`，接受分组退化为扁平键。

## 两种形态对比

| 维度 | 直接实现 Target（非 handler 型） | 内嵌 `*HandlerTarget`（handler 型） |
| --- | --- | --- |
| 预设属性 | 折叠进记录 | 原生 `WithAttrs` 回放到下层 handler |
| 分组 | 扁平键 `g.a` | 由下层 handler 决定，JSON 通常是嵌套对象 |
| 记录中的 `category` | 总是有 | 注入时有；来自预设属性时由下层 handler 输出 |
| 自定义 `Handle` 在派生子 logger 上 | 会调用 | 不会调用（外层类型被替换为 `*HandlerTarget`） |
| 适用场景 | 需要逐条加工、转发到自有系统 | 只想换格式与输出端、不需要逐条逻辑 |

## 构建失败的回滚

工厂返回错误会使整个配置构建失败。此时 Router 会**按顺序关闭此前已构建且实现 `Closer`
的 Target**，再返回错误：

```go
// 第一条 file 已成功构建并打开写状态；第二条自定义 Target 的工厂失败。
// 文件 Target 会被关闭，LoadFromFile 返回 targets[1] (type="kafka"): ... 且 Router 为 nil。
```

工厂自身在返回错误前应清理已经申请的资源（上面示例在 dial 成功后才构造 Target；如果
构造过程中还有额外资源，需要工厂自己回滚）。

## 并发的责任

Router 本身不串行化对 Target 的调用，`Handle` 会被多个 goroutine 并发调用。自定义 Target
必须自行保证并发安全（加锁、使用原子变量，或把工作投递给自有后台协程）。若实现了
`Close`，还需保证 `Close` 与并发的 `Handle` 之间没有数据竞争。

## 相关页面

- 路由语义与折叠规则：[路由与分发](routing.md)
- 完整 API 一览：[Go API](api.md)
- 并发与关闭：[生产注意事项](production.md)
