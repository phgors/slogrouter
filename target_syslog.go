package slogrouter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// syslogDialTimeout 是默认拨号超时。
const syslogDialTimeout = 3 * time.Second

// syslogDefaultNetwork 是未指定网络类型时使用的网络。
const syslogDefaultNetwork = "udp"

// syslogDefaultAddress 是未指定地址时使用的地址。
const syslogDefaultAddress = "127.0.0.1:514"

// syslogDefaultHostname 是主机名不可用时的兜底值。
const syslogDefaultHostname = "localhost"

// syslogDefaultTag 是应用名不可用时的兜底值。
const syslogDefaultTag = "go-app"

// syslogHexDigits 是转义控制字符时使用的十六进制数字表。
const syslogHexDigits = "0123456789abcdef"

// syslogHostname 返回本机主机名，测试可替换。
var syslogHostname = os.Hostname

// syslogExecutable 返回当前进程的可执行文件路径，测试可替换。
var syslogExecutable = func() string {
	if len(os.Args) == 0 {
		return ""
	}
	return os.Args[0]
}

// syslogMessageEscaper 把消息体内的换行与回车替换为字面转义，保证 TCP 分帧正确。
var syslogMessageEscaper = strings.NewReplacer("\n", `\n`, "\r", `\r`)

// SyslogFacility 是 syslog 消息的来源类别，参与计算 PRI。
type SyslogFacility int

// RFC 5424 标准设施取值。
const (
	// FacilityKern 是内核设施，零值，保留给内核使用。
	FacilityKern SyslogFacility = 0
	// FacilityUser 是用户级设施。
	FacilityUser SyslogFacility = 1
	// FacilityMail 是邮件系统设施。
	FacilityMail SyslogFacility = 2
	// FacilityDaemon 是系统守护进程设施。
	FacilityDaemon SyslogFacility = 3
	// FacilityAuth 是认证与授权设施。
	FacilityAuth SyslogFacility = 4
	// FacilitySyslog 是 syslog 内部设施。
	FacilitySyslog SyslogFacility = 5
	// FacilityLPR 是行式打印机设施。
	FacilityLPR SyslogFacility = 6
	// FacilityNews 是新闻系统设施。
	FacilityNews SyslogFacility = 7
	// FacilityUUCP 是 UUCP 设施。
	FacilityUUCP SyslogFacility = 8
	// FacilityCron 是时钟守护进程设施。
	FacilityCron SyslogFacility = 9
	// FacilityAuthPriv 是私有认证设施。
	FacilityAuthPriv SyslogFacility = 10
	// FacilityFTP 是 FTP 守护进程设施。
	FacilityFTP SyslogFacility = 11
	// FacilityLocal0 是本地用途设施 0，也是未指定设施时的默认值。
	FacilityLocal0 SyslogFacility = 16
	// FacilityLocal1 是本地用途设施 1。
	FacilityLocal1 SyslogFacility = 17
	// FacilityLocal2 是本地用途设施 2。
	FacilityLocal2 SyslogFacility = 18
	// FacilityLocal3 是本地用途设施 3。
	FacilityLocal3 SyslogFacility = 19
	// FacilityLocal4 是本地用途设施 4。
	FacilityLocal4 SyslogFacility = 20
	// FacilityLocal5 是本地用途设施 5。
	FacilityLocal5 SyslogFacility = 21
	// FacilityLocal6 是本地用途设施 6。
	FacilityLocal6 SyslogFacility = 22
	// FacilityLocal7 是本地用途设施 7。
	FacilityLocal7 SyslogFacility = 23
)

// SyslogConfig 是 SyslogTarget 的配置。
type SyslogConfig struct {
	// Network 是网络类型，取 udp、udp4、udp6、tcp、tcp4、tcp6、unix、unixgram、
	// unixpacket 之一；空值取 udp。
	Network string
	// Address 是 syslog 服务地址，空值取 127.0.0.1:514。
	Address string
	// Facility 是设施，零值取 FacilityLocal0。
	Facility SyslogFacility
	// Tag 是报文中的应用名，空值取可执行文件名。
	Tag string
	// Hostname 是报文中的主机名，空值取本机主机名。
	Hostname string
}

