# slogrouter 详细设计

> 状态：已接受。本文件是实现工单的**权威规格**；工单执行期间冻结，发现缺口或矛盾时写进工单评论并停下，不要直接修改。
> 偏离原始需求文档的决策见 [ADR-0001](adr/0001-deviations-from-source-spec.md)；术语见根目录 [CONTEXT.md](../CONTEXT.md)。

## 1. 概述

slogrouter 是受 Yii2 `yii\log\Target` 启发的 Go `log/slog` 多目标路由类库。一个 `slog.Handler`（Router）持有有序的 Target 列表；每条日志按各 Target 自带的 Rule（最低级别、包含/排除模式、是否独占）匹配后依次分发。

| 项 | 值 |
| --- | --- |
| module path | `github.com/phgors/slogrouter` |
| Go 指令 | `go 1.22`（CI 矩阵 `1.22` + `stable`） |
| 依赖 | `gopkg.in/yaml.v3 v3.0.1`、`gopkg.in/natefinch/lumberjack.v2 v2.2.1`；禁止新增 |
| 包布局 | 单包 `slogrouter`，源码在仓库根目录；示例在 `examples/<name>/`（`package main`，同一 module） |

## 2. 文件与职责

| 文件 | 职责 |
| --- | --- |
| `router.go` | `CategoryKey`、`DefaultCategory`、`WithCategory`/`CategoryFromContext`、`Target`、`Closer`、`Rule`、`matchPattern`、`RouterHandler`（含预设属性/分组的原生回放与折叠）、`handlerHolder`、属性扁平化辅助函数 |
| `options.go` | `Option` 与 `WithMinLevel`/`WithCategories`/`WithExcept`/`WithFinal`、`buildRule` |
| `target_discard.go` | `DiscardTarget` |
| `target_handler.go` | `HandlerTarget` |
| `target_file.go` | `FileConfig`、`FileTarget`（含共享写状态 `fileSink`、轮转/归档/保留策略/压缩）、`WriterTarget`、`NewLumberjackTarget` |
| `target_syslog.go` | `SyslogFacility`、`SyslogConfig`、`SyslogTarget`、RFC 5424 报文编码 |
| `target_sink.go` | `Entry`、`BatchFunc`、`SinkTarget`、`SinkOption`、`WebhookConfig`、`NewWebhookTarget`、`ErrQueueFull` |
| `config.go` | YAML 结构体、`LoadFromFile`/`LoadFromReader`/`BuildRouter`、严格校验、`RegisterTargetFactory`、`parseLevel`/`parseFacility` |

`handlerHolder` 放在 `router.go`（原始文档放在 `options.go`，但它只被 Router 使用）。

## 3. 公开 API

签名固定：不得改名、改参数、改返回值；允许新增未导出标识符。所有导出标识符都要有中文 doc comment，以标识符名开头。

### router.go

```go
const CategoryKey = "category"
const DefaultCategory = "application"

func WithCategory(ctx context.Context, category string) context.Context // ctx 或 category 为空时原样返回
func CategoryFromContext(ctx context.Context) (string, bool)            // 空值视为未设置

type Target interface {
    Enabled(ctx context.Context, level slog.Level) bool
    MatchCategory(category string) bool
    Exclusive() bool
    Handle(ctx context.Context, r slog.Record) error
}

type Closer interface{ Close() error }

type Rule struct {
    MinLevel   slog.Level
    Categories []string // 为空或含 "*" 表示匹配全部
    Except     []string // 优先于 Categories
    Final      bool
}
func (r Rule) Enabled(_ context.Context, level slog.Level) bool // level >= MinLevel
func (r Rule) Exclusive() bool                                  // Final
func (r Rule) MatchCategory(category string) bool

type RouterHandler struct{ /* 未导出字段 */ }
func New(targets ...Target) *RouterHandler // 拷贝切片
func (h *RouterHandler) Enabled(ctx context.Context, level slog.Level) bool
func (h *RouterHandler) Handle(ctx context.Context, r slog.Record) error
func (h *RouterHandler) WithAttrs(attrs []slog.Attr) slog.Handler
func (h *RouterHandler) WithGroup(name string) slog.Handler
func (h *RouterHandler) Close() error
```

`Target.Handle` 契约：不得修改传入记录的属性切片，也不得在返回后继续持有该记录。

### options.go

```go
type Option func(*Rule)
func WithMinLevel(lvl slog.Level) Option
func WithCategories(cats ...string) Option
func WithExcept(except ...string) Option
func WithFinal(final bool) Option
```

`buildRule(opts ...Option) Rule`：默认 `MinLevel: slog.LevelInfo`，忽略 nil 选项。

### target_discard.go / target_handler.go

