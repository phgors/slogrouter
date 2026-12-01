package slogrouter

import (
	"context"
	"log/slog"
)

// DiscardTarget 是丢弃全部匹配日志的 Target，常配合 WithFinal 过滤噪音。
type DiscardTarget struct {
	Rule
}

// NewDiscardTarget 用给定选项构造 DiscardTarget。
func NewDiscardTarget(opts ...Option) *DiscardTarget {
	return &DiscardTarget{Rule: buildRule(opts...)}
}

// Handle 丢弃记录，恒返回 nil。
func (d *DiscardTarget) Handle(_ context.Context, _ slog.Record) error {
	return nil
}
