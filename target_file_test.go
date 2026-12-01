package slogrouter

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"
)

// 本文件覆盖 FileTarget 的轮转状态机、归档命名与保留策略、压缩、派生副本共享写状态，
// 以及 WriterTarget 与 lumberjack 桥接。涉及后台协程的断言一律用轮询 + 截止时间。

// fileArchiveRe 独立于实现构造归档文件名正则，避免用被测正则验证被测输出。
func fileArchiveRe(prefix string, daily bool) *regexp.Regexp {
	quoted := regexp.QuoteMeta(prefix)
	stamp := `\.\d{8}-\d{6}\.\d{3}(-\d+)?`
	if daily {
		return regexp.MustCompile(`^` + quoted + `-\d{4}-\d{2}-\d{2}\.log` + stamp + `\.bak(\.gz)?$`)
	}
	return regexp.MustCompile(`^` + quoted + `\.log` + stamp + `\.bak(\.gz)?$`)
}

// listArchives 返回目录中匹配归档正则的文件名，按字典序排列。
func listArchives(t *testing.T, dir string, re *regexp.Regexp) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目录 %q 失败: %v", dir, err)
	}

	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !re.MatchString(entry.Name()) {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

// waitFor 轮询直到条件成立或超时，超时按测试失败处理。
func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", desc)
}

// writeFile 在测试目录写入文件，失败即终止。
func writeFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写入 %q 失败: %v", path, err)
	}
}

// readFile 读取测试目录中的文件，失败即终止。
func readFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %q 失败: %v", path, err)
	}
	return string(data)
}

// countLines 统计文件的换行数，即写入的行数。
func countLines(t *testing.T, path string) int {
	t.Helper()

	return strings.Count(readFile(t, path), "\n")
}

// TestNewFileTargetValidation 覆盖构造校验与默认值、目录创建、构造时不打开文件。
func TestNewFileTargetValidation(t *testing.T) {
	dir := t.TempDir()

	cases := []struct {
		name    string
		cfg     FileConfig
		wantErr string
	}{
		{"缺少目录", FileConfig{Prefix: "app"}, "file: dir and prefix are required"},
		{"缺少前缀", FileConfig{Dir: dir}, "file: dir and prefix are required"},
		{"前缀含斜杠", FileConfig{Dir: dir, Prefix: "sub/app"}, "file: prefix must not contain path separators"},
		{"前缀含反斜杠", FileConfig{Dir: dir, Prefix: `sub\app`}, "file: prefix must not contain path separators"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, err := NewFileTarget(tc.cfg)
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("NewFileTarget() 错误 = %v, 期望 %q", err, tc.wantErr)
			}
			if target != nil {
				t.Fatalf("构造失败时返回了非 nil Target")
			}
		})
	}

	logDir := filepath.Join(dir, "nested", "logs")
	target, err := NewFileTarget(FileConfig{Dir: logDir, Prefix: "app"})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	defer func() { _ = target.Close() }()

	if got := target.sink.cfg.MaxBytes; got != 100*1024*1024 {
		t.Errorf("MaxBytes 默认值 = %d, 期望 %d", got, 100*1024*1024)
	}
	if info, err := os.Stat(logDir); err != nil || !info.IsDir() {
		t.Errorf("构造未创建日志目录 %q: %v", logDir, err)
	}
	if _, err := os.Stat(filepath.Join(logDir, "app.log")); !os.IsNotExist(err) {
		t.Errorf("构造时不应打开或创建日志文件, stat 错误 = %v", err)
	}
}

// TestFileTargetRotateBySize 覆盖按大小轮转、归档命名与归档内容完整。
func TestFileTargetRotateBySize(t *testing.T) {
	dir := t.TempDir()
	const maxBytes = 512
	const records = 20

	target, err := NewFileTarget(FileConfig{Dir: dir, Prefix: "app", MaxBytes: maxBytes})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	defer func() { _ = target.Close() }()

	msg := strings.Repeat("x", 120)
	for i := 0; i < records; i++ {
		if err := target.Handle(context.Background(), newTestRecord(slog.LevelInfo, msg, slog.Int("i", i))); err != nil {
			t.Fatalf("第 %d 条写入失败: %v", i, err)
		}
	}

	archives := listArchives(t, dir, fileArchiveRe("app", false))
	if len(archives) == 0 {
		t.Fatalf("写入量超过 MaxBytes 后未产生归档")
	}
	for _, name := range archives {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("归档 %q 不可用: %v", name, err)
		}
		if info.Size() == 0 {
			t.Errorf("归档 %q 为空", name)
		}
	}

	current, err := os.Stat(filepath.Join(dir, "app.log"))
	if err != nil {
		t.Fatalf("当前文件不可用: %v", err)
	}
	if current.Size() > maxBytes {
		t.Errorf("当前文件大小 = %d, 超过 MaxBytes %d", current.Size(), maxBytes)
	}

	total := countLines(t, filepath.Join(dir, "app.log"))
	for _, name := range archives {
		total += countLines(t, filepath.Join(dir, name))
	}
	if total != records {
		t.Errorf("归档与当前文件总行数 = %d, 期望 %d", total, records)
	}
}

