// Package slogrouter 提供基于 log/slog 的多目标日志路由：一个 slog.Handler（Router）
// 持有有序的 Target 列表，每条日志按各 Target 自带的 Rule 匹配后依次分发。
package slogrouter

import (
	"context"
	"log/slog"
	"strings"
)

// CategoryKey 是分类属性在日志记录与 context 中使用的键名。
const CategoryKey = "category"

// DefaultCategory 是未提供分类时使用的默认分类。
const DefaultCategory = "application"

// categoryCtxKey 是分类在 context 中的私有键类型，避免与其他包的键冲突。
type categoryCtxKey struct{}

// WithCategory 返回带分类的 context。ctx 为 nil 或 category 为空时原样返回 ctx。
func WithCategory(ctx context.Context, category string) context.Context {
	if ctx == nil || category == "" {
		return ctx
	}
	return context.WithValue(ctx, categoryCtxKey{}, category)
}

// CategoryFromContext 从 context 中取出分类。未设置或值为空时返回 ("", false)。
func CategoryFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	category, ok := ctx.Value(categoryCtxKey{}).(string)
	if !ok || category == "" {
		return "", false
	}
	return category, true
}

// Target 是接收并输出匹配日志的终点。
//
// Enabled 与 MatchCategory 决定某条日志是否分发到该 Target，Exclusive 决定命中后
// 是否停止向后分发。Handle 的契约是不得修改传入记录的属性切片，也不得在返回后继续
// 持有该记录。
type Target interface {
	// Enabled 报告该 Target 是否启用给定级别。
	Enabled(ctx context.Context, level slog.Level) bool
	// MatchCategory 报告该 Target 是否接受给定分类。
	MatchCategory(category string) bool
	// Exclusive 报告命中该 Target 后是否停止分发。
	Exclusive() bool
	// Handle 输出一条日志记录。
	Handle(ctx context.Context, r slog.Record) error
}

// Closer 是可被 Router 优雅关闭的 Target。
type Closer interface {
	// Close 释放 Target 持有的资源，实现必须幂等。
	Close() error
}

// Rule 是 Target 自带的匹配条件：最低级别、包含模式列表、排除模式列表与是否独占。
type Rule struct {
	// MinLevel 是允许通过的最低级别。
	MinLevel slog.Level
	// Categories 是包含模式列表；为空或含 `*` 时匹配全部分类。
	Categories []string
	// Except 是排除模式列表，优先于 Categories。
	Except []string
	// Final 为 true 时，命中该 Target 后不再分发给后续 Target。
	Final bool
}

// Enabled 报告级别是否不低于 MinLevel。
func (r Rule) Enabled(_ context.Context, level slog.Level) bool {
	return level >= r.MinLevel
}

// Exclusive 报告命中该 Rule 后是否停止分发。
func (r Rule) Exclusive() bool {
	return r.Final
}

// MatchCategory 报告分类是否满足包含与排除模式。空分类按 DefaultCategory 处理；
// 任一排除模式命中即拒绝；包含列表为空表示全部通过。
func (r Rule) MatchCategory(category string) bool {
	if category == "" {
		category = DefaultCategory
	}
	for _, pattern := range r.Except {
		if matchPattern(category, pattern) {
			return false
		}
	}
	if len(r.Categories) == 0 {
		return true
	}
	for _, pattern := range r.Categories {
		if matchPattern(category, pattern) {
			return true
		}
	}
	return false
}

// matchPattern 报告分类是否命中单个模式：`*` 匹配全部；以 `.` 结尾为前缀匹配；其余
// 匹配精确分类及其子级。
func matchPattern(val, pattern string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, ".") {
		return strings.HasPrefix(val, pattern)
	}
	return val == pattern || strings.HasPrefix(val, pattern+".")
}

// handlerHolder 是包装了 slog.Handler 的 Target 的公共接口，用于在派生时把预设属性
// 与分组原生回放到底层 handler。
type handlerHolder interface {
	// getHandler 返回底层 handler。
	getHandler() slog.Handler
	// withHandler 返回替换了底层 handler 的副本，其余状态与原 Target 共享。
	withHandler(h slog.Handler) Target
}

// withOp 是子 Logger 发起的一次派生操作，按调用顺序记录在 RouterHandler 中。
type withOp struct {
	// group 非空表示一次 WithGroup。
	group string
	// attrs 非空表示一次 WithAttrs。
	attrs []slog.Attr
}

// RouterHandler 是持有有序 Target 列表、实现 slog.Handler 的分发器。
//
// 派生通过 WithAttrs 与 WithGroup 完成：handler 型 Target 在派生时生成已绑定预设属性
// 与分组的副本，非 handler 型 Target 在分发时把预设属性折叠进记录。
type RouterHandler struct {
	targets []Target
	ops     []withOp
}

// New 用给定 Target 构造 RouterHandler，Target 顺序即分发顺序。
func New(targets ...Target) *RouterHandler {
	return &RouterHandler{targets: append([]Target(nil), targets...)}
}

// Enabled 报告是否有任一 Target 启用给定级别；无 Target 时返回 false。
func (h *RouterHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, t := range h.targets {
		if t.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

// WithAttrs 返回携带预设属性的派生 handler。attrs 为空时返回自身。
func (h *RouterHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}

	derived := &RouterHandler{
		targets: make([]Target, len(h.targets)),
		ops:     append(append([]withOp(nil), h.ops...), withOp{attrs: append([]slog.Attr(nil), attrs...)}),
	}
	op := derived.ops[len(derived.ops)-1]
	for i, t := range h.targets {
		derived.targets[i] = bindOp(t, op)
	}
	return derived
}

// WithGroup 返回把后续属性放入命名分组的派生 handler。name 为空时返回自身。
func (h *RouterHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}

	derived := &RouterHandler{
		targets: make([]Target, len(h.targets)),
		ops:     append(append([]withOp(nil), h.ops...), withOp{group: name}),
	}
	op := derived.ops[len(derived.ops)-1]
	for i, t := range h.targets {
		derived.targets[i] = bindOp(t, op)
	}
	return derived
}

