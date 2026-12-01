# Go API

不用 YAML 时，可以直接用代码组装 Router。本页给出公开 API 的完整列表与用法；签名以源码
为准。

## 概览

| 类别 | 标识符 |
| --- | --- |
| 常量 | `CategoryKey`、`DefaultCategory` |
| 分类 context | `WithCategory`、`CategoryFromContext` |
| 接口 | `Target`、`Closer`、`BatchFunc` |
| 规则 | `Rule`、`Option`、`WithMinLevel`、`WithCategories`、`WithExcept`、`WithFinal` |
| 路由 | `RouterHandler`、`New` |
| 内置 Target | `DiscardTarget`、`HandlerTarget`、`WriterTarget`、`FileTarget`、`SyslogTarget`、`SinkTarget` |
| 汇聚 | `Entry`、`SinkOption`、`WithBatchSize`、`WithFlushInterval`、`WithErrorHandler`、`ErrQueueFull` |
| webhook | `WebhookConfig`、`NewWebhookTarget` |
| 配置 | `Config`、`TargetConfig`、`LoadFromFile`、`LoadFromReader`、`BuildRouter`、`RegisterTargetFactory`、`TargetFactory` |

## 常量

```go
const CategoryKey = "category"
const DefaultCategory = "application"
```

`CategoryKey` 是分类属性在日志记录与 context 中使用的键名；`DefaultCategory` 是未提供
分类时使用的默认分类。

## 分类与 context

```go
func WithCategory(ctx context.Context, category string) context.Context
func CategoryFromContext(ctx context.Context) (string, bool)
```

`WithCategory` 在 `ctx` 为 `nil` 或 `category` 为空时原样返回 `ctx`。
`CategoryFromContext` 在未设置或值为空时返回 `("", false)`。

分类按 context 传递时必须走带 `context.Context` 的日志方法，否则 Router 读不到：

```go
ctx := slogrouter.WithCategory(context.Background(), "db.mysql")
logger.InfoContext(ctx, "连接池接近上限")
```

## 接口

### Target

```go
type Target interface {
	Enabled(ctx context.Context, level slog.Level) bool
	MatchCategory(category string) bool
	Exclusive() bool
	Handle(ctx context.Context, r slog.Record) error
}
```

契约：`Handle` 不得修改传入记录的属性切片，也不得在返回后继续持有该记录。实现方式见
[自定义 Target](custom-target.md)。

### Closer

```go
type Closer interface {
	Close() error
}
```

Router 的 `Close` 只关闭实现了该接口的 Target。实现必须幂等。

### BatchFunc

```go
type BatchFunc func(ctx context.Context, entries []Entry) error
```

汇聚目标的发送函数。`entries` 是内部缓冲的拷贝，可以安全保留。返回错误表示本批投递失败，
批次随后被丢弃且不重试。函数内不得调用目标的 `Close`（会死锁）。

## Rule 与选项

```go
type Rule struct {
	MinLevel   slog.Level
	Categories []string
	Except     []string
	Final      bool
}

func (r Rule) Enabled(_ context.Context, level slog.Level) bool
func (r Rule) Exclusive() bool
func (r Rule) MatchCategory(category string) bool
```

选项：

```go
type Option func(*Rule)
func WithMinLevel(lvl slog.Level) Option
func WithCategories(cats ...string) Option
func WithExcept(except ...string) Option
func WithFinal(final bool) Option
```

所有 `New*` 构造器都接受 `...Option`。构造 Rule 时的默认法是 `MinLevel: slog.LevelInfo`，
其余字段为零值——即 `Categories`/`Except` 为空（匹配全部）、`Final` 为 `false`。`nil`
选项被忽略。`WithCategories` 与 `WithExcept` 会拷贝切片，之后修改传入切片不影响 Rule。

匹配语义见[路由与分发](routing.md)。

## Router

