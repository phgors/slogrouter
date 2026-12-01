package slogrouter

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// bytesPerMiB 是兆字节换算字节数的倍数。
const bytesPerMiB int64 = 1024 * 1024

// Config 是 YAML 配置的根结构。
type Config struct {
	// Targets 是 Target 列表，顺序即分发顺序，至少需要一项。
	Targets []TargetConfig `yaml:"targets"`
}

// TargetConfig 是单个 Target 的 YAML 声明：通用路由字段、专属块与自定义参数。
//
// 专属块是否允许由 Type 决定：console 允许 console，file 要求 file，syslog 允许
// syslog，webhook 要求 webhook，discard 不允许任何专属块；自定义类型只允许 params。
type TargetConfig struct {
	// Type 是 Target 类型名，大小写不敏感，stdout 是 console 的别名。
	Type string `yaml:"type"`
	// Enabled 为 false 时跳过该 Target，缺省视为 true。
	Enabled *bool `yaml:"enabled"`
	// MinLevel 是允许通过的最低级别，支持 debug/info/warn/warning/error/err 与
	// slog 的带偏移写法，缺省 info。
	MinLevel string `yaml:"min_level"`
	// Categories 是包含模式列表，缺省匹配全部分类。
	Categories []string `yaml:"categories"`
	// Except 是排除模式列表，优先于包含模式。
	Except []string `yaml:"except"`
	// Final 为 true 时命中后停止向后分发。
	Final bool `yaml:"final"`

	// Console 是 console 类型（含 stdout 别名）的专属块。
	Console *ConsoleYAMLConfig `yaml:"console"`
	// File 是 file 类型的专属块，必填。
	File *FileYAMLConfig `yaml:"file"`
	// Syslog 是 syslog 类型的专属块，可省略，省略时全部使用默认值。
	Syslog *SyslogYAMLConfig `yaml:"syslog"`
	// Webhook 是 webhook 类型的专属块，必填。
	Webhook *WebhookYAMLConfig `yaml:"webhook"`
	// Params 是自定义类型的参数节点，交由注册的工厂自行解析。
	Params yaml.Node `yaml:"params"`
}

// ConsoleYAMLConfig 是 console 类型的专属配置。
type ConsoleYAMLConfig struct {
	// Stream 是输出流，取 stdout 或 stderr，缺省 stdout。
	Stream string `yaml:"stream"`
	// JSON 为 true 时输出 JSON 格式，否则输出文本格式。
	JSON bool `yaml:"json"`
}

// FileYAMLConfig 是 file 类型的专属配置。
type FileYAMLConfig struct {
	// Dir 是日志目录，构造时不存在会被创建。
	Dir string `yaml:"dir"`
	// Prefix 是当前文件名前缀，不得包含路径分隔符。
	Prefix string `yaml:"prefix"`
	// Daily 为 true 时按天命名当前文件并在跨天时轮转。
	Daily bool `yaml:"daily"`
	// MaxSizeMB 是单个当前文件的大小上限（MiB），缺省 100。
	MaxSizeMB int64 `yaml:"max_size_mb"`
	// MaxBackups 是归档最多保留数量，0 表示不限。
	MaxBackups int `yaml:"max_backups"`
	// MaxAge 是归档最多保留天数，0 表示不限。
	MaxAge int `yaml:"max_age"`
	// Compress 为 true 时把归档 gzip 压缩为 `.gz`。
	Compress bool `yaml:"compress"`
	// JSON 为 true 时使用 JSON 格式，否则使用文本格式。
	JSON bool `yaml:"json"`
}

// SyslogYAMLConfig 是 syslog 类型的专属配置，字段缺省时使用 Target 的默认值。
type SyslogYAMLConfig struct {
	// Network 是网络类型，取 udp、udp4、udp6、tcp、tcp4、tcp6、unix、unixgram、
	// unixpacket 之一，缺省 udp。
	Network string `yaml:"network"`
	// Address 是 syslog 服务地址，缺省 127.0.0.1:514。
	Address string `yaml:"address"`
	// Facility 是设施名，缺省 local0，kern 保留给内核、不可选。
	Facility string `yaml:"facility"`
	// Tag 是报文中的应用名，缺省取进程名。
	Tag string `yaml:"tag"`
	// Hostname 是报文中的主机名，缺省取本机主机名。
	Hostname string `yaml:"hostname"`
}