// TestFileTargetDailyNamingAndDateRotate 覆盖按天命名与跨天归档。
func TestFileTargetDailyNamingAndDateRotate(t *testing.T) {
	dir := t.TempDir()

	target, err := NewFileTarget(FileConfig{Dir: dir, Prefix: "app", Daily: true})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	defer func() { _ = target.Close() }()

	ctx := context.Background()
	if err := target.Handle(ctx, newTestRecord(slog.LevelInfo, "今天第一条")); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	todayPath := filepath.Join(dir, "app-"+time.Now().Format("2006-01-02")+".log")
	if _, err := os.Stat(todayPath); err != nil {
		t.Fatalf("按天命名的当前文件 %q 不存在: %v", todayPath, err)
	}

	// 把写状态切换成"昨天打开的文件"，模拟跨天：下一次写入应先归档旧文件再开今天的新文件。
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	yesterdayPath := filepath.Join(dir, "app-"+yesterday+".log")
	writeFile(t, yesterdayPath, "旧日志\n")
	file, err := os.OpenFile(yesterdayPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("打开模拟的旧文件失败: %v", err)
	}

	sink := target.sink
	sink.mu.Lock()
	if sink.file != nil {
		_ = sink.file.Close()
	}
	sink.file = file
	sink.curFilePath = yesterdayPath
	sink.curDate = yesterday
	sink.curSize = int64(len("旧日志\n"))
	sink.mu.Unlock()

	if err := target.Handle(ctx, newTestRecord(slog.LevelInfo, "今天第二条")); err != nil {
		t.Fatalf("跨天写入失败: %v", err)
	}

	archives := listArchives(t, dir, fileArchiveRe("app", true))
	if len(archives) != 1 {
		t.Fatalf("跨天归档数 = %d, 期望 1: %v", len(archives), archives)
	}
	if !strings.HasPrefix(archives[0], "app-"+yesterday+".log.") {
		t.Errorf("归档名 = %q, 期望以 %q 开头", archives[0], "app-"+yesterday+".log.")
	}
	if content := readFile(t, filepath.Join(dir, archives[0])); !strings.Contains(content, "旧日志") {
		t.Errorf("归档内容 = %q, 缺少跨天前的日志", content)
	}
	if content := readFile(t, todayPath); !strings.Contains(content, "今天第二条") {
		t.Errorf("今天的当前文件内容 = %q, 缺少跨天后的日志", content)
	}
}

