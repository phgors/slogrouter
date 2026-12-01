package slogrouter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// 本文件覆盖 SyslogTarget 的构造默认值与校验、RFC 5424 风格报文编码（PRI、设施全表、
// 严重级别映射、字段清洗、属性转义、分组扁平化）、懒连接与写失败重连，以及本地 UDP
// 投递。涉及连接的断言通过注入假连接完成，不依赖真实网络。

// fixedSyslogConfig 返回主机名、标签与设施固定的配置，便于断言完整报文。
func fixedSyslogConfig() SyslogConfig {
	return SyslogConfig{
		Network:  "udp",
		Address:  "127.0.0.1:514",
		Facility: FacilityLocal3,
		Hostname: "host-1",
		Tag:      "app-1",
	}
}

// mustNewSyslogTarget 构造 SyslogTarget，失败即终止测试。
func mustNewSyslogTarget(t *testing.T, cfg SyslogConfig) *SyslogTarget {
	t.Helper()

	target, err := NewSyslogTarget(cfg)
	if err != nil {
		t.Fatalf("NewSyslogTarget() 错误 = %v", err)
	}
	return target
}

// newFakeSyslogTarget 构造 SyslogTarget 并注入一个假连接。
func newFakeSyslogTarget(t *testing.T, cfg SyslogConfig) (*SyslogTarget, *fakeSyslogConn) {
	t.Helper()

	target := mustNewSyslogTarget(t, cfg)
	conn := &fakeSyslogConn{}
	target.dial = func(string, string) (net.Conn, error) {
		return conn, nil
	}
	return target, conn
}

// handleAndCapture 发送一条记录并返回假连接收到的报文。
func handleAndCapture(t *testing.T, target *SyslogTarget, conn *fakeSyslogConn, r slog.Record) string {
	t.Helper()

	if err := target.Handle(context.Background(), r); err != nil {
		t.Fatalf("Handle() 错误 = %v", err)
	}
	writes := conn.snapshot()
	if len(writes) != 1 {
		t.Fatalf("写入次数 = %d, 期望 1", len(writes))
	}
	return string(writes[0])
}

// syslogTestRecord 构造固定时间戳的记录，避免断言依赖真实时间。
func syslogTestRecord(level slog.Level, msg string, attrs ...slog.Attr) slog.Record {
	r := slog.NewRecord(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), level, msg, 0)
	r.AddAttrs(attrs...)
	return r
}

// fakeSyslogConn 是 net.Conn 的测试替身：记录写入内容、可注入写失败并统计关闭次数。
type fakeSyslogConn struct {
	mu         sync.Mutex
	writes     [][]byte
	writeErr   error
	closeErr   error
	closeCount int
}

func (c *fakeSyslogConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.writeErr != nil {
		return 0, c.writeErr
	}
	c.writes = append(c.writes, append([]byte(nil), p...))
	return len(p), nil
}

func (c *fakeSyslogConn) Read([]byte) (int, error) { return 0, io.EOF }

func (c *fakeSyslogConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closeCount++
	return c.closeErr
}

func (c *fakeSyslogConn) LocalAddr() net.Addr              { return fakeSyslogAddr{} }
func (c *fakeSyslogConn) RemoteAddr() net.Addr             { return fakeSyslogAddr{} }
func (c *fakeSyslogConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeSyslogConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeSyslogConn) SetWriteDeadline(time.Time) error { return nil }

// snapshot 返回已写入报文的拷贝。
func (c *fakeSyslogConn) snapshot() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([][]byte(nil), c.writes...)
}

// closes 返回 Close 被调用的次数。
func (c *fakeSyslogConn) closes() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.closeCount
}

// fakeSyslogAddr 是 net.Addr 的测试替身。
type fakeSyslogAddr struct{}

func (fakeSyslogAddr) Network() string { return "fake" }
func (fakeSyslogAddr) String() string  { return "fake" }

// fakeDialResult 是一次假拨号的结果。
type fakeDialResult struct {
	conn net.Conn
	err  error
}

// fakeDial 按顺序返回预置的拨号结果，并记录调用参数。
type fakeDial struct {
	results   []fakeDialResult
	calls     int
	networks  []string
	addresses []string
}

