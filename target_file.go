package slogrouter

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"
)

// defaultMaxBytes 是未指定大小上限时单个当前文件的上限（100 MiB）。
const defaultMaxBytes int64 = 100 * 1024 * 1024

// archiveStampFormat 是归档名中的时间戳格式，精确到毫秒。
const archiveStampFormat = "20060102-150405.000"

// dateFormat 是当前文件命名与跨天判断使用的日期格式。
const dateFormat = "2006-01-02"

// FileConfig 是 FileTarget 的配置。
type FileConfig struct {
	// Dir 是日志目录，构造时不存在会被创建。
	Dir string
	// Prefix 是当前文件名前缀，不得包含路径分隔符。
	Prefix string
	// Daily 为 true 时按天命名当前文件，并在跨天时轮转。
	Daily bool
	// MaxBytes 是单个当前文件的大小上限，非正数时取 100 MiB。
	MaxBytes int64
	// MaxBackups 是归档最多保留数量，非正数时表示不限。
	MaxBackups int
	// MaxAge 是归档最多保留天数，非正数时表示不限。
	MaxAge int
	// Compress 为 true 时把轮转产生的归档 gzip 压缩为 `.gz`。
	Compress bool
	// JSON 为 true 时使用 JSON 格式，否则使用文本格式。
	JSON bool
}

// FileTarget 是把日志写入文件、按大小或天轮转并管理归档的 Target。
//
// 派生副本共享同一份写状态（文件句柄、已写字节数、打开状态），因此 WithAttrs 与
// WithGroup 产生的副本写的是同一个文件、按总写入量触发轮转。
type FileTarget struct {
	Rule

	cfg     FileConfig
	sink    *fileSink
	handler slog.Handler
}

// NewFileTarget 校验配置并构造 FileTarget。构造时创建日志目录，但不打开日志文件。
func NewFileTarget(cfg FileConfig, opts ...Option) (*FileTarget, error) {
	if cfg.Dir == "" || cfg.Prefix == "" {
		return nil, errors.New("file: dir and prefix are required")
	}
	if containsPathSeparator(cfg.Prefix) {
		return nil, errors.New("file: prefix must not contain path separators")
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = defaultMaxBytes
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("file: create dir %s: %w", cfg.Dir, err)
	}

	sink := &fileSink{cfg: cfg}
	return &FileTarget{
		Rule:    buildRule(opts...),
		cfg:     cfg,
		sink:    sink,
		handler: newStreamHandler(sink, cfg.JSON),
	}, nil
}

// WithCustomHandler 替换底层 handler，返回自身。须在首次写入前调用，非并发安全。
func (f *FileTarget) WithCustomHandler(h slog.Handler) *FileTarget {
	f.handler = h
	return f
}

// Handle 把记录交给底层 handler 写入文件。
func (f *FileTarget) Handle(ctx context.Context, r slog.Record) error {
	return f.handler.Handle(ctx, r)
}

// Close 关闭当前文件并禁止后续写入，幂等。派生副本上调用等价于关闭共享写状态。
func (f *FileTarget) Close() error {
	return f.sink.Close()
}

// getHandler 返回底层 handler。
func (f *FileTarget) getHandler() slog.Handler {
	return f.handler
}

// withHandler 返回替换了 handler 的副本，写状态与 Rule 之外的状态保持共享。
func (f *FileTarget) withHandler(h slog.Handler) Target {
	cp := *f
	cp.handler = h
	return &cp
}

// WriterTarget 是把任意 io.Writer 包装成 Target 的适配器，线程安全由被包装的
// io.Writer 保证。
type WriterTarget struct {
	Rule

	handler slog.Handler
}

// NewWriterTarget 用 JSON 或文本 handler 包装 w 构造 WriterTarget，级别过滤交给 Rule。
func NewWriterTarget(w io.Writer, jsonFormat bool, opts ...Option) *WriterTarget {
	return &WriterTarget{
		Rule:    buildRule(opts...),
		handler: newStreamHandler(w, jsonFormat),
	}
}

