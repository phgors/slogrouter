# syslog Target

syslog Target 把日志编码成 RFC 5424 风格报文，发送到本机或远程 syslog 服务（UDP、TCP、
Unix socket）。

## 配置

YAML：

```yaml
targets:
  - type: syslog
    min_level: info
    categories: ["*"]
    syslog:
      network: udp
      address: "127.0.0.1:514"
      facility: local0
      tag: my-service
      hostname: host-1
```

`syslog:` 块可以整体省略，此时全部取默认值：

```yaml
targets:
  - type: syslog
```

代码：

```go
target, err := slogrouter.NewSyslogTarget(slogrouter.SyslogConfig{
	Network:  "tcp",
	Address:  "logs.internal:514",
	Facility: slogrouter.FacilityLocal0,
	Tag:      "my-service",
})
if err != nil {
	panic(err)
}
defer target.Close()
```

| 字段（YAML） | 字段（代码） | 默认值 | 说明 |
| --- | --- | --- | --- |
| `network` | `Network` | `udp` | 去空白转小写后比较；必须属于 `udp`、`udp4`、`udp6`、`tcp`、`tcp4`、`tcp6`、`unix`、`unixgram`、`unixpacket` |
| `address` | `Address` | `127.0.0.1:514` | 服务地址；unix 网络下为套接字路径 |
| `facility` | `Facility` | `local0` | 设施；代码里零值（`FacilityKern`）也按 `local0` 处理 |
| `tag` | `Tag` | 可执行文件名 | 报文中的应用名 |
| `hostname` | `Hostname` | 本机主机名 | 报文中的主机名 |

默认值的兜底链：

- `Network` 为空 -> `udp`；其余不在支持列表 -> 错误
  `syslog: unsupported network %q`。
- `Address` 为空 -> `127.0.0.1:514`。
- `Facility` 为零值 `FacilityKern` -> `FacilityLocal0`。这是因为零值同时也是"未设置"，
  不能与显式要求 kern 区分。
- `Hostname` 为空 -> 取 `os.Hostname()`，仍为空 -> `localhost`。
- `Tag` 为空 -> 取 `filepath.Base(os.Args[0])`，仍为空 -> `go-app`。

## 懒连接

**构造时不做任何网络 I/O。** `NewSyslogTarget` 只做参数校验，错误只来自非法参数。首个
需要发送的日志到来时才拨号，拨号超时 3 秒。

这条策略的直接效果：syslog 服务没启动时，应用仍能正常加载配置并启动；故障被推迟到第一次
真正要写 syslog 的时刻，以 `Handle` 返回错误的形式出现。

```mermaid
stateDiagram-v2
    [*] --> Disconnected: 构造（不做 I/O）
    Disconnected --> Connected: Handle -> dial 成功
    Disconnected --> Disconnected: dial 失败 -> 返回错误
    Connected --> Connected: Write 成功
    Connected --> Connected: Write 失败 -> 关闭连接 -> 重新 dial -> 重发一次
    Connected --> Closed: Close()
    Disconnected --> Closed: Close()
    Closed --> Closed: Handle -> os.ErrClosed
```

### 写失败后的重连

连接写失败时（对端重启、连接被回收等），Target 关闭旧连接、重建一次连接并**重发一次**
同一条报文：

- 重连失败：返回 `errors.Join(写错误, 拨号错误)`，两个原因都能透过 `errors.Is` /
  `errors.As` 查到。
- 重连成功但重发仍失败：返回重发的错误。

只重试一次，没有退避循环。若 syslog 目标属于必须送达的审计链路，需要自行在应用层或
收集端补齐。

## 报文格式

```text
<PRI>1 <TIMESTAMP> <HOSTNAME> <APP-NAME> <PROCID> <MSGID> - <MSG>\n
```

| 字段 | 取值 |
| --- | --- |
| PRI | `int(Facility)*8 + severity` |
| TIMESTAMP | 记录时间（为零值时取当前时间）的 UTC 时间，格式 `RFC3339Nano` |
| HOSTNAME | `hostname` 经 `sanitizeToken` 处理 |
| APP-NAME | `tag` 经 `sanitizeToken` 处理 |
| PROCID | 当前进程 PID |
| MSGID | 分类经 `sanitizeToken` 处理；记录里没有分类时取 `application` |
| MSG | 日志消息；有属性时追加 ` | key="value"` |

