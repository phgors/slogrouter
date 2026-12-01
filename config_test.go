package slogrouter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// 本文件覆盖 YAML 配置的解码、默认值、严格校验、类型分发、工厂注册、参数解析与
// 构建失败回滚。错误信息断言与规格逐字对应。

// configRouter 用 YAML 文本构建 Router，失败即终止；测试结束时关闭 Router。
func configRouter(t *testing.T, doc string) *RouterHandler {
	t.Helper()

	router, err := LoadFromReader(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("加载配置失败: %v", err)
	}
	t.Cleanup(func() {
		_ = router.Close()
	})
	return router
}

// configBuildError 构建 Router 并返回错误文本；构建成功或返回非空 Router 视为失败。
func configBuildError(t *testing.T, doc string) string {
	t.Helper()

	router, err := LoadFromReader(strings.NewReader(doc))
	if err == nil {
		_ = router.Close()
		t.Fatalf("配置 %q 期望构建失败，实际成功", doc)
	}
	if router != nil {
		t.Fatalf("构建失败时 Router 应为 nil，实际为 %v", router)
	}
	return err.Error()
}

// assertBuildError 断言构建失败的完整错误文本。
func assertBuildError(t *testing.T, doc, want string) {
	t.Helper()

	if got := configBuildError(t, doc); got != want {
		t.Fatalf("错误信息 = %q, 期望 %q", got, want)
	}
}

// configTargetAt 返回构建结果中第 i 个 Target。
func configTargetAt(t *testing.T, router *RouterHandler, i int) Target {
	t.Helper()

	if i >= len(router.targets) {
		t.Fatalf("Target 数量 = %d, 取第 %d 个越界", len(router.targets), i)
	}
	return router.targets[i]
}

// captureStdout 把 os.Stdout 换成管道执行 fn，返回捕获到的输出。
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	old := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("创建管道失败: %v", err)
	}
	os.Stdout = writer
	defer func() {
		os.Stdout = old
	}()

	fn()

	if err := writer.Close(); err != nil {
		t.Fatalf("关闭管道写端失败: %v", err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("读取管道失败: %v", err)
	}
	_ = reader.Close()
	return string(data)
}

// 编译期断言公开 API 的签名与规格一致。
var (
	_ func(path string) (*RouterHandler, error) = LoadFromFile
	_ func(r io.Reader) (*RouterHandler, error) = LoadFromReader
	_ func(cfg Config) (*RouterHandler, error)  = BuildRouter
	_ func(typ string, fn TargetFactory)        = RegisterTargetFactory
)

// TestConfigYAMLTags 校验配置结构的字段名与全部 yaml tag。
func TestConfigYAMLTags(t *testing.T) {
	tests := []struct {
		value any
		want  map[string]string
	}{
		{
			Config{},
			map[string]string{"Targets": "targets"},
		},
		{
			TargetConfig{},
			map[string]string{
				"Type":       "type",
				"Enabled":    "enabled",
				"MinLevel":   "min_level",
				"Categories": "categories",
				"Except":     "except",
				"Final":      "final",
				"Console":    "console",
				"File":       "file",
				"Syslog":     "syslog",
				"Webhook":    "webhook",
				"Params":     "params",
			},
		},
		{
			ConsoleYAMLConfig{},
			map[string]string{"Stream": "stream", "JSON": "json"},
		},
		{
			FileYAMLConfig{},
			map[string]string{
				"Dir":        "dir",
				"Prefix":     "prefix",
				"Daily":      "daily",
				"MaxSizeMB":  "max_size_mb",
				"MaxBackups": "max_backups",
				"MaxAge":     "max_age",
				"Compress":   "compress",
				"JSON":       "json",
			},
		},
		{
			SyslogYAMLConfig{},
			map[string]string{
				"Network":  "network",
				"Address":  "address",
				"Facility": "facility",
				"Tag":      "tag",
				"Hostname": "hostname",
			},
		},
		{
			WebhookYAMLConfig{},
			map[string]string{
				"URL":           "url",
				"Headers":       "headers",
				"Timeout":       "timeout",
				"BatchSize":     "batch_size",
				"FlushInterval": "flush_interval",
			},
		},
	}

	for _, tc := range tests {
		typ := reflect.TypeOf(tc.value)
		seen := make(map[string]bool, len(tc.want))
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			want, ok := tc.want[field.Name]
			if !ok {
				t.Errorf("%s 出现未声明的字段 %q", typ.Name(), field.Name)
				continue
			}
			seen[field.Name] = true
			if got := field.Tag.Get("yaml"); got != want {
				t.Errorf("%s.%s 的 yaml tag = %q, 期望 %q", typ.Name(), field.Name, got, want)
			}
		}
		for name := range tc.want {
			if !seen[name] {
				t.Errorf("%s 缺少字段 %q", typ.Name(), name)
			}
		}
	}
}

