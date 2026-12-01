package slogrouter_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"

	"github.com/phgors/slogrouter"
)

// ExampleLoadFromReader 演示从 YAML 文本构建 Router。
func ExampleLoadFromReader() {
	doc := `
targets:
  - type: discard
    min_level: debug
    categories: ["health."]
    final: true
  - type: console
    console:
      json: true
`

	router, err := slogrouter.LoadFromReader(strings.NewReader(doc))
	if err != nil {
		panic(err)
	}
	defer func() {
		_ = router.Close()
	}()

	fmt.Println("router ready")
	// Output:
	// router ready
}

// ExampleNew 演示用代码直接组装 Router 并分发日志。
func ExampleNew() {
	var out bytes.Buffer
	handler := slog.NewTextHandler(&out, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			// 去掉时间字段，使示例输出稳定。
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})

	router := slogrouter.New(
		// health.* 日志命中这个独占 Target 后被丢弃，不再到达后面的控制台 Target。
		slogrouter.NewDiscardTarget(
			slogrouter.WithCategories("health."),
			slogrouter.WithFinal(true),
		),
		slogrouter.NewHandlerTarget(handler, slogrouter.WithMinLevel(slog.LevelInfo)),
	)
	logger := slog.New(router)

	logger.Info("服务启动", "port", 8080)
	logger.Debug("调试日志被最低级别过滤")
	logger.With(slog.String("category", "health.check")).Warn("健康检查命中独占 Target，不输出")

	fmt.Print(out.String())
	// Output:
	// level=INFO msg=服务启动 port=8080 category=application
}
