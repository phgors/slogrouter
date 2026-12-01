package slogrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// 本文件覆盖 SinkTarget 的批次刷写、刷写间隔、队列满、关闭生命周期与条目构造，以及
// WebhookTarget 的 JSON 批次投递、请求头、状态码校验与响应体排空。涉及后台协程的断言
// 一律用轮询 + 截止时间，不用裸 time.Sleep 碰运气。

// sinkTestRecord 构造固定时间戳的日志记录，避免断言依赖真实时间。
func sinkTestRecord(level slog.Level, msg string, attrs ...slog.Attr) slog.Record {
	r := slog.NewRecord(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), level, msg, 0)
	r.AddAttrs(attrs...)
	return r
}

// mustHandleSink 向汇聚目标投递一条记录，出错即终止测试。
func mustHandleSink(t *testing.T, target *SinkTarget, r slog.Record) {
	t.Helper()

	if err := target.Handle(context.Background(), r); err != nil {
		t.Fatalf("Handle() 错误 = %v", err)
	}
}

// assertStays 在给定时间内反复检查条件始终不成立，用于断言"不会再发生"。
func assertStays(t *testing.T, duration time.Duration, desc string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(duration)
	for time.Now().Before(deadline) {
		if cond() {
			t.Fatalf("条件不应成立: %s", desc)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// sinkRecorder 是记录每次发送函数调用的测试替身，保存的批次切片直接引用传入参数，
// 便于验证发送函数拿到的是缓冲的拷贝。
type sinkRecorder struct {
	mu      sync.Mutex
	batches [][]Entry
}

func (r *sinkRecorder) send(_ context.Context, entries []Entry) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.batches = append(r.batches, entries)
	return nil
}

func (r *sinkRecorder) snapshot() [][]Entry {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([][]Entry(nil), r.batches...)
}

func (r *sinkRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.batches)
}

// errorCollector 收集错误回调的参数，供轮询断言使用。
type errorCollector struct {
	mu   sync.Mutex
	errs []error
}

func (c *errorCollector) collect(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.errs = append(c.errs, err)
}

func (c *errorCollector) snapshot() []error {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]error(nil), c.errs...)
}

// TestNewSinkTargetDefaultsAndOptions 覆盖构造默认值、Option 与 SinkOption 混用，以及
// 非正数与未知类型选项被忽略。
func TestNewSinkTargetDefaultsAndOptions(t *testing.T) {
	rec := &sinkRecorder{}
	target := NewSinkTarget(rec.send,
		WithMinLevel(slog.LevelWarn),
		WithBatchSize(7),
		WithFlushInterval(25*time.Millisecond),
		WithErrorHandler(func(error) {}),
		"ignored",
		nil,
		42,
	)
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	if target.MinLevel != slog.LevelWarn {
		t.Fatalf("MinLevel = %v, 期望 %v", target.MinLevel, slog.LevelWarn)
	}
	if target.batchSize != 7 {
		t.Fatalf("batchSize = %d, 期望 7", target.batchSize)
	}
	if target.flushInterval != 25*time.Millisecond {
		t.Fatalf("flushInterval = %v, 期望 25ms", target.flushInterval)
	}
	if target.onErr == nil {
		t.Fatal("onErr 未被设置")
	}
	if got := cap(target.ch); got != 1024 {
		t.Fatalf("队列容量 = %d, 期望 1024", got)
	}

	fallback := NewSinkTarget(nil, WithBatchSize(0), WithFlushInterval(-time.Second))
	defer func() {
		if err := fallback.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()
	if fallback.batchSize != 50 {
		t.Fatalf("默认 batchSize = %d, 期望 50", fallback.batchSize)
	}
	if fallback.flushInterval != time.Second {
		t.Fatalf("默认 flushInterval = %v, 期望 1s", fallback.flushInterval)
	}
}

// TestSinkTargetBatchSizeFlush 验证批次大小达到上限时立即刷写。
func TestSinkTargetBatchSizeFlush(t *testing.T) {
	rec := &sinkRecorder{}
	target := NewSinkTarget(rec.send, WithBatchSize(2), WithFlushInterval(time.Hour))
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "first"))
	mustHandleSink(t, target, sinkTestRecord(slog.LevelWarn, "second"))

	waitFor(t, 2*time.Second, "批次大小触发刷写", func() bool {
		return rec.count() >= 1
	})

	batches := rec.snapshot()
	if len(batches[0]) != 2 {
		t.Fatalf("批次条目数 = %d, 期望 2", len(batches[0]))
	}
	if batches[0][0].Message != "first" || batches[0][1].Message != "second" {
		t.Fatalf("批次顺序 = %q, %q, 期望 first, second", batches[0][0].Message, batches[0][1].Message)
	}
}