// TestLoadFromReaderEmptyInput 覆盖空输入、targets 缺失与空列表。
func TestLoadFromReaderEmptyInput(t *testing.T) {
	for _, doc := range []string{"", "# 只有注释\n", "  \n"} {
		_, err := LoadFromReader(strings.NewReader(doc))
		if err == nil || err.Error() != "log config is empty" {
			t.Fatalf("输入 %q 的错误 = %v, 期望 log config is empty", doc, err)
		}
	}

	for _, doc := range []string{"{}\n", "targets: []\n"} {
		_, err := LoadFromReader(strings.NewReader(doc))
		if err == nil || err.Error() != "targets: at least one target is required" {
			t.Fatalf("输入 %q 的错误 = %v, 期望 targets: at least one target is required", doc, err)
		}
	}
}

// TestLoadFromReaderRejectsUnknownFields 覆盖 KnownFields 对顶层、Target 与专属块未知字段的拒绝。
func TestLoadFromReaderRejectsUnknownFields(t *testing.T) {
	tests := []struct {
		name  string
		doc   string
		field string
	}{
		{
			"顶层未知字段",
			"bogus: 1\ntargets:\n  - type: discard\n",
			"bogus",
		},
		{
			"Target 未知字段",
			"targets:\n  - type: discard\n    priority: 3\n",
			"priority",
		},
		{
			"专属块未知字段",
			"targets:\n  - type: console\n    console:\n      color: true\n",
			"color",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadFromReader(strings.NewReader(tc.doc))
			if err == nil {
				t.Fatal("期望解码失败")
			}
			if !strings.HasPrefix(err.Error(), "decode yaml log config: ") {
				t.Fatalf("错误 = %q, 期望 decode yaml log config: 前缀", err)
			}
			if !strings.Contains(err.Error(), "field "+tc.field+" not found") {
				t.Fatalf("错误 = %q, 未提及未知字段 %q", err, tc.field)
			}
		})
	}
}

// TestLoadFromFile 覆盖打开失败与从文件加载配置后实际分发日志。
func TestLoadFromFile(t *testing.T) {
	dir := t.TempDir()

	t.Run("打开失败", func(t *testing.T) {
		path := filepath.Join(dir, "missing.yaml")
		_, err := LoadFromFile(path)
		if err == nil {
			t.Fatal("期望打开失败")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("错误 = %v, 期望包含 os.ErrNotExist", err)
		}
		if want := fmt.Sprintf("open log config %q: ", path); !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("错误 = %q, 期望前缀 %q", err, want)
		}
	})

	t.Run("加载并分发", func(t *testing.T) {
		logDir := filepath.Join(dir, "logs")
		path := filepath.Join(dir, "log.yaml")
		writeFile(t, path, fmt.Sprintf(
			"targets:\n  - type: file\n    min_level: warn\n    file:\n      dir: %s\n      prefix: app\n",
			logDir,
		))

		router, err := LoadFromFile(path)
		if err != nil {
			t.Fatalf("加载配置失败: %v", err)
		}
		logger := slog.New(router)
		logger.Info("被最低级别过滤")
		logger.Warn("来自配置文件")
		if err := router.Close(); err != nil {
			t.Fatalf("关闭 Router 失败: %v", err)
		}

		content := readFile(t, filepath.Join(logDir, "app.log"))
		if !strings.Contains(content, "来自配置文件") {
			t.Fatalf("日志文件内容 = %q, 未包含 warn 日志", content)
		}
		if strings.Contains(content, "被最低级别过滤") {
			t.Fatalf("日志文件内容 = %q, info 日志不应写入", content)
		}
	})
}