// WebhookYAMLConfig 是 webhook 类型的专属配置。
//
// Timeout 与 FlushInterval 是时间间隔，必须带单位（如 5s、500ms），不带单位的纯数字
// 无法解析。
type WebhookYAMLConfig struct {
	// URL 是接收批次的 HTTP 地址，必须以 http:// 或 https:// 开头。
	URL string `yaml:"url"`
	// Headers 是附加请求头，可覆盖默认的 Content-Type。
	Headers map[string]string `yaml:"headers"`
	// Timeout 是单次请求超时，缺省 5s。
	Timeout time.Duration `yaml:"timeout"`
	// BatchSize 是每批的最大条目数，0 表示使用默认值 50。
	BatchSize int `yaml:"batch_size"`
	// FlushInterval 是定时刷写周期，缺省 1s。
	FlushInterval time.Duration `yaml:"flush_interval"`
}

// TargetFactory 是自定义 Target 类型的构建函数。
//
// 工厂从 tc.Params 解析己方参数，并把 ruleOpts 依次应用到自建 Rule 上；
// params 缺失时 tc.Params 是零值 yaml.Node，Decode 得到零值结构体。
type TargetFactory func(tc TargetConfig, ruleOpts []Option) (Target, error)

// builtinTargetTypes 是内置 Target 类型名集合，注册工厂不能覆盖它们。
var builtinTargetTypes = map[string]struct{}{
	"discard": {},
	"console": {},
	"stdout":  {},
	"file":    {},
	"syslog":  {},
	"webhook": {},
}

// facilityNames 是 YAML 设施名到设施的映射，不含保留给内核的 kern。
var facilityNames = map[string]SyslogFacility{
	"user":     FacilityUser,
	"mail":     FacilityMail,
	"daemon":   FacilityDaemon,
	"auth":     FacilityAuth,
	"syslog":   FacilitySyslog,
	"lpr":      FacilityLPR,
	"news":     FacilityNews,
	"uucp":     FacilityUUCP,
	"cron":     FacilityCron,
	"authpriv": FacilityAuthPriv,
	"ftp":      FacilityFTP,
	"local0":   FacilityLocal0,
	"local1":   FacilityLocal1,
	"local2":   FacilityLocal2,
	"local3":   FacilityLocal3,
	"local4":   FacilityLocal4,
	"local5":   FacilityLocal5,
	"local6":   FacilityLocal6,
	"local7":   FacilityLocal7,
}

// 自定义 Target 工厂注册表，由 customFactoriesMu 保护。
var (
	customFactoriesMu sync.RWMutex
	customFactories   = make(map[string]TargetFactory)
)

// RegisterTargetFactory 注册自定义 Target 类型的工厂。
//
// 类型名去空白并转小写后作为注册键；空名、nil 工厂与内置类型名（discard、console、
// stdout、file、syslog、webhook）的注册会被忽略，内置类型不会被工厂覆盖。
func RegisterTargetFactory(typ string, fn TargetFactory) {
	name := normalizeTargetType(typ)
	if name == "" || fn == nil || isBuiltinTargetType(name) {
		return
	}

	customFactoriesMu.Lock()
	defer customFactoriesMu.Unlock()
	customFactories[name] = fn
}

// LoadFromFile 读取 YAML 配置文件并构建 Router。打开文件失败时返回错误，其余错误与
// LoadFromReader 相同。
func LoadFromFile(path string) (*RouterHandler, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open log config %q: %w", path, err)
	}
	defer func() {
		_ = file.Close()
	}()

	return LoadFromReader(file)
}

