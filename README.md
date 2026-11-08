# ihproxy — 仿 Hypixel 的 L4–L5 Minecraft 代理

这是一个对 `ih-accel`（`iha` v3 / `hyp` v2）行为的净室重实现，并做了通用化：
可以代理**任意**“在握手包里校验域名、而不是校验 TCP 目标”的 Minecraft 服务器。

`ih-accel` 是闭源 Go 程序（strip + UPX）。我解包了两个 release，从 `.gopclntab`
恢复了 Go 符号表，并反汇编了代理路径。本仓库用纯标准库复现其行为，不写死任何服务器。

## 为什么普通反向代理不行

Minecraft Java 的握手包内部带有 `ServerAddress` 和 `ServerPort` 字段。一些大型网络
（最典型的是 Hypixel）在登录时会校验这个字段是否为自己的域名，因此 Nginx
`stream {}` 或按 SNI 转发的方案即使 TCP 连到了正确机器也会被拒绝。

ih-accel 白皮书称之为 HeaderMod，从二进制还原出来的做法是：

1. 接受客户端连接，在本地解析握手包；
2. 直接拨号后端（可选按 IP 直连，绕过 DNS/anycast）；
3. 用配置好的 `ServerAddress` / `ServerPort` 重放握手包；
4. 原样转发 Login Start 包，然后双向拼接两个 socket；
5. `status` / `ping` 在本地应答，从而自定义服务器列表里的 MOTD。

## 与原版二进制的对照

| 项目 | ih-accel v3 (`iha`) | 本代理 |
|---|---|---|
| 监听 | 写死 `tcp :25565` | `listen` |
| 后端 | 写死单个 IP `172.65.197.160:25565` | `backend` / `backend_ips` |
| 握手域名 | 写死 `mc.hypixel.net:25565`，nextState 2 | `handshake_host` + 后端端口 |
| 客户端地址/端口 | 解析后**丢弃** | 相同，可选保留 BungeeCord 后缀 |
| 状态查询 | 本地应答，不连后端 | 相同 |
| 状态版本 | 名称 `iH_Accel`、协议 `47`、在线 = 计数+5、上限 = 计数+6 | `version_name`、`protocol`、`fake_online`、`fake_max_extra` |
| 图标 | 内嵌 9701 字节 64×64 PNG | `favicon` 文件路径 |
| Ping | 本地回显 int64 负载 | 相同 |
| 登录 | Login Start 整包逐字节转发 | 相同 |
| 重复登录 | 用户名集合 + 521 字节中文公告踢出 | `duplicate_kick` + `kick_message` |
| Socket 调优 | SO_RCVBUF/SO_SNDBUF = 128 KiB、keepalive 500 ms、`TCP_NODELAY=false`（开启 Nagle） | `buffer_kb`、`keepalive`、`nodelay` |
| 拷贝缓冲 | 客户端→服务端 1 KiB，服务端→客户端 4 KiB | 相同 |
| IP 选择 | v3 固定 IP；v2 (`hyp`) 在 20 个 Cloudflare anycast IP 间轮询，每 2 s 探测，自适应超时：快样本 `(3t+rtt)/4`，慢样本 `(39t+rtt)/40` | `backend_ips`、`scan_interval`、`scan_timeout` |

白皮书还宣传了 ANaggle 合包、MCQoS、NeverSleep，但在实际发布的两个二进制里，
这些只体现为上面的 socket 参数与拷贝缓冲区，代码中并不存在自适应合包或按场景
调节 QoS 的逻辑。

## 使用

```bash
cd Projects/ihproxy
go build -o ihproxy .

# 代理一个 Hypixel 类网络（单后端）
./ihproxy -listen :25565 -backend mc.hypixel.net:25565 -host mc.hypixel.net

# 代理任意其他会校验握手域名的服务器
./ihproxy -listen :25565 -backend 203.0.113.10:25565 -host play.example.com

# 使用完整配置
cp config.example.json config.json
./ihproxy -config config.json
```

命令行参数（`-listen`、`-backend`、`-host`、`-motd`、`-debug`）会覆盖配置文件；
`-version` 打印版本信息。

### 使用 IP 池（EveryCast 式）

```json
{
  "backend": "mc.hypixel.net:25565",
  "handshake_host": "mc.hypixel.net",
  "backend_ips": ["172.65.196.232", "172.65.238.120", "172.65.211.101"],
  "scan_interval": "2s"
}
```

代理每个间隔探测一个 IP，把最近一次可连通的 IP 作为拨号目标，并按 `hyp` v2 的
公式自适应调整探测预算。`backend_ips` 留空则正常按 DNS 拨号 `backend`。

### BungeeCord / Forge 转发数据

客户端请求的地址字段可能包含 NUL 分隔的转发信息
（`host\0ip\0uuid\0properties`）。设置 `"preserve_suffix": true` 后，代理会保留
第一个 NUL 之后的全部内容，并在前面拼接配置的 `handshake_host`，这正是下游
BungeeCord 期望的格式。

## 配置项

| 键 | 默认值 | 含义 |
|---|---|---|
| `listen` | `:25565` | 本地监听地址 |
| `backend` | `mc.hypixel.net:25565` | 真实后端 `host:port` |
| `handshake_host` | 取 `backend` 的 host | 写入握手包的域名 |
| `preserve_suffix` | `false` | 保留客户端地址的 NUL 后缀 |
| `backend_ips` | `[]` | 可选 IP 池，拨号时优先于 DNS |
| `dial_timeout` | `5s` | 连接后端超时 |
| `scan_interval` | `2s` | IP 池探测间隔 |
| `scan_timeout` | `1s` | 初始探测预算（之后自适应） |
| `buffer_kb` | `128` | SO_RCVBUF / SO_SNDBUF |
| `keepalive` | `500ms` | TCP keepalive 周期 |
| `nodelay` | `false` | `false` 表示保持 Nagle 开启，与原版一致 |
| `motd` | — | 服务器列表文本，支持 `§` 颜色码和 `\n` 换行 |
| `version_name` | `ihproxy` | 列表中显示的版本名 |
| `protocol` | `47` | 状态应答中的协议号（与原版一样是伪装的） |
| `fake_online` | `5` | 在真实连接数上增加的在线人数 |
| `fake_max_extra` | `1` | 上限 = 在线人数 + 该值 |
| `favicon` | `""` | PNG 路径（64×64），以 data URI 形式下发 |
| `duplicate_kick` | `false` | 拒绝同名用户的第二次登录 |
| `kick_message` | — | 重复登录时的踢出原因 |
| `debug` | `false` | 输出详细的单连接日志 |
| `log_connections` | `false` | 记录每个被转发的用户名 |

## 测试

```bash
go test -race ./...
```

测试会启动一个模拟后端，覆盖：握手域名/端口重写、Login Start 原样转发、状态 JSON
（MOTD/版本/在线数）、ping 回显、BungeeCord 后缀保留、在线计数与重复登录踢出。
