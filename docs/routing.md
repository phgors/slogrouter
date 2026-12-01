# 路由与分发

本页说明 Router 如何决定一条日志去哪些 Target：分类从哪里来、模式怎么匹配、命中后何时
停止，以及预设属性与分组在两类 Target 上的不同呈现。

## 分类与默认分类

分类（Category）是键为 `category` 的字符串属性，用 `.` 分隔层级，如 `db.mysql.query`。
未提供分类时使用默认分类 `application`（常量 `slogrouter.DefaultCategory`），属性键名为
`category`（常量 `slogrouter.CategoryKey`）。

`Rule.MatchCategory` 收到空分类时也按 `application` 处理。

## 分类来源与优先级

四个来源，优先级从高到低：

1. **调用点属性**中最后一个非空的 `category`：
   `logger.Info("m", slog.String("category", "db"))`。
2. **预设属性**中最后一个非空的顶层 `category`：
   `logger.With(slog.String("category", "db"))`。多次 `With` 时后者覆盖前者；位于
   `WithGroup` 之后的属性属于分组内（键为 `g.category`），不参与分类解析。
3. **context**：`slogrouter.WithCategory(ctx, "db")` 写入，由
   `slogrouter.CategoryFromContext` 读取。
4. **默认分类** `application`。

"最后一个非空"意味着同一来源里出现多个同名属性时，位置靠后的生效；值为空串的属性被忽略，
不会覆盖前一个非空值。

```mermaid
flowchart TD
    A["Handle(ctx, record)"] --> B{"调用点有非空 category？"}
    B -- 是 --> C["用调用点分类"]
    B -- 否 --> D{"顶层预设属性有非空 category？"}
    D -- 是 --> E["用预设属性分类"]
    D -- 否 --> F{"context 有分类？"}
    F -- 是 --> G["用 context 分类，需要注入"]
    F -- 否 --> H["用默认分类 application，需要注入"]
    C --> I["按分类过滤 Target"]
    E --> I
    G --> I
    H --> I
```

预设属性里分类的查找有一个细节：`WithGroup` 之后的 `With` 属性已经进入分组，键变成
`g.category`，不再作为分类来源。例如下面这行日志会被路由成 `application`，而不是
`db.mysql`：

```go
logger := slog.New(router).WithGroup("g").With("category", "db.mysql")
logger.Info("m") // 路由按 application 判定
```

而且因为分组作用于整条记录，注入的 `category=application` 也会落进该分组，JSON 输出里
出现两个 `g.category` 键（一个是 `db.mysql`，一个是 `application`）。结论很直接：**不要把
分类写进分组**，需要分类就放在 `With`/调用点的顶层，或改用 `WithCategory` 传 context。

## 分类注入

当分类来自 **context 或默认值**，且记录里**不存在** `category` 键时，分发前把
`category=<分类>` 追加到记录末尾。这样非 handler 型 Target（syslog、汇聚目标、自定义
Target）也能输出分类。

两条边界：

- 分类来自调用点或预设属性时**不注入**：调用点的值本来就在记录里；预设属性的值由底层
  handler 原生输出。
- 记录里已存在 `category` 键（哪怕值为空串）时**不注入**，沿用原始行为。若该键值为空，
  路由时仍然落到默认分类，但记录里不会额外出现第二个 `category`。

## 模式匹配

包含模式与排除模式共用同一套匹配函数：

| 模式 | 匹配条件 | 命中 | 不命中 |
| --- | --- | --- | --- |
| `*` | 全部 | 任意分类 | — |
| `db.` | 以 `db.` 开头（前缀匹配） | `db.mysql`、`db.` | `db`、`dbc` |
| `app.order` | 等于 `app.order` 或以 `app.order.` 开头 | `app.order`、`app.order.pay` | `app.orders`、`app` |

要点：

- 以 `.` 结尾的模式是**前缀匹配**，只按字符串前缀比较，所以 `db.` 命中 `db.` 与
  `db.mysql`，但不命中 `db` 本身。
- 不以 `.` 结尾的模式匹配**精确分类及其全部子级**，因此 `app.order` 命中
  `app.order.pay`，但不命中 `app.orders`（不是按字符串前缀切分，`app.orders` 不是
  `app.order` 的子级）。
- `categories` 为空表示匹配全部；出现 `*` 也匹配全部。

## Rule 的判定顺序

每条 Target 的分发判定是：

```text
level >= MinLevel
    && not any(pattern in Except: matchPattern(category, pattern))
    && (len(Categories) == 0 || any(pattern in Categories: matchPattern(category, pattern)))
```

即**排除优先于包含**：任一排除模式命中就拒绝，即使同时命中包含模式。`*` 在
`categories` 里只是"匹配全部"，不能解除 `except`。

判定表达式写作：

```text
enabled = (level >= MinLevel)
    && !anyMatch(Except, category)          // 排除优先，任一命中即拒绝
    && (len(Categories) == 0 || anyMatch(Categories, category))
```

## 分发算法与独占

Router 按声明顺序遍历 Target：

1. `Enabled(level) && MatchCategory(category)` 为真才分发。
2. handler 型 Target 收到**原始记录**（必要时注入分类）；非 handler 型 Target 收到
   **折叠记录**（见下节）。