// Handle 把记录交给底层 handler 写入被包装的 io.Writer。
func (w *WriterTarget) Handle(ctx context.Context, r slog.Record) error {
	return w.handler.Handle(ctx, r)
}

// getHandler 返回底层 handler。
func (w *WriterTarget) getHandler() slog.Handler {
	return w.handler
}

// withHandler 返回替换了 handler 的副本，Rule 随之复制。
func (w *WriterTarget) withHandler(h slog.Handler) Target {
	cp := *w
	cp.handler = h
	return &cp
}

// NewLumberjackTarget 把 lumberjack.Logger 包装成 WriterTarget。
func NewLumberjackTarget(lj *lumberjack.Logger, jsonFormat bool, opts ...Option) *WriterTarget {
	return NewWriterTarget(lj, jsonFormat, opts...)
}

// newStreamHandler 按格式创建不设最低级别的 JSON 或文本 handler；级别过滤由 Rule 负责。
func newStreamHandler(w io.Writer, jsonFormat bool) slog.Handler {
	opts := &slog.HandlerOptions{Level: slog.LevelDebug}
	if jsonFormat {
		return slog.NewJSONHandler(w, opts)
	}
	return slog.NewTextHandler(w, opts)
}

// containsPathSeparator 报告字符串是否包含正斜杠或反斜杠。
func containsPathSeparator(s string) bool {
	for _, r := range s {
		if r == '/' || r == '\\' {
			return true
		}
	}
	return false
}

// fileSink 是 FileTarget 及其派生副本共享的写状态，全部字段由 mu 保护。
type fileSink struct {
	mu          sync.Mutex
	cfg         FileConfig
	curDate     string
	curFilePath string
	file        *os.File
	curSize     int64
	closed      bool
}

// Write 实现 io.Writer：必要时打开文件，超过大小上限时先轮转，再写入并累计已写字节数。
func (s *fileSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return 0, os.ErrClosed
	}

	now := time.Now()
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
}

// Close 关闭当前文件并标记写状态已关闭，幂等。
func (s *fileSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true
	if s.file == nil {
		return nil
	}

	err := s.file.Close()
	s.file = nil
	if err != nil {
		return fmt.Errorf("file: close %s: %w", s.curFilePath, err)
	}
	return nil
}

// activePath 返回当前应写入的文件路径：按天模式带日期，否则只有前缀。
func (s *fileSink) activePath(now time.Time) string {
	if s.cfg.Daily {
		return filepath.Join(s.cfg.Dir, s.cfg.Prefix+"-"+now.Format(dateFormat)+".log")
	}
	return filepath.Join(s.cfg.Dir, s.cfg.Prefix+".log")
}