```go
func New(targets ...Target) *RouterHandler

func (h *RouterHandler) Enabled(ctx context.Context, level slog.Level) bool
func (h *RouterHandler) Handle(ctx context.Context, r slog.Record) error
func (h *RouterHandler) WithAttrs(attrs []slog.Attr) slog.Handler
func (h *RouterHandler) WithGroup(name string) slog.Handler
func (h *RouterHandler) Close() error
```

`RouterHandler` 实现了 `slog.Handler`。`New` 会拷贝 `targets` 切片，之后修改原切片不影响
Router。`WithAttrs` 与 `WithGroup` 返回派生 handler（`attrs` 为空 / `name` 为空时返回
自身）。

```go
router := slogrouter.New(
	slogrouter.NewDiscardTarget(slogrouter.WithCategories("health."), slogrouter.WithFinal(true)),
	slogrouter.NewWriterTarget(os.Stdout, false, slogrouter.WithMinLevel(slog.LevelInfo)),
)
defer router.Close()

logger := slog.New(router)
logger.With("service", "api").Info("启动")
```

### 关闭语义

```go
router := slogrouter.New(targets...)
defer router.Close()

// 派生 handler 同样是 *RouterHandler，在它上面调用 Close 等价于关闭整个 Router。
derived := slog.New(router).With("service", "api").Handler()
if closer, ok := derived.(slogrouter.Closer); ok {
	_ = closer.Close()
}
```

`Close` 按 Target 声明顺序调用每个 `Closer`，返回第一个错误，并继续关闭其余 Target。
由于 Target 实例或写状态在派生副本间共享，在派生 handler 上调用与在根 Router 上调用效果
相同；派生副本上的 `Close` 与根上的 `Close` 也是幂等的（各 Target 的 `Close` 幂等）。

## 内置 Target

### DiscardTarget

```go
type DiscardTarget struct{ Rule }
func NewDiscardTarget(opts ...Option) *DiscardTarget
```

`Handle` 恒返回 `nil`。常配合 `WithFinal(true)` 过滤噪音。

### HandlerTarget

```go
type HandlerTarget struct {
	Rule
	// 未导出：被包装的 slog.Handler
}
func NewHandlerTarget(h slog.Handler, opts ...Option) *HandlerTarget
```

把任意 `slog.Handler` 包装成 Target。`Handle` 透传给被包装的 handler（`h` 为 `nil` 时
返回 `nil`）。派生时 `With`/`WithGroup` 会被原生回放到底层 handler。

### WriterTarget

```go
type WriterTarget struct {
	Rule
	// 未导出：handler slog.Handler
}
func NewWriterTarget(w io.Writer, jsonFormat bool, opts ...Option) *WriterTarget
func NewLumberjackTarget(lj *lumberjack.Logger, jsonFormat bool, opts ...Option) *WriterTarget
```

用 `slog.NewJSONHandler` 或 `slog.NewTextHandler` 包装任意 `io.Writer`。内置 handler 的
最低级别设为 `DEBUG`，级别过滤完全交给 Rule。线程安全由被包装的 `io.Writer` 保证（内置
handler 每条记录只调用一次 `Write`）。

`WriterTarget` 不实现 `Closer`：需要关闭的写入端由调用方管理。

### FileTarget

```go
type FileConfig struct {
	Dir        string
	Prefix     string
	Daily      bool
	MaxBytes   int64 // <= 0 -> 100 MiB
	MaxBackups int   // <= 0 -> 不限
	MaxAge     int   // <= 0 -> 不限，单位天
	Compress   bool
	JSON       bool
}
type FileTarget struct {
	Rule
	// 未导出：cfg、sink、handler
}
func NewFileTarget(cfg FileConfig, opts ...Option) (*FileTarget, error)
func (f *FileTarget) WithCustomHandler(h slog.Handler) *FileTarget
func (f *FileTarget) Close() error
```

`NewFileTarget` 校验 `Dir`/`Prefix`、创建目录，构造时不打开文件。`Close` 幂等，关闭后
写入返回 `os.ErrClosed`。完整行为见[文件 Target](targets/file.md)。

