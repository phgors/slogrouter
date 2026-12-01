package slogrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- 测试替身 ---

// captureTarget 是记录收到的日志记录的非 handler 型 Target 替身。
type captureTarget struct {
	rule    Rule
	records []slog.Record
	err     error

	mu            sync.Mutex
	closeAttempts int
	closeRuns     int
	closed        bool
}

func newCaptureTarget(opts ...Option) *captureTarget {
	return &captureTarget{rule: buildRule(opts...)}
}

func (c *captureTarget) Enabled(ctx context.Context, level slog.Level) bool {
	return c.rule.Enabled(ctx, level)
}

func (c *captureTarget) MatchCategory(category string) bool {
	return c.rule.MatchCategory(category)
}

func (c *captureTarget) Exclusive() bool { return c.rule.Exclusive() }

func (c *captureTarget) Handle(_ context.Context, r slog.Record) error {
	c.records = append(c.records, r)
	return c.err
}

func (c *captureTarget) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closeAttempts++
	if !c.closed {
		c.closed = true
		c.closeRuns++
	}
	return nil
}

func (c *captureTarget) snapshot() []slog.Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]slog.Record(nil), c.records...)
}

// newTestRecord 构造固定时间戳的日志记录，避免断言依赖真实时间。
func newTestRecord(level slog.Level, msg string, attrs ...slog.Attr) slog.Record {
	r := slog.NewRecord(time.Unix(0, 0), level, msg, 0)
	r.AddAttrs(attrs...)
	return r
}

// recordAttrs 把记录的属性展开成键值映射。
func recordAttrs(r slog.Record) map[string]string {
	attrs := make(map[string]string)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	return attrs
}

func countOccurrences(s, sub string) int {
	return strings.Count(s, sub)
}

// --- 模式匹配 ---

func TestMatchPattern(t *testing.T) {
	tests := []struct {
		name    string
		val     string
		pattern string
		want    bool
	}{
		{name: "通配匹配任意分类", val: "db.mysql", pattern: "*", want: true},
		{name: "通配匹配空分类", val: "", pattern: "*", want: true},
		{name: "前缀匹配子级", val: "db.mysql", pattern: "db.", want: true},
		{name: "前缀匹配自身带点", val: "db.", pattern: "db.", want: true},
		{name: "前缀不匹配同名前缀", val: "db", pattern: "db.", want: false},
		{name: "前缀不匹配同前缀的他人", val: "dbc", pattern: "db.", want: false},
		{name: "精确匹配自身", val: "app.order", pattern: "app.order", want: true},
		{name: "精确匹配子级", val: "app.order.pay", pattern: "app.order", want: true},
		{name: "精确模式不匹配相似分类", val: "app.orders", pattern: "app.order", want: false},
		{name: "精确模式不匹配父级", val: "app", pattern: "app.order", want: false},
		{name: "精确模式匹配单词本身", val: "db", pattern: "db", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchPattern(tt.val, tt.pattern); got != tt.want {
				t.Fatalf("matchPattern(%q, %q) = %v，期望 %v", tt.val, tt.pattern, got, tt.want)
			}
		})
	}
}

// --- Rule 匹配 ---

func TestRuleEnabled(t *testing.T) {
	rule := Rule{MinLevel: slog.LevelWarn}
	ctx := context.Background()

	if rule.Enabled(ctx, slog.LevelInfo) {
		t.Fatal("低于 MinLevel 的级别不应启用")
	}
	if !rule.Enabled(ctx, slog.LevelWarn) {
		t.Fatal("等于 MinLevel 的级别应启用")
	}
	if !rule.Enabled(ctx, slog.LevelError) {
		t.Fatal("高于 MinLevel 的级别应启用")
	}
}

func TestRuleExclusive(t *testing.T) {
	if (Rule{Final: false}).Exclusive() {
		t.Fatal("Final 为 false 时不应独占")
	}
	if !(Rule{Final: true}).Exclusive() {
		t.Fatal("Final 为 true 时应独占")
	}
}

