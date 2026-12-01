// Package main 演示从 YAML 配置加载 Router：同一份 logging.yaml 同时声明
// discard+final、console、file、syslog 与 webhook 五种 Target，并观察分类路由结果。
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
	"strings"

	"github.com/phgors/slogrouter"
)

// configPath 是示例配置相对仓库根目录的路径；请在仓库根目录执行 go run ./examples/yaml。
const configPath = "examples/yaml/logging.yaml"

// main 运行示例，失败时以非零状态退出。
func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "示例运行失败: %v\n", err)
		os.Exit(1)
	}
}

// run 执行完整示例：启动本地 webhook 服务、加载配置、分发日志并输出各 Target 的结果。
func run() error {
	logDir, err := os.MkdirTemp("", "slogrouter-yaml-")
	if err != nil {
		return fmt.Errorf("创建临时日志目录: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(logDir)
	}()

	// 示例内的本地 webhook 服务：把收到的批次大小交给主协程打印，避免输出交错。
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

	configText, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("读取 %s: %w", configPath, err)
	}

	// 把配置里的占位符替换成运行时的临时目录与本地服务地址。
	replaced := strings.NewReplacer(
		"__LOG_DIR__", logDir,
		"__WEBHOOK_URL__", server.URL,
	).Replace(string(configText))

	router, err := slogrouter.LoadFromReader(strings.NewReader(replaced))
	if err != nil {
		return fmt.Errorf("加载 YAML 配置: %w", err)
	}
	defer func() {
		_ = router.Close()
	}()

	logger := slog.New(router)

	fmt.Println("== 分发日志 ==")

	// 方式一：调用点属性。category 直接写在日志调用里，优先级最高。
	logger.Info("调用点属性注入分类", slog.String(slogrouter.CategoryKey, "db.mysql"), "pool", "primary")

	// 方式二：WithCategory 写入 context。必须使用 InfoContext 一类带 context 的方法，
	// Router 才能从 Handle 的 ctx 参数里读到分类。
	ctx := slogrouter.WithCategory(context.Background(), "db.mysql")
	logger.InfoContext(ctx, "context 注入分类", "pool", "replica")

	// 方式三：子 Logger 绑定。With 携带的预设属性随每条日志输出并参与分类解析。
	dbLogger := logger.With(slog.String(slogrouter.CategoryKey, "db.mysql"))
	dbLogger.Warn("子 Logger 绑定分类", "slow_query_ms", 1200)

	// 不提供分类时路由为默认分类 application，Router 会把 category 属性注入记录。
	logger.Info("默认分类", "component", "scheduler")

	// health. 前缀命中第一个独占 Target，被丢弃且不再分发给后面的 Target。
	logger.Warn("健康检查", slog.String(slogrouter.CategoryKey, "health.check"))

	// error 级别同时进入 console、syslog 与 webhook。
	dbLogger.Error("数据库连接失败", "err", "connection refused")

	// debug 级别只进入 file Target：console 的最低级别是 info。
	dbLogger.Debug("查询计划", "sql", "SELECT 1")

	// Close 会刷写 webhook 缓冲并关闭文件句柄；各 Target 的 Close 幂等。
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