```go
type DiscardTarget struct{ Rule }
func NewDiscardTarget(opts ...Option) *DiscardTarget
func (d *DiscardTarget) Handle(_ context.Context, _ slog.Record) error // 恒为 nil

type HandlerTarget struct {
    Rule
    // 未导出：被包装的 slog.Handler
}
func NewHandlerTarget(h slog.Handler, opts ...Option) *HandlerTarget
func (ht *HandlerTarget) Handle(ctx context.Context, r slog.Record) error // handler 为 nil 时返回 nil
```

### target_file.go

```go
type FileConfig struct {
    Dir        string
    Prefix     string
    Daily      bool
    MaxBytes   int64 // <= 0 → 100 MiB
    MaxBackups int   // <= 0 → 不限
    MaxAge     int   // <= 0 → 不限，单位天
    Compress   bool
    JSON       bool
}
type FileTarget struct {
    Rule
    // 未导出：cfg、sink *fileSink、handler slog.Handler
}
func NewFileTarget(cfg FileConfig, opts ...Option) (*FileTarget, error)
func (f *FileTarget) WithCustomHandler(h slog.Handler) *FileTarget // 须在首次写入前调用，非并发安全
func (f *FileTarget) Handle(ctx context.Context, r slog.Record) error
func (f *FileTarget) Close() error

type WriterTarget struct {
    Rule
    // 未导出：handler slog.Handler
}
func NewWriterTarget(w io.Writer, jsonFormat bool, opts ...Option) *WriterTarget
func (w *WriterTarget) Handle(ctx context.Context, r slog.Record) error
func NewLumberjackTarget(lj *lumberjack.Logger, jsonFormat bool, opts ...Option) *WriterTarget
```

### target_syslog.go

```go
type SyslogFacility int
const (
    FacilityKern     SyslogFacility = 0
    FacilityUser     SyslogFacility = 1
    FacilityMail     SyslogFacility = 2
    FacilityDaemon   SyslogFacility = 3
    FacilityAuth     SyslogFacility = 4
    FacilitySyslog   SyslogFacility = 5
    FacilityLPR      SyslogFacility = 6
    FacilityNews     SyslogFacility = 7
    FacilityUUCP     SyslogFacility = 8
    FacilityCron     SyslogFacility = 9
    FacilityAuthPriv SyslogFacility = 10
    FacilityFTP      SyslogFacility = 11
    FacilityLocal0   SyslogFacility = 16
    FacilityLocal1   SyslogFacility = 17
    FacilityLocal2   SyslogFacility = 18
    FacilityLocal3   SyslogFacility = 19
    FacilityLocal4   SyslogFacility = 20
    FacilityLocal5   SyslogFacility = 21
    FacilityLocal6   SyslogFacility = 22
    FacilityLocal7   SyslogFacility = 23
)
type SyslogConfig struct {
    Network  string
    Address  string
    Facility SyslogFacility
    Tag      string
    Hostname string
}
type SyslogTarget struct {
    Rule
    // 未导出：cfg、hostname、tag、dial、mu、conn、closed
}
func NewSyslogTarget(cfg SyslogConfig, opts ...Option) (*SyslogTarget, error)
func (s *SyslogTarget) Handle(_ context.Context, r slog.Record) error
func (s *SyslogTarget) Close() error
```

### target_sink.go

```go
var ErrQueueFull = errors.New("slogrouter: sink queue full")

type Entry struct {
    Time     time.Time
    Level    slog.Level
    Category string
    Message  string
    Attrs    map[string]any
}
type BatchFunc func(ctx context.Context, entries []Entry) error
type SinkTarget struct {
    Rule
    // 未导出：batchSize、flushInterval、sendFn、onErr、ch、wg、stopCh、once、closed
}
type SinkOption func(*SinkTarget)
func WithBatchSize(n int) SinkOption          // n <= 0 时忽略
func WithFlushInterval(d time.Duration) SinkOption // d <= 0 时忽略
func WithErrorHandler(fn func(error)) SinkOption
func NewSinkTarget(sendFn BatchFunc, opts ...any) *SinkTarget // 同时接受 Option 与 SinkOption
func (s *SinkTarget) Handle(_ context.Context, r slog.Record) error
func (s *SinkTarget) Close() error

type WebhookConfig struct {
    URL     string
    Headers map[string]string
    Timeout time.Duration // <= 0 → 5s
}
func NewWebhookTarget(cfg WebhookConfig, opts ...any) *SinkTarget
```

### config.go