func TestRuleMatchCategory(t *testing.T) {
	tests := []struct {
		name     string
		rule     Rule
		category string
		want     bool
	}{
		{name: "空包含列表匹配全部", rule: Rule{}, category: "db.mysql", want: true},
		{name: "通配包含匹配全部", rule: Rule{Categories: []string{"*"}}, category: "db.mysql", want: true},
		{name: "前缀包含匹配子级", rule: Rule{Categories: []string{"db."}}, category: "db.mysql", want: true},
		{name: "前缀包含不匹配他人", rule: Rule{Categories: []string{"db."}}, category: "app", want: false},
		{name: "精确包含匹配子级", rule: Rule{Categories: []string{"app.order"}}, category: "app.order.pay", want: true},
		{name: "精确包含不匹配相似分类", rule: Rule{Categories: []string{"app.order"}}, category: "app.orders", want: false},
		{
			name:     "排除模式优先于包含模式",
			rule:     Rule{Categories: []string{"db."}, Except: []string{"db.secret"}},
			category: "db.secret",
			want:     false,
		},
		{
			name:     "排除模式连带拒绝其子级",
			rule:     Rule{Categories: []string{"*"}, Except: []string{"db.secret"}},
			category: "db.secret.key",
			want:     false,
		},
		{
			name:     "排除模式之外仍可匹配",
			rule:     Rule{Categories: []string{"db."}, Except: []string{"db.secret"}},
			category: "db.mysql",
			want:     true,
		},
		{name: "空分类按默认分类匹配", rule: Rule{Categories: []string{"application"}}, category: "", want: true},
		{name: "空分类不匹配其他包含模式", rule: Rule{Categories: []string{"db."}}, category: "", want: false},
		{
			name:     "空分类也受排除模式约束",
			rule:     Rule{Except: []string{"application"}},
			category: "",
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.rule.MatchCategory(tt.category); got != tt.want {
				t.Fatalf("MatchCategory(%q) = %v，期望 %v", tt.category, got, tt.want)
			}
		})
	}
}

// --- 分类来源与优先级 ---

func TestWithCategoryRoundTrip(t *testing.T) {
	ctx := context.Background()
	var nilCtx context.Context

	if got := WithCategory(ctx, ""); got != ctx {
		t.Fatal("空分类应原样返回 context")
	}
	if got := WithCategory(nilCtx, "db"); got != nil {
		t.Fatal("nil context 应原样返回")
	}

	got := WithCategory(ctx, "db.mysql")
	category, ok := CategoryFromContext(got)
	if !ok || category != "db.mysql" {
		t.Fatalf("CategoryFromContext() = (%q, %v)，期望 (\"db.mysql\", true)", category, ok)
	}

	if _, ok := CategoryFromContext(ctx); ok {
		t.Fatal("未写入分类的 context 不应返回分类")
	}
	if _, ok := CategoryFromContext(nilCtx); ok {
		t.Fatal("nil context 不应返回分类")
	}
}