// bindOp 把一次派生操作应用到单个 Target：handler 型 Target 生成已回放该操作的副本，
// 其余 Target（含底层 handler 为 nil 的）原样返回，实例在派生副本间共享。
func bindOp(t Target, op withOp) Target {
	holder, ok := t.(handlerHolder)
	if !ok {
		return t
	}
	handler := holder.getHandler()
	if handler == nil {
		return t
	}
	if len(op.attrs) != 0 {
		handler = handler.WithAttrs(op.attrs)
	}
	if op.group != "" {
		handler = handler.WithGroup(op.group)
	}
	return holder.withHandler(handler)
}

// Handle 解析分类后按声明顺序把记录分发给匹配的 Target，返回第一个错误。
//
// handler 型 Target 收到注入了分类的原始记录；非 handler 型 Target 收到额外折叠了预设
// 属性的记录，该折叠记录在首个匹配的非 handler 型 Target 处懒构建一次。
func (h *RouterHandler) Handle(ctx context.Context, r slog.Record) error {
	category, inject := h.resolveCategory(ctx, r)

	base := r
	if inject && !hasAttr(r, CategoryKey) {
		base = r.Clone()
		base.AddAttrs(slog.String(CategoryKey, category))
	}

	var (
		folded      slog.Record
		foldedReady bool
		firstErr    error
	)
	for _, t := range h.targets {
		if !t.Enabled(ctx, r.Level) || !t.MatchCategory(category) {
			continue
		}

		record := base
		if _, holder := t.(handlerHolder); !holder {
			if !foldedReady {
				folded = h.foldRecord(base, r)
				foldedReady = true
			}
			record = folded
		}

		if err := t.Handle(ctx, record); err != nil && firstErr == nil {
			firstErr = err
		}
		if t.Exclusive() {
			break
		}
	}
	return firstErr
}

// Close 按顺序关闭实现 Closer 的 Target，返回第一个错误。在任意派生 handler 上调用都
// 等价于关闭整个 Router。
func (h *RouterHandler) Close() error {
	var firstErr error
	for _, t := range h.targets {
		closer, ok := t.(Closer)
		if !ok {
			continue
		}
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// resolveCategory 解析本次日志的分类，并报告分类是否来自 context 或默认值（即需要注入）。
//
// 优先级：调用点属性中最后一个非空的 category -> 预设属性中最后一个非空的顶层
// category（分组内属性不参与）-> context -> 默认分类。
func (h *RouterHandler) resolveCategory(ctx context.Context, r slog.Record) (string, bool) {
	if category := lastCategoryValue(r); category != "" {
		return category, false
	}
	if category := h.presetCategory(); category != "" {
		return category, false
	}
	if category, ok := CategoryFromContext(ctx); ok {
		return category, true
	}
	return DefaultCategory, true
}

// presetCategory 返回预设属性中最后一个非空的顶层 category，跳过分组之后的属性。
func (h *RouterHandler) presetCategory() string {
	category := ""
	grouped := false
	for _, op := range h.ops {
		if op.group != "" {
			grouped = true
			continue
		}
		if grouped {
			continue
		}
		for _, a := range op.attrs {
			if value := categoryValue(a); value != "" {
				category = value
			}
		}
	}
	return category
}

// foldRecord 构造供非 handler 型 Target 使用的记录：先按序写入各次 WithAttrs 的属性
// （带分组前缀），再追加 base 的全部属性。
func (h *RouterHandler) foldRecord(base, r slog.Record) slog.Record {
	folded := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	var groups []string
	for _, op := range h.ops {
		if op.group != "" {
			groups = append(groups, op.group)
		}
		for _, a := range op.attrs {
			appendFlat(&folded, groups, a)
		}
	}
	base.Attrs(func(a slog.Attr) bool {
		appendFlat(&folded, nil, a)
		return true
	})
	return folded
}

// appendFlat 把属性写入记录，分组值递归展开，键用 `.` 连接前缀；空键分组在当前前缀下
// 展开。
func appendFlat(rec *slog.Record, groups []string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		next := groups
		if a.Key != "" {
			next = append(append([]string(nil), groups...), a.Key)
		}
		for _, child := range a.Value.Group() {
			appendFlat(rec, next, child)
		}
		return
	}
	key := a.Key
	if len(groups) != 0 {
		key = strings.Join(append(append([]string(nil), groups...), a.Key), ".")
	}
	rec.AddAttrs(slog.Attr{Key: key, Value: a.Value})
}

// lastCategoryValue 返回记录中最后一个非空分类属性的值。
func lastCategoryValue(r slog.Record) string {
	value := ""
	r.Attrs(func(a slog.Attr) bool {
		if v := categoryValue(a); v != "" {
			value = v
		}
		return true
	})
	return value
}

// categoryValue 返回分类属性的字符串值；键不匹配、值不是字符串或为空时返回空串。
func categoryValue(a slog.Attr) string {
	if a.Key != CategoryKey {
		return ""
	}
	resolved := a.Value.Resolve()
	if resolved.Kind() != slog.KindString {
		return ""
	}
	return resolved.String()
}

// hasAttr 报告记录中是否存在指定键的顶层属性，值是否为空不影响结果。
func hasAttr(r slog.Record, key string) bool {
	found := false
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			found = true
			return false
		}
		return true
	})
	return found
}