```go
type Config struct {
    Targets []TargetConfig `yaml:"targets"`
}
type TargetConfig struct {
    Type       string             `yaml:"type"`
    Enabled    *bool              `yaml:"enabled"`
    MinLevel   string             `yaml:"min_level"`
    Categories []string           `yaml:"categories"`
    Except     []string           `yaml:"except"`
    Final      bool               `yaml:"final"`

    Console *ConsoleYAMLConfig `yaml:"console"`
    File    *FileYAMLConfig    `yaml:"file"`
    Syslog  *SyslogYAMLConfig  `yaml:"syslog"`
    Webhook *WebhookYAMLConfig `yaml:"webhook"`
    Params  yaml.Node          `yaml:"params"`
}
type ConsoleYAMLConfig struct {
    Stream string `yaml:"stream"`
    JSON   bool   `yaml:"json"`
}
type FileYAMLConfig struct {
    Dir        string `yaml:"dir"`
    Prefix     string `yaml:"prefix"`
    Daily      bool   `yaml:"daily"`
    MaxSizeMB  int64  `yaml:"max_size_mb"`
    MaxBackups int    `yaml:"max_backups"`
    MaxAge     int    `yaml:"max_age"`
    Compress   bool   `yaml:"compress"`
    JSON       bool   `yaml:"json"`
}
type SyslogYAMLConfig struct {
    Network  string `yaml:"network"`
    Address  string `yaml:"address"`
    Facility string `yaml:"facility"`
    Tag      string `yaml:"tag"`
    Hostname string `yaml:"hostname"`
}
type WebhookYAMLConfig struct {
    URL           string            `yaml:"url"`
    Headers       map[string]string `yaml:"headers"`
    Timeout       time.Duration     `yaml:"timeout"`
    BatchSize     int               `yaml:"batch_size"`
    FlushInterval time.Duration     `yaml:"flush_interval"`
}
type TargetFactory func(tc TargetConfig, ruleOpts []Option) (Target, error)

func RegisterTargetFactory(typ string, fn TargetFactory) // 键为小写去空白；内置类型名不可覆盖
func LoadFromFile(path string) (*RouterHandler, error)    // 打开失败：open log config %q: %w
func LoadFromReader(r io.Reader) (*RouterHandler, error)  // 解码失败：decode yaml log config: %w；空输入：log config is empty
func BuildRouter(cfg Config) (*RouterHandler, error)     // 单个 target 失败：targets[%d] (type=%q): %w，并关闭已构建的 target
```

## 4. 核心语义

### 4.1 分类来源与优先级

分类是键为 `category` 的字符串属性。解析顺序（前者优先）：

1. 调用点属性中最后一个非空的 `category`（`logger.Info("m", slog.String("category", "db"))`）。
2. 预设属性中最后一个非空的顶层 `category`（`logger.With(slog.String("category", "db"))`）。位于 `WithGroup` 之后的预设属性属于分组内（键为 `g.category`），不参与解析。
3. `CategoryFromContext(ctx)`。
4. 默认分类 `DefaultCategory`。

分类注入：当分类来自第 3、4 步且记录里没有 `category` 键时，分发前把 `category=<分类>` 追加到记录末尾。记录里已存在 `category` 键（哪怕值为空）则不注入，沿用原始文档行为。

`Rule.MatchCategory` 收到空分类时按 `DefaultCategory` 处理。

### 4.2 Rule 匹配

```go
func matchPattern(val, pattern string) bool {
    if pattern == "*" {
        return true
    }
    if strings.HasSuffix(pattern, ".") {
        return strings.HasPrefix(val, pattern)
    }
    return val == pattern || strings.HasPrefix(val, pattern+".")
}
```

| 模式 | 匹配条件 | 命中 | 不命中 |
| --- | --- | --- | --- |
| `*` | 全部 | 任意 | — |
| `db.` | `strings.HasPrefix(category, "db.")` | `db.mysql`、`db.` | `db`、`dbc` |
| `app.order` | `category == "app.order" \|\| strings.HasPrefix(category, "app.order.")` | `app.order`、`app.order.pay` | `app.orders`、`app` |

`MatchCategory`：空分类 → `DefaultCategory`；任一排除模式命中 → `false`；包含列表为空 → `true`；任一包含模式命中 → `true`；否则 `false`。

### 4.3 RouterHandler 的状态与派生

```go
type withOp struct {
    group string      // 非空：一次 WithGroup
    attrs []slog.Attr // 非空：一次 WithAttrs
}
type RouterHandler struct {
    targets []Target
    ops     []withOp // 按调用顺序
}
```

- `New`：拷贝 target 切片，`ops` 为空。
- `WithAttrs(attrs)`：`len(attrs) == 0` 返回自身；否则 `ops` 追加 `{attrs: attrs 的拷贝}`，`targets` 逐个经 `bindOp` 派生出新切片。
- `WithGroup(name)`：`name == ""` 返回自身；否则 `ops` 追加 `{group: name}`，`targets` 逐个经 `bindOp` 派生。
- `bindOp(t, op)`：`t` 不是 `handlerHolder` → 原样返回（实例共享）；是 → 取其底层 handler，对 `attrs` 调 `WithAttrs`、对 `group` 调 `WithGroup`，再用 `withHandler` 生成副本。底层 handler 为 nil 时原样返回。
- 派生只发生在 `With`/`WithGroup` 时，`Handle` 不再做任何绑定。

```go
type handlerHolder interface {
    getHandler() slog.Handler
    withHandler(h slog.Handler) Target
}
```