// TestFileTargetArchiveNameUniquenessWithinMillisecond 覆盖同一毫秒内多次轮转的归档名去重。
func TestFileTargetArchiveNameUniquenessWithinMillisecond(t *testing.T) {
	dir := t.TempDir()

	target, err := NewFileTarget(FileConfig{Dir: dir, Prefix: "app", MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	defer func() { _ = target.Close() }()

	if err := target.Handle(context.Background(), newTestRecord(slog.LevelInfo, "初始内容")); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	sink := target.sink
	now := time.Now()
	for i := 0; i < 3; i++ {
		sink.mu.Lock()
		err := sink.rotateLocked(now)
		sink.mu.Unlock()
		if err != nil {
			t.Fatalf("第 %d 次轮转失败: %v", i, err)
		}
	}

	archives := listArchives(t, dir, fileArchiveRe("app", false))
	if len(archives) != 3 {
		t.Fatalf("同一毫秒内归档数 = %d, 期望 3: %v", len(archives), archives)
	}
	seen := make(map[string]bool, len(archives))
	for _, name := range archives {
		if seen[name] {
			t.Errorf("归档名 %q 重复", name)
		}
		seen[name] = true
	}
}

// TestFileTargetMaxBackupsAndPrefixIsolation 覆盖保留数量与"只清理本前缀归档"。
func TestFileTargetMaxBackupsAndPrefixIsolation(t *testing.T) {
	dir := t.TempDir()

	foreign := []string{
		"app-api.log.20240101-120000.000.bak",
		"application.log.20240101-120000.000.bak",
		"other.log.20240101-120000.000.bak",
		"app-api-2024-01-01.log.20240101-120000.000.bak",
	}
	for _, name := range foreign {
		writeFile(t, filepath.Join(dir, name), "保留\n")
	}

	target, err := NewFileTarget(FileConfig{Dir: dir, Prefix: "app", MaxBytes: 256, MaxBackups: 2})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	defer func() { _ = target.Close() }()

	msg := strings.Repeat("y", 100)
	for i := 0; i < 24; i++ {
		if err := target.Handle(context.Background(), newTestRecord(slog.LevelInfo, msg, slog.Int("i", i))); err != nil {
			t.Fatalf("第 %d 条写入失败: %v", i, err)
		}
	}

	waitFor(t, 5*time.Second, "归档数量被清理到 MaxBackups", func() bool {
		return len(listArchives(t, dir, fileArchiveRe("app", false))) == 2
	})

	if got := listArchives(t, dir, fileArchiveRe("app", false)); len(got) != 2 {
		t.Errorf("保留归档数 = %d, 期望 2: %v", len(got), got)
	}
	for _, name := range foreign {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("相似前缀的归档 %q 被误删: %v", name, err)
		}
	}
}

// TestFileTargetMaxAge 覆盖按保留天数清理归档。
func TestFileTargetMaxAge(t *testing.T) {
	dir := t.TempDir()

	target, err := NewFileTarget(FileConfig{Dir: dir, Prefix: "app", MaxBytes: 256, MaxAge: 1})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	defer func() { _ = target.Close() }()

	if err := target.Handle(context.Background(), newTestRecord(slog.LevelInfo, strings.Repeat("z", 100))); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	// 两次轮转显式传入相差 1ms 的时间。归档名由传入时间决定，跨毫秒保证两个名字不同：
	// 若两次轮转落在同一毫秒，第一次轮转的后台清理可能先删掉过期归档，第二次轮转随后
	// 复用这个刚释放的名字，等待“该路径消失”就会与真实清理结果脱节。
	first := time.Now()
	second := first.Add(time.Millisecond)

	sink := target.sink
	sink.mu.Lock()
	err = sink.rotateLocked(first)
	sink.mu.Unlock()
	if err != nil {
		t.Fatalf("第一次轮转失败: %v", err)
	}

	archives := listArchives(t, dir, fileArchiveRe("app", false))
	if len(archives) != 1 {
		t.Fatalf("第一次轮转后归档数 = %d, 期望 1: %v", len(archives), archives)
	}
	expired := filepath.Join(dir, archives[0])
	past := first.Add(-48 * time.Hour)
	if err := os.Chtimes(expired, past, past); err != nil {
		t.Fatalf("调整归档修改时间失败: %v", err)
	}

	sink.mu.Lock()
	err = sink.rotateLocked(second)
	sink.mu.Unlock()
	if err != nil {
		t.Fatalf("第二次轮转失败: %v", err)
	}

	// 第二次轮转的归档名与第一次不同，清理结果可以按路径稳定断言。
	keptName := "app.log." + second.Format(archiveStampFormat) + ".bak"
	waitFor(t, 5*time.Second, "过期归档被清理", func() bool {
		_, statErr := os.Stat(expired)
		return os.IsNotExist(statErr)
	})

	remaining := listArchives(t, dir, fileArchiveRe("app", false))
	if len(remaining) != 1 || remaining[0] != keptName {
		t.Fatalf("清理后归档 = %v, 期望只有 %q", remaining, keptName)
	}
}

// TestFileTargetCompress 覆盖压缩后只剩 .gz 且内容可解压。
func TestFileTargetCompress(t *testing.T) {
	dir := t.TempDir()

	target, err := NewFileTarget(FileConfig{Dir: dir, Prefix: "app", MaxBytes: 320, Compress: true})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	defer func() { _ = target.Close() }()

	msg := strings.Repeat("c", 80)
	for i := 0; i < 10; i++ {
		if err := target.Handle(context.Background(), newTestRecord(slog.LevelInfo, msg, slog.Int("i", i))); err != nil {
			t.Fatalf("第 %d 条写入失败: %v", i, err)
		}
	}

	waitFor(t, 10*time.Second, "归档全部压缩为 .gz", func() bool {
		archives := listArchives(t, dir, fileArchiveRe("app", false))
		if len(archives) == 0 {
			return false
		}
		for _, name := range archives {
			if !strings.HasSuffix(name, ".gz") {
				return false
			}
		}
		return true
	})

	archives := listArchives(t, dir, fileArchiveRe("app", false))
	compressed := filepath.Join(dir, archives[0])
	reader, err := gzip.NewReader(bytes.NewReader([]byte(readFile(t, compressed))))
	if err != nil {
		t.Fatalf("打开 gzip 归档 %q 失败: %v", compressed, err)
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("解压归档失败: %v", err)
	}
	if !strings.Contains(string(data), msg) {
		t.Errorf("解压后的归档内容缺少日志消息")
	}
}

// TestFileTargetConcurrentDerivedWrites 覆盖派生副本共享写状态：无竞争、按总写入量轮转、
// 不丢日志。
func TestFileTargetConcurrentDerivedWrites(t *testing.T) {
	dir := t.TempDir()
	const (
		workers    = 8
		perWorker  = 12
		maxBytes   = 1024
		recordSize = 80
	)

	base, err := NewFileTarget(FileConfig{Dir: dir, Prefix: "app", MaxBytes: maxBytes})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	defer func() { _ = base.Close() }()

	// 根 Target 与全部派生副本同时写入，验证共享写状态在并发下按总写入量轮转。
	targets := make([]*FileTarget, 0, workers+1)
	targets = append(targets, base)
	for i := 0; i < workers; i++ {
		handler := base.handler.WithAttrs([]slog.Attr{slog.Int("worker", i)})
		derived, ok := base.withHandler(handler).(*FileTarget)
		if !ok {
			t.Fatalf("withHandler 未返回 *FileTarget")
		}
		if derived.sink != base.sink {
			t.Fatalf("派生副本未共享写状态")
		}
		targets = append(targets, derived)
	}

	msg := strings.Repeat("w", recordSize)
	var wg sync.WaitGroup
	for _, target := range targets {
		wg.Add(1)
		go func(target *FileTarget) {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				if err := target.Handle(context.Background(), newTestRecord(slog.LevelInfo, msg, slog.Int("n", j))); err != nil {
					t.Errorf("并发写入失败: %v", err)
					return
				}
			}
		}(target)
	}
	wg.Wait()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目录失败: %v", err)
	}
	total := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || (!strings.HasSuffix(name, ".log") && !strings.HasSuffix(name, ".bak")) {
			continue
		}
		total += countLines(t, filepath.Join(dir, name))
	}
	if want := len(targets) * perWorker; total != want {
		t.Errorf("写入日志总行数 = %d, 期望 %d", total, want)
	}
	if archives := listArchives(t, dir, fileArchiveRe("app", false)); len(archives) == 0 {
		t.Errorf("共享的已写字节数未按总写入量触发轮转")
	}
}