// TestSinkTargetFlushInterval 验证刷写间隔到期时把不足一批的条目刷出。
func TestSinkTargetFlushInterval(t *testing.T) {
	rec := &sinkRecorder{}
	target := NewSinkTarget(rec.send, WithBatchSize(100), WithFlushInterval(10*time.Millisecond))
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "tick"))

	waitFor(t, 2*time.Second, "刷写间隔触发刷写", func() bool {
		batches := rec.snapshot()
		return len(batches) >= 1 && len(batches[0]) == 1
	})
}

// TestSinkTargetEntryFields 覆盖条目构造：零值时间取当前时间、显式时间与分类保留、
// 缺省分类、分组属性键扁平化与级别。
func TestSinkTargetEntryFields(t *testing.T) {
	rec := &sinkRecorder{}
	target := NewSinkTarget(rec.send, WithBatchSize(1), WithFlushInterval(time.Hour))
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	zeroTime := slog.NewRecord(time.Time{}, slog.LevelWarn, "default-category", 0)
	zeroTime.AddAttrs(
		slog.Group("g", slog.Int("a", 1), slog.String("b", "c")),
		slog.String("k", "v"),
	)

	before := time.Now()
	mustHandleSink(t, target, zeroTime)
	waitFor(t, 2*time.Second, "条目入队并刷写", func() bool {
		return rec.count() >= 1
	})

	entry := rec.snapshot()[0][0]
	if entry.Time.IsZero() {
		t.Fatal("记录时间为零值时条目时间不应为零值")
	}
	if entry.Time.Before(before) || entry.Time.After(time.Now()) {
		t.Fatalf("条目时间 = %v, 期望落在 [%v, 当前时间] 内", entry.Time, before)
	}
	if entry.Level != slog.LevelWarn {
		t.Fatalf("条目级别 = %v, 期望 %v", entry.Level, slog.LevelWarn)
	}
	if entry.Category != DefaultCategory {
		t.Fatalf("条目分类 = %q, 期望默认分类 %q", entry.Category, DefaultCategory)
	}
	if entry.Message != "default-category" {
		t.Fatalf("条目消息 = %q", entry.Message)
	}
	for key, want := range map[string]any{"g.a": int64(1), "g.b": "c", "k": "v"} {
		if got := entry.Attrs[key]; got != want {
			t.Fatalf("条目属性 %s = %v, 期望 %v（全部属性 %v）", key, got, want, entry.Attrs)
		}
	}

	explicit := time.Date(2026, 11, 30, 8, 30, 0, 0, time.UTC)
	explicitRecord := slog.NewRecord(explicit, slog.LevelError, "explicit", 0)
	explicitRecord.AddAttrs(slog.String(CategoryKey, "db.mysql"))
	mustHandleSink(t, target, explicitRecord)
	waitFor(t, 2*time.Second, "第二条条目刷写", func() bool {
		return rec.count() >= 2
	})

	entry = rec.snapshot()[1][0]
	if !entry.Time.Equal(explicit) {
		t.Fatalf("条目时间 = %v, 期望保留记录时间 %v", entry.Time, explicit)
	}
	if entry.Level != slog.LevelError {
		t.Fatalf("条目级别 = %v, 期望 %v", entry.Level, slog.LevelError)
	}
	if entry.Category != "db.mysql" {
		t.Fatalf("条目分类 = %q, 期望 db.mysql", entry.Category)
	}
}