`HandlerTarget`、`WriterTarget`、`FileTarget` 实现 `handlerHolder`；其余 Target 不实现。

### 4.4 Handle 算法

```go
func (h *RouterHandler) Handle(ctx context.Context, r slog.Record) error {
    cat, inject := h.resolveCategory(ctx, r)
    base := r
    if inject && !hasAttr(base, CategoryKey) {
        base = r.Clone()
        base.AddAttrs(slog.String(CategoryKey, cat))
    }
    var folded slog.Record
    foldedReady := false
    var firstErr error
    for _, t := range h.targets {
        if !t.Enabled(ctx, r.Level) || !t.MatchCategory(cat) {
            continue
        }
        rec := base
        if _, holder := t.(handlerHolder); !holder {
            if !foldedReady {
                folded = h.foldRecord(base, r)
                foldedReady = true
            }
            rec = folded
        }
        if err := t.Handle(ctx, rec); err != nil && firstErr == nil {
            firstErr = err
        }
        if t.Exclusive() {
            break
        }
    }
    return firstErr
}
```

- `resolveCategory` 返回 `(分类, 是否需要注入)`；"需要注入"即分类来自 context 或默认值。
- `foldRecord(base, r)`：`slog.NewRecord(r.Time, r.Level, r.Message, r.PC)`，先按序写入各 `withOp.attrs`（经 `appendFlat`，带分组前缀），再追加 `base` 的全部属性。
- `appendFlat(rec, groups, a)`：分组值（`slog.KindGroup`）递归展开，键用 `.` 连接前缀；空键分组的子属性在当前前缀下展开；非分组属性键为 `strings.Join(append(groups, a.Key), ".")`。
- 折叠记录只在第一个匹配的非 handler 型 Target 处懒构建一次。
- `Enabled`：任一 Target `Enabled` 即为 `true`；无 Target 时为 `false`。
- `Close`：按顺序对实现 `Closer` 的 Target 调 `Close`，返回第一个错误。各 Target 的 `Close` 必须幂等；在任意派生 handler 上调用都等价于关闭整个 Router（Target 实例或写状态在派生副本间共享）。

```mermaid
sequenceDiagram
    participant L as slog.Logger
    participant H as RouterHandler
    participant T as Target 列表（声明顺序）
    L->>H: Handle(ctx, record)
    H->>H: resolveCategory：调用点属性 -> 预设属性 -> context -> 默认值
    H->>H: base = record（需要时注入 category 属性）
    loop 每个 Target
        H->>T: Enabled(level) && MatchCategory(category)
        alt 非 handler 型 Target
            H->>H: 懒构建 folded：预设属性折叠进记录
            H->>T: Handle(ctx, folded)
        else handler 型 Target
            H->>T: Handle(ctx, base)
        end
        alt Exclusive()
            H-->>L: 停止分发
        end
    end
```

### 4.5 两类 Target 的传播差异

| Target 类型 | 预设属性/分组的呈现方式 | 记录中是否含 `category` |
| --- | --- | --- |
| handler 型（console、file、`HandlerTarget`、`WriterTarget`） | 底层 handler 原生 `WithAttrs`/`WithGroup`，JSON 输出为嵌套对象 | 注入时有；来自预设属性时已由底层 handler 输出 |
| 非 handler 型（syslog、sink、discard、自定义） | 折叠进记录，分组为扁平键 `g.a` | 总是（注入或折叠） |

自定义 Target 想获得原生回放，应内嵌/包装 `HandlerTarget`。

## 5. 各 Target 设计

### 5.1 DiscardTarget / HandlerTarget / WriterTarget

- `DiscardTarget`：`Handle` 直接返回 nil，常配合 `WithFinal(true)` 过滤噪音。
- `HandlerTarget`：`Handle` 透传给被包装的 handler（nil 时返回 nil）；`withHandler` 浅拷贝并替换 handler。
- `WriterTarget`：以 `slog.NewJSONHandler` 或 `slog.NewTextHandler`（`Level: slog.LevelDebug`，级别过滤交给 Rule）包装任意 `io.Writer`；`withHandler` 浅拷贝。线程安全由被包装的 `io.Writer` 保证（内置 handler 每条记录只调用一次 `Write`）。`NewLumberjackTarget` 等价于 `NewWriterTarget(lj, ...)`。

### 5.2 FileTarget

写状态下沉到 `*fileSink`，派生副本共享同一个 sink：

```go
type fileSink struct {
    mu          sync.Mutex
    cfg         FileConfig
    curDate     string // "2006-01-02"
    curFilePath string
    file        *os.File
    curSize     int64
    closed      bool
}
```

