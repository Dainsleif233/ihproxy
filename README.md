# ihproxy

ihproxy 是 [ih-accel](https://github.com/huzpsb/ih-accel) 的 Go 语言开源实现，为 Minecraft Java Edition 提供握手主机名改写、本地服务器列表状态响应和登录连接 TCP 透传。它适用于需要让后端按握手主机名路由的部署。

## 工作方式

- 代理在本地读取并解析客户端握手。状态查询和 Ping 由本地应答，不会转发到后端。
- 登录连接按配置拨号后端，并重建握手：保留客户端协议号，写入配置的 `handshake_host` 与后端端口，然后转发客户端的 Login Start 包。随后等待并转发后端首次响应数据（单次 `Read` 最多读取 32 KiB），不解析该响应，并清除设置阶段的 deadline。
- Login Start 之后，代理不解密或解释游戏协议内容；双方连接之间以不透明字节流双向透传。连接建立后没有常规游戏流量的空闲超时。
- 本地状态应答中的 online 是当前已进入透传阶段的连接数，再加上 `fake_online`；它不是 Mojang 认证结果，也不是游戏服务器的在线人数查询。
- Login Start 中的用户名仅用于校验和可选日志，仅允许字母、数字和下划线，长度为 1–16。实际认证、同名登录处理和游戏会话均由后端负责。

协议解析有明确上限：普通握手主机名最多 255 个字符；握手包体最多 32,783 字节（包含可信转发后缀）；Login Start 包体最多 1,024 字节；状态请求或 Ping 包体最多 9 字节，均不含外层长度前缀。状态应答 JSON 的总长度上限为 32,767 字节，配置会在启动时校验。超出限制或格式不合法的连接会被关闭。

## 构建与运行

需要 Go 1.22 或更高版本。TOML 配置由 [go-toml/v2](https://github.com/pelletier/go-toml) v2.4.3 解析。

```sh
go build -o ihproxy ./cmd/ihproxy
cp configs/example.toml config.toml
./ihproxy -config config.toml
```

程序不会自动搜索或读取配置文件；需要通过 `-config` 显式指定路径。配置文件和图标的相对路径均以进程当前工作目录为基准。启动前可运行 `./ihproxy -config config.toml -check-config` 检查配置和图标；该命令不会监听端口或探测后端，也不验证 DNS、端口占用或后端可达性。

也可以用命令行覆盖常用项：

```sh
./ihproxy -listen :25565 -backend play.example.net:25565 -host play.example.net
```

可用参数：

| 参数 | 作用 |
|---|---|
| `-config` | 读取指定 TOML 文件；不指定时使用内建默认值 |
| `-listen` | 覆盖监听地址 |
| `-backend` | 覆盖后端 `host:port` |
| `-host` | 覆盖写入后端握手的主机名 |
| `-motd` | 覆盖服务器列表 MOTD |
| `-debug` | 启用调试日志 |
| `-version` | 打印版本信息并退出 |
| `-check-config` | 校验指定配置后退出，不启动监听 |

配置文件提供完整选项；命令行只覆盖上表所列字段。布尔型 `-debug` 仅能从默认的 false 打开。

## 配置

从 [configs/example.toml](configs/example.toml) 复制并编辑。配置为平铺的 snake_case TOML；旧 JSON 配置不再支持。未知键会导致读取失败，避免拼错配置时静默使用默认值。`duplicate_kick` 与 `kick_message` 不再是代理配置项：身份认证与同名登录行为交由后端处理。

```toml
listen = ":25565"
backend = "mc.hypixel.net:25565"
handshake_host = "mc.hypixel.net"
preserve_suffix = false
trusted_proxies = []
backend_ips = []

dial_timeout = "5s"
handshake_timeout = "5s"
status_timeout = "5s"
login_timeout = "10s"
drain_timeout = "5s"
scan_interval = "2s"
scan_timeout = "1s"

buffer_kb = 128
keepalive = "500ms"
nodelay = false

motd = "§aihproxy\n§7Hypixel-like header-rewriting proxy"
version_name = "ihproxy"
protocol = 47
fake_online = 5
fake_max_extra = 1
favicon = ""

debug = false
log_connections = false
```

### 连接与转发

| 键 | 默认值 | 说明 |
|---|---:|---|
| `listen` | `":25565"` | TCP 监听地址。 |
| `backend` | `mc.hypixel.net:25565` | 后端 `host:port`；端口必须非零。未设置 `handshake_host` 时，握手主机名取这里的 host。 |
| `handshake_host` | 后端 host | 登录握手写入的主机名。最多 255 个字符、1,020 个 UTF-8 字节，且不能含 NUL。 |
| `preserve_suffix` | `false` | 是否把客户端握手主机名第一个 NUL 及其后的转发后缀接到 `handshake_host` 后。 |
| `trusted_proxies` | `[]` | 允许提交 NUL 转发后缀的 TCP 对端 IP/CIDR。启用 `preserve_suffix` 时必须非空；仅按直连 TCP 对端地址匹配。 |
| `backend_ips` | `[]` | 可选后端 IP 字面量池；非空时拨号到池中最近一次探测成功的地址，并沿用 `backend` 的端口。留空则拨号 `backend`。 |

NUL 后缀可能承载 BungeeCord 或 Forge 转发身份数据。仅在代理前方确实有受信任的代理层时才启用：把该层连接到 ihproxy 时实际使用的源 IP 或网段写入 `trusted_proxies`。未经信任的 NUL 握手会被拒绝。Forge 兼容同样受此信任校验约束；不要为了兼容而把不受信任的公网范围加入列表。

### 超时

所有超时均使用 Go duration 格式，例如 `250ms`、`5s`。

| 键 | 默认值 | 作用 |
|---|---:|---|
| `handshake_timeout` | `5s` | 读取客户端握手的总时限。 |
| `status_timeout` | `5s` | 状态请求及 Ping 应答阶段的总时限。 |
| `login_timeout` | `10s` | 登录建立阶段总预算：读取 Login Start、拨号及等待并转发后端首次响应数据共用此预算。收到数据后进入不透明透传阶段并清除 deadline；这不表示等待完整协议包或认证完成。 |
| `dial_timeout` | `5s` | 后端拨号的单独上限；实际拨号时限不会超过 `login_timeout` 剩余预算。 |
| `drain_timeout` | `5s` | 任一方向 EOF 并半关闭写端后，等待另一方向完成排空的上限。 |

### IP 池

填写 `backend_ips` 后，代理按列表轮询执行 TCP 连通性探测，使用最近一次成功探测的 IP 作为新连接拨号目标；探测预算会根据成功样本自适应调整。`scan_interval`（默认 `2s`）控制探测间隔，`scan_timeout`（默认 `1s`）是初始探测预算。该机制不对连接失败执行逐地址重试，也不保证所选地址延迟最低、后端可用性或绕过 Anycast；IP 池故障时请由部署方处理。

### Socket 与状态应答

| 键 | 默认值 | 说明 |
|---|---:|---|
| `buffer_kb` | `128` | 尝试设置每条 TCP 连接的读写 socket 缓冲区大小，单位 KiB，范围为 0–2,097,151。设为 `0` 使用系统默认值。系统拒绝 socket 参数时记录日志，不因此拒绝连接。 |
| `keepalive` | `500ms` | TCP keepalive 周期；设为字符串 `"0"` 禁用。实际粒度受操作系统限制，例如 Linux 会将不足一秒的值向上取整。 |
| `nodelay` | `false` | TCP_NODELAY 设置；默认 false，即保持 Nagle 算法开启。设置失败只记日志。 |
| `motd` | 内建文本 | 状态响应中的服务器列表描述；可用 `§` 颜色码及 `\n` 换行。 |
| `version_name` | `ihproxy` | 状态响应显示的版本名称。 |
| `protocol` | `47` | 状态响应中的协议号。它只是列表状态字段，不会改变握手中保留的客户端协议号。 |
| `fake_online` | `5` | 加到当前透传连接数上的状态在线人数偏移。 |
| `fake_max_extra` | `1` | 状态响应最大人数 = 响应在线人数 + 此值。 |
| `favicon` | `""` | 可选 PNG 文件路径；文件最多 20 KiB，必须为可完整解码的 64×64 PNG，作为 data URI 发送。 |
| `debug` | `false` | 输出握手、登录与连接处理的详细日志。 |
| `log_connections` | `false` | 记录被转发的用户名和后端目标。请按部署环境评估日志的隐私与保留策略。 |

MOTD 状态应答由代理本地生成；不会查询后端状态或认证服务。状态响应 JSON 总长需不超过 32,767 字节，程序启动时会为在线人数的位数增长预留空间后验证。`protocol`、在线人数和图标只影响客户端列表显示。

## 验证

```sh
go test -race ./...
go vet ./...
go test -run '^$' -bench BenchmarkRelay -benchmem ./internal/java
```

`BenchmarkRelay` 在本机回环 TCP 上测量 32 字节往返，分别比较 `buffer_kb=0/128` 与 `nodelay=false/true` 的四种组合。基准报告 `ns/op` 与 `allocs/op`；计时器精度允许时也报告 p50、p95、p99。运行结果只反映该回环测试条件，可用于对比配置，不代表公网链路或真实游戏负载的表现。