func (d *fakeDial) dial(network, addr string) (net.Conn, error) {
	d.calls++
	d.networks = append(d.networks, network)
	d.addresses = append(d.addresses, addr)

	index := d.calls - 1
	if index >= len(d.results) {
		return nil, errors.New("fake dial: 预置结果不足")
	}
	return d.results[index].conn, d.results[index].err
}

// TestNewSyslogTargetDefaults 覆盖构造默认值：udp、默认地址、local0、主机名、标签与
// 默认拨号函数，且构造时不做任何网络 I/O。
func TestNewSyslogTargetDefaults(t *testing.T) {
	target := mustNewSyslogTarget(t, SyslogConfig{})

	if target.cfg.Network != "udp" {
		t.Errorf("Network = %q, 期望 %q", target.cfg.Network, "udp")
	}
	if target.cfg.Address != "127.0.0.1:514" {
		t.Errorf("Address = %q, 期望 %q", target.cfg.Address, "127.0.0.1:514")
	}
	if target.cfg.Facility != FacilityLocal0 {
		t.Errorf("Facility = %d, 期望 FacilityLocal0", target.cfg.Facility)
	}

	wantHostname, err := os.Hostname()
	if err != nil {
		wantHostname = ""
	}
	if wantHostname == "" {
		wantHostname = "localhost"
	}
	if target.hostname != wantHostname {
		t.Errorf("hostname = %q, 期望 %q", target.hostname, wantHostname)
	}

	wantTag := filepath.Base(os.Args[0])
	if wantTag == "" {
		wantTag = "go-app"
	}
	if target.tag != wantTag {
		t.Errorf("tag = %q, 期望 %q", target.tag, wantTag)
	}

	if target.dial == nil {
		t.Fatal("默认 dial 为 nil")
	}
	if target.conn != nil {
		t.Fatal("构造时不应建立连接")
	}
	if target.closed {
		t.Fatal("构造后不应处于关闭状态")
	}
}

// TestNewSyslogTargetNetwork 覆盖网络类型去空白转小写、全部合法取值与非法取值报错。
func TestNewSyslogTargetNetwork(t *testing.T) {
	valid := []struct{ in, want string }{
		{"", "udp"},
		{" UDP ", "udp"},
		{"Udp4", "udp4"},
		{"tcp", "tcp"},
		{"TCP6", "tcp6"},
		{"unix", "unix"},
		{"unixgram", "unixgram"},
		{"unixpacket", "unixpacket"},
	}
	for _, tc := range valid {
		t.Run("有效 "+tc.in, func(t *testing.T) {
			target := mustNewSyslogTarget(t, SyslogConfig{Network: tc.in})
			if target.cfg.Network != tc.want {
				t.Errorf("Network = %q, 期望 %q", target.cfg.Network, tc.want)
			}
		})
	}

	for _, network := range []string{"sctp", "http", "icmp"} {
		t.Run("无效 "+network, func(t *testing.T) {
			target, err := NewSyslogTarget(SyslogConfig{Network: network})
			wantErr := fmt.Sprintf("syslog: unsupported network %q", network)
			if err == nil || err.Error() != wantErr {
				t.Fatalf("NewSyslogTarget() 错误 = %v, 期望 %q", err, wantErr)
			}
			if target != nil {
				t.Fatal("构造失败时返回了非 nil Target")
			}
		})
	}
}

// TestNewSyslogTargetLazyConnection 覆盖懒连接：地址不可达也能构造成功。
func TestNewSyslogTargetLazyConnection(t *testing.T) {
	target, err := NewSyslogTarget(SyslogConfig{
		Network:  "tcp",
		Address:  "127.0.0.1:1",
		Hostname: "host-1",
		Tag:      "app-1",
	})
	if err != nil {
		t.Fatalf("地址不可达时构造应成功，实际错误 = %v", err)
	}
	if target.conn != nil {
		t.Fatal("构造时不应建立连接")
	}
}