- `NewFileTarget`：校验 `Dir`、`Prefix` 非空且 `Prefix` 不含 `/` 或 `\`（错误 `file: dir and prefix are required` / `file: prefix must not contain path separators`）；`os.MkdirAll(Dir, 0o755)`；`MaxBytes <= 0` → `100 * 1024 * 1024`；按 `JSON` 选 JSON/Text handler（`Level: slog.LevelDebug`）写入 sink。构造时不打开文件。
- `WithCustomHandler`：替换 handler。
- `withHandler(h)`：`cp := *f; cp.handler = h; return &cp`——`sink` 指针共享，不拷贝锁。
- `Close`：`sink.Close()`，幂等。

`Write(p []byte)`（持锁）：

```go
if closed {
    return 0, os.ErrClosed
}
if err := s.ensureOpen(now); err != nil {
    return 0, err
}
if s.curSize+int64(len(p)) > s.cfg.MaxBytes {
    if err := s.rotateLocked(now); err != nil {
        return 0, err
    }
}
n, err := s.file.Write(p)
s.curSize += int64(n)
return n, err
```

- `activePath(now)`：`Daily` → `Join(Dir, Prefix+"-"+now.Format("2006-01-02")+".log")`；否则 `Join(Dir, Prefix+".log")`。日期按本地时区。
- `ensureOpen(now)`：`file != nil && Daily && curDate != 今天` → 先 `rotateLocked`；`file != nil && curFilePath == activePath` → 返回；`file != nil` → 关闭；`OpenFile(path, O_CREATE|O_WRONLY|O_APPEND, 0o644)`，`Stat` 取初始 `curSize`，记录 `curFilePath`、`curDate`。
- `rotateLocked(now)`：关闭当前文件、`curSize = 0`；若 `curFilePath` 非空且文件存在 → 重命名为归档名，成功后 `go postRotate(archived, now)`；最后 `ensureOpen(now)`。
- 归档名：`<当前文件路径>.<now.Format("20060102-150405.000")>.bak`；若已存在则追加 `-1`、`-2`…直到不存在（毫秒内多次轮转不互相覆盖）。
- `postRotate(archived, now)`（后台，不持锁）：`Compress` → `compressFile(archived)` 成功后删除原文件；随后 `cleanupOldFiles(now)`。
- `compressFile(src)`：gzip 写入 `src+".gz"`（权限 `0o644`），失败时删除半成品并返回错误。
- `cleanupOldFiles(now)`：读取目录，筛出匹配归档名的文件，按文件名升序；先按 `MaxAge` 删除修改时间早于 `now - MaxAge*24h` 的，再在 `MaxBackups > 0` 时删除最旧的 `len - MaxBackups` 个。只删除本 Target 前缀的归档，不碰其他前缀。

归档名的识别（`regexp.QuoteMeta(Prefix)`）：

| 模式 | 正则 |
| --- | --- |
| `Daily` | `^<prefix>-\d{4}-\d{2}-\d{2}\.log(\.\d{8}-\d{6}\.\d{3}(-\d+)?)?\.bak(\.gz)?$` |
| 非 Daily | `^<prefix>\.log(\.\d{8}-\d{6}\.\d{3}(-\d+)?)?\.bak(\.gz)?$` |

```mermaid
stateDiagram-v2
    [*] --> Closed
    Closed --> Open: Write -> ensureOpen 打开当前文件
    Open --> Open: 未超 MaxBytes && 未跨天
    Open --> Rotating: curSize+len(p) > MaxBytes || (Daily && 日期变化)
    Rotating --> Open: 关闭当前文件 -> 重命名为归档 -> 开启新文件
    Rotating --> Open: 后台 postRotate：压缩归档、按保留策略清理
    Open --> Closed: Close()
    Closed --> Closed: Write -> os.ErrClosed