// SyslogTarget 是把日志以 RFC 5424 风格报文发送到 syslog 服务的 Target。
//
// 构造时不做任何网络 I/O；首次写入时才连接，写失败时关闭连接、重连一次并重发。
// 它是非 handler 型 Target，派生 handler 原样复用同一实例，连接状态在全部派生
// handler 间共享，由内部互斥锁保护。
type SyslogTarget struct {
	Rule

	cfg      SyslogConfig
	hostname string
	tag      string
	dial     func(network, addr string) (net.Conn, error)

	mu     sync.Mutex
	conn   net.Conn
	closed bool
}

// NewSyslogTarget 校验配置并构造 SyslogTarget。构造只做参数校验，不建立连接。
func NewSyslogTarget(cfg SyslogConfig, opts ...Option) (*SyslogTarget, error) {
	network := strings.ToLower(strings.TrimSpace(cfg.Network))
	if network == "" {
		network = syslogDefaultNetwork
	}
	if !supportedSyslogNetwork(network) {
		return nil, fmt.Errorf("syslog: unsupported network %q", network)
	}

	address := cfg.Address
	if address == "" {
		address = syslogDefaultAddress
	}

	facility := cfg.Facility
	if facility == FacilityKern {
		facility = FacilityLocal0
	}

	return &SyslogTarget{
		Rule: buildRule(opts...),
		cfg: SyslogConfig{
			Network:  network,
			Address:  address,
			Facility: facility,
			Tag:      cfg.Tag,
			Hostname: cfg.Hostname,
		},
		hostname: resolveSyslogHostname(cfg.Hostname),
		tag:      resolveSyslogTag(cfg.Tag),
		dial: func(network, addr string) (net.Conn, error) {
			return net.DialTimeout(network, addr, syslogDialTimeout)
		},
	}, nil
}

// Handle 把记录编码为 RFC 5424 风格报文并写入连接，必要时建立或重建连接。
func (s *SyslogTarget) Handle(_ context.Context, r slog.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return os.ErrClosed
	}

	payload := s.encode(r)
	if s.conn == nil {
		if err := s.redial(); err != nil {
			return fmt.Errorf("syslog dial: %w", err)
		}
	}

	if _, err := s.conn.Write(payload); err != nil {
		_ = s.conn.Close()
		s.conn = nil
		if derr := s.redial(); derr != nil {
			return errors.Join(err, derr)
		}
		_, werr := s.conn.Write(payload)
		return werr
	}
	return nil
}

// Close 关闭连接并禁止后续写入，幂等。
func (s *SyslogTarget) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true
	if s.conn == nil {
		return nil
	}

	err := s.conn.Close()
	s.conn = nil
	if err != nil {
		return fmt.Errorf("syslog: close connection: %w", err)
	}
	return nil
}

// redial 按配置建立新连接并保存。调用方必须持有 mu。
func (s *SyslogTarget) redial() error {
	conn, err := s.dial(s.cfg.Network, s.cfg.Address)
	if err != nil {
		return err
	}
	s.conn = conn
	return nil
}