// TestBuildRouterTargetTypes 覆盖 type 大小写不敏感、stdout 别名、缺失与未知类型。
func TestBuildRouterTargetTypes(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want any
	}{
		{"console", "targets:\n  - type: console\n", (*WriterTarget)(nil)},
		{"console 大写", "targets:\n  - type: CONSOLE\n", (*WriterTarget)(nil)},
		{"空白与混合大小写", "targets:\n  - type: '  Console  '\n", (*WriterTarget)(nil)},
		{"stdout 别名", "targets:\n  - type: stdout\n", (*WriterTarget)(nil)},
		{"stdout 大写别名", "targets:\n  - type: STDOUT\n", (*WriterTarget)(nil)},
		{"discard 大写", "targets:\n  - type: DISCARD\n", (*DiscardTarget)(nil)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			router := configRouter(t, tc.doc)
			target := configTargetAt(t, router, 0)
			if got, want := reflect.TypeOf(target), reflect.TypeOf(tc.want); got != want {
				t.Fatalf("Target 类型 = %v, 期望 %v", got, want)
			}
		})
	}

	assertBuildError(t, "targets:\n  - type: ''\n", `targets[0] (type=""): type is required`)
	assertBuildError(t, "targets:\n  - enabled: true\n", `targets[0] (type=""): type is required`)
	assertBuildError(t, "targets:\n  - type: kafka\n", `targets[0] (type="kafka"): unsupported target type "kafka"`)
}

// TestBuildRouterEnabled 覆盖 enabled: false 跳过、全部禁用允许与禁用目标仍校验配置。
func TestBuildRouterEnabled(t *testing.T) {
	t.Run("禁用跳过", func(t *testing.T) {
		router := configRouter(t, "targets:\n  - type: discard\n    enabled: false\n  - type: console\n")
		if len(router.targets) != 1 {
			t.Fatalf("Target 数量 = %d, 期望 1", len(router.targets))
		}
		if _, ok := configTargetAt(t, router, 0).(*WriterTarget); !ok {
			t.Fatalf("保留的 Target 类型 = %T, 期望 *WriterTarget", configTargetAt(t, router, 0))
		}
	})

	t.Run("全部禁用允许", func(t *testing.T) {
		router := configRouter(t, "targets:\n  - type: discard\n    enabled: false\n  - type: console\n    enabled: false\n")
		if len(router.targets) != 0 {
			t.Fatalf("Target 数量 = %d, 期望 0", len(router.targets))
		}
		if router.Enabled(context.Background(), slog.LevelError) {
			t.Fatal("全部禁用时 Enabled 期望 false")
		}
	})

	t.Run("禁用目标仍校验", func(t *testing.T) {
		assertBuildError(t,
			"targets:\n  - type: console\n    enabled: false\n    console:\n      stream: file\n",
			`targets[0] (type="console"): console.stream must be stdout or stderr, got "file"`)
	})
}