```

### 5.3 SyslogTarget

- 构造：`Network` 去空白转小写，为空 → `udp`；必须属于 `udp udp4 udp6 tcp tcp4 tcp6 unix unixgram unixpacket`，否则错误 `syslog: unsupported network %q`。`Address` 为空 → `127.0.0.1:514`。`Facility == 0` → `FacilityLocal0`。`Hostname` 为空 → `os.Hostname()`，再为空 → `localhost`。`Tag` 为空 → `filepath.Base(os.Args[0])`，再为空 → `go-app`。构造时**不做任何网络 I/O**。
- 未导出字段 `dial func(network, addr string) (net.Conn, error)`，默认 `net.DialTimeout(network, addr, 3*time.Second)`，测试可替换。

报文（RFC 5424 风格，尾部 `\n` 用于 TCP 的非透明分帧）：

```text
<PRI>1 <TIMESTAMP> <HOSTNAME> <APP-NAME> <PROCID> <MSGID> - <MSG>\n
```

| 字段 | 取值 |
| --- | --- |
| PRI | `int(Facility)*8 + severity` |
| TIMESTAMP | 记录时间（为零值取当前时间）的 UTC `RFC3339Nano` |
| HOSTNAME / APP-NAME / MSGID | `sanitizeToken(hostname)` / `sanitizeToken(tag)` / `sanitizeToken(分类)`；`sanitizeToken` 把码点 `<= 32` 或 `>= 127` 替换为 `_` |
| PROCID | `os.Getpid()` |
| MSG | 记录消息；有属性时追加 `" | " + join(" ", key="value")`，属性顺序即折叠记录的顺序（含 `category`） |

- 属性键 `sanitizeKey`：空白、`=`、`"` 替换为 `_`。属性值用 `quoteValue`：包裹双引号，转义 `\`、`"`、`\n`、`\r`、`\t` 及其他控制字符（`\u00XX`），**保留 UTF-8 可打印字符**（不使用 `%q`，它会把中文转义成 `\uXXXX`）。
- 消息体内的 `\n`、`\r` 替换为字面 `\\n`、`\\r`，保证 TCP 分帧正确。
- 分组属性（调用点传入的 `slog.Group`）按 `appendFlat` 规则展开为扁平键。

严重级别映射：

| 条件 | severity |
| --- | --- |
| `level >= slog.LevelError` | 3（err） |
| `level >= slog.LevelWarn` | 4（warning） |
| `level >= slog.LevelInfo` | 6（info） |
| 其他 | 7（debug） |

发送路径（持锁）：

```go
if closed {
    return os.ErrClosed
}
if conn == nil {
    if err := s.redial(); err != nil {
        return fmt.Errorf("syslog dial: %w", err)
    }
}
if _, err := s.conn.Write(payload); err != nil {
    s.conn.Close()
    s.conn = nil
    if derr := s.redial(); derr != nil {
        return errors.Join(err, derr)
    }
    _, werr := s.conn.Write(payload)
    return werr
}
return nil
```

`Close`（持锁）：`closed = true`，关闭并清空连接，幂等。

```mermaid
stateDiagram-v2
    [*] --> Disconnected: 构造（不做 I/O）
    Disconnected --> Connected: Handle -> dial 成功
    Disconnected --> Disconnected: dial 失败 -> 返回错误
    Connected --> Connected: Write 成功
    Connected --> Connected: Write 失败 -> 关闭连接 -> 重新 dial -> 重发一次
    Connected --> Closed: Close()
    Disconnected --> Closed: Close()
    Closed --> Closed: Handle -> os.ErrClosed
```

### 5.4 SinkTarget

```go
type SinkTarget struct {
    Rule
    batchSize     int           // 默认 50
    flushInterval time.Duration // 默认 1s
    sendFn        BatchFunc
    onErr         func(error)
    ch            chan Entry    // 容量 1024，从不关闭
    wg            sync.WaitGroup
    stopCh        chan struct{}
    once          sync.Once
    closed        atomic.Bool
}
```

- `NewSinkTarget`：按类型把 `opts` 拆成 `Option` 与 `SinkOption`，忽略其他类型；构造后启动后台协程 `loop`。
- `Handle`：从折叠记录构造 `Entry`（`Time` 为零值取当前时间；`Category` 取 `category` 属性，缺省 `DefaultCategory`；`Attrs` 为 `a.Value.Any()`，分组键扁平化）。`closed` → 返回 `os.ErrClosed`；否则非阻塞入队，满则调用 `onErr(ErrQueueFull)` 并丢弃，`Handle` 恒返回 nil。
- `ErrorHandler` 在调用方协程（队列满）或后台协程（发送失败）上同步调用，必须并发安全且不阻塞；不得在 `BatchFunc`/`ErrorHandler` 内调用 `Close`（会死锁）。
- `loop`：`ticker(flushInterval)`；从 `ch` 取条目入缓冲，`len(buf) >= batchSize` 即 `flush`；ticker 到期 `flush`；收到 `stopCh` → 非阻塞排空 `ch` → `flush` → 退出。
- `flush`：缓冲为空或 `sendFn == nil` 直接返回；否则以 `context.WithTimeout(5s)` 调用 `sendFn(ctx, buf 的拷贝)`，失败调用 `onErr(err)`；**不重试**，批次丢弃。
- `Close`：`once.Do(closed.Store(true); close(stopCh); wg.Wait())`，返回 nil。已排空的条目在 `Close` 返回前全部发送完毕（每次 flush 最长 5s）。

```mermaid
sequenceDiagram
    participant C as 日志调用方 goroutine
    participant S as SinkTarget
    participant Q as loop goroutine
    participant F as sendFn
    C->>S: Handle(record)
    S->>S: closed? -> os.ErrClosed
    S-->>C: 非阻塞入队；满 -> onErr(ErrQueueFull)，返回 nil
    Q->>F: len(buf) >= batchSize -> flush（5s 超时）
    Q->>F: ticker 到期 -> flush
    C->>S: Close()
    S->>Q: close(stopCh)
    Q->>Q: 排空已缓冲条目
    Q->>F: flush
    Q-->>S: wg.Done