func TestResolveCategoryPriority(t *testing.T) {
	base := New(NewDiscardTarget())
	ctx := WithCategory(context.Background(), "ctx.category")

	tests := []struct {
		name       string
		handler    *RouterHandler
		ctx        context.Context
		record     slog.Record
		wantCat    string
		wantInject bool
	}{
		{
			name:       "调用点属性优先于其他来源",
			handler:    base.WithAttrs([]slog.Attr{slog.String("category", "preset")}).(*RouterHandler),
			ctx:        ctx,
			record:     newTestRecord(slog.LevelInfo, "m", slog.String("category", "call")),
			wantCat:    "call",
			wantInject: false,
		},
		{
			name:       "调用点多个分类取最后一个",
			handler:    base,
			ctx:        context.Background(),
			record:     newTestRecord(slog.LevelInfo, "m", slog.String("category", "first"), slog.String("category", "last")),
			wantCat:    "last",
			wantInject: false,
		},
		{
			name:       "调用点空分类被跳过回落到 context",
			handler:    base,
			ctx:        ctx,
			record:     newTestRecord(slog.LevelInfo, "m", slog.String("category", "")),
			wantCat:    "ctx.category",
			wantInject: true,
		},
		{
			name:       "调用点非字符串分类被忽略回落到 context",
			handler:    base,
			ctx:        ctx,
			record:     newTestRecord(slog.LevelInfo, "m", slog.Int("category", 1)),
			wantCat:    "ctx.category",
			wantInject: true,
		},
		{
			name:       "预设属性优先于 context",
			handler:    base.WithAttrs([]slog.Attr{slog.String("category", "preset")}).(*RouterHandler),
			ctx:        ctx,
			record:     newTestRecord(slog.LevelInfo, "m"),
			wantCat:    "preset",
			wantInject: false,
		},
		{
			name: "多个预设属性后者覆盖",
			handler: base.WithAttrs([]slog.Attr{slog.String("category", "old")}).
				WithAttrs([]slog.Attr{slog.String("category", "new")}).(*RouterHandler),
			ctx:        context.Background(),
			record:     newTestRecord(slog.LevelInfo, "m"),
			wantCat:    "new",
			wantInject: false,
		},
		{
			name:       "分组之后的预设属性不参与解析",
			handler:    base.WithGroup("g").WithAttrs([]slog.Attr{slog.String("category", "grouped")}).(*RouterHandler),
			ctx:        context.Background(),
			record:     newTestRecord(slog.LevelInfo, "m"),
			wantCat:    DefaultCategory,
			wantInject: true,
		},
		{
			name:       "context 分类",
			handler:    base,
			ctx:        ctx,
			record:     newTestRecord(slog.LevelInfo, "m"),
			wantCat:    "ctx.category",
			wantInject: true,
		},
		{
			name:       "默认分类",
			handler:    base,
			ctx:        context.Background(),
			record:     newTestRecord(slog.LevelInfo, "m"),
			wantCat:    DefaultCategory,
			wantInject: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			category, inject := tt.handler.resolveCategory(tt.ctx, tt.record)
			if category != tt.wantCat || inject != tt.wantInject {
				t.Fatalf("resolveCategory() = (%q, %v)，期望 (%q, %v)", category, inject, tt.wantCat, tt.wantInject)
			}
		})
	}
}

func TestCategoryInjection(t *testing.T) {
	tests := []struct {
		name      string
		ctx       context.Context
		record    slog.Record
		wantAttrs map[string]string
	}{
		{
			name:      "context 分类注入到记录末尾",
			ctx:       WithCategory(context.Background(), "ctx.category"),
			record:    newTestRecord(slog.LevelInfo, "m", slog.String("k", "v")),
			wantAttrs: map[string]string{"k": "v", "category": "ctx.category"},
		},
		{
			name:      "默认分类注入",
			ctx:       context.Background(),
			record:    newTestRecord(slog.LevelInfo, "m"),
			wantAttrs: map[string]string{"category": DefaultCategory},
		},
		{
			name:      "调用点已有分类不再注入",
			ctx:       context.Background(),
			record:    newTestRecord(slog.LevelInfo, "m", slog.String("category", "call")),
			wantAttrs: map[string]string{"category": "call"},
		},
		{
			name:      "空值分类键阻止注入",
			ctx:       WithCategory(context.Background(), "ctx.category"),
			record:    newTestRecord(slog.LevelInfo, "m", slog.String("category", "")),
			wantAttrs: map[string]string{"category": ""},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := newCaptureTarget()
			router := New(target)

			if err := router.Handle(tt.ctx, tt.record); err != nil {
				t.Fatalf("Handle() 返回错误: %v", err)
			}
			records := target.snapshot()
			if len(records) != 1 {
				t.Fatalf("期望收到 1 条记录，实际 %d 条", len(records))
			}
			got := recordAttrs(records[0])
			for k, want := range tt.wantAttrs {
				if got[k] != want {
					t.Fatalf("属性 %q = %q，期望 %q（全部属性 %v）", k, got[k], want, got)
				}
			}
			if len(tt.wantAttrs) == 1 {
				if n := countCategoryKey(records[0]); n != 1 {
					t.Fatalf("category 键出现 %d 次，期望 1 次", n)
				}
			}
		})
	}
}