// TestSinkTargetBatchIsCopy 验证发送函数收到的是缓冲的拷贝：发送函数保留的切片不会被
// 后续批次复用内部缓冲覆盖。
func TestSinkTargetBatchIsCopy(t *testing.T) {
	rec := &sinkRecorder{}
	target := NewSinkTarget(rec.send, WithBatchSize(2), WithFlushInterval(time.Hour))
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	for _, msg := range []string{"first", "second", "third", "fourth"} {
		mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, msg, slog.String("k", msg)))
	}
	waitFor(t, 2*time.Second, "两个批次先后刷写", func() bool {
		return rec.count() >= 2
	})

	batches := rec.snapshot()
	if got := batches[0][0].Message; got != "first" {
		t.Fatalf("首批消息 = %q, 期望 first（保留的切片被后续批次覆盖，说明未传拷贝）", got)
	}
	if got := batches[0][1].Message; got != "second" {
		t.Fatalf("首批第二条消息 = %q, 期望 second", got)
	}
	if got := batches[0][0].Attrs["k"]; got != "first" {
		t.Fatalf("首批属性 k = %v, 期望 first", got)
	}
	if got := batches[1][0].Message; got != "third" {
		t.Fatalf("第二批消息 = %q, 期望 third", got)
	}
	if got := batches[1][0].Attrs["k"]; got != "third" {
		t.Fatalf("第二批属性 k = %v, 期望 third", got)
	}
}

// TestSinkTargetQueueFull 在发送函数阻塞、后台协程不再消费的前提下填满 1024 容量的
// 队列，验证队列满时回调 ErrQueueFull 且 Handle 恒返回 nil。
func TestSinkTargetQueueFull(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once

	var collector errorCollector
	target := NewSinkTarget(func(context.Context, []Entry) error {
		enterOnce.Do(func() {
			close(entered)
		})
		<-release
		return nil
	}, WithBatchSize(1), WithFlushInterval(time.Hour), WithErrorHandler(collector.collect))
	defer func() {
		// 先释放阻塞中的发送函数，Close 才能等到后台协程把队列排空后退出。
		close(release)
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "trigger"))
	waitFor(t, 2*time.Second, "发送函数进入阻塞", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})

	for i := 0; i < 1024; i++ {
		if err := target.Handle(context.Background(), sinkTestRecord(slog.LevelInfo, "fill")); err != nil {
			t.Fatalf("填充队列第 %d 条时 Handle() 错误 = %v", i, err)
		}
	}
	if errs := collector.snapshot(); len(errs) != 0 {
		t.Fatalf("队列未满时不应回调错误: %v", errs)
	}

	if err := target.Handle(context.Background(), sinkTestRecord(slog.LevelInfo, "overflow")); err != nil {
		t.Fatalf("队列满时 Handle() 错误 = %v, 期望 nil", err)
	}
	waitFor(t, 2*time.Second, "队列满回调 ErrQueueFull", func() bool {
		errs := collector.snapshot()
		return len(errs) >= 1 && errors.Is(errs[0], ErrQueueFull)
	})
}

// TestSinkTargetSendFailureReportedOnce 验证发送失败经错误回调报告且不重试。
func TestSinkTargetSendFailureReportedOnce(t *testing.T) {
	var (
		mu      sync.Mutex
		calls   int
		sendErr = errors.New("send failed")
	)
	var collector errorCollector

	target := NewSinkTarget(func(context.Context, []Entry) error {
		mu.Lock()
		calls++
		mu.Unlock()
		return sendErr
	}, WithBatchSize(1), WithFlushInterval(10*time.Millisecond), WithErrorHandler(collector.collect))
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "fail"))
	waitFor(t, 2*time.Second, "发送失败被回调", func() bool {
		return len(collector.snapshot()) >= 1
	})

	errs := collector.snapshot()
	if !errors.Is(errs[0], sendErr) {
		t.Fatalf("回调错误 = %v, 期望 %v", errs[0], sendErr)
	}
	assertStays(t, 60*time.Millisecond, "发送失败后不重试", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return calls > 1
	})
}

// TestSinkTargetNilSendFunc 验证发送函数为 nil 时刷写直接返回、不回调错误也不 panic。
func TestSinkTargetNilSendFunc(t *testing.T) {
	var collector errorCollector
	target := NewSinkTarget(nil, WithBatchSize(1), WithFlushInterval(10*time.Millisecond), WithErrorHandler(collector.collect))

	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "noop"))

	assertStays(t, 60*time.Millisecond, "发送函数为 nil 时不应回调错误", func() bool {
		return len(collector.snapshot()) != 0
	})

	if err := target.Close(); err != nil {
		t.Fatalf("Close() 错误 = %v", err)
	}
}

