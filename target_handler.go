package slogrouter

import (
	"context"
	"log/slog"
)

// HandlerTarget 把任意 slog.Handler 包装成 Target，使预设属性与分组以底层 handler 的
// 原生 WithAttrs / WithGroup 回放。
type HandlerTarget struct {
	Rule

	handler slog.Handler
}

// NewHandlerTarget 用给定选项包装 handler 构造 HandlerTarget。
func NewHandlerTarget(h slog.Handler, opts ...Option) *HandlerTarget {
	return &HandlerTarget{Rule: buildRule(opts...), handler: h}
}

// Handle 把记录透传给被包装的 handler；handler 为 nil 时返回 nil。
func (ht *HandlerTarget) Handle(ctx context.Context, r slog.Record) error {
	if ht.handler == nil {
		return nil
	}
	return ht.handler.Handle(ctx, r)
}

// getHandler 返回被包装的 handler。
func (ht *HandlerTarget) getHandler() slog.Handler {
	return ht.handler
}

// withHandler 返回替换了 handler 的副本，Rule 随之复制。
func (ht *HandlerTarget) withHandler(h slog.Handler) Target {
	derived := *ht
	derived.handler = h
	return &derived
}