// TestNewSyslogTargetIdentityFallback 覆盖主机名与应用名的默认来源及其为空时的兜底。
func TestNewSyslogTargetIdentityFallback(t *testing.T) {
	originalHostname, originalExecutable := syslogHostname, syslogExecutable
	t.Cleanup(func() {
		syslogHostname = originalHostname
		syslogExecutable = originalExecutable
	})

	syslogHostname = func() (string, error) { return "", errors.New("主机名不可用") }
	syslogExecutable = func() string { return "" }

	target := mustNewSyslogTarget(t, SyslogConfig{})
	if target.hostname != "localhost" {
		t.Errorf("hostname = %q, 期望 %q", target.hostname, "localhost")
	}
	if target.tag != "go-app" {
		t.Errorf("tag = %q, 期望 %q", target.tag, "go-app")
	}

	syslogHostname = func() (string, error) { return "system-host", nil }
	target = mustNewSyslogTarget(t, SyslogConfig{Hostname: "given-host", Tag: "given-tag"})
	if target.hostname != "given-host" {
		t.Errorf("显式 Hostname 被覆盖为 %q", target.hostname)
	}
	if target.tag != "given-tag" {
		t.Errorf("显式 Tag 被覆盖为 %q", target.tag)
	}
}

// TestSyslogDialUsesNormalizedConfig 覆盖首次写入时按规范化后的网络与地址拨号。
func TestSyslogDialUsesNormalizedConfig(t *testing.T) {
	target := mustNewSyslogTarget(t, SyslogConfig{Network: " UDP ", Hostname: "host-1", Tag: "app-1"})
	dialer := &fakeDial{results: []fakeDialResult{{conn: &fakeSyslogConn{}}}}
	target.dial = dialer.dial

	if err := target.Handle(context.Background(), syslogTestRecord(slog.LevelInfo, "msg")); err != nil {
		t.Fatalf("Handle() 错误 = %v", err)
	}
	if dialer.calls != 1 {
		t.Fatalf("拨号次数 = %d, 期望 1", dialer.calls)
	}
	if dialer.networks[0] != "udp" {
		t.Errorf("拨号 network = %q, 期望 %q", dialer.networks[0], "udp")
	}
	if dialer.addresses[0] != "127.0.0.1:514" {
		t.Errorf("拨号 address = %q, 期望 %q", dialer.addresses[0], "127.0.0.1:514")
	}
}

// TestSyslogSeverityMapping 覆盖严重级别四档映射及其边界。
func TestSyslogSeverityMapping(t *testing.T) {
	cases := []struct {
		name     string
		level    slog.Level
		severity int
	}{
		{"低于 debug", slog.LevelDebug - 4, 7},
		{"debug", slog.LevelDebug, 7},
		{"info", slog.LevelInfo, 6},
		{"warn", slog.LevelWarn, 4},
		{"error", slog.LevelError, 3},
		{"高于 error", slog.LevelError + 8, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, conn := newFakeSyslogTarget(t, fixedSyslogConfig())
			payload := handleAndCapture(t, target, conn, syslogTestRecord(tc.level, "msg"))

			// fixedSyslogConfig 的设施为 local3（19）。
			wantPRI := 19*8 + tc.severity
			if want := fmt.Sprintf("<%d>1 ", wantPRI); !strings.HasPrefix(payload, want) {
				t.Errorf("报文 %q 未以 %q 开头", payload, want)
			}
		})
	}
}

// TestSyslogFacilityPRI 覆盖设施全表的数值与 PRI 计算。
func TestSyslogFacilityPRI(t *testing.T) {
	cases := []struct {
		name     string
		facility SyslogFacility
		value    int
	}{
		{"kern", FacilityKern, 0},
		{"user", FacilityUser, 1},
		{"mail", FacilityMail, 2},
		{"daemon", FacilityDaemon, 3},
		{"auth", FacilityAuth, 4},
		{"syslog", FacilitySyslog, 5},
		{"lpr", FacilityLPR, 6},
		{"news", FacilityNews, 7},
		{"uucp", FacilityUUCP, 8},
		{"cron", FacilityCron, 9},
		{"authpriv", FacilityAuthPriv, 10},
		{"ftp", FacilityFTP, 11},
		{"local0", FacilityLocal0, 16},
		{"local1", FacilityLocal1, 17},
		{"local2", FacilityLocal2, 18},
		{"local3", FacilityLocal3, 19},
		{"local4", FacilityLocal4, 20},
		{"local5", FacilityLocal5, 21},
		{"local6", FacilityLocal6, 22},
		{"local7", FacilityLocal7, 23},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := int(tc.facility); got != tc.value {
				t.Fatalf("设施数值 = %d, 期望 %d", got, tc.value)
			}
			if got, want := syslogPRI(tc.facility, slog.LevelError), tc.value*8+3; got != want {
				t.Errorf("PRI = %d, 期望 %d", got, want)
			}
		})
	}
}

