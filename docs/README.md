# slogrouter 使用文档

slogrouter 是受 Yii2 `yii\log\Target` 启发的 Go `log/slog` 多目标路由类库。一个
`slog.Handler`（Router）持有有序的 Target 列表，每条日志按各 Target 自带的 Rule
（最低级别、包含模式、排除模式、是否独占）匹配后依次分发。

本目录面向使用者：读完即可完成安装、配置全部 Target、理解路由语义与传播规则、
编写自定义 Target，并掌握并发、关闭与失败语义等生产注意事项。

## 阅读路线

第一次使用按下面顺序读：

1. [快速开始](getting-started.md)：安装、最小 YAML、把 Router 交给 `slog`、关闭。
2. [配置参考](configuration.md)：YAML 结构、通用字段、专属块、默认值与严格校验。
3. [路由与分发](routing.md)：分类来源与优先级、模式匹配、独占、两类 Target 的传播差异。
4. 按需阅读 Target 页：[文件](targets/file.md)、[syslog](targets/syslog.md)、
   [webhook](targets/webhook.md)。
5. [自定义 Target](custom-target.md)：用注册工厂把自有类型接入 YAML。
6. [Go API](api.md)：不用配置文件时直接用代码组装。
7. [生产注意事项](production.md)：并发、关闭、失败与投递语义。

## 页面索引

| 页面 | 内容 |
| --- | --- |
| [快速开始](getting-started.md) | 安装、最小可运行示例、从 YAML 与从代码两条路径 |
| [配置参考](configuration.md) | 通用字段、各专属块、默认值表、级别与设施写法、严格校验与错误信息 |
| [路由与分发](routing.md) | 分类解析优先级、分类注入、模式匹配、独占语义、预设属性与分组 |
| [文件 Target](targets/file.md) | 当前文件命名、按大小/按天轮转、归档名、压缩、保留策略 |
| [syslog Target](targets/syslog.md) | 懒连接、网络与设施、RFC 5424 风格报文格式、PRI 与级别映射 |
| [webhook Target](targets/webhook.md) | 批次缓冲、刷写触发、JSON 载荷、请求头与超时、at-most-once |
| [自定义 Target](custom-target.md) | 工厂注册、`params` 解析、原生回放与扁平键的区别、回滚行为 |
| [Go API](api.md) | 构造、选项、Rule、Target 接口、RouterHandler 的派生与关闭 |
| [生产注意事项](production.md) | 并发模型、优雅关闭、at-most-once、错误处理与容量规划 |

## 可运行示例

仓库 `examples/` 下有三个可直接运行的完整示例，在仓库根目录执行：

```shell
go run ./examples/yaml           # 从 logging.yaml 加载，演示三种分类注入方式与五类 Target
go run ./examples/programmatic   # 纯代码组装 Router 与各 Target
go run ./examples/custom-target  # 注册自定义 Target 类型并从 params 解析参数
```

| 示例 | 内容 |
| --- | --- |
| [`examples/yaml`](../examples/yaml/) | `logging.yaml` 覆盖 discard+final、console、file、syslog、webhook；调用点属性、`WithCategory` 与子 Logger 三种分类注入方式 |
| [`examples/programmatic`](../examples/programmatic/) | 不依赖 YAML，用构造函数与选项拼出等价路由 |
| [`examples/custom-target`](../examples/custom-target/) | `RegisterTargetFactory` 注册工厂、`params` 解析，以及非 handler 型 Target 的扁平键表现 |

示例的文件输出写到 `os.MkdirTemp` 创建的临时目录并在结束前清理，不会污染仓库。

## 相关文档

- [项目 README](../README.md)：项目概览与最短示例。
- [术语表](../CONTEXT.md)：Target、Rule、Category、汇聚目标等概念的统一说法。
- [设计规格](../dev-docs/design.md)：实现的权威规格（面向维护者）。
- [CHANGELOG](../CHANGELOG.md)：版本变更记录。
