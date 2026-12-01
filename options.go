package slogrouter

import "log/slog"

// Option 修改 Rule 的构造选项。
type Option func(*Rule)

// WithMinLevel 设置 Rule 允许通过的最低级别。
func WithMinLevel(lvl slog.Level) Option {
	return func(r *Rule) {
		r.MinLevel = lvl
	}
}

// WithCategories 设置 Rule 的包含模式列表。模式 `*` 匹配全部分类，以 `.` 结尾表示
// 前缀匹配，其余匹配精确分类及其子级。
func WithCategories(cats ...string) Option {
	copied := append([]string(nil), cats...)
	return func(r *Rule) {
		r.Categories = append([]string(nil), copied...)
	}
}

// WithExcept 设置 Rule 的排除模式列表，优先于包含模式。
func WithExcept(except ...string) Option {
	copied := append([]string(nil), except...)
	return func(r *Rule) {
		r.Except = append([]string(nil), copied...)
	}
}

// WithFinal 设置 Rule 是否独占：为 true 时命中后停止分发。
func WithFinal(final bool) Option {
	return func(r *Rule) {
		r.Final = final
	}
}

// buildRule 按默认值构造 Rule 并依次应用选项，nil 选项被忽略。
func buildRule(opts ...Option) Rule {
	rule := Rule{MinLevel: slog.LevelInfo}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		opt(&rule)
	}
	return rule
}