3. Target 返回错误时记录下来，但**继续分发**：只有第一个错误会被返回。
4. Target 的 `Exclusive()`（即 `final: true`）为真时，**在本次分发之后**停止遍历。

因此独占语义是"这条日志到此为止"，不是"跳过这个 Target"。常见用法是把它放在噪音过滤处：

```yaml
targets:
  # 健康检查日志只丢不写，且不惊动后面的 Target
  - type: discard
    min_level: debug
    categories: ["health."]
    final: true
  # 其余日志照常进控制台
  - type: console
    min_level: info
```

```mermaid
flowchart TD
    S["Handle(ctx, record)"] --> R["resolveCategory：调用点 -> 预设属性 -> context -> 默认值"]
    R --> B["base = record（来自 context 或默认值时注入 category）"]
    B --> L{"还有未遍历的 Target？"}
    L -- 否 --> X["返回第一个错误"]
    L -- 是 --> E{"Enabled(level) && MatchCategory(category)？"}
    E -- 否 --> L
    E -- 是 --> F{"handler 型 Target？"}
    F -- 是 --> H1["Handle(ctx, base)"]
    F -- 否 --> H2["Handle(ctx, folded)  首次匹配时懒构建"]
    H1 --> C{"Exclusive()？"}
    H2 --> C
    C -- 是 --> X
    C -- 否 --> L
```

### 沿途错误不中断分发

多个 Target 同时失败时只返回**第一个**错误，其余错误被丢弃。若业务需要知道所有失败，
应在 Target 内部自行上报（例如汇聚目标配合 `ErrorHandler`），而不是依赖 `Handle` 的返回值。

### 空 Router 与全拒绝

- `Enabled`：任一 Target 的 `Enabled` 为 `true` 即返回 `true`；空 Router 或所有 Target
  都拒绝该级别时返回 `false`，`slog` 随即短路，不构造记录。
- `Handle`：没有 Target 匹配时直接返回 `nil`。

## 两类 Target 的传播差异

区分标准是 Target 是否实现内部的 `handlerHolder` 接口——即是否包装了一个底层
`slog.Handler`。`HandlerTarget`、`WriterTarget`（含 console）、`FileTarget` 是 handler 型；
`DiscardTarget`、`SyslogTarget`、`SinkTarget`（含 webhook）以及**未内嵌 `HandlerTarget`
的自定义 Target** 是非 handler 型。

| Target 类型 | 预设属性与分组的呈现 | 记录中是否含 `category` |
| --- | --- | --- |
| handler 型（console、file、`HandlerTarget`、`WriterTarget`） | 底层 handler 通过 `WithAttrs`/`WithGroup` 原生回放；JSON 中分组是嵌套对象 | 注入时有；来自预设属性时由底层 handler 输出 |
| 非 handler 型（syslog、汇聚目标、discard、自定义） | 折叠进记录，分组键用 `.` 连接为扁平键，如 `g.a` | 总是有（注入或折叠）；仅当调用方自带一个值为空的 `category` 属性时，键存在但值为空 |

### 原生回放

派生只发生在 `With` / `WithGroup` 调用时：Router 记录按序的操作序列，把每次操作对每个
handler 型 Target 的底层 handler 回放一次，生成新的 Target 副本。`Handle` 不再做绑定，
所以不会出现属性重复输出或分组翻倍。

对 console 与 file 目标，`logger.With("k", "v").WithGroup("g").Info("m")` 的 JSON 输出是：

```json
{"time":"2026-12-01T10:00:00+08:00","level":"INFO","msg":"m","k":"v","g":{"category":"application"}}
```

### 折叠记录（扁平键）

非 handler 型 Target 拿不到底层 handler，Router 在**首个匹配的非 handler 型 Target**
处构建一次折叠记录：先按序写入各次 `With` 的属性（带分组前缀），再追加记录本身的属性。
分组值递归展开，键用 `.` 连接，形成 `g.a` 这样的扁平键。

折叠记录只构建一次，同一条日志上的多个非 handler 型 Target 共享它。

```go
// 假设 logger 上先 WithGroup("g") 再 With("a", 1)，调用点带 "category","db" 与 "user","alice"。
// 折叠后的顺序是：预设属性在前（带分组前缀），记录属性在后且保持原序：
// | g.a="1" category="db" user="alice"
```

自定义 Target 想获得原生回放（JSON 嵌套对象、分组语义），应内嵌或包装 `HandlerTarget`。
两种写法的差别见[自定义 Target](custom-target.md)。

## 分组与空键

折叠时，分组属性按以下规则展开：

- 分组属性本身不落键，只把组名压入前缀栈，再逐个展开子属性。
- 分组键为空串时，子属性在当前前缀下展开，不额外加一层。
- 非分组属性最终键为 `Join(前缀..., 属性键, ".")`。
- 解析后为零值的属性（如 `slog.Attr{}`，常见于 `ReplaceAttr` 返回空属性）被丢弃。

## 下一步

- 每个 Target 的具体输出格式：[文件](targets/file.md)、[syslog](targets/syslog.md)、
  [webhook](targets/webhook.md)
- 接入自有类型：[自定义 Target](custom-target.md)
- 并发与关闭语义：[生产注意事项](production.md)