// ensureOpen 确保文件句柄指向当前文件：跨天先轮转，路径变化先关闭，再以追加模式打开。
func (s *fileSink) ensureOpen(now time.Time) error {
	if s.file != nil && s.cfg.Daily && s.curDate != now.Format(dateFormat) {
		if err := s.rotateLocked(now); err != nil {
			return err
		}
	}

	path := s.activePath(now)
	if s.file != nil && s.curFilePath == path {
		return nil
	}
	if s.file != nil {
		if err := s.file.Close(); err != nil {
			s.file = nil
			return fmt.Errorf("file: close %s: %w", s.curFilePath, err)
		}
		s.file = nil
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("file: open %s: %w", path, err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("file: stat %s: %w", path, err)
	}

	s.file = file
	s.curSize = info.Size()
	s.curFilePath = path
	s.curDate = now.Format(dateFormat)
	return nil
}

// rotateLocked 关闭当前文件，把存在的当前文件重命名为归档名并在后台压缩与清理，最后
// 打开新的当前文件。调用方必须持有 mu。
func (s *fileSink) rotateLocked(now time.Time) error {
	if s.file != nil {
		err := s.file.Close()
		s.file = nil
		if err != nil {
			return fmt.Errorf("file: close %s: %w", s.curFilePath, err)
		}
	}
	s.curSize = 0

	if s.curFilePath != "" {
		if _, err := os.Stat(s.curFilePath); err == nil {
			archived, err := s.archiveName(now)
			if err != nil {
				return err
			}
			if err := os.Rename(s.curFilePath, archived); err != nil {
				return fmt.Errorf("file: archive %s: %w", s.curFilePath, err)
			}
			go s.postRotate(archived, now)
		}
	}

	return s.ensureOpen(now)
}

// archiveName 返回当前文件的归档名，同一毫秒内重复时在时间戳后追加 -1、-2 等后缀直到
// 不冲突。
func (s *fileSink) archiveName(now time.Time) (string, error) {
	base := s.curFilePath + "." + now.Format(archiveStampFormat)
	candidate := base + ".bak"
	for i := 1; ; i++ {
		_, err := os.Stat(candidate)
		if os.IsNotExist(err) {
			return candidate, nil
		}
		if err != nil {
			return "", fmt.Errorf("file: stat %s: %w", candidate, err)
		}
		candidate = fmt.Sprintf("%s-%d.bak", base, i)
	}
}

// postRotate 在后台压缩归档并按保留策略清理；不持锁，只操作归档文件。
func (s *fileSink) postRotate(archived string, now time.Time) {
	if s.cfg.Compress {
		// 压缩失败时保留原归档，保留策略照常执行。
		if err := compressFile(archived); err == nil {
			_ = os.Remove(archived)
		}
	}
	s.cleanupOldFiles(now)
}

// compressFile 把 src 压缩为 src+".gz"，失败时删除半成品并返回错误。
func compressFile(src string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("file: open %s for compression: %w", src, err)
	}
	defer func() {
		_ = in.Close()
	}()

	dst := src + ".gz"
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("file: create %s: %w", dst, err)
	}

	gz := gzip.NewWriter(out)
	if _, err := io.Copy(gz, in); err != nil {
		_ = gz.Close()
		_ = out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("file: compress %s: %w", src, err)
	}
	if err := gz.Close(); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("file: compress %s: %w", src, err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("file: write %s: %w", dst, err)
	}
	return nil
}

// cleanupOldFiles 删除本前缀的过期或超额归档：先按 MaxAge 删除修改时间过旧的，再按
// MaxBackups 删除最旧的超额部分；其他前缀的归档不受影响。
func (s *fileSink) cleanupOldFiles(now time.Time) {
	entries, err := os.ReadDir(s.cfg.Dir)
	if err != nil {
		return
	}

	pattern := s.archivePattern()
	archives := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !pattern.MatchString(entry.Name()) {
			continue
		}
		archives = append(archives, filepath.Join(s.cfg.Dir, entry.Name()))
	}
	sort.Strings(archives)

	if s.cfg.MaxAge > 0 {
		cutoff := now.Add(-time.Duration(s.cfg.MaxAge) * 24 * time.Hour)
		kept := archives[:0]
		for _, path := range archives {
			info, err := os.Stat(path)
			if err != nil {
				kept = append(kept, path)
				continue
			}
			if info.ModTime().Before(cutoff) {
				_ = os.Remove(path)
				continue
			}
			kept = append(kept, path)
		}
		archives = kept
	}

	if s.cfg.MaxBackups > 0 && len(archives) > s.cfg.MaxBackups {
		for _, path := range archives[:len(archives)-s.cfg.MaxBackups] {
			_ = os.Remove(path)
		}
	}
}

// archivePattern 返回识别本 Target 归档文件名的正则，按名称即可区分相似前缀。
func (s *fileSink) archivePattern() *regexp.Regexp {
	quoted := regexp.QuoteMeta(s.cfg.Prefix)
	stamp := `(\.\d{8}-\d{6}\.\d{3}(-\d+)?)?`
	if s.cfg.Daily {
		return regexp.MustCompile(`^` + quoted + `-\d{4}-\d{2}-\d{2}\.log` + stamp + `\.bak(\.gz)?$`)
	}
	return regexp.MustCompile(`^` + quoted + `\.log` + stamp + `\.bak(\.gz)?$`)
}