// countCategoryKey 统计记录里顶层 category 键出现的次数。
func countCategoryKey(r slog.Record) int {
	n := 0
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == CategoryKey {
			n++
		}
		return true
	})
	return n
}

// --- 分发语义 ---

func TestHandleDispatchesToMatchingTargets(t *testing.T) {
	match := newCaptureTarget()
	missLevel := newCaptureTarget(WithMinLevel(slog.LevelError))
	missCategory := newCaptureTarget(WithCategories("db."))

	router := New(match, missLevel, missCategory)
	if err := router.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}

	if len(match.snapshot()) != 1 {
		t.Fatal("匹配的 Target 应收到记录")
	}
	if len(missLevel.snapshot()) != 0 {
		t.Fatal("未达最低级别的 Target 不应收到记录")
	}
	if len(missCategory.snapshot()) != 0 {
		t.Fatal("分类不匹配的 Target 不应收到记录")
	}
}

func TestHandleFinalStopsDispatch(t *testing.T) {
	final := newCaptureTarget(WithFinal(true))
	after := newCaptureTarget()

	router := New(final, after)
	if err := router.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}

	if len(final.snapshot()) != 1 {
		t.Fatal("独占 Target 应收到记录")
	}
	if len(after.snapshot()) != 0 {
		t.Fatal("独占命中后不应继续分发")
	}
}

func TestHandleReturnsFirstErrorAndContinues(t *testing.T) {
	firstErr := errors.New("首个错误")
	secondErr := errors.New("第二个错误")

	failing := newCaptureTarget()
	failing.err = firstErr
	alsoFailing := newCaptureTarget()
	alsoFailing.err = secondErr
	trailing := newCaptureTarget()

	router := New(failing, alsoFailing, trailing)
	if err := router.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); !errors.Is(err, firstErr) {
		t.Fatalf("Handle() 错误 = %v，期望 %v", err, firstErr)
	}
	if len(trailing.snapshot()) != 1 {
		t.Fatal("某个 Target 出错后仍应继续分发")
	}
}

func TestEnabledAggregatesTargets(t *testing.T) {
	quiet := newCaptureTarget(WithMinLevel(slog.LevelError))
	loud := newCaptureTarget(WithMinLevel(slog.LevelDebug))
	ctx := context.Background()

	if !New(quiet, loud).Enabled(ctx, slog.LevelDebug) {
		t.Fatal("任一 Target 启用时应启用")
	}
	if New(quiet).Enabled(ctx, slog.LevelInfo) {
		t.Fatal("全部 Target 未启用时不应启用")
	}
	if New().Enabled(ctx, slog.LevelError) {
		t.Fatal("无 Target 时不应启用")
	}
}

func TestNewCopiesTargets(t *testing.T) {
	original := newCaptureTarget()
	replacement := newCaptureTarget()

	targets := []Target{original}
	router := New(targets...)
	targets[0] = replacement

	if err := router.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}
	if len(original.snapshot()) != 1 {
		t.Fatal("New 应拷贝 Target 切片，不受调用方后续修改影响")
	}
	if len(replacement.snapshot()) != 0 {
		t.Fatal("New 不应持有调用方切片的别名")
	}
}

// --- 预设属性与分组的传播 ---

func TestWithEmptyReturnsSelf(t *testing.T) {
	router := New(newCaptureTarget())

	if router.WithAttrs(nil) != router {
		t.Fatal("空属性应返回自身")
	}
	if router.WithAttrs([]slog.Attr{}) != router {
		t.Fatal("空属性切片应返回自身")
	}
	if router.WithGroup("") != router {
		t.Fatal("空分组名应返回自身")
	}
}

// jsonHelper 构造 JSON handler，并去掉时间使输出可断言。
func jsonHelper(buf *bytes.Buffer) slog.Handler {
	return slog.NewJSONHandler(buf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})
}

