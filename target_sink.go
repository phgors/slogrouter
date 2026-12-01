package slogrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// 汇聚目标的默认值与固定参数。
const (
	// defaultSinkBatchSize 是未指定批次大小时每批的最大条目数。
	defaultSinkBatchSize = 50
	// defaultSinkFlushInterval 是未指定刷写间隔时的定时刷写周期。
	defaultSinkFlushInterval = time.Second
	// sinkQueueCapacity 是入队通道的容量，即队列满的判定上限。
	sinkQueueCapacity = 1024
	// sinkFlushTimeout 是单次刷写调用发送函数的超时。
	sinkFlushTimeout = 5 * time.Second
	// defaultWebhookTimeout 是 webhook 请求的默认超时。
	defaultWebhookTimeout = 5 * time.Second
)

// ErrQueueFull 表示汇聚目标的队列已满、新日志条目被丢弃。
var ErrQueueFull = errors.New("slogrouter: sink queue full")

// Entry 是汇聚目标发送的一条日志条目，由折叠后的日志记录转换而来。
type Entry struct {
	// Time 是记录时间，记录时间为零值时取转换为条目的时刻。
	Time time.Time
	// Level 是日志级别，JSON 序列化时输出为 ERROR 等文本。
	Level slog.Level
	// Category 是日志分类，记录中缺少分类属性时取默认分类。
	Category string
	// Message 是日志消息。
	Message string
	// Attrs 是扁平化后的属性键值集合，分组属性以 `.` 连接的键展开。
	Attrs map[string]any
}

// BatchFunc 是汇聚目标的发送函数：接收一个批次并投递到外部系统。
//
// 批次是内部缓冲的拷贝，发送函数可以保留或修改它。返回错误表示该批次投递失败，
// 批次随后被丢弃且不会重试。发送函数内不得调用目标的 Close，否则会死锁。
type BatchFunc func(ctx context.Context, entries []Entry) error

// SinkTarget 是先缓冲、再按批次异步发送的汇聚目标。
//
// 日志条目由 Handle 非阻塞入队：队列满时丢弃新条目并回调 ErrQueueFull，绝不阻塞
// 日志调用方。后台协程按批次大小或刷写间隔把缓冲交给发送函数，发送失败经错误回调
// 报告且不重试（at-most-once）。Close 停止接收、把已缓冲的条目刷写完毕后退出后台
// 协程。它是非 handler 型 Target，派生 handler 原样复用同一实例。
type SinkTarget struct {
	Rule

	batchSize     int
	flushInterval time.Duration
	sendFn        BatchFunc
	onErr         func(error)

	ch     chan Entry
	wg     sync.WaitGroup
	stopCh chan struct{}
	once   sync.Once
	closed atomic.Bool
}

// SinkOption 修改 SinkTarget 的汇聚行为，可与路由选项一起传给 NewSinkTarget。
type SinkOption func(*SinkTarget)

// WithBatchSize 设置每批的最大条目数，n 小于等于 0 时忽略。
func WithBatchSize(n int) SinkOption {
	return func(s *SinkTarget) {
		if n <= 0 {
			return
		}
		s.batchSize = n
	}
}

// WithFlushInterval 设置定时刷写周期，d 小于等于 0 时忽略。
func WithFlushInterval(d time.Duration) SinkOption {
	return func(s *SinkTarget) {
		if d <= 0 {
			return
		}
		s.flushInterval = d
	}
}

// WithErrorHandler 设置错误回调。回调在调用方协程（队列满）或后台协程（发送失败）上
// 同步执行，必须并发安全且不阻塞；不得在回调内调用 Close。
func WithErrorHandler(fn func(error)) SinkOption {
	return func(s *SinkTarget) {
		s.onErr = fn
	}
}

// NewSinkTarget 用发送函数与选项构造 SinkTarget 并启动后台刷写协程。
//
// opts 同时接受 Option（路由规则）与 SinkOption（汇聚行为），其他类型被忽略。
// 发送函数为 nil 时仍可入队，但刷写不会投递任何条目。
func NewSinkTarget(sendFn BatchFunc, opts ...any) *SinkTarget {
	target := &SinkTarget{
		Rule:          buildRule(),
		batchSize:     defaultSinkBatchSize,
		flushInterval: defaultSinkFlushInterval,
		sendFn:        sendFn,
		ch:            make(chan Entry, sinkQueueCapacity),
		stopCh:        make(chan struct{}),
	}

	for _, opt := range opts {
		switch v := opt.(type) {
		case Option:
			if v != nil {
				v(&target.Rule)
			}
		case SinkOption:
			if v != nil {
				v(target)
			}
		}
	}

	target.wg.Add(1)
	go target.loop()
	return target
}

// Handle 把记录转换为条目后非阻塞入队。
//
// 目标已关闭时返回 os.ErrClosed；队列满时丢弃条目并回调 ErrQueueFull，返回 nil。
// 其余情况恒返回 nil，不等待发送完成。
func (s *SinkTarget) Handle(_ context.Context, r slog.Record) error {
	if s.closed.Load() {
		return os.ErrClosed
	}

	entry := entryFromRecord(r)
	select {
	case s.ch <- entry:
	default:
		s.reportError(ErrQueueFull)
	}
	return nil
}