// TestSinkTargetCloseFlushesBuffer 验证 Close 把缓冲中的条目刷写完毕，且幂等。
func TestSinkTargetCloseFlushesBuffer(t *testing.T) {
	rec := &sinkRecorder{}
	target := NewSinkTarget(rec.send, WithBatchSize(50), WithFlushInterval(time.Hour))

	for _, msg := range []string{"a", "b", "c"} {
		mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, msg))
	}
	if err := target.Close(); err != nil {
		t.Fatalf("Close() 错误 = %v", err)
	}

	batches := rec.snapshot()
	if len(batches) != 1 {
		t.Fatalf("Close 后发送次数 = %d, 期望 1", len(batches))
	}
	if len(batches[0]) != 3 {
		t.Fatalf("Close 刷写的条目数 = %d, 期望 3", len(batches[0]))
	}
	for i, want := range []string{"a", "b", "c"} {
		if batches[0][i].Message != want {
			t.Fatalf("第 %d 条消息 = %q, 期望 %q", i, batches[0][i].Message, want)
		}
	}

	if err := target.Close(); err != nil {
		t.Fatalf("重复 Close() 错误 = %v", err)
	}
	if got := rec.count(); got != 1 {
		t.Fatalf("重复 Close 后发送次数 = %d, 期望 1", got)
	}

	empty := &sinkRecorder{}
	idle := NewSinkTarget(empty.send, WithFlushInterval(time.Hour))
	if err := idle.Close(); err != nil {
		t.Fatalf("空目标 Close() 错误 = %v", err)
	}
	if got := empty.count(); got != 0 {
		t.Fatalf("空目标 Close 触发发送 %d 次, 期望 0", got)
	}
}

// TestSinkTargetHandleAfterClose 验证关闭后 Handle 返回 os.ErrClosed。
func TestSinkTargetHandleAfterClose(t *testing.T) {
	target := NewSinkTarget(func(context.Context, []Entry) error { return nil })
	if err := target.Close(); err != nil {
		t.Fatalf("Close() 错误 = %v", err)
	}

	if err := target.Handle(context.Background(), sinkTestRecord(slog.LevelInfo, "after")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("关闭后 Handle() 错误 = %v, 期望 os.ErrClosed", err)
	}
}

// TestSinkTargetConcurrentHandleDuringClose 在并发投递过程中关闭目标，验证不 panic、
// 错误只可能是 nil 或 os.ErrClosed（配合 -race 运行）。
func TestSinkTargetConcurrentHandleDuringClose(t *testing.T) {
	target := NewSinkTarget(func(context.Context, []Entry) error { return nil },
		WithBatchSize(8), WithFlushInterval(10*time.Millisecond))

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				err := target.Handle(context.Background(), sinkTestRecord(slog.LevelInfo, "concurrent"))
				if err != nil && !errors.Is(err, os.ErrClosed) {
					t.Errorf("并发 Handle() 错误 = %v", err)
					return
				}
			}
		}()
	}

	if err := target.Close(); err != nil {
		t.Fatalf("Close() 错误 = %v", err)
	}
	wg.Wait()

	if err := target.Handle(context.Background(), sinkTestRecord(slog.LevelInfo, "after")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("关闭完成后 Handle() 错误 = %v, 期望 os.ErrClosed", err)
	}
}

// TestSinkTargetFlushContextTimeout 验证每次刷写都以 5s 超时的 context 调用发送函数。
func TestSinkTargetFlushContextTimeout(t *testing.T) {
	type deadlineInfo struct {
		found     bool
		remaining time.Duration
	}
	deadlines := make(chan deadlineInfo, 1)

	target := NewSinkTarget(func(ctx context.Context, _ []Entry) error {
		d, ok := ctx.Deadline()
		select {
		case deadlines <- deadlineInfo{found: ok, remaining: time.Until(d)}:
		default:
		}
		return nil
	}, WithBatchSize(1), WithFlushInterval(time.Hour))
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "timeout"))

	var got deadlineInfo
	waitFor(t, 2*time.Second, "发送函数收到带超时的 context", func() bool {
		select {
		case got = <-deadlines:
			return true
		default:
			return false
		}
	})

	if !got.found {
		t.Fatal("发送函数的 context 缺少截止时间")
	}
	if got.remaining <= 4*time.Second || got.remaining > 5*time.Second {
		t.Fatalf("context 剩余时间 = %v, 期望在 (4s, 5s] 内", got.remaining)
	}
}