func TestHandlerTargetDoesNotDuplicatePresetAttrs(t *testing.T) {
	var buf bytes.Buffer
	router := New(NewHandlerTarget(jsonHelper(&buf)))
	logger := slog.New(router).With(slog.String("k", "v"))

	logger.Info("m")

	out := buf.String()
	if n := countOccurrences(out, `"k":`); n != 1 {
		t.Fatalf("预设属性输出 %d 次，期望 1 次：%s", n, out)
	}
	if n := countOccurrences(out, `"category":`); n != 1 {
		t.Fatalf("category 输出 %d 次，期望 1 次：%s", n, out)
	}
	if !strings.Contains(out, `"k":"v"`) {
		t.Fatalf("输出缺少预设属性：%s", out)
	}
}

func TestWithGroupNestsOnce(t *testing.T) {
	var buf bytes.Buffer
	router := New(NewHandlerTarget(jsonHelper(&buf)))
	logger := slog.New(router).WithGroup("g")

	logger.Info("m", slog.Int("a", 1))

	out := buf.String()
	if n := countOccurrences(out, `"g":`); n != 1 {
		t.Fatalf("分组键输出 %d 次，期望 1 次：%s", n, out)
	}

	var decoded map[string]any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("解析 JSON 输出失败: %v", err)
	}
	group, ok := decoded["g"].(map[string]any)
	if !ok {
		t.Fatalf("分组应为嵌套对象：%s", out)
	}
	if _, nested := group["g"]; nested {
		t.Fatalf("分组不应重复嵌套：%s", out)
	}
	if group["a"] != float64(1) {
		t.Fatalf("分组内属性 a = %v，期望 1：%s", group["a"], out)
	}
}

func TestNonHandlerTargetReceivesFoldedRecord(t *testing.T) {
	target := newCaptureTarget()
	router := New(target).WithGroup("g").WithAttrs([]slog.Attr{slog.String("a", "1")}).(*RouterHandler)

	if err := router.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}

	records := target.snapshot()
	if len(records) != 1 {
		t.Fatalf("期望收到 1 条记录，实际 %d 条", len(records))
	}

	attrs := recordAttrs(records[0])
	if attrs["g.a"] != "1" {
		t.Fatalf("折叠记录的键 g.a = %q，期望 \"1\"（全部属性 %v）", attrs["g.a"], attrs)
	}
	if attrs[CategoryKey] != DefaultCategory {
		t.Fatalf("折叠记录应含默认分类，实际 %v", attrs)
	}
}

func TestFoldedRecordIncludesPresetCategory(t *testing.T) {
	target := newCaptureTarget()
	router := New(target).WithAttrs([]slog.Attr{slog.String(CategoryKey, "db.mysql")}).(*RouterHandler)

	if err := router.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}

	records := target.snapshot()
	if len(records) != 1 {
		t.Fatalf("期望收到 1 条记录，实际 %d 条", len(records))
	}
	if got := recordAttrs(records[0])[CategoryKey]; got != "db.mysql" {
		t.Fatalf("折叠记录的分类 = %q，期望 \"db.mysql\"", got)
	}
	if n := countCategoryKey(records[0]); n != 1 {
		t.Fatalf("折叠记录的 category 键出现 %d 次，期望 1 次", n)
	}
}

func TestFoldedRecordFlattensNestedGroups(t *testing.T) {
	target := newCaptureTarget()
	router := New(target).
		WithGroup("g").
		WithAttrs([]slog.Attr{slog.Group("sub", slog.Int("x", 7))}).
		WithGroup("").
		WithAttrs([]slog.Attr{slog.Group("", slog.String("y", "z"))}).(*RouterHandler)

	if err := router.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}

	records := target.snapshot()
	if len(records) != 1 {
		t.Fatalf("期望收到 1 条记录，实际 %d 条", len(records))
	}

	attrs := recordAttrs(records[0])
	if attrs["g.sub.x"] != "7" {
		t.Fatalf("嵌套分组键 = %q，期望 \"g.sub.x\"（全部属性 %v）", attrs["g.sub.x"], attrs)
	}
	if attrs["g.y"] != "z" {
		t.Fatalf("空键分组键 = %q，期望 \"g.y\"（全部属性 %v）", attrs["g.y"], attrs)
	}
}

