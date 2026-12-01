// Package main 演示不借助 YAML、纯代码组装 Router 与各 Target：discard、console、
// file、syslog、webhook 全部用构造函数创建，路由规则用 Option 表达。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	"github.com/phgors/slogrouter"
)

// main 运行示例，失败时以非零状态退出。
func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "示例运行失败: %v\n", err)
		os.Exit(1)
	}
}

// run 构造全部 Target、分发几条日志并输出各 Target 的结果。
func run() error {
	logDir, err := os.MkdirTemp("", "slogrouter-programmatic-")
	if err != nil {
		return fmt.Errorf("创建临时日志目录: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(logDir)
	}()

	// 示例内的本地 webhook 服务：记录每个批次的大小，便于在主协程统一打印。
	batches := make(chan int, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var entries []slogrouter.Entry
		if err := json.NewDecoder(r.Body).Decode(&entries); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case batches <- len(entries):
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	// 文件 Target：db. 前缀、debug 及以上，按天轮转、JSON 格式。
	fileTarget, err := slogrouter.NewFileTarget(
		slogrouter.FileConfig{
			Dir:        logDir,
			Prefix:     "app",
			Daily:      true,
			MaxBackups: 3,
			Compress:   true,
			JSON:       true,
		},
		slogrouter.WithMinLevel(slog.LevelDebug),
		slogrouter.WithCategories("db."),
	)
	if err != nil {
		return fmt.Errorf("构造文件 Target: %w", err)
	}

	// syslog Target：warn 及以上，UDP 发往本地回环；构造不做网络 I/O。
	syslogTarget, err := slogrouter.NewSyslogTarget(
		slogrouter.SyslogConfig{
			Network:  "udp",
			Address:  "127.0.0.1:514",
			Facility: slogrouter.FacilityLocal3,
			Tag:      "slogrouter-example",
			Hostname: "example-host",
		},
		slogrouter.WithMinLevel(slog.LevelWarn),
	)
	if err != nil {
		return fmt.Errorf("构造 syslog Target: %w", err)
	}

	router := slogrouter.New(
		// 独占 Target 必须排在前面，health. 前缀的日志在这里被拦截。
		slogrouter.NewDiscardTarget(
			slogrouter.WithMinLevel(slog.LevelDebug),
			slogrouter.WithCategories("health."),
			slogrouter.WithFinal(true),
		),
		// 控制台：把标准输出包装成 Target，文本格式输出 info 及以上。
		slogrouter.NewWriterTarget(os.Stdout, false, slogrouter.WithMinLevel(slog.LevelInfo)),
		fileTarget,
		syslogTarget,
		// webhook：error 及以上，批次异步投递到本地服务。
		slogrouter.NewWebhookTarget(
			slogrouter.WebhookConfig{
				URL:     server.URL,
				Headers: map[string]string{"Authorization": "Bearer your-secret-token"},
				Timeout: 2 * time.Second,
			},
			slogrouter.WithMinLevel(slog.LevelError),
			slogrouter.WithBatchSize(10),
			slogrouter.WithFlushInterval(500*time.Millisecond),
			slogrouter.WithErrorHandler(func(err error) {
				fmt.Fprintf(os.Stderr, "webhook 投递失败: %v\n", err)
			}),
		),
	)

	logger := slog.New(router)

	fmt.Println("== 分发日志 ==")

	// 调用点属性决定分类，优先级最高。
	logger.Info("调用点属性注入分类", slog.String(slogrouter.CategoryKey, "db.mysql"), "pool", "primary")

	// WithCategory 写入 context，必须走带 context 的日志方法。
	ctx := slogrouter.WithCategory(context.Background(), "db.mysql")
	logger.InfoContext(ctx, "context 注入分类", "pool", "replica")

	// 子 Logger 绑定预设属性，同时参与分类解析。
	dbLogger := logger.With(slog.String(slogrouter.CategoryKey, "db.mysql"))
	dbLogger.Warn("子 Logger 绑定分类", "slow_query_ms", 1200)

	// 未提供分类时使用默认分类 application。
	logger.Info("默认分类", "component", "scheduler")

	// health. 前缀命中独占 Target，被丢弃且不再分发。
	logger.Warn("健康检查", slog.String(slogrouter.CategoryKey, "health.check"))

	// error 级别同时进入 console、syslog 与 webhook。
	dbLogger.Error("数据库连接失败", "err", "connection refused")

	// debug 级别只进入文件 Target。
	dbLogger.Debug("查询计划", "sql", "SELECT 1")

	// Close 刷写 webhook 缓冲、关闭文件句柄与 syslog 连接。
	if err := router.Close(); err != nil {
		return fmt.Errorf("关闭 Router: %w", err)
	}

	fmt.Println()
	fmt.Println("== webhook 收到的批次 ==")
drain:
	for {
		select {
		case n := <-batches:
			fmt.Printf("收到一批 %d 条\n", n)
		default:
			break drain
		}
	}

	fmt.Println()
	fmt.Printf("== 文件 Target 输出（临时目录 %s）==\n", logDir)
	files, err := filepath.Glob(filepath.Join(logDir, "*.log"))
	if err != nil {
		return fmt.Errorf("查找日志文件: %w", err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("读取日志文件: %w", err)
		}
		fmt.Printf("--- %s ---\n%s", filepath.Base(file), data)
	}

	fmt.Println()
	fmt.Println("syslog Target 通过 UDP 发往 127.0.0.1:514；本机没有 syslog 服务时报文被丢弃，不影响示例运行。")
	return nil
}