// Close 停止接收新条目、把缓冲与队列中的条目刷写完毕并等待后台协程退出，幂等。
//
// 已排空的条目在 Close 返回前全部交给发送函数，每次刷写最长等待 5s。
func (s *SinkTarget) Close() error {
	s.once.Do(func() {
		s.closed.Store(true)
		close(s.stopCh)
		s.wg.Wait()
	})
	return nil
}

// loop 是后台刷写协程：批次达到上限或刷写间隔到期时刷写，收到停止信号后排空队列、
// 刷写剩余条目并退出。
func (s *SinkTarget) loop() {
	defer s.wg.Done()

	ticker := time.NewTicker(s.flushInterval)
	defer ticker.Stop()

	// 缓冲的初始容量按批次大小预分配，但不超过队列容量，避免异常大的批次设置直接
	// 占用巨量内存；超出部分由 append 按需增长。
	buf := make([]Entry, 0, min(s.batchSize, sinkQueueCapacity))
	for {
		select {
		case entry := <-s.ch:
			buf = append(buf, entry)
			if len(buf) >= s.batchSize {
				s.flush(buf)
				buf = buf[:0]
			}
		case <-ticker.C:
			s.flush(buf)
			buf = buf[:0]
		case <-s.stopCh:
			buf = s.drain(buf)
			s.flush(buf)
			return
		}
	}
}

// drain 非阻塞地把队列中剩余的条目追加到缓冲，返回追加后的缓冲。
func (s *SinkTarget) drain(buf []Entry) []Entry {
	for {
		select {
		case entry := <-s.ch:
			buf = append(buf, entry)
		default:
			return buf
		}
	}
}

// flush 把缓冲交给发送函数：缓冲为空或发送函数为 nil 时直接返回；否则以 5s 超时的
// context 调用发送函数，失败经错误回调报告，批次丢弃且不重试。发送函数收到的是缓冲的
// 拷贝，调用方可安全保留。
func (s *SinkTarget) flush(buf []Entry) {
	if len(buf) == 0 || s.sendFn == nil {
		return
	}

	batch := append([]Entry(nil), buf...)
	ctx, cancel := context.WithTimeout(context.Background(), sinkFlushTimeout)
	defer cancel()

	if err := s.sendFn(ctx, batch); err != nil {
		s.reportError(err)
	}
}

// reportError 调用错误回调；未设置回调时忽略。
func (s *SinkTarget) reportError(err error) {
	if s.onErr != nil {
		s.onErr(err)
	}
}

// entryFromRecord 把折叠后的记录转换为条目：零值时间取当前时间，缺少分类时取默认
// 分类，属性按扁平化规则展开为键值映射。
func entryFromRecord(r slog.Record) Entry {
	stamp := r.Time
	if stamp.IsZero() {
		stamp = time.Now()
	}

	category := lastCategoryValue(r)
	if category == "" {
		category = DefaultCategory
	}

	var flat slog.Record
	r.Attrs(func(a slog.Attr) bool {
		appendFlat(&flat, nil, a)
		return true
	})

	attrs := make(map[string]any, flat.NumAttrs())
	flat.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})

	return Entry{
		Time:     stamp,
		Level:    r.Level,
		Category: category,
		Message:  r.Message,
		Attrs:    attrs,
	}
}

// WebhookConfig 是 WebhookTarget 的配置。
type WebhookConfig struct {
	// URL 是接收批次的 HTTP 地址，非 http:// 或 https:// 的地址在首次发送时报错。
	URL string
	// Headers 是附加请求头，可覆盖默认的 Content-Type。
	Headers map[string]string
	// Timeout 是单次请求超时，非正数时取 5s。
	Timeout time.Duration
}

// NewWebhookTarget 构造把批次以 JSON 数组 POST 到 webhook 地址的汇聚目标。
//
// 请求使用内容类型 application/json，可用 WebhookConfig.Headers 覆盖；响应的状态码
// 大于等于 300 视为发送失败。每个目标复用同一个 HTTP 客户端，连接的复用依赖响应体
// 被完整排空。URL 合法性不在构造时校验，错误在首次发送时经错误回调报告。
func NewWebhookTarget(cfg WebhookConfig, opts ...any) *SinkTarget {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultWebhookTimeout
	}
	client := &http.Client{Timeout: timeout}

	return NewSinkTarget(newWebhookSender(client, cfg), opts...)
}

// newWebhookSender 返回把批次序列化为 JSON 数组后 POST 到配置地址的发送函数。
func newWebhookSender(client *http.Client, cfg WebhookConfig) BatchFunc {
	return func(ctx context.Context, entries []Entry) error {
		payload, err := json.Marshal(entries)
		if err != nil {
			return fmt.Errorf("webhook: marshal entries: %w", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(payload))
		if err != nil {
			// 解析错误的原文包含 URL，其中可能带凭据，因此不向上传递。
			return errors.New("webhook: invalid url")
		}
		req.Header.Set("Content-Type", "application/json")
		for key, value := range cfg.Headers {
			req.Header.Set(key, value)
		}

		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("webhook: post: %w", stripURLError(err))
		}
		defer func() {
			_ = resp.Body.Close()
		}()
		_, _ = io.Copy(io.Discard, resp.Body)

		if resp.StatusCode >= http.StatusMultipleChoices {
			return fmt.Errorf("webhook: unexpected status %d", resp.StatusCode)
		}
		return nil
	}
}

// stripURLError 去掉 *url.Error 包装中的 URL，避免地址里的凭据进入错误信息；其余错误
// 原样返回，错误链上的判定（如 errors.Is）保持可用。
func stripURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}