### SyslogTarget

```go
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
func (s *SyslogTarget) Close() error
```

`NewSyslogTarget` 只做参数校验，不做网络 I/O。`Close` 幂等。完整行为见
[syslog Target](targets/syslog.md)。

设施常量：

```go
const (
	FacilityKern     SyslogFacility = 0  // 保留给内核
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
```

零值 `FacilityKern` 在构造时被替换为 `FacilityLocal0`，无法通过 `SyslogConfig` 显式选择
kern。

### SinkTarget

```go
var ErrQueueFull = errors.New("slogrouter: sink queue full")

type Entry struct {
	Time     time.Time
	Level    slog.Level
	Category string
	Message  string
	Attrs    map[string]any
}
type SinkTarget struct {
	Rule
	// 未导出：batchSize、flushInterval、sendFn、onErr、ch、wg、stopCh、once、closed
}
type SinkOption func(*SinkTarget)
func WithBatchSize(n int) SinkOption
func WithFlushInterval(d time.Duration) SinkOption
func WithErrorHandler(fn func(error)) SinkOption
func NewSinkTarget(sendFn BatchFunc, opts ...any) *SinkTarget
func (s *SinkTarget) Close() error
```

`NewSinkTarget` 与 `NewWebhookTarget` 的 `opts` 同时接受 `Option` 与 `SinkOption`，其他
类型被忽略。默认 `batchSize` 为 50、`flushInterval` 为 1 秒、队列容量 1024 条；`Handle`
非阻塞，队列满时回调 `ErrQueueFull` 并丢弃条目。完整行为见
[webhook Target](targets/webhook.md)。

### WebhookConfig

```go
type WebhookConfig struct {
	URL     string
	Headers map[string]string
	Timeout time.Duration // <= 0 -> 5s
}
func NewWebhookTarget(cfg WebhookConfig, opts ...any) *SinkTarget
```

## 配置 API

```go
type Config struct {
	Targets []TargetConfig `yaml:"targets"`
}
```

`TargetConfig` 与各专属块的结构见[配置参考](configuration.md)。

```go
func LoadFromFile(path string) (*RouterHandler, error)
func LoadFromReader(r io.Reader) (*RouterHandler, error)
func BuildRouter(cfg Config) (*RouterHandler, error)
func RegisterTargetFactory(typ string, fn TargetFactory)

type TargetFactory func(tc TargetConfig, ruleOpts []Option) (Target, error)
```

| 函数 | 错误形态 |
| --- | --- |
| `LoadFromFile` | 打开失败：`open log config %q: ...`；其余同 `LoadFromReader` |
| `LoadFromReader` | 空输入：`log config is empty`；解码失败：`decode yaml log config: ...` |
| `BuildRouter` | `targets: at least one target is required`；单个 Target 失败：`targets[%d] (type=%q): ...` |

三者都返回 `*RouterHandler`，用它构造 `slog.Logger`。`BuildRouter` 失败时会关闭此前已
构建的 `Closer`。

## 用代码构造等价于 YAML

YAML 只是这些构造函数的前端，同一份路由两种写法等价：

| YAML | 等效代码 |
| --- | --- |
| `type: console` | `slogrouter.NewWriterTarget(os.Stdout, false, opts...)` |
| `type: stdout` | 同上（`stdout` 只是 `console` 的别名） |
| `type: file` | `slogrouter.NewFileTarget(slogrouter.FileConfig{...}, opts...)` |
| `type: discard` | `slogrouter.NewDiscardTarget(opts...)` |
| `type: syslog` | `slogrouter.NewSyslogTarget(slogrouter.SyslogConfig{...}, opts...)` |
| `type: webhook` | `slogrouter.NewWebhookTarget(slogrouter.WebhookConfig{...}, opts...)` |

差别只在错误报告时机：YAML 路径在加载期做严格校验并给出统一错误前缀；代码路径的构造错误
以各自 Target 的错误形式返回（如 `file: dir and prefix are required`）。