```

### 5.5 WebhookTarget

- `Timeout <= 0` → 5s；`http.Client{Timeout}` 每个 Target 创建一次并复用（连接复用）。
- 发送函数：`json.Marshal(entries)`（`Entry` 无 json tag，字段名即 Go 字段名；`Level` 经 `slog.Level.MarshalText` 输出为 `"ERROR"` 等文本）；`POST cfg.URL`；`Content-Type: application/json` 后叠加 `cfg.Headers`（可覆盖）；`resp.Body` 先 `io.Copy(io.Discard, resp.Body)` 再 `Close`；状态码 `>= 300` → `fmt.Errorf("webhook: unexpected status %d", code)`。
- 非法 URL 不在构造时校验，首次发送时经 `ErrorHandler` 报告（保持原始文档的构造签名）。

## 6. YAML 配置

- 解码器 `KnownFields(true)`：未知字段报错。
- `time.Duration` 字段（`timeout`、`flush_interval`）必须带单位（`5s`、`500ms`）；纯数字会按纳秒解释。

### 6.1 默认值

| 字段 | 默认值 |
| --- | --- |
| `enabled` | `true` |
| `min_level` | `info` |
| `categories` / `except` | 空 |
| `final` | `false` |
| `console.stream` / `console.json` | `stdout` / `false` |
| `file.daily` / `max_size_mb` / `max_backups` / `max_age` / `compress` / `json` | `false` / `100` / `0`（不限）/ `0`（不限）/ `false` / `false` |
| `syslog.network` / `address` / `facility` / `tag` / `hostname` | `udp` / `127.0.0.1:514` / `local0` / 进程名 / 主机名 |
| `webhook.timeout` / `batch_size` / `flush_interval` | `5s` / `50` / `1s` |

`type` 大小写不敏感；`stdout` 是 `console` 的别名。

### 6.2 严格校验（全部报错）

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

专属块与 `type` 的对应：

| type | 允许的专属块 |
| --- | --- |
| `discard` | 无 |
| `console`、`stdout` | `console` |
| `file` | `file`（必填） |
| `syslog` | `syslog`（可选，全走默认） |
| `webhook` | `webhook`（必填） |
| 自定义类型 | 仅 `params` |

`targets: []` 之外，全部 `enabled: false` 是允许的（得到一个丢弃一切的 Router）。

### 6.3 解析规则

- `min_level`：`debug`/`info`/`warn`/`warning`/`error`/`err`（大小写不敏感），其余交给 `slog.Level.UnmarshalText`（支持 `DEBUG+2` 等）。
- `facility`：`local0`–`local7`、`user`、`mail`、`daemon`、`auth`、`syslog`、`lpr`、`news`、`uucp`、`cron`、`authpriv`、`ftp`；空 → `local0`；`kern` 拒绝。
- `webhook.batch_size > 0` → `WithBatchSize`；`flush_interval > 0` → `WithFlushInterval`；`timeout` 传给 `WebhookConfig`。
- 自定义类型：`RegisterTargetFactory` 注册，工厂内用 `tc.Params.Decode(&cfg)` 解析 `params`；`params` 缺失时 `tc.Params` 为零值 `yaml.Node`，`Decode` 不报错、得到零值结构体。

## 7. 并发模型

| 组件 | 共享状态 | 保护方式 | 后台协程 |
| --- | --- | --- | --- |
| `RouterHandler` | 无（派生创建新副本） | 不可变 | 无 |
| `fileSink` | 文件句柄、`curSize`、路径、日期、`closed` | `mu` 互斥锁 | `postRotate`（压缩、清理；不持锁，只操作归档文件） |
| `SyslogTarget` | `conn`、`closed` | `mu` 互斥锁 | 无 |
| `SinkTarget` | `closed` | `atomic.Bool`；`stopCh` 由 `once` 关闭；`ch` 从不关闭 | `loop`（`wg` 跟踪，`Close` 等待） |
| `customFactories` | 注册表 | `sync.RWMutex` | 无 |
| `WriterTarget`/`HandlerTarget` | 无 | 由底层 handler / `io.Writer` 保证 | 无 |

## 8. 测试策略

按 `AGENTS.md`：路由决策、协议编码、配置转换、并发状态机走 TDD；交付前 `go test -race ./...` 全绿；时间相关断言一律轮询 + 截止时间，不用裸 `time.Sleep`。

| 测试文件 | 必测内容 |
| --- | --- |
| `router_test.go` | `matchPattern` 决策表；`Rule` 的 `Enabled`/`Exclusive`/`MatchCategory`（含排除优先、空分类）；分类优先级四级；注入规则（含空值 `category` 不注入）；预设属性不重复输出；`WithGroup` 只嵌套一次且 JSON 为嵌套对象；非 handler 型 Target 收到折叠记录（`g.a` 键）；`final` 停止分发；`Enabled` 聚合；`Close` 幂等且经派生 handler 调用等价 |
| `config_test.go` | 未知字段报错；空输入；`targets` 为空；`enabled: false` 跳过；`type` 大小写与 `stdout` 别名；专属块不匹配；`console.stream`；`webhook.url`；`min_level` 全部写法；`facility` 全表与 `kern` 拒绝；默认值表；工厂注册与 `params` 解析（含缺失）；构建失败回滚关闭已构建 Target |
| `target_file_test.go` | 构造校验；按大小轮转与归档名；`Daily` 命名与跨天归档；毫秒内多次轮转归档名不冲突；`MaxBackups`；`MaxAge`；压缩后只剩 `.gz`；不删除其他前缀的归档；派生副本并发写（`-race`）且共享 `curSize`；`Close` 后写入返回 `os.ErrClosed`；`Close` 幂等 |
| `target_syslog_test.go` | 构造默认值与非法 `network`；懒连接（地址不可达也能构造）；报文格式（正则断言完整报文）；severity 四档；facility 全表 PRI；`tag`/`hostname` 默认与 `sanitizeToken`；中文属性值保留 UTF-8；消息换行转义；写失败重连并重发（注入 `dial` 假连接）；重连失败 `errors.Join`；`Close` 后 `os.ErrClosed`；本地 UDP 监听收到报文的集成用例 |
| `target_sink_test.go` | 批次大小触发 flush；刷写间隔触发 flush；队列满回调 `ErrQueueFull`；`Handle` 恒返回 nil；`Close` 刷写缓冲且幂等；`Close` 后 `os.ErrClosed`；`sendFn == nil`；批次为拷贝（回调后修改不影响缓冲）；发送失败回调且不重试；webhook：`httptest` 断言 JSON 数组、`Level` 文本、请求头、`>= 300` 报错、`Headers` 覆盖 `Content-Type` |
| `doclinks_test.go` | `README.md` 与 `docs/**/*.md` 的相对链接与锚点必须存在；README 目录结构中列出的路径必须存在，仓库根目录的每个目录（忽略 `.git`）必须出现；`docs/README.md` 必须链接到 `docs/` 下每一页 |
| `example_test.go` | `Example*` 函数（godoc 示例，带 `// Output:`） |

