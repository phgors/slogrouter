// Package main 演示用 RegisterTargetFactory 把自定义 Target 类型接入 YAML 配置：
// 工厂从 params 块解析参数，自定义 Target 直接实现 Target 接口（非 handler 型），
// 因此预设属性会被折叠进记录、分组退化为扁平键。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/phgors/slogrouter"
)

// memoryParams 是自定义 Target 从 params 块解析出的参数。
type memoryParams struct {
	// Name 是缓冲区名称，必填。
	Name string `yaml:"name"`
	// MaxEntries 是最多保留的条目数，非正数时取 100。
	MaxEntries int `yaml:"max_entries"`
}

// capturedEntry 是自定义 Target 捕获的一条日志，数据已从记录中拷贝，不持有原记录。
type capturedEntry struct {
	// Level 是日志级别。
	Level slog.Level
	// Message 是日志消息。
	Message string
	// Attrs 是属性键值集合；非 handler 型 Target 收到的是折叠记录，分组键已扁平化。
	Attrs map[string]any
}

// memoryTarget 是把日志留在内存中的自定义 Target。
//
// 它没有内嵌 HandlerTarget，属于非 handler 型 Target：Router 分发前会把子 Logger 的
// 预设属性折叠进记录，分组属性以 `.` 连接为扁平键（如 http.method），而不是嵌套结构；
// 记录中也总能看到 category 属性。
type memoryTarget struct {
	slogrouter.Rule

	name       string
	maxEntries int

	mu      sync.Mutex
	entries []capturedEntry
	dropped int
	closed  bool
}

// lastMemoryTarget 保存工厂最近构造的实例，供示例在主协程检查结果。
// 示例只在加载配置前注册一次工厂，不存在并发构造。
var lastMemoryTarget *memoryTarget

// init 在配置加载前注册工厂，使 YAML 中的 type: memory 可用。
func init() {
	slogrouter.RegisterTargetFactory("memory", newMemoryTarget)
}

// newMemoryTarget 是自定义类型的工厂：解析 params，把路由选项应用到自建 Rule。
func newMemoryTarget(tc slogrouter.TargetConfig, ruleOpts []slogrouter.Option) (slogrouter.Target, error) {
	var cfg memoryParams
	// params 缺失时 tc.Params 是零值 yaml.Node；Decode 不报错并得到零值结构体。
	if !tc.Params.IsZero() {
		if err := tc.Params.Decode(&cfg); err != nil {
			return nil, fmt.Errorf("memory: decode params: %w", err)
		}
	}
	if cfg.Name == "" {
		return nil, fmt.Errorf("memory: params.name is required")
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = 100
	}

	// 工厂负责把通用字段转换出的选项应用到自己的 Rule 上。
	rule := slogrouter.Rule{MinLevel: slog.LevelInfo}
	for _, opt := range ruleOpts {
		opt(&rule)
	}

	target := &memoryTarget{
		Rule:       rule,
		name:       cfg.Name,
		maxEntries: cfg.MaxEntries,
	}
	lastMemoryTarget = target
	return target, nil
}

// Handle 捕获一条日志记录；达到容量上限后丢弃新条目并计数。
func (t *memoryTarget) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Resolve().Any()
		return true
	})

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return os.ErrClosed
	}
	if len(t.entries) >= t.maxEntries {
		t.dropped++
		return nil
	}
	t.entries = append(t.entries, capturedEntry{Level: r.Level, Message: r.Message, Attrs: attrs})
	return nil
}

// Close 停止接收新条目，幂等。
func (t *memoryTarget) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	return nil
}

// snapshot 返回已捕获条目的拷贝与因容量上限丢弃的条数。
func (t *memoryTarget) snapshot() ([]capturedEntry, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]capturedEntry(nil), t.entries...), t.dropped
}

// configYAML 是接入自定义 Target 的配置样例：通用字段由 Router 转成 Rule 选项，
// params 由注册的工厂自行解析。
const configYAML = `
targets:
  - type: console
    min_level: info
  - type: memory
    min_level: debug
    except: ["app.audit"]
    params:
      name: demo-buffer
      max_entries: 5
`

// main 运行示例，失败时以非零状态退出。
func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "示例运行失败: %v\n", err)
		os.Exit(1)
	}
}

// run 加载内嵌配置、分发几条日志并打印自定义 Target 捕获的内容。
func run() error {
	router, err := slogrouter.LoadFromReader(strings.NewReader(configYAML))
	if err != nil {
		return fmt.Errorf("加载配置: %w", err)
	}
	if lastMemoryTarget == nil {
		return fmt.Errorf("自定义 Target 未被构造")
	}

	logger := slog.New(router)

	fmt.Println("== 分发日志 ==")

	// 没有分类时使用默认分类 application，Router 把它注入记录。
	logger.Info("服务启动", "port", 8080)

	// 子 Logger 的预设属性在非 handler 型 Target 上被折叠进记录。
	serviceLogger := logger.With("service", "api")
	serviceLogger.Info("处理请求")

	// WithGroup 之后的预设属性在折叠记录里变成扁平键 http.method、http.status。
	serviceLogger.WithGroup("http").With("method", "GET", "status", 200).Info("请求完成")

	// debug 级别通过 min_level: debug 进入自定义 Target。
	serviceLogger.Debug("缓存命中", slog.String(slogrouter.CategoryKey, "app.cache"))

	// app.audit 命中 except，自定义 Target 不接收；console 不受影响。
	serviceLogger.Info("审计事件", slog.String(slogrouter.CategoryKey, "app.audit"))

	// 关闭 Router 会按序关闭各 Closer，自定义 Target 的 Close 也被调用。
	if err := router.Close(); err != nil {
		return fmt.Errorf("关闭 Router: %w", err)
	}

	fmt.Printf("\n== 自定义 Target 捕获的条目（缓冲区 %s）==\n", lastMemoryTarget.name)
	entries, dropped := lastMemoryTarget.snapshot()
	for i, entry := range entries {
		fmt.Printf("[%d] level=%s msg=%q attrs=%v\n", i+1, entry.Level, entry.Message, entry.Attrs)
	}
	if dropped > 0 {
		fmt.Printf("因容量上限丢弃 %d 条\n", dropped)
	}

	fmt.Println()
	fmt.Println("注意：分组属性在折叠记录中是扁平键（如 http.method），不是嵌套结构；")
	fmt.Println("这是非 handler 型 Target 的传播方式，需要原生回放时请包装 HandlerTarget。")
	return nil
}