// webhookRequest 是测试服务器收到的一次请求快照。
type webhookRequest struct {
	method string
	header http.Header
	body   []byte
	remote string
}

// webhookRecorder 是记录请求并返回固定状态码与 8 KiB 响应体的测试服务器处理器。
type webhookRecorder struct {
	status int
	body   []byte

	mu       sync.Mutex
	requests []webhookRequest
}

func (r *webhookRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)

	r.mu.Lock()
	r.requests = append(r.requests, webhookRequest{
		method: req.Method,
		header: req.Header.Clone(),
		body:   body,
		remote: req.RemoteAddr,
	})
	r.mu.Unlock()

	status := r.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(r.body)
}

func (r *webhookRecorder) snapshot() []webhookRequest {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]webhookRequest(nil), r.requests...)
}

func (r *webhookRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.requests)
}

// newWebhookServer 启动返回固定状态码的测试服务器；响应体为 8 KiB，确保不排空时连接
// 无法复用。
func newWebhookServer(t *testing.T, status int) (*httptest.Server, *webhookRecorder) {
	t.Helper()

	rec := &webhookRecorder{status: status, body: bytes.Repeat([]byte("x"), 8192)}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	return srv, rec
}

// TestWebhookTargetPostsJSONArray 验证 webhook 以 JSON 数组 POST 批次，级别为文本，
// 并携带默认与自定义请求头。
func TestWebhookTargetPostsJSONArray(t *testing.T) {
	srv, rec := newWebhookServer(t, http.StatusOK)
	var collector errorCollector

	target := NewWebhookTarget(
		WebhookConfig{URL: srv.URL, Headers: map[string]string{"X-Test": "yes"}},
		WithBatchSize(2),
		WithFlushInterval(time.Hour),
		WithErrorHandler(collector.collect),
	)
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	mustHandleSink(t, target, sinkTestRecord(slog.LevelError, "boom",
		slog.String(CategoryKey, "db.mysql"),
		slog.String("k", "v"),
	))
	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "ok"))

	waitFor(t, 5*time.Second, "webhook 收到批次", func() bool {
		return rec.count() >= 1
	})

	reqs := rec.snapshot()
	if reqs[0].method != http.MethodPost {
		t.Fatalf("请求方法 = %q, 期望 POST", reqs[0].method)
	}
	if got := reqs[0].header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, 期望 application/json", got)
	}
	if got := reqs[0].header.Get("X-Test"); got != "yes" {
		t.Fatalf("自定义请求头 X-Test = %q, 期望 yes", got)
	}

	var entries []map[string]any
	if err := json.Unmarshal(reqs[0].body, &entries); err != nil {
		t.Fatalf("请求体不是 JSON: %v（内容 %s）", err, reqs[0].body)
	}
	if len(entries) != 2 {
		t.Fatalf("JSON 数组条目数 = %d, 期望 2", len(entries))
	}
	if got := entries[0]["Level"]; got != "ERROR" {
		t.Fatalf("Level = %v, 期望文本 ERROR", got)
	}
	if got := entries[0]["Message"]; got != "boom" {
		t.Fatalf("Message = %v, 期望 boom", got)
	}
	if got := entries[0]["Category"]; got != "db.mysql" {
		t.Fatalf("Category = %v, 期望 db.mysql", got)
	}
	attrs, ok := entries[0]["Attrs"].(map[string]any)
	if !ok {
		t.Fatalf("Attrs 不是 JSON 对象: %v", entries[0]["Attrs"])
	}
	if attrs["k"] != "v" {
		t.Fatalf("Attrs.k = %v, 期望 v", attrs["k"])
	}
	if got := entries[1]["Category"]; got != DefaultCategory {
		t.Fatalf("第二条 Category = %v, 期望默认分类", got)
	}
	if errs := collector.snapshot(); len(errs) != 0 {
		t.Fatalf("成功投递不应回调错误: %v", errs)
	}
}