示例目录由 CI 的 `go build ./...`、`go vet ./...`、lint 覆盖。

## 9. 工程配置

- `.golangci.yml`：`version: "2"`，`linters.default: standard`，启用 `revive`（规则：`exported`、`package-comments`、`var-naming`、`indent-error-flow`、`errorf`）；配置必须通过 `golangci-lint config verify`。
- CI（`.github/workflows/ci.yml`）：触发为 push 到 `develop`/`main` 与 PR；`test` 作业矩阵 `go: ['1.22', 'stable']` 执行 `go vet ./...`、`go build ./...`、`go test -race ./...`；`lint` 作业仅在 `stable` 上运行 `golangci-lint-action`，lint 版本固定 `v2.15.0`。
- README 目录结构：每张新增顶层文件/目录的工单同步更新 README 的目录树。

## 10. 与原始文档的偏离清单

| 偏离 | 原因 | 决策 |
| --- | --- | --- |
| `target_syslog.go` 导入 `path/filepath`，`filepathBase` 改用 `filepath.Base` | 原文无法编译 | — |
| 分类解析考虑预设属性，优先级见 4.1 | 子 Logger 分类失效 | ADR-0001 D2 |
| `With`/`WithGroup` 派生时回放，`Handle` 不再绑定 | 重复输出、分组翻倍、热路径分配 | ADR-0001 D1 |
| `FileTarget` 写状态下沉到共享 `fileSink` | 派生副本数据竞争 | ADR-0001 D1 |
| `fileSink.closed`：`Close` 后写入返回 `os.ErrClosed` | 原文关闭后会静默重开文件 | — |
| 归档名毫秒内去重；归档识别改为严格正则 | 归档互相覆盖；误删相似前缀的归档 | — |
| `FileTarget` 构造校验 `Dir`/`Prefix` | 防止路径分隔符注入 | — |
| 新增 `DefaultCategory`、`ErrQueueFull` | 消除魔法值；替代误导的 `context.DeadlineExceeded` | ADR-0001 D4 |
| syslog 懒连接；构造不拨号 | 服务未启动不应拖垮配置加载 | ADR-0001 D3 |
| 设施全表；`kern` 在 YAML 层拒绝 | 零值歧义 | ADR-0001 D6 |
| 属性值引号转义保留 UTF-8；消息换行转义；键中 `=`、`"` 替换 | `%q` 把中文转义成 `\uXXXX`；TCP 分帧 | — |
| `SinkTarget` 不关闭通道；`closed` 原子标记；批次传拷贝；`Close` 后 `os.ErrClosed` | send on closed channel panic | ADR-0001 D4 |
| webhook 排空响应体；错误信息不含 URL | 连接复用；URL 可能含凭据 | — |
| YAML 严格校验（见 6.2） | 配置错误在启动期暴露 | ADR-0001 D5 |
| `handlerHolder` 移至 `router.go` | 仅 Router 使用 | — |