// TestFileTargetClose 覆盖关闭后写入返回 os.ErrClosed、Close 幂等，以及派生副本关闭共享
// 写状态。
func TestFileTargetClose(t *testing.T) {
	dir := t.TempDir()

	target, err := NewFileTarget(FileConfig{Dir: dir, Prefix: "app"})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	ctx := context.Background()
	if err := target.Handle(ctx, newTestRecord(slog.LevelInfo, "关闭前")); err != nil {
		t.Fatalf("关闭前写入失败: %v", err)
	}
	if err := target.Close(); err != nil {
		t.Fatalf("Close() 失败: %v", err)
	}
	if err := target.Close(); err != nil {
		t.Errorf("第二次 Close() 失败: %v", err)
	}
	if err := target.Handle(ctx, newTestRecord(slog.LevelInfo, "关闭后")); !errors.Is(err, os.ErrClosed) {
		t.Errorf("关闭后写入错误 = %v, 期望 os.ErrClosed", err)
	}

	unwritten, err := NewFileTarget(FileConfig{Dir: filepath.Join(dir, "unwritten"), Prefix: "app"})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	if err := unwritten.Close(); err != nil {
		t.Errorf("未写入过就 Close() 失败: %v", err)
	}

	derivedBase, err := NewFileTarget(FileConfig{Dir: filepath.Join(dir, "derived"), Prefix: "app"})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	derived, ok := derivedBase.withHandler(derivedBase.handler.WithAttrs([]slog.Attr{slog.String("k", "v")})).(*FileTarget)
	if !ok {
		t.Fatalf("withHandler 未返回 *FileTarget")
	}
	if err := derived.Close(); err != nil {
		t.Fatalf("派生副本 Close() 失败: %v", err)
	}
	if err := derivedBase.Handle(ctx, newTestRecord(slog.LevelInfo, "派生副本关闭后")); !errors.Is(err, os.ErrClosed) {
		t.Errorf("派生副本关闭后根 Target 写入错误 = %v, 期望 os.ErrClosed", err)
	}
}