// LoadFromReader 解码 YAML 配置并构建 Router。
//
// 解码器拒绝未知字段；输入为空时返回 log config is empty；解码失败时返回带
// decode yaml log config 前缀的错误；Target 构建失败时关闭已构建的 Target 并返回
// 首个错误。
func LoadFromReader(r io.Reader) (*RouterHandler, error) {
	decoder := yaml.NewDecoder(r)
	decoder.KnownFields(true)

	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("log config is empty")
		}
		return nil, fmt.Errorf("decode yaml log config: %w", err)
	}

	return BuildRouter(cfg)
}

// BuildRouter 按配置构建 Router，Target 顺序即配置中的声明顺序。
//
// targets 缺失或为空列表时报错；单个 Target 构建失败时返回
// targets[下标] (type=类型): 原因 形式的错误，并关闭此前已构建且实现 Closer 的 Target。
// enabled 为 false 的 Target 会被跳过，但配置本身仍会校验。
func BuildRouter(cfg Config) (*RouterHandler, error) {
	if len(cfg.Targets) == 0 {
		return nil, errors.New("targets: at least one target is required")
	}

	targets := make([]Target, 0, len(cfg.Targets))
	for i, tc := range cfg.Targets {
		target, err := buildTarget(tc)
		if err != nil {
			closeTargets(targets)
			return nil, fmt.Errorf("targets[%d] (type=%q): %w", i, normalizeTargetType(tc.Type), err)
		}
		if target != nil {
			targets = append(targets, target)
		}
	}
	return New(targets...), nil
}

// buildTarget 校验单个 Target 配置并构造 Target；enabled 为 false 时返回 nil Target。
func buildTarget(tc TargetConfig) (Target, error) {
	typ := normalizeTargetType(tc.Type)
	if typ == "" {
		return nil, errors.New("type is required")
	}

	level, err := parseLevel(tc.MinLevel)
	if err != nil {
		return nil, fmt.Errorf("invalid min_level %q: %w", tc.MinLevel, err)
	}

	for _, section := range presentSections(tc) {
		if section.set && !sectionAllowed(typ, section.name) {
			return nil, fmt.Errorf("unexpected %q section for type %q", section.name, typ)
		}
	}

	if err := validateTargetSection(typ, tc); err != nil {
		return nil, err
	}

	factory := lookupTargetFactory(typ)
	if !isBuiltinTargetType(typ) && factory == nil {
		return nil, fmt.Errorf("unsupported target type %q", typ)
	}
	if tc.Enabled != nil && !*tc.Enabled {
		return nil, nil
	}

	ruleOpts := targetRuleOptions(level, tc)
	switch typ {
	case "discard":
		return NewDiscardTarget(ruleOpts...), nil
	case "console", "stdout":
		return newConsoleTarget(tc.Console, ruleOpts)
	case "file":
		return newFileTargetFromConfig(tc.File, ruleOpts)
	case "syslog":
		return newSyslogTargetFromConfig(tc.Syslog, ruleOpts)
	case "webhook":
		return newWebhookTargetFromConfig(tc.Webhook, ruleOpts)
	}

	return factory(tc, ruleOpts)
}

// validateTargetSection 校验内置类型的专属块取值，使禁用目标也会被完整校验。
func validateTargetSection(typ string, tc TargetConfig) error {
	switch typ {
	case "console", "stdout":
		_, err := consoleWriter(consoleStream(tc.Console))
		return err
	case "file":
		return validateFileSection(tc.File)
	case "syslog":
		_, err := parseFacility(syslogFacility(tc.Syslog))
		return err
	case "webhook":
		_, err := webhookSettings(tc.Webhook)
		return err
	default:
		return nil
	}
}

// newConsoleTarget 按 console 专属块构造写入标准输出或标准错误的 Target。
func newConsoleTarget(cfg *ConsoleYAMLConfig, opts []Option) (Target, error) {
	writer, err := consoleWriter(consoleStream(cfg))
	if err != nil {
		return nil, err
	}
	return NewWriterTarget(writer, cfg != nil && cfg.JSON, opts...), nil
}

// consoleStream 返回 console 专属块配置的输出流名，块缺失时返回空串。
func consoleStream(cfg *ConsoleYAMLConfig) string {
	if cfg == nil {
		return ""
	}
	return cfg.Stream
}