// skipAttr 用于验证折叠记录会丢弃解析后为零值的属性。
func skipAttr() slog.Attr {
	return slog.Attr{}
}

func TestFoldedRecordSkipsEmptyAttr(t *testing.T) {
	target := newCaptureTarget()
	router := New(target).WithAttrs([]slog.Attr{slog.String("k", "v"), skipAttr()}).(*RouterHandler)

	if err := router.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}

	attrs := recordAttrs(target.snapshot()[0])
	if attrs["k"] != "v" {
		t.Fatalf("折叠记录缺少预留属性（全部属性 %v）", attrs)
	}
	if _, ok := attrs[""]; ok {
		t.Fatalf("折叠记录不应写入空属性（全部属性 %v）", attrs)
	}
}

func TestFoldedRecordBuiltOnceForMultipleNonHandlerTargets(t *testing.T) {
	first := newCaptureTarget()
	second := newCaptureTarget()

	router := New(first, second).WithAttrs([]slog.Attr{slog.String("k", "v")}).(*RouterHandler)
	if err := router.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}

	if len(first.snapshot()) != 1 || len(second.snapshot()) != 1 {
		t.Fatal("两个非 handler 型 Target 都应收到记录")
	}
	if got := recordAttrs(second.snapshot()[0]); got["k"] != "v" {
		t.Fatalf("折叠记录缺少预设属性（全部属性 %v）", got)
	}
}

func TestMixedTargetsPropagatePerType(t *testing.T) {
	var buf bytes.Buffer
	folded := newCaptureTarget()

	router := New(NewHandlerTarget(jsonHelper(&buf)), folded).WithAttrs([]slog.Attr{slog.String("k", "v")}).(*RouterHandler)
	if err := router.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}

	out := buf.String()
	if n := countOccurrences(out, `"k":`); n != 1 {
		t.Fatalf("handler 型 Target 输出预设属性 %d 次，期望 1 次：%s", n, out)
	}

	records := folded.snapshot()
	if len(records) != 1 {
		t.Fatalf("非 handler 型 Target 应收到 1 条记录，实际 %d 条", len(records))
	}
	if got := recordAttrs(records[0])["k"]; got != "v" {
		t.Fatalf("非 handler 型 Target 收到的折叠记录缺少预设属性，实际 %v", recordAttrs(records[0]))
	}
}

func TestHandlerTargetReplaysWithOpsNatively(t *testing.T) {
	var buf bytes.Buffer
	target := NewHandlerTarget(jsonHelper(&buf))
	router := New(target)

	derived := router.WithGroup("g").WithAttrs([]slog.Attr{slog.String("k", "v")}).(*RouterHandler)

	if len(derived.targets) != 1 {
		t.Fatalf("派生后应有 1 个 Target，实际 %d 个", len(derived.targets))
	}
	if derived.targets[0] == Target(target) {
		t.Fatal("handler 型 Target 在派生时应生成副本")
	}
	if err := derived.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("解析 JSON 输出失败: %v", err)
	}
	group, ok := decoded["g"].(map[string]any)
	if !ok || group["k"] != "v" {
		t.Fatalf("分组内预设属性应原生回放为嵌套对象：%s", buf.String())
	}
}

func TestBindOpKeepsNilHandlerTarget(t *testing.T) {
	holder := NewHandlerTarget(nil)
	router := New(holder)

	derived := router.WithAttrs([]slog.Attr{slog.String("k", "v")}).(*RouterHandler)
	if len(derived.targets) != 1 {
		t.Fatalf("派生后应有 1 个 Target，实际 %d 个", len(derived.targets))
	}
	if derived.targets[0] != Target(holder) {
		t.Fatal("底层 handler 为 nil 时应原样返回 Target")
	}
	if err := derived.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("Handle() 返回错误: %v", err)
	}
}

func TestHandlerTargetHandleWithNilHandler(t *testing.T) {
	if err := NewHandlerTarget(nil).Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("handler 为 nil 时 Handle() 应返回 nil，实际 %v", err)
	}
}

// --- 关闭 ---