// TestSyslogMessageFormat 用正则断言一条完整报文：PRI、版本、时间戳、主机名、应用名、
// 进程号、分类、消息与属性。
func TestSyslogMessageFormat(t *testing.T) {
	target, conn := newFakeSyslogTarget(t, fixedSyslogConfig())
	r := syslogTestRecord(slog.LevelInfo, "hello",
		slog.String("user", "alice"),
		slog.String(CategoryKey, "db.mysql"),
	)
	payload := handleAndCapture(t, target, conn, r)

	pattern := fmt.Sprintf(
		`^<158>1 2026-12-01T10:00:00Z host-1 app-1 %d db\.mysql - hello \| user="alice" category="db\.mysql"\n$`,
		os.Getpid(),
	)
	if !regexp.MustCompile(pattern).MatchString(payload) {
		t.Fatalf("报文 %q 不匹配 %q", payload, pattern)
	}
}

// TestSyslogTimestampZeroUsesNow 覆盖记录时间为零值时使用当前时间。
func TestSyslogTimestampZeroUsesNow(t *testing.T) {
	target, conn := newFakeSyslogTarget(t, fixedSyslogConfig())
	payload := handleAndCapture(t, target, conn, slog.NewRecord(time.Time{}, slog.LevelInfo, "now", 0))

	fields := strings.Fields(payload)
	if len(fields) < 2 {
		t.Fatalf("报文 %q 字段不足", payload)
	}
	stamp, err := time.Parse(time.RFC3339Nano, fields[1])
	if err != nil {
		t.Fatalf("时间戳 %q 无法解析: %v", fields[1], err)
	}
	if delta := time.Since(stamp); delta < -time.Minute || delta > time.Minute {
		t.Errorf("时间戳 %v 与当前时间相差 %v，期望在一分钟内", stamp, delta)
	}
}