// TestFileTargetFormats 覆盖 JSON / 文本两种默认 handler 与自定义 handler。
func TestFileTargetFormats(t *testing.T) {
	ctx := context.Background()

	jsonDir := filepath.Join(t.TempDir(), "json")
	jsonTarget, err := NewFileTarget(FileConfig{Dir: jsonDir, Prefix: "app", JSON: true})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	if err := jsonTarget.Handle(ctx, newTestRecord(slog.LevelInfo, "JSON 格式", slog.String("k", "v"))); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	if err := jsonTarget.Close(); err != nil {
		t.Fatalf("Close() 失败: %v", err)
	}
	var decoded map[string]any
	line := strings.TrimSpace(readFile(t, filepath.Join(jsonDir, "app.log")))
	if err := json.Unmarshal([]byte(line), &decoded); err != nil {
		t.Fatalf("JSON 行解析失败: %v, 行内容 %q", err, line)
	}
	if decoded["msg"] != "JSON 格式" || decoded["k"] != "v" {
		t.Errorf("JSON 输出 = %v, 缺少 msg 或 k", decoded)
	}

	textDir := filepath.Join(t.TempDir(), "text")
	textTarget, err := NewFileTarget(FileConfig{Dir: textDir, Prefix: "app"})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	if err := textTarget.Handle(ctx, newTestRecord(slog.LevelInfo, "文本格式")); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	if err := textTarget.Close(); err != nil {
		t.Fatalf("Close() 失败: %v", err)
	}
	if content := readFile(t, filepath.Join(textDir, "app.log")); !strings.Contains(content, "msg=文本格式") {
		t.Errorf("文本输出 = %q, 缺少 msg=文本格式", content)
	}

	customDir := filepath.Join(t.TempDir(), "custom")
	customTarget, err := NewFileTarget(FileConfig{Dir: customDir, Prefix: "app"})
	if err != nil {
		t.Fatalf("NewFileTarget() 失败: %v", err)
	}
	var buf bytes.Buffer
	customTarget.WithCustomHandler(slog.NewTextHandler(&buf, nil))
	if err := customTarget.Handle(ctx, newTestRecord(slog.LevelInfo, "自定义 handler")); err != nil {
		t.Fatalf("自定义 handler 写入失败: %v", err)
	}
	if !strings.Contains(buf.String(), "自定义 handler") {
		t.Errorf("自定义 handler 输出 = %q, 缺少日志消息", buf.String())
	}
	if _, err := os.Stat(filepath.Join(customDir, "app.log")); !os.IsNotExist(err) {
		t.Errorf("替换 handler 后仍写入了默认文件, stat 错误 = %v", err)
	}
}

// TestWriterTarget 覆盖包装任意 io.Writer 的 WriterTarget。
func TestWriterTarget(t *testing.T) {
	var buf bytes.Buffer
	target := NewWriterTarget(&buf, true, WithMinLevel(slog.LevelDebug))
	if err := target.Handle(context.Background(), newTestRecord(slog.LevelDebug, "写入", slog.String("k", "v"))); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &decoded); err != nil {
		t.Fatalf("JSON 行解析失败: %v, 行内容 %q", err, buf.String())
	}
	if decoded["msg"] != "写入" || decoded["k"] != "v" || decoded["level"] != "DEBUG" {
		t.Errorf("JSON 输出 = %v, 字段不符合预期", decoded)
	}

	derived, ok := target.withHandler(target.handler.WithAttrs([]slog.Attr{slog.String("scope", "derived")})).(*WriterTarget)
	if !ok {
		t.Fatalf("withHandler 未返回 *WriterTarget")
	}
	if derived.handler == target.handler {
		t.Errorf("withHandler 未替换 handler")
	}
}

// TestNewLumberjackTarget 覆盖 lumberjack 桥接。
func TestNewLumberjackTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lumberjack.log")
	lj := &lumberjack.Logger{Filename: path, MaxSize: 1}
	target := NewLumberjackTarget(lj, false)
	if err := target.Handle(context.Background(), newTestRecord(slog.LevelInfo, "lumberjack写入")); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	if err := lj.Close(); err != nil {
		t.Fatalf("关闭 lumberjack 失败: %v", err)
	}
	if content := readFile(t, path); !strings.Contains(content, "msg=lumberjack写入") {
		t.Errorf("lumberjack 输出 = %q, 缺少日志消息", content)
	}
}