// encode 把记录编码为完整报文，不含连接状态，便于直接断言。
//
// 报文格式为 `<PRI>1 TIMESTAMP HOSTNAME APP-NAME PROCID MSGID - MSG\n`；有属性时在
// 消息后追加 ` | key="value"`，属性按扁平化后的记录顺序排列。
func (s *SyslogTarget) encode(r slog.Record) []byte {
	stamp := r.Time
	if stamp.IsZero() {
		stamp = time.Now()
	}

	category := lastCategoryValue(r)
	if category == "" {
		category = DefaultCategory
	}

	var b strings.Builder
	b.WriteByte('<')
	b.WriteString(strconv.Itoa(syslogPRI(s.cfg.Facility, r.Level)))
	b.WriteString(">1 ")
	b.WriteString(stamp.UTC().Format(time.RFC3339Nano))
	b.WriteByte(' ')
	b.WriteString(sanitizeToken(s.hostname))
	b.WriteByte(' ')
	b.WriteString(sanitizeToken(s.tag))
	b.WriteByte(' ')
	b.WriteString(strconv.Itoa(os.Getpid()))
	b.WriteByte(' ')
	b.WriteString(sanitizeToken(category))
	b.WriteString(" - ")
	b.WriteString(syslogMessageEscaper.Replace(r.Message))

	if attrs := syslogAttrs(r); len(attrs) != 0 {
		b.WriteString(" | ")
		b.WriteString(strings.Join(attrs, " "))
	}
	b.WriteByte('\n')
	return []byte(b.String())
}

// syslogAttrs 按扁平化规则展开记录属性，返回 `key="value"` 形式的有序片段。
func syslogAttrs(r slog.Record) []string {
	var flat slog.Record
	r.Attrs(func(a slog.Attr) bool {
		appendFlat(&flat, nil, a)
		return true
	})

	var attrs []string
	flat.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, sanitizeKey(a.Key)+"="+quoteValue(a.Value.String()))
		return true
	})
	return attrs
}

// syslogPRI 计算 PRI：设施数值乘 8 加严重级别。
func syslogPRI(facility SyslogFacility, level slog.Level) int {
	return int(facility)*8 + syslogSeverity(level)
}

// syslogSeverity 把日志级别映射为 syslog 严重级别：error 为 3、warn 为 4、info 为 6，
// 其余为 7。
func syslogSeverity(level slog.Level) int {
	switch {
	case level >= slog.LevelError:
		return 3
	case level >= slog.LevelWarn:
		return 4
	case level >= slog.LevelInfo:
		return 6
	default:
		return 7
	}
}

// sanitizeToken 把码点 <= 32 或 >= 127 的字符替换为 `_`，用于报文头字段。
func sanitizeToken(v string) string {
	var b strings.Builder
	b.Grow(len(v))
	for _, r := range v {
		if r <= 32 || r >= 127 {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// sanitizeKey 把空白、`=` 与 `"` 替换为 `_`，其余字符（含 UTF-8）保留。
func sanitizeKey(k string) string {
	var b strings.Builder
	b.Grow(len(k))
	for _, r := range k {
		if unicode.IsSpace(r) || r == '=' || r == '"' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// quoteValue 用双引号包裹属性值并转义反斜杠、双引号、换行、回车、制表与其他控制字符；
// 可打印的 UTF-8 字符原样保留。
func quoteValue(v string) string {
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte('"')
	for _, r := range v {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
				b.WriteString(`\u00`)
				b.WriteByte(syslogHexDigits[(r>>4)&0xf])
				b.WriteByte(syslogHexDigits[r&0xf])
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// supportedSyslogNetwork 报告网络类型是否为 syslog 支持的取值。
func supportedSyslogNetwork(network string) bool {
	switch network {
	case "udp", "udp4", "udp6", "tcp", "tcp4", "tcp6", "unix", "unixgram", "unixpacket":
		return true
	default:
		return false
	}
}

// resolveSyslogHostname 返回配置的主机名，未提供时取本机主机名，仍为空时取兜底值。
func resolveSyslogHostname(configured string) string {
	if configured != "" {
		return configured
	}
	if hostname, err := syslogHostname(); err == nil && hostname != "" {
		return hostname
	}
	return syslogDefaultHostname
}

// resolveSyslogTag 返回配置的应用名，未提供时取可执行文件名，仍为空时取兜底值。
func resolveSyslogTag(configured string) string {
	if configured != "" {
		return configured
	}
	if executable := syslogExecutable(); executable != "" {
		if tag := filepath.Base(executable); tag != "" {
			return tag
		}
	}
	return syslogDefaultTag
}