// TestSanitizeToken 覆盖报文头字段的字符清洗。
func TestSanitizeToken(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"空串", "", ""},
		{"普通", "app-1", "app-1"},
		{"空格", "a b", "a_b"},
		{"制表", "a\tb", "a_b"},
		{"中文", "中文", "__"},
		{"可打印边界", "a~b", "a~b"},
		{"删除字符", "a\x7fb", "a_b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeToken(tc.in); got != tc.want {
				t.Errorf("sanitizeToken(%q) = %q, 期望 %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestSanitizeKey 覆盖属性键中空白、等号与双引号的清洗。
func TestSanitizeKey(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"普通", "key", "key"},
		{"空格", "a b", "a_b"},
		{"等号", "a=b", "a_b"},
		{"双引号", `a"b`, "a_b"},
		{"制表", "a\tb", "a_b"},
		{"中文", "中文", "中文"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeKey(tc.in); got != tc.want {
				t.Errorf("sanitizeKey(%q) = %q, 期望 %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestQuoteValue 覆盖属性值引号转义，并确认可打印的 UTF-8 字符不被转义。
func TestQuoteValue(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"普通", "plain", `"plain"`},
		{"反斜杠", `a\b`, `"a\\b"`},
		{"双引号", `a"b`, `"a\"b"`},
		{"换行", "a\nb", `"a\nb"`},
		{"回车", "a\rb", `"a\rb"`},
		{"制表", "a\tb", `"a\tb"`},
		{"控制字符", "a\x01b", `"a\u0001b"`},
		{"删除字符", "a\x7fb", `"a\u007fb"`},
		{"C1 控制字符", "a\u0085b", `"a\u0085b"`},
		{"中文", "中文值", `"中文值"`},
		{"emoji", "🙂", `"🙂"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := quoteValue(tc.in); got != tc.want {
				t.Errorf("quoteValue(%q) = %q, 期望 %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestSyslogMessageEscapesNewlines 覆盖消息体内换行与回车的字面转义，保证 TCP 分帧正确。
func TestSyslogMessageEscapesNewlines(t *testing.T) {
	target, conn := newFakeSyslogTarget(t, fixedSyslogConfig())
	payload := handleAndCapture(t, target, conn, syslogTestRecord(slog.LevelInfo, "第一行\n第二行\r第三行"))

	want := "- 第一行\\n第二行\\r第三行\n"
	if !strings.HasSuffix(payload, want) {
		t.Errorf("报文 %q 未以 %q 结尾", payload, want)
	}
	if got := strings.Count(payload, "\n"); got != 1 {
		t.Errorf("报文实际换行数 = %d, 期望 1", got)
	}
}

// TestSyslogSanitizesHeaderTokens 覆盖主机名、标签与分类在报文头中的清洗。
func TestSyslogSanitizesHeaderTokens(t *testing.T) {
	target, conn := newFakeSyslogTarget(t, SyslogConfig{
		Network:  "udp",
		Hostname: "my host",
		Tag:      "app\t1",
	})
	payload := handleAndCapture(t, target, conn, syslogTestRecord(slog.LevelInfo, "msg", slog.String(CategoryKey, "db mysql")))

	// 默认设施 local0（16）加 info 严重级别 6 得到 PRI 134。
	wantPrefix := "<134>1 2026-12-01T10:00:00Z my_host app_1 "
	if !strings.HasPrefix(payload, wantPrefix) {
		t.Errorf("报文 %q 未以 %q 开头", payload, wantPrefix)
	}
	if !strings.Contains(payload, " db_mysql - msg") {
		t.Errorf("报文 %q 未包含清洗后的分类", payload)
	}
}

// TestSyslogSanitizesAttrKeys 覆盖属性键清洗后的渲染结果。
func TestSyslogSanitizesAttrKeys(t *testing.T) {
	target, conn := newFakeSyslogTarget(t, fixedSyslogConfig())
	payload := handleAndCapture(t, target, conn, syslogTestRecord(slog.LevelInfo, "msg", slog.String(`a b=c"d`, "v")))

	if !strings.Contains(payload, `a_b_c_d="v"`) {
		t.Errorf("报文 %q 未包含清洗后的属性键", payload)
	}
}

// TestSyslogPreservesUTF8AttrValues 覆盖中文属性值在报文中保持原始 UTF-8。
func TestSyslogPreservesUTF8AttrValues(t *testing.T) {
	target, conn := newFakeSyslogTarget(t, fixedSyslogConfig())
	payload := handleAndCapture(t, target, conn, syslogTestRecord(slog.LevelInfo, "启动", slog.String("note", "中文值")))

	if !strings.Contains(payload, `note="中文值"`) {
		t.Errorf("报文 %q 未保留中文属性值", payload)
	}
	if !strings.Contains(payload, "- 启动") {
		t.Errorf("报文 %q 未保留中文消息", payload)
	}
	if strings.Contains(payload, `\u`) {
		t.Errorf("报文 %q 不应包含 Unicode 转义", payload)
	}
}

// TestSyslogFlattensGroupAttrs 覆盖调用点传入的分组属性按扁平键展开。
func TestSyslogFlattensGroupAttrs(t *testing.T) {
	target, conn := newFakeSyslogTarget(t, fixedSyslogConfig())
	r := syslogTestRecord(slog.LevelInfo, "msg",
		slog.String(CategoryKey, "app.db"),
		slog.Group("g", slog.String("a", "1"), slog.Group("h", slog.Int("b", 2))),
	)
	payload := handleAndCapture(t, target, conn, r)

	if !strings.Contains(payload, `category="app.db" g.a="1" g.h.b="2"`) {
		t.Errorf("报文 %q 未按扁平键展开分组属性", payload)
	}
}

// TestSyslogReceivesFoldedRecord 覆盖经 Router 分发时收到折叠了预设属性与分类的记录。
func TestSyslogReceivesFoldedRecord(t *testing.T) {
	target, conn := newFakeSyslogTarget(t, fixedSyslogConfig())
	logger := slog.New(New(target))

	logger.With(
		slog.String(CategoryKey, "db.mysql"),
		slog.Group("g", slog.String("a", "1")),
	).Info("hi")

	writes := conn.snapshot()
	if len(writes) != 1 {
		t.Fatalf("写入次数 = %d, 期望 1", len(writes))
	}
	payload := string(writes[0])
	want := " db.mysql - hi | category=\"db.mysql\" g.a=\"1\"\n"
	if !strings.Contains(payload, want) {
		t.Errorf("报文 %q 未包含折叠记录 %q", payload, want)
	}
}

// TestSyslogWriteFailureReconnectsAndResends 覆盖写失败后关闭连接、重连并重发一次。
func TestSyslogWriteFailureReconnectsAndResends(t *testing.T) {
	writeErr := errors.New("写入失败")
	first := &fakeSyslogConn{writeErr: writeErr}
	second := &fakeSyslogConn{}
	dialer := &fakeDial{results: []fakeDialResult{{conn: first}, {conn: second}}}

	target := mustNewSyslogTarget(t, fixedSyslogConfig())
	target.dial = dialer.dial

	r := syslogTestRecord(slog.LevelInfo, "重发")
	if err := target.Handle(context.Background(), r); err != nil {
		t.Fatalf("Handle() 错误 = %v", err)
	}
	if dialer.calls != 2 {
		t.Fatalf("拨号次数 = %d, 期望 2", dialer.calls)
	}
	if first.closes() != 1 {
		t.Errorf("失败连接关闭次数 = %d, 期望 1", first.closes())
	}
	if len(first.snapshot()) != 0 {
		t.Errorf("失败连接收到 %d 次成功写入, 期望 0", len(first.snapshot()))
	}
	writes := second.snapshot()
	if len(writes) != 1 {
		t.Fatalf("重连后写入次数 = %d, 期望 1", len(writes))
	}
	if got, want := string(writes[0]), string(target.encode(r)); got != want {
		t.Errorf("重发报文 = %q, 期望 %q", got, want)
	}
}

// TestSyslogRedialFailureJoinsErrors 覆盖重连失败时用 errors.Join 同时保留写错误与拨号错误。
func TestSyslogRedialFailureJoinsErrors(t *testing.T) {
	writeErr := errors.New("写入失败")
	dialErr := errors.New("重连失败")
	first := &fakeSyslogConn{writeErr: writeErr}
	dialer := &fakeDial{results: []fakeDialResult{{conn: first}, {err: dialErr}}}

	target := mustNewSyslogTarget(t, fixedSyslogConfig())
	target.dial = dialer.dial

	err := target.Handle(context.Background(), syslogTestRecord(slog.LevelInfo, "msg"))
	if err == nil {
		t.Fatal("Handle() 错误 = nil, 期望重连失败")
	}
	if !errors.Is(err, writeErr) {
		t.Errorf("错误 %v 未包含写错误", err)
	}
	if !errors.Is(err, dialErr) {
		t.Errorf("错误 %v 未包含拨号错误", err)
	}
	if first.closes() != 1 {
		t.Errorf("失败连接关闭次数 = %d, 期望 1", first.closes())
	}
	if dialer.calls != 2 {
		t.Errorf("拨号次数 = %d, 期望 2", dialer.calls)
	}
}

// TestSyslogInitialDialFailure 覆盖首次写入拨号失败时的错误包装。
func TestSyslogInitialDialFailure(t *testing.T) {
	dialErr := errors.New("拨号失败")
	dialer := &fakeDial{results: []fakeDialResult{{err: dialErr}}}

	target := mustNewSyslogTarget(t, fixedSyslogConfig())
	target.dial = dialer.dial

	err := target.Handle(context.Background(), syslogTestRecord(slog.LevelInfo, "msg"))
	if !errors.Is(err, dialErr) {
		t.Fatalf("Handle() 错误 = %v, 期望包含拨号错误", err)
	}
	if !strings.HasPrefix(err.Error(), "syslog dial: ") {
		t.Errorf("错误 %q 未以 syslog dial: 开头", err)
	}
	if target.conn != nil {
		t.Error("拨号失败后不应保留连接")
	}
}

// TestSyslogClose 覆盖关闭连接、幂等与关闭后写入返回 os.ErrClosed。
func TestSyslogClose(t *testing.T) {
	conn := &fakeSyslogConn{}
	dialer := &fakeDial{results: []fakeDialResult{{conn: conn}}}
	target := mustNewSyslogTarget(t, fixedSyslogConfig())
	target.dial = dialer.dial

	if err := target.Handle(context.Background(), syslogTestRecord(slog.LevelInfo, "msg")); err != nil {
		t.Fatalf("Handle() 错误 = %v", err)
	}
	if err := target.Close(); err != nil {
		t.Fatalf("Close() 错误 = %v", err)
	}
	if conn.closes() != 1 {
		t.Errorf("连接关闭次数 = %d, 期望 1", conn.closes())
	}
	if err := target.Close(); err != nil {
		t.Fatalf("第二次 Close() 错误 = %v", err)
	}
	if conn.closes() != 1 {
		t.Errorf("重复关闭后连接关闭次数 = %d, 期望 1", conn.closes())
	}

	err := target.Handle(context.Background(), syslogTestRecord(slog.LevelInfo, "msg"))
	if !errors.Is(err, os.ErrClosed) {
		t.Errorf("关闭后 Handle() 错误 = %v, 期望 os.ErrClosed", err)
	}
	if dialer.calls != 1 {
		t.Errorf("关闭后拨号次数 = %d, 期望 1", dialer.calls)
	}
}

// TestSyslogCloseWithoutConnection 覆盖未连接时的关闭与关闭后不再拨号。
func TestSyslogCloseWithoutConnection(t *testing.T) {
	dialer := &fakeDial{}
	target := mustNewSyslogTarget(t, fixedSyslogConfig())
	target.dial = dialer.dial

	if err := target.Close(); err != nil {
		t.Fatalf("Close() 错误 = %v", err)
	}
	if err := target.Close(); err != nil {
		t.Fatalf("第二次 Close() 错误 = %v", err)
	}
	if err := target.Handle(context.Background(), syslogTestRecord(slog.LevelInfo, "msg")); !errors.Is(err, os.ErrClosed) {
		t.Errorf("关闭后 Handle() 错误 = %v, 期望 os.ErrClosed", err)
	}
	if dialer.calls != 0 {
		t.Errorf("关闭后拨号次数 = %d, 期望 0", dialer.calls)
	}
}

// TestSyslogUDPLocalDelivery 是本地 UDP 集成用例：监听 127.0.0.1 的随机端口并断言收到
// 完整报文。读取设置截止时间，避免偶发阻塞。
func TestSyslogUDPLocalDelivery(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听 UDP 失败: %v", err)
	}
	defer func() {
		_ = pc.Close()
	}()

	target := mustNewSyslogTarget(t, SyslogConfig{
		Network:  "udp",
		Address:  pc.LocalAddr().String(),
		Facility: FacilityUser,
		Hostname: "host-1",
		Tag:      "app-1",
	})
	defer func() {
		_ = target.Close()
	}()

	r := syslogTestRecord(slog.LevelWarn, "udp 集成", slog.String("k", "v"))
	if err := target.Handle(context.Background(), r); err != nil {
		t.Fatalf("Handle() 错误 = %v", err)
	}

	if err := pc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("设置读截止时间失败: %v", err)
	}
	buf := make([]byte, 4096)
	n, _, err := pc.ReadFrom(buf)
	if err != nil {
		t.Fatalf("读取 UDP 报文失败: %v", err)
	}
	if got, want := string(buf[:n]), string(target.encode(r)); got != want {
		t.Errorf("收到报文 = %q, 期望 %q", got, want)
	}
}