// TestWebhookTargetHeadersOverrideContentType 验证 Headers 可以覆盖默认 Content-Type。
func TestWebhookTargetHeadersOverrideContentType(t *testing.T) {
	srv, rec := newWebhookServer(t, http.StatusOK)

	target := NewWebhookTarget(
		WebhookConfig{
			URL:     srv.URL,
			Headers: map[string]string{"Content-Type": "application/vnd.slogrouter+json"},
		},
		WithBatchSize(1),
		WithFlushInterval(time.Hour),
	)
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "override"))
	waitFor(t, 5*time.Second, "webhook 收到批次", func() bool {
		return rec.count() >= 1
	})

	if got := rec.snapshot()[0].header.Get("Content-Type"); got != "application/vnd.slogrouter+json" {
		t.Fatalf("Content-Type = %q, 期望被 Headers 覆盖", got)
	}
}

// TestWebhookTargetUnexpectedStatus 验证状态码 >= 300 时经错误回调报告。
func TestWebhookTargetUnexpectedStatus(t *testing.T) {
	srv, _ := newWebhookServer(t, http.StatusInternalServerError)
	var collector errorCollector

	target := NewWebhookTarget(WebhookConfig{URL: srv.URL},
		WithBatchSize(1),
		WithFlushInterval(time.Hour),
		WithErrorHandler(collector.collect),
	)
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "bad-status"))
	waitFor(t, 5*time.Second, "状态码错误被回调", func() bool {
		return len(collector.snapshot()) >= 1
	})

	err := collector.snapshot()[0]
	if err == nil || !strings.Contains(err.Error(), "webhook: unexpected status 500") {
		t.Fatalf("回调错误 = %v, 期望包含 webhook: unexpected status 500", err)
	}
}

// TestWebhookTargetDrainsResponseBody 验证响应体被排空：连续两次请求复用同一连接。
func TestWebhookTargetDrainsResponseBody(t *testing.T) {
	srv, rec := newWebhookServer(t, http.StatusOK)

	target := NewWebhookTarget(WebhookConfig{URL: srv.URL},
		WithBatchSize(1),
		WithFlushInterval(time.Hour),
	)
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	for i := 0; i < 2; i++ {
		mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "drain"))
	}
	waitFor(t, 5*time.Second, "webhook 收到两次请求", func() bool {
		return rec.count() >= 2
	})

	reqs := rec.snapshot()
	if reqs[0].remote != reqs[1].remote {
		t.Fatalf("两次请求的连接地址 %q != %q, 响应体未排空导致连接无法复用", reqs[0].remote, reqs[1].remote)
	}
}

// TestWebhookTargetInvalidURLReportsOnFirstSend 验证非法 URL 不在构造时报错，首次发送
// 时经错误回调报告。
func TestWebhookTargetInvalidURLReportsOnFirstSend(t *testing.T) {
	var collector errorCollector

	target := NewWebhookTarget(WebhookConfig{URL: "://invalid"},
		WithBatchSize(1),
		WithFlushInterval(time.Hour),
		WithErrorHandler(collector.collect),
	)
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "invalid-url"))
	waitFor(t, 5*time.Second, "非法 URL 的错误被回调", func() bool {
		return len(collector.snapshot()) >= 1
	})

	if err := collector.snapshot()[0]; err == nil {
		t.Fatal("非法 URL 应回调非空错误")
	}
}

// TestWebhookTargetErrorOmitsURLCredentials 验证投递错误信息不包含 URL，避免地址中的
// 凭据进入日志或监控。
func TestWebhookTargetErrorOmitsURLCredentials(t *testing.T) {
	var collector errorCollector

	// 127.0.0.1:1 上没有监听者，连接会立即被拒绝，从而走发送失败路径。
	target := NewWebhookTarget(WebhookConfig{URL: "http://user:s3cret@127.0.0.1:1/ingest"},
		WithBatchSize(1),
		WithFlushInterval(time.Hour),
		WithErrorHandler(collector.collect),
	)
	defer func() {
		if err := target.Close(); err != nil {
			t.Fatalf("Close() 错误 = %v", err)
		}
	}()

	mustHandleSink(t, target, sinkTestRecord(slog.LevelInfo, "refused"))
	waitFor(t, 5*time.Second, "连接失败被回调", func() bool {
		return len(collector.snapshot()) >= 1
	})

	err := collector.snapshot()[0]
	if err == nil {
		t.Fatal("连接失败应回调非空错误")
	}
	// URL 可能携带凭据，错误信息不得回显 URL 原文；底层网络错误中的地址不构成 URL。
	if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "http://") {
		t.Fatalf("错误信息泄露了 URL: %v", err)
	}
}