// TestBuildRouterUnexpectedSections 覆盖专属块与 type 不匹配时的报错。
func TestBuildRouterUnexpectedSections(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want string
	}{
		{
			"file 下出现 webhook",
			"targets:\n  - type: file\n    webhook:\n      url: https://example.com\n",
			`targets[0] (type="file"): unexpected "webhook" section for type "file"`,
		},
		{
			"console 下出现 file",
			"targets:\n  - type: console\n    file:\n      dir: logs\n      prefix: app\n",
			`targets[0] (type="console"): unexpected "file" section for type "console"`,
		},
		{
			"stdout 下出现 syslog",
			"targets:\n  - type: stdout\n    syslog:\n      facility: local1\n",
			`targets[0] (type="stdout"): unexpected "syslog" section for type "stdout"`,
		},
		{
			"discard 下出现 console",
			"targets:\n  - type: discard\n    console:\n      stream: stderr\n",
			`targets[0] (type="discard"): unexpected "console" section for type "discard"`,
		},
		{
			"syslog 下出现 webhook",
			"targets:\n  - type: syslog\n    webhook:\n      url: https://example.com\n",
			`targets[0] (type="syslog"): unexpected "webhook" section for type "syslog"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertBuildError(t, tc.doc, tc.want)
		})
	}

	t.Run("自定义类型只允许 params", func(t *testing.T) {
		RegisterTargetFactory("test.custom.section", func(TargetConfig, []Option) (Target, error) {
			return newCaptureTarget(), nil
		})
		assertBuildError(t,
			"targets:\n  - type: test.custom.section\n    console:\n      stream: stderr\n",
			`targets[0] (type="test.custom.section"): unexpected "console" section for type "test.custom.section"`)
	})

	t.Run("内置类型不接受 params", func(t *testing.T) {
		assertBuildError(t,
			"targets:\n  - type: discard\n    params:\n      any: 1\n",
			`targets[0] (type="discard"): unexpected "params" section for type "discard"`)
	})
}

// TestConsoleWriter 覆盖 console.stream 的默认值与取值校验。
func TestConsoleWriter(t *testing.T) {
	tests := []struct {
		stream string
		want   io.Writer
		err    string
	}{
		{"", os.Stdout, ""},
		{"stdout", os.Stdout, ""},
		{"stderr", os.Stderr, ""},
		{"file", nil, `console.stream must be stdout or stderr, got "file"`},
		{"STDOUT", nil, `console.stream must be stdout or stderr, got "STDOUT"`},
	}
	for _, tc := range tests {
		writer, err := consoleWriter(tc.stream)
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Fatalf("stream %q 的错误 = %v, 期望 %q", tc.stream, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("stream %q 意外出错: %v", tc.stream, err)
		}
		if writer != tc.want {
			t.Fatalf("stream %q 的 writer = %v, 期望 %v", tc.stream, writer, tc.want)
		}
	}
}

// TestBuildRouterConsoleOutput 覆盖 console 默认文本输出与 json 开关。
func TestBuildRouterConsoleOutput(t *testing.T) {
	t.Run("默认文本输出到 stdout", func(t *testing.T) {
		out := captureStdout(t, func() {
			router, err := BuildRouter(Config{Targets: []TargetConfig{{Type: "console"}}})
			if err != nil {
				t.Fatalf("构建失败: %v", err)
			}
			slog.New(router).Info("hello", "port", 8080)
			if err := router.Close(); err != nil {
				t.Fatalf("关闭失败: %v", err)
			}
		})
		if !strings.Contains(out, "msg=hello") {
			t.Fatalf("输出 = %q, 期望文本格式含 msg=hello", out)
		}
		if !strings.Contains(out, "category=application") {
			t.Fatalf("输出 = %q, 期望含默认分类", out)
		}
	})

	t.Run("json 输出", func(t *testing.T) {
		out := captureStdout(t, func() {
			router, err := BuildRouter(Config{Targets: []TargetConfig{{
				Type:    "console",
				Console: &ConsoleYAMLConfig{JSON: true},
			}}})
			if err != nil {
				t.Fatalf("构建失败: %v", err)
			}
			slog.New(router).Info("hello", "port", 8080)
			if err := router.Close(); err != nil {
				t.Fatalf("关闭失败: %v", err)
			}
		})

		var decoded map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &decoded); err != nil {
			t.Fatalf("输出 %q 不是 JSON: %v", out, err)
		}
		if decoded["msg"] != "hello" || decoded["category"] != DefaultCategory {
			t.Fatalf("解码结果 = %v, 期望 msg=hello 且 category=%s", decoded, DefaultCategory)
		}
	})
}

// TestBuildRouterMinLevel 覆盖 min_level 的全部写法与非法值。
func TestBuildRouterMinLevel(t *testing.T) {
	tests := []struct {
		minLevel string
		want     slog.Level
	}{
		{"", slog.LevelInfo},
		{"debug", slog.LevelDebug},
		{"DEBUG", slog.LevelDebug},
		{"debug+2", slog.LevelDebug + 2},
		{"info", slog.LevelInfo},
		{"INFO", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"warning", slog.LevelWarn},
		{"WARNING", slog.LevelWarn},
		{"error", slog.LevelError},
		{"err", slog.LevelError},
		{"ERR", slog.LevelError},
		{"DEBUG+2", slog.LevelDebug + 2},
		{"INFO-1", slog.LevelInfo - 1},
	}
	for _, tc := range tests {
		t.Run(tc.minLevel, func(t *testing.T) {
			router, err := BuildRouter(Config{Targets: []TargetConfig{{Type: "console", MinLevel: tc.minLevel}}})
			if err != nil {
				t.Fatalf("构建失败: %v", err)
			}
			defer func() {
				_ = router.Close()
			}()

			target, ok := configTargetAt(t, router, 0).(*WriterTarget)
			if !ok {
				t.Fatalf("Target 类型 = %T, 期望 *WriterTarget", configTargetAt(t, router, 0))
			}
			if target.MinLevel != tc.want {
				t.Fatalf("MinLevel = %v, 期望 %v", target.MinLevel, tc.want)
			}
		})
	}

	assertBuildError(t, "targets:\n  - type: console\n    min_level: verbose\n",
		`targets[0] (type="console"): invalid min_level "verbose": slog: level string "verbose": unknown name`)
}

// TestBuildRouterRuleFields 覆盖通用路由字段的默认值与显式映射。
func TestBuildRouterRuleFields(t *testing.T) {
	router := configRouter(t, "targets:\n  - type: console\n")
	target := configTargetAt(t, router, 0).(*WriterTarget)
	if target.MinLevel != slog.LevelInfo {
		t.Fatalf("默认 MinLevel = %v, 期望 info", target.MinLevel)
	}
	if len(target.Categories) != 0 || len(target.Except) != 0 || target.Final {
		t.Fatalf("默认 Rule = %+v, 期望空包含/排除模式且非独占", target.Rule)
	}

	router = configRouter(t, "targets:\n  - type: console\n    min_level: warn\n    categories: [db., cache]\n    except: [db.audit]\n    final: true\n")
	target = configTargetAt(t, router, 0).(*WriterTarget)
	if target.MinLevel != slog.LevelWarn {
		t.Fatalf("MinLevel = %v, 期望 warn", target.MinLevel)
	}
	if !reflect.DeepEqual(target.Categories, []string{"db.", "cache"}) {
		t.Fatalf("Categories = %v", target.Categories)
	}
	if !reflect.DeepEqual(target.Except, []string{"db.audit"}) {
		t.Fatalf("Except = %v", target.Except)
	}
	if !target.Final {
		t.Fatal("Final 期望 true")
	}
}

// TestBuildRouterFacility 覆盖设施全表、默认值、大小写与 kern 拒绝。
func TestBuildRouterFacility(t *testing.T) {
	tests := []struct {
		facility string
		want     SyslogFacility
	}{
		{"", FacilityLocal0},
		{"local0", FacilityLocal0},
		{"local1", FacilityLocal1},
		{"local2", FacilityLocal2},
		{"local3", FacilityLocal3},
		{"local4", FacilityLocal4},
		{"local5", FacilityLocal5},
		{"local6", FacilityLocal6},
		{"local7", FacilityLocal7},
		{"user", FacilityUser},
		{"mail", FacilityMail},
		{"daemon", FacilityDaemon},
		{"auth", FacilityAuth},
		{"syslog", FacilitySyslog},
		{"lpr", FacilityLPR},
		{"news", FacilityNews},
		{"uucp", FacilityUUCP},
		{"cron", FacilityCron},
		{"authpriv", FacilityAuthPriv},
		{"ftp", FacilityFTP},
	}
	for _, tc := range tests {
		t.Run(tc.facility, func(t *testing.T) {
			router, err := BuildRouter(Config{Targets: []TargetConfig{{
				Type:   "syslog",
				Syslog: &SyslogYAMLConfig{Facility: tc.facility},
			}}})
			if err != nil {
				t.Fatalf("构建失败: %v", err)
			}
			defer func() {
				_ = router.Close()
			}()

			target, ok := configTargetAt(t, router, 0).(*SyslogTarget)
			if !ok {
				t.Fatalf("Target 类型 = %T, 期望 *SyslogTarget", configTargetAt(t, router, 0))
			}
			if target.cfg.Facility != tc.want {
				t.Fatalf("Facility = %d, 期望 %d", target.cfg.Facility, tc.want)
			}
		})
	}

	assertBuildError(t, "targets:\n  - type: syslog\n    syslog:\n      facility: kern\n",
		`targets[0] (type="syslog"): invalid syslog facility "kern": kern is reserved for the kernel`)
	assertBuildError(t, "targets:\n  - type: syslog\n    syslog:\n      facility: nope\n",
		`targets[0] (type="syslog"): invalid syslog facility "nope"`)
	assertBuildError(t, "targets:\n  - type: syslog\n    syslog:\n      facility: Local3\n",
		`targets[0] (type="syslog"): invalid syslog facility "Local3"`)
}

// TestBuildRouterSyslogDefaults 覆盖 syslog 专属块可省略与字段映射。
func TestBuildRouterSyslogDefaults(t *testing.T) {
	router := configRouter(t, "targets:\n  - type: syslog\n")
	target := configTargetAt(t, router, 0).(*SyslogTarget)
	if target.cfg.Network != "udp" {
		t.Fatalf("Network = %q, 期望 udp", target.cfg.Network)
	}
	if target.cfg.Address != "127.0.0.1:514" {
		t.Fatalf("Address = %q, 期望 127.0.0.1:514", target.cfg.Address)
	}
	if target.cfg.Facility != FacilityLocal0 {
		t.Fatalf("Facility = %d, 期望 local0", target.cfg.Facility)
	}
	if target.hostname != resolveSyslogHostname("") {
		t.Fatalf("hostname = %q, 期望 %q", target.hostname, resolveSyslogHostname(""))
	}
	if target.tag != resolveSyslogTag("") {
		t.Fatalf("tag = %q, 期望 %q", target.tag, resolveSyslogTag(""))
	}

	router = configRouter(t, "targets:\n  - type: syslog\n    syslog:\n      network: tcp4\n      address: 10.0.0.1:1514\n      facility: local7\n      tag: myapp\n      hostname: host1\n")
	target = configTargetAt(t, router, 0).(*SyslogTarget)
	if target.cfg.Network != "tcp4" || target.cfg.Address != "10.0.0.1:1514" ||
		target.cfg.Facility != FacilityLocal7 || target.tag != "myapp" || target.hostname != "host1" {
		t.Fatalf("显式配置未映射: %+v tag=%q hostname=%q", target.cfg, target.tag, target.hostname)
	}
}

// TestBuildRouterFileConfig 覆盖 file 专属块的默认值、显式映射与必填校验。
func TestBuildRouterFileConfig(t *testing.T) {
	t.Run("默认值", func(t *testing.T) {
		dir := t.TempDir()
		router := configRouter(t, "targets:\n  - type: file\n    file:\n      dir: "+dir+"\n      prefix: app\n")
		target := configTargetAt(t, router, 0).(*FileTarget)
		cfg := target.cfg
		if cfg.Dir != dir || cfg.Prefix != "app" {
			t.Fatalf("Dir/Prefix = %q/%q", cfg.Dir, cfg.Prefix)
		}
		if cfg.Daily || cfg.MaxBytes != defaultMaxBytes || cfg.MaxBackups != 0 || cfg.MaxAge != 0 || cfg.Compress || cfg.JSON {
			t.Fatalf("默认值 = %+v", cfg)
		}
	})

	t.Run("显式配置", func(t *testing.T) {
		dir := t.TempDir()
		router := configRouter(t, "targets:\n  - type: file\n    file:\n      dir: "+dir+
			"\n      prefix: app\n      daily: true\n      max_size_mb: 3\n      max_backups: 2\n      max_age: 1\n      compress: true\n      json: true\n")
		target := configTargetAt(t, router, 0).(*FileTarget)
		cfg := target.cfg
		if !cfg.Daily || cfg.MaxBytes != 3*1024*1024 || cfg.MaxBackups != 2 || cfg.MaxAge != 1 || !cfg.Compress || !cfg.JSON {
			t.Fatalf("显式配置 = %+v", cfg)
		}
	})

	assertBuildError(t, "targets:\n  - type: file\n",
		`targets[0] (type="file"): file.dir and file.prefix are required`)
	assertBuildError(t, "targets:\n  - type: file\n    file:\n      dir: "+t.TempDir()+"\n",
		`targets[0] (type="file"): file.dir and file.prefix are required`)
	assertBuildError(t, "targets:\n  - type: file\n    file:\n      dir: "+t.TempDir()+"\n      prefix: a/b\n",
		`targets[0] (type="file"): file.prefix must not contain path separators`)
}

// TestBuildRouterWebhookConfig 覆盖 webhook 必填、URL 校验、汇聚默认值与 timeout 映射。
func TestBuildRouterWebhookConfig(t *testing.T) {
	t.Run("默认汇聚参数", func(t *testing.T) {
		router := configRouter(t, "targets:\n  - type: webhook\n    webhook:\n      url: https://example.com/ingest\n")
		target := configTargetAt(t, router, 0).(*SinkTarget)
		if target.batchSize != 50 || target.flushInterval != time.Second {
			t.Fatalf("batchSize/flushInterval = %d/%v, 期望 50/1s", target.batchSize, target.flushInterval)
		}
	})

	t.Run("显式汇聚参数", func(t *testing.T) {
		router := configRouter(t, "targets:\n  - type: webhook\n    webhook:\n      url: https://example.com/ingest\n      batch_size: 20\n      flush_interval: 250ms\n")
		target := configTargetAt(t, router, 0).(*SinkTarget)
		if target.batchSize != 20 || target.flushInterval != 250*time.Millisecond {
			t.Fatalf("batchSize/flushInterval = %d/%v, 期望 20/250ms", target.batchSize, target.flushInterval)
		}
	})

	t.Run("timeout 映射", func(t *testing.T) {
		cfg := &WebhookYAMLConfig{URL: "https://example.com"}
		webhook, _ := webhookSettings(cfg)
		if webhook.Timeout != 5*time.Second {
			t.Fatalf("默认 Timeout = %v, 期望 5s", webhook.Timeout)
		}
		cfg = &WebhookYAMLConfig{URL: "https://example.com", Timeout: 250 * time.Millisecond, Headers: map[string]string{"Authorization": "Bearer t"}}
		webhook, _ = webhookSettings(cfg)
		if webhook.Timeout != 250*time.Millisecond {
			t.Fatalf("显式 Timeout = %v, 期望 250ms", webhook.Timeout)
		}
		if webhook.Headers["Authorization"] != "Bearer t" {
			t.Fatalf("Headers = %v", webhook.Headers)
		}
	})

	assertBuildError(t, "targets:\n  - type: webhook\n",
		`targets[0] (type="webhook"): webhook.url is required`)
	assertBuildError(t, "targets:\n  - type: webhook\n    webhook:\n      url: ''\n",
		`targets[0] (type="webhook"): webhook.url is required`)
	assertBuildError(t, "targets:\n  - type: webhook\n    webhook:\n      url: ftp://example.com/x\n",
		`targets[0] (type="webhook"): webhook.url must start with http:// or https://`)
	assertBuildError(t, "targets:\n  - type: webhook\n    webhook:\n      url: example.com/x\n",
		`targets[0] (type="webhook"): webhook.url must start with http:// or https://`)

	t.Run("时间间隔必须带单位", func(t *testing.T) {
		configRouter(t, "targets:\n  - type: webhook\n    webhook:\n      url: https://example.com\n      timeout: 250ms\n      flush_interval: 2s\n")

		for _, field := range []string{"timeout", "flush_interval"} {
			_, err := LoadFromReader(strings.NewReader(
				"targets:\n  - type: webhook\n    webhook:\n      url: https://example.com\n      " + field + ": 123\n"))
			if err == nil {
				t.Fatalf("%s 为纯数字时期望解码失败", field)
			}
			if !strings.HasPrefix(err.Error(), "decode yaml log config: ") {
				t.Fatalf("%s 的错误 = %q, 期望 decode yaml log config: 前缀", field, err)
			}
			if !strings.Contains(err.Error(), "into time.Duration") {
				t.Fatalf("%s 的错误 = %q, 未指出 time.Duration", field, err)
			}
		}
	})
}

// TestRegisterTargetFactory 覆盖注册键归一化、params 解析、params 缺失与内置类型保护。
func TestRegisterTargetFactory(t *testing.T) {
	t.Run("注册解析 params", func(t *testing.T) {
		var (
			got struct {
				Prefix string `yaml:"prefix"`
				Queue  int    `yaml:"queue"`
			}
			zeroNode bool
		)
		RegisterTargetFactory(" Test.Custom.Params ", func(tc TargetConfig, ruleOpts []Option) (Target, error) {
			zeroNode = tc.Params.IsZero()
			if err := tc.Params.Decode(&got); err != nil {
				return nil, err
			}
			return newCaptureTarget(ruleOpts...), nil
		})

		router := configRouter(t, "targets:\n  - type: test.custom.params\n    min_level: warn\n    categories: [db.]\n    except: [db.audit]\n    final: true\n    params:\n      prefix: audit\n      queue: 7\n")
		if zeroNode {
			t.Fatal("params 存在时不应为零值节点")
		}
		if got.Prefix != "audit" || got.Queue != 7 {
			t.Fatalf("params 解码结果 = %+v, 期望 prefix=audit queue=7", got)
		}

		target := configTargetAt(t, router, 0).(*captureTarget)
		if target.rule.MinLevel != slog.LevelWarn {
			t.Fatalf("MinLevel = %v, 期望 warn", target.rule.MinLevel)
		}
		if !reflect.DeepEqual(target.rule.Categories, []string{"db."}) {
			t.Fatalf("Categories = %v", target.rule.Categories)
		}
		if !reflect.DeepEqual(target.rule.Except, []string{"db.audit"}) || !target.rule.Final {
			t.Fatalf("Rule = %+v", target.rule)
		}
	})

	t.Run("params 缺失", func(t *testing.T) {
		var (
			got struct {
				Prefix string `yaml:"prefix"`
			}
			zeroNode bool
		)
		RegisterTargetFactory("test.custom.noparams", func(tc TargetConfig, ruleOpts []Option) (Target, error) {
			zeroNode = tc.Params.IsZero()
			if err := tc.Params.Decode(&got); err != nil {
				return nil, err
			}
			return newCaptureTarget(ruleOpts...), nil
		})

		configRouter(t, "targets:\n  - type: test.custom.noparams\n")
		if !zeroNode {
			t.Fatal("params 缺失时应为零值节点")
		}
		if got.Prefix != "" {
			t.Fatalf("params 缺失时应得到零值结构体，实际 %+v", got)
		}
	})

	t.Run("空名与 nil 工厂被忽略", func(t *testing.T) {
		RegisterTargetFactory("", func(TargetConfig, []Option) (Target, error) {
			t.Fatal("空名注册后不应被调用")
			return nil, nil
		})
		RegisterTargetFactory("   ", nil)
		RegisterTargetFactory("test.custom.nilfactory", nil)

		assertBuildError(t, "targets:\n  - type: test.custom.nilfactory\n",
			`targets[0] (type="test.custom.nilfactory"): unsupported target type "test.custom.nilfactory"`)
	})

	t.Run("内置类型不可覆盖", func(t *testing.T) {
		called := false
		for _, typ := range []string{"console", "stdout", "discard", "file", "syslog", "webhook"} {
			RegisterTargetFactory(typ, func(TargetConfig, []Option) (Target, error) {
				called = true
				return newCaptureTarget(), nil
			})
		}

		dir := t.TempDir()
		configs := []Config{
			{Targets: []TargetConfig{{Type: "console"}}},
			{Targets: []TargetConfig{{Type: "stdout"}}},
			{Targets: []TargetConfig{{Type: "discard"}}},
			{Targets: []TargetConfig{{Type: "file", File: &FileYAMLConfig{Dir: dir, Prefix: "app"}}}},
			{Targets: []TargetConfig{{Type: "syslog"}}},
			{Targets: []TargetConfig{{Type: "webhook", Webhook: &WebhookYAMLConfig{URL: "https://example.com"}}}},
		}
		for _, cfg := range configs {
			router, err := BuildRouter(cfg)
			if err != nil {
				t.Fatalf("类型 %q 构建失败: %v", cfg.Targets[0].Type, err)
			}
			target := configTargetAt(t, router, 0)
			if _, ok := target.(*captureTarget); ok {
				t.Fatalf("类型 %q 被注册的工厂覆盖，得到 %T", cfg.Targets[0].Type, target)
			}
			if err := router.Close(); err != nil {
				t.Fatalf("关闭失败: %v", err)
			}
		}
		if called {
			t.Fatal("内置类型不应调用注册的工厂")
		}
	})
}

// TestBuildRouterRollsBackBuiltTargets 覆盖构建失败时关闭已构建 Target。
func TestBuildRouterRollsBackBuiltTargets(t *testing.T) {
	var built []*captureTarget
	RegisterTargetFactory("test.custom.closer", func(TargetConfig, []Option) (Target, error) {
		target := newCaptureTarget()
		built = append(built, target)
		return target, nil
	})
	RegisterTargetFactory("test.custom.boom", func(TargetConfig, []Option) (Target, error) {
		return nil, errors.New("boom")
	})

	router, err := BuildRouter(Config{Targets: []TargetConfig{{Type: "test.custom.closer"}, {Type: "test.custom.boom"}}})
	if router != nil {
		t.Fatalf("构建失败时 Router 应为 nil，实际为 %v", router)
	}
	if err == nil || err.Error() != `targets[1] (type="test.custom.boom"): boom` {
		t.Fatalf("错误 = %v, 期望 targets[1] (type=\"test.custom.boom\"): boom", err)
	}
	if len(built) != 1 || built[0].closeRuns != 1 {
		t.Fatalf("已构建 Target 的 Close 次数 = %d, 期望 1", built[0].closeRuns)
	}

	router, err = BuildRouter(Config{Targets: []TargetConfig{{Type: "test.custom.closer"}, {Type: "file"}}})
	if router != nil {
		t.Fatalf("构建失败时 Router 应为 nil，实际为 %v", router)
	}
	if err == nil || err.Error() != `targets[1] (type="file"): file.dir and file.prefix are required` {
		t.Fatalf("错误 = %v, 期望 file.dir and file.prefix are required", err)
	}
	if len(built) != 2 || built[1].closeRuns != 1 {
		t.Fatalf("第二个已构建 Target 的 Close 次数 = %d, 期望 1", built[1].closeRuns)
	}
}