// consoleWriter 把输出流名解析为写入端：空串与 stdout 取标准输出，stderr 取标准错误。
func consoleWriter(stream string) (io.Writer, error) {
	switch stream {
	case "", "stdout":
		return os.Stdout, nil
	case "stderr":
		return os.Stderr, nil
	default:
		return nil, fmt.Errorf("console.stream must be stdout or stderr, got %q", stream)
	}
}

// validateFileSection 校验 file 专属块：块缺失或目录、前缀为空时报错，前缀不得包含
// 路径分隔符。
func validateFileSection(cfg *FileYAMLConfig) error {
	if cfg == nil || cfg.Dir == "" || cfg.Prefix == "" {
		return errors.New("file.dir and file.prefix are required")
	}
	if containsPathSeparator(cfg.Prefix) {
		return errors.New("file.prefix must not contain path separators")
	}
	return nil
}

// newFileTargetFromConfig 按 file 专属块构造 FileTarget。
func newFileTargetFromConfig(cfg *FileYAMLConfig, opts []Option) (Target, error) {
	if err := validateFileSection(cfg); err != nil {
		return nil, err
	}

	return NewFileTarget(FileConfig{
		Dir:        cfg.Dir,
		Prefix:     cfg.Prefix,
		Daily:      cfg.Daily,
		MaxBytes:   cfg.MaxSizeMB * bytesPerMiB,
		MaxBackups: cfg.MaxBackups,
		MaxAge:     cfg.MaxAge,
		Compress:   cfg.Compress,
		JSON:       cfg.JSON,
	}, opts...)
}

// syslogFacility 返回 syslog 专属块配置的设施名，块缺失时返回空串。
func syslogFacility(cfg *SyslogYAMLConfig) string {
	if cfg == nil {
		return ""
	}
	return cfg.Facility
}

// parseFacility 把设施名解析为设施：空串取 local0，kern 保留给内核因而拒绝。
//
// 设施名按标准全表精确匹配，不接受大小写变体，避免配置漂移到未定义取值。
func parseFacility(name string) (SyslogFacility, error) {
	if name == "" {
		return FacilityLocal0, nil
	}
	if name == "kern" {
		return 0, fmt.Errorf("invalid syslog facility %q: kern is reserved for the kernel", name)
	}
	if facility, ok := facilityNames[name]; ok {
		return facility, nil
	}
	return 0, fmt.Errorf("invalid syslog facility %q", name)
}

// newSyslogTargetFromConfig 按 syslog 专属块构造 SyslogTarget。
func newSyslogTargetFromConfig(cfg *SyslogYAMLConfig, opts []Option) (Target, error) {
	facility, err := parseFacility(syslogFacility(cfg))
	if err != nil {
		return nil, err
	}

	var network, address, tag, hostname string
	if cfg != nil {
		network, address, tag, hostname = cfg.Network, cfg.Address, cfg.Tag, cfg.Hostname
	}
	return NewSyslogTarget(SyslogConfig{
		Network:  network,
		Address:  address,
		Facility: facility,
		Tag:      tag,
		Hostname: hostname,
	}, opts...)
}

// webhookSettings 校验 webhook 专属块并转换为 WebhookConfig：块缺失或 url 为空时报错，
// url 必须以 http:// 或 https:// 开头，timeout 非正数时取 5s。
func webhookSettings(cfg *WebhookYAMLConfig) (WebhookConfig, error) {
	if cfg == nil || cfg.URL == "" {
		return WebhookConfig{}, errors.New("webhook.url is required")
	}
	if !strings.HasPrefix(cfg.URL, "http://") && !strings.HasPrefix(cfg.URL, "https://") {
		return WebhookConfig{}, errors.New("webhook.url must start with http:// or https://")
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultWebhookTimeout
	}
	return WebhookConfig{URL: cfg.URL, Headers: cfg.Headers, Timeout: timeout}, nil
}