`sanitizeToken` 把码点 `<= 32` 或 `>= 127` 的字符替换为 `_`，因此空格、控制字符与非 ASCII
字符在头部字段里都会变成下划线。

尾部固定的 `\n` 用于 **TCP 的非透明分帧**：每条报文以换行结束，接收端可按行切分。

### 属性部分

有属性时在消息后追加 ` | `，然后是按记录顺序排列的 `key="value"` 片段，用单个空格连接：

```text
<134>1 2026-12-01T10:00:00Z host-1 app-1 4242 db.mysql - hello | user="alice" category="db.mysql"\n
```

规则：

- 属性键经 `sanitizeKey`：空白、`=`、`"` 替换为 `_`，其余字符（含中文）保留。
- 属性值经 `quoteValue`：双引号包裹，转义 `\`、`"`、换行、回车、制表与其他控制字符
  （`\u00XX`）；**可打印的 UTF-8 字符原样保留**，中文不会变成 `\uXXXX`。
- 消息体内的换行与回车替换为字面 `\n`、`\r`，保证一条日志始终只占一行。
- 分组属性（调用点或预设属性里的 `slog.Group`）按扁平键展开，如 `g.a="1"`。
- syslog 是非 handler 型 Target，收到的记录已经折叠过预设属性，记录中总是带 `category`。

### 严重级别映射

| 日志级别 | severity | 名称 |
| --- | --- | --- |
| `>= ERROR` | 3 | err |
| `>= WARN` | 4 | warning |
| `>= INFO` | 6 | info |
| 其他（含 DEBUG 及自定义低级别） | 7 | debug |

未映射到 0（emerg）、1（alert）、2（crit）、5（notice）。PRI 于是落在
`facility*8 + {3,4,6,7}` 上。

## 设施

代码里 `SyslogFacility` 覆盖 RFC 5424 的标准设施：

| 设施名 | 常量 | 数值 |
| --- | --- | --- |
| `kern` | `FacilityKern` | 0（保留给内核，不可选） |
| `user` | `FacilityUser` | 1 |
| `mail` | `FacilityMail` | 2 |
| `daemon` | `FacilityDaemon` | 3 |
| `auth` | `FacilityAuth` | 4 |
| `syslog` | `FacilitySyslog` | 5 |
| `lpr` | `FacilityLPR` | 6 |
| `news` | `FacilityNews` | 7 |
| `uucp` | `FacilityUUCP` | 8 |
| `cron` | `FacilityCron` | 9 |
| `authpriv` | `FacilityAuthPriv` | 10 |
| `ftp` | `FacilityFTP` | 11 |
| `local0` – `local7` | `FacilityLocal0` – `FacilityLocal7` | 16 – 23 |

YAML 层的 `facility` 按标准全表**精确匹配、区分大小写**，未知名字报
`invalid syslog facility %q`。`kern` 被显式拒绝：零值表示"未设置"、会被替换成 `local0`，
所以不能让用户以为选了内核设施。代码里想要显式设置 `FacilityKern` 同样会被替换成
`FacilityLocal0`。

## 并发行与关闭

`SyslogTarget` 是非 handler 型 Target：派生 handler 原样复用同一实例，连接状态由内部
互斥锁保护，多个 goroutine 并发写安全。

`Close()` 关闭连接并禁止后续写入，幂等。关闭后的 `Handle` 返回 `os.ErrClosed`。

## 排障清单

| 现象 | 可能原因 |
| --- | --- |
| 首次写日志报 `syslog dial: ...` | 服务未启动、地址或网络类型不符、防火墙拦截 |
| 间歇性 `errors.Join` 含拨号错误 | 对端重启导致连接失效且重连失败 |
| 接收端把一条日志拆成多条 | 使用 UDP 时按报文边界收；TCP 时按 `\n` 分帧 |
| 头部字段出现 `_` | 字段含空格、控制字符或非 ASCII 字符，被 `sanitizeToken` 替换 |
| 中文属性值正常但头部显示 `_` | 预期行为：头部只允许 ASCII 可打印字符 |

## 相关页面

- 字段与校验总表：[配置参考](../configuration.md)
- 折叠记录与传播语义：[路由与分发](../routing.md)
- 并发与关闭：[生产注意事项](../production.md)