func TestCloseCallsClosersInOrder(t *testing.T) {
	first := newCaptureTarget()
	second := newCaptureTarget()
	notCloser := NewHandlerTarget(nil)

	router := New(first, notCloser, second)
	if err := router.Close(); err != nil {
		t.Fatalf("Close() 返回错误: %v", err)
	}

	if first.closeRuns != 1 || second.closeRuns != 1 {
		t.Fatalf("每个 Closer 应关闭 1 次，实际 %d / %d", first.closeRuns, second.closeRuns)
	}
}

func TestCloseIdempotentAcrossDerivedHandler(t *testing.T) {
	target := newCaptureTarget()
	router := New(target)
	derived := router.WithAttrs([]slog.Attr{slog.String("k", "v")}).(*RouterHandler)

	if err := derived.Close(); err != nil {
		t.Fatalf("派生 handler Close() 返回错误: %v", err)
	}
	if err := router.Close(); err != nil {
		t.Fatalf("再次 Close() 返回错误: %v", err)
	}

	// 派生副本共享同一 Target 实例：两次关闭只产生一次实际关闭。
	if target.closeRuns != 1 {
		t.Fatalf("Target 实际关闭 %d 次，期望 1 次", target.closeRuns)
	}
	if target.closeAttempts != 2 {
		t.Fatalf("Target 被调用关闭 %d 次，期望 2 次", target.closeAttempts)
	}
}

// failingCloser 是关闭时返回错误的 Closer 替身。
type failingCloser struct {
	err error
	run int
}

func (f *failingCloser) Enabled(context.Context, slog.Level) bool  { return true }
func (f *failingCloser) MatchCategory(string) bool                 { return true }
func (f *failingCloser) Exclusive() bool                           { return false }
func (f *failingCloser) Handle(context.Context, slog.Record) error { return nil }
func (f *failingCloser) Close() error {
	f.run++
	return f.err
}

func TestCloseReturnsFirstErrorAndContinues(t *testing.T) {
	wantErr := errors.New("关闭失败")
	failing := &failingCloser{err: wantErr}
	trailing := newCaptureTarget()

	router := New(failing, trailing)
	if err := router.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("Close() 错误 = %v，期望 %v", err, wantErr)
	}
	if trailing.closeRuns != 1 {
		t.Fatal("某个 Target 关闭失败后仍应关闭其余 Target")
	}
}

// --- 内置 Target ---

func TestDiscardTarget(t *testing.T) {
	target := NewDiscardTarget(WithCategories("health."))

	if !target.MatchCategory("health.check") {
		t.Fatal("DiscardTarget 应保留 Rule 的分类匹配")
	}
	if target.MatchCategory("db.mysql") {
		t.Fatal("DiscardTarget 的分类匹配应受 Rule 约束")
	}
	if err := target.Handle(context.Background(), newTestRecord(slog.LevelInfo, "m")); err != nil {
		t.Fatalf("DiscardTarget.Handle() 应返回 nil，实际 %v", err)
	}
}

func TestBuildRuleDefaultsAndNilOption(t *testing.T) {
	rule := buildRule(nil, WithCategories("db."), WithFinal(true), WithExcept("db.secret"))

	if rule.MinLevel != slog.LevelInfo {
		t.Fatalf("默认最低级别 = %v，期望 Info", rule.MinLevel)
	}
	if !rule.Final {
		t.Fatal("WithFinal(true) 未生效")
	}
	if len(rule.Categories) != 1 || rule.Categories[0] != "db." {
		t.Fatalf("WithCategories 未生效: %v", rule.Categories)
	}
	if len(rule.Except) != 1 || rule.Except[0] != "db.secret" {
		t.Fatalf("WithExcept 未生效: %v", rule.Except)
	}
}

func TestOptionCopiesVariadicSlice(t *testing.T) {
	cats := []string{"db."}
	target := newCaptureTarget(WithCategories(cats...))
	cats[0] = "app."

	if !target.rule.MatchCategory("db.mysql") || target.rule.MatchCategory("app.x") {
		t.Fatal("WithCategories 应拷贝传入切片")
	}
}