// newWebhookTargetFromConfig 按 webhook 专属块构造 WebhookTarget，正数 batch_size 与
// flush_interval 转为汇聚选项。
func newWebhookTargetFromConfig(cfg *WebhookYAMLConfig, opts []Option) (Target, error) {
	webhook, err := webhookSettings(cfg)
	if err != nil {
		return nil, err
	}

	sinkOpts := make([]any, 0, len(opts)+2)
	for _, opt := range opts {
		sinkOpts = append(sinkOpts, opt)
	}
	if cfg.BatchSize > 0 {
		sinkOpts = append(sinkOpts, WithBatchSize(cfg.BatchSize))
	}
	if cfg.FlushInterval > 0 {
		sinkOpts = append(sinkOpts, WithFlushInterval(cfg.FlushInterval))
	}
	return NewWebhookTarget(webhook, sinkOpts...), nil
}

// targetRuleOptions 把通用路由字段转换为 Rule 选项，空模式列表不附加选项。
func targetRuleOptions(level slog.Level, tc TargetConfig) []Option {
	opts := []Option{WithMinLevel(level), WithFinal(tc.Final)}
	if len(tc.Categories) > 0 {
		opts = append(opts, WithCategories(tc.Categories...))
	}
	if len(tc.Except) > 0 {
		opts = append(opts, WithExcept(tc.Except...))
	}
	return opts
}

// parseLevel 解析 min_level：空串取 info；debug/info/warn/warning/error/err 大小写不敏感；
// 其余写法交给 slog.Level.UnmarshalText，支持 DEBUG+2 这类偏移。
func parseLevel(value string) (slog.Level, error) {
	trimmed := strings.TrimSpace(value)
	switch strings.ToLower(trimmed) {
	case "":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error", "err":
		return slog.LevelError, nil
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(trimmed)); err != nil {
		return 0, err
	}
	return level, nil
}

// configSection 是 Target 配置中一个可选的专属块及其是否出现。
type configSection struct {
	name string
	set  bool
}

// presentSections 按固定顺序返回各专属块（含 params）的出现情况，保证校验错误信息稳定。
func presentSections(tc TargetConfig) []configSection {
	return []configSection{
		{name: "console", set: tc.Console != nil},
		{name: "file", set: tc.File != nil},
		{name: "syslog", set: tc.Syslog != nil},
		{name: "webhook", set: tc.Webhook != nil},
		{name: "params", set: hasParamsNode(tc.Params)},
	}
}

// hasParamsNode 报告 params 是否给出了实际内容；`params:` 后无值的空节点视为未提供。
func hasParamsNode(node yaml.Node) bool {
	return !node.IsZero() && node.Tag != "!!null"
}

// sectionAllowed 报告专属块是否属于给定类型：内置类型只允许各自的专属块，自定义类型
// 只允许 params。
func sectionAllowed(typ, section string) bool {
	if section == "params" {
		return !isBuiltinTargetType(typ)
	}
	switch typ {
	case "console", "stdout":
		return section == "console"
	case "file":
		return section == "file"
	case "syslog":
		return section == "syslog"
	case "webhook":
		return section == "webhook"
	default:
		return false
	}
}

// normalizeTargetType 把类型名去空白并转小写，作为类型比较与工厂注册的键。
func normalizeTargetType(typ string) string {
	return strings.ToLower(strings.TrimSpace(typ))
}

// isBuiltinTargetType 报告类型名是否为内置类型。
func isBuiltinTargetType(typ string) bool {
	_, ok := builtinTargetTypes[typ]
	return ok
}

// lookupTargetFactory 返回已注册的自定义 Target 工厂，未注册时返回 nil。
func lookupTargetFactory(typ string) TargetFactory {
	customFactoriesMu.RLock()
	defer customFactoriesMu.RUnlock()
	return customFactories[typ]
}

// closeTargets 关闭已构建且实现 Closer 的 Target，用于构建失败时的回滚。
func closeTargets(targets []Target) {
	for _, target := range targets {
		if closer, ok := target.(Closer); ok {
			_ = closer.Close()
		}
	}
}
