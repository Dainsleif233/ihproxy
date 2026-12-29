# ihproxy

ihproxy 是 Minecraft 加速代理，包含两个并列的功能：

- **Java 版**：[ih-accel](https://github.com/huzpsb/ih-accel) 的 Go 语言开源实现，提供握手主机名改写、本地服务器列表状态响应和登录连接 TCP 透传，适用于需要让后端按握手主机名路由的部署。
- **基岩版**：NetherNet（Bedrock 1.26.50 起的 WebRTC 传输）中继。转发 HTTP 信令，改写 SDP 中的 ICE 候选，并在一个 UDP 端口上转发媒体，不需要改动后端配置。

两者共用后端 IP 池（`backend_ips`）：按列表轮询做 TCP 探测，新连接拨号到最近一次探测成功的 IP。

## 构建

需要 Go 1.22 或更高版本。TOML 配置由 [go-toml/v2](https://github.com/pelletier/go-toml) v2.4.3 解析。

```sh
go build -o ihproxy ./cmd/ihproxy
```

各平台二进制也可从 GitHub Actions 的构建产物下载。

## 命令行

参数采用 GNU 风格：短参数为单横线加单个字母（`-c`，区分大小写，可合并为 `-dt`），长参数为双横线加小写单词、多个单词用连字符连接（`--media-listen`），取值可写成 `--backend host:port` 或 `--backend=host:port`。

```sh
ihproxy run     -c FILE [-d]            # 启动配置文件中出现的全部段
ihproxy java    [-c FILE] [参数]        # 只运行 Java 版代理
ihproxy bedrock [-c FILE] [参数]        # 只运行基岩版代理
ihproxy check   -c FILE                 # 校验配置后退出
ihproxy version                         # 也可用 -V / --version
```

程序不会自动搜索配置文件，需要通过 `-c` 显式指定；配置文件、证书和图标的相对路径均以进程当前工作目录为基准。收到 SIGINT 或 SIGTERM，或任一代理出错时，所有代理一起退出。参数错误或配置无效时退出码为 2。

`java` 与 `bedrock` 子命令读取配置文件中对应的段（没有该段时使用默认值），再用命令行参数覆盖常用项。`check` 与 `-t` 会读取并校验图标，但不监听端口，也不验证 DNS、端口占用或后端可达性。

| 子命令 | 参数 | 作用 |
|---|---|---|
| 全部 | `-h`, `--help` | 显示帮助 |
| `run` `java` `bedrock` | `-c`, `--config FILE` | 配置文件（`run`、`check` 必填） |
| `run` `java` `bedrock` | `-d`, `--debug` | 启用调试日志 |
| `java` `bedrock` | `-t`, `--check` | 只校验配置，不启动 |
| `java` `bedrock` | `-l`, `--listen ADDR` | 覆盖 `listen` |
| `java` `bedrock` | `-b`, `--backend HOST:PORT` | 覆盖 `backend` |
| `java` `bedrock` | `-m`, `--motd TEXT` | 覆盖 `motd` |
| `java` | `-H`, `--handshake-host HOST` | 覆盖 `handshake_host` |
| `bedrock` | `-L`, `--media-listen ADDR` | 覆盖 `media_listen` |
| `bedrock` | `-a`, `--advertise ADDR` | 覆盖 `advertise`（IP 或域名）；可重复或用逗号分隔 |
| `bedrock` | `-T`, `--backend-tls` | 打开 `backend_tls` |
| `bedrock` | `-H`, `--host HOST` | 覆盖 `host` |

示例：

```sh
ihproxy java -b play.example.net:25565 -H play.example.net
ihproxy bedrock -b play.example.net:19132 -a 203.0.113.10 -a 2001:db8::10
cp configs/example.toml config.toml && ihproxy run -c config.toml
```

## 配置

从 [configs/example.toml](configs/example.toml) 复制并编辑。文件由全局选项和 `[java]`、`[bedrock]` 两段组成，删掉不需要的段即可只运行一种代理。未知键会导致读取失败，避免拼错配置时静默使用默认值。

| 全局键 | 默认值 | 说明 |
|---|---:|---|
| `debug` | `false` | 输出两个代理的详细日志。 |
| `log_connections` | `false` | 记录被转发的用户名（Java）或网络 ID（基岩版）及后端目标。请按部署环境评估日志的隐私与保留策略。 |

## Java 版

### 工作方式

- 代理在本地读取并解析客户端握手。状态查询和 Ping 由本地应答，不会转发到后端。
- 登录连接按配置拨号后端，并重建握手：保留客户端协议号，写入配置的 `handshake_host` 与后端端口，然后转发客户端的 Login Start 包。随后等待并转发后端首次响应数据（单次 `Read` 最多读取 32 KiB），不解析该响应，并清除设置阶段的 deadline。
- Login Start 之后，代理不解密或解释游戏协议内容；双方连接之间以不透明字节流双向透传。连接建立后没有常规游戏流量的空闲超时。
- 本地状态应答中的 online 是当前已进入透传阶段的连接数，再加上 `fake_online`；它不是 Mojang 认证结果，也不是游戏服务器的在线人数查询。
- Login Start 中的用户名仅用于校验和可选日志，仅允许字母、数字和下划线，长度为 1–16。实际认证、同名登录处理和游戏会话均由后端负责。

协议解析有明确上限：普通握手主机名最多 255 个字符；握手包体最多 32,783 字节（包含可信转发后缀）；Login Start 包体最多 1,024 字节；状态请求或 Ping 包体最多 9 字节，均不含外层长度前缀。状态应答 JSON 的总长度上限为 32,767 字节，配置会在启动时校验。超出限制或格式不合法的连接会被关闭。

### 配置（`[java]`）

`duplicate_kick` 与 `kick_message` 不是代理配置项：身份认证与同名登录行为交由后端处理。

#### 连接与转发

| 键 | 默认值 | 说明 |
|---|---:|---|
| `listen` | `":25565"` | TCP 监听地址。 |
| `backend` | `mc.hypixel.net:25565` | 后端 `host:port`；端口必须非零。未设置 `handshake_host` 时，握手主机名取这里的 host。 |
| `handshake_host` | 后端 host | 登录握手写入的主机名。最多 255 个字符、1,020 个 UTF-8 字节，且不能含 NUL。 |
| `preserve_suffix` | `false` | 是否把客户端握手主机名第一个 NUL 及其后的转发后缀接到 `handshake_host` 后。 |
| `trusted_proxies` | `[]` | 允许提交 NUL 转发后缀的 TCP 对端 IP/CIDR。启用 `preserve_suffix` 时必须非空；仅按直连 TCP 对端地址匹配。 |
| `backend_ips` | `[]` | 可选后端 IP 字面量池；非空时拨号到池中最近一次探测成功的地址，并沿用 `backend` 的端口。留空则拨号 `backend`。 |

NUL 后缀可能承载 BungeeCord 或 Forge 转发身份数据。仅在代理前方确实有受信任的代理层时才启用：把该层连接到 ihproxy 时实际使用的源 IP 或网段写入 `trusted_proxies`。未经信任的 NUL 握手会被拒绝。Forge 兼容同样受此信任校验约束；不要为了兼容而把不受信任的公网范围加入列表。

#### 超时

所有超时均使用 Go duration 格式，例如 `250ms`、`5s`。

| 键 | 默认值 | 作用 |
|---|---:|---|
| `handshake_timeout` | `5s` | 读取客户端握手的总时限。 |
| `status_timeout` | `5s` | 状态请求及 Ping 应答阶段的总时限。 |
| `login_timeout` | `10s` | 登录建立阶段总预算：读取 Login Start、拨号及等待并转发后端首次响应数据共用此预算。收到数据后进入不透明透传阶段并清除 deadline；这不表示等待完整协议包或认证完成。 |
| `dial_timeout` | `5s` | 后端拨号的单独上限；实际拨号时限不会超过 `login_timeout` 剩余预算。 |
| `drain_timeout` | `5s` | 任一方向 EOF 并半关闭写端后，等待另一方向完成排空的上限。 |

#### IP 池

填写 `backend_ips` 后，代理按列表轮询执行 TCP 连通性探测，使用最近一次成功探测的 IP 作为新连接拨号目标；探测预算会根据成功样本自适应调整。`scan_interval`（默认 `2s`）控制探测间隔，`scan_timeout`（默认 `1s`）是初始探测预算。该机制不对连接失败执行逐地址重试，也不保证所选地址延迟最低、后端可用性或绕过 Anycast；IP 池故障时请由部署方处理。

#### Socket 与状态应答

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

MOTD 状态应答由代理本地生成；不会查询后端状态或认证服务。状态响应 JSON 总长需不超过 32,767 字节，程序启动时会为在线人数的位数增长预留空间后验证。`protocol`、在线人数和图标只影响客户端列表显示。

## 基岩版

### 工作方式

NetherNet 把连接拆成两部分：客户端先对服务器的 TCP 端口发 HTTP 请求交换 SDP（`GET /v1/join` 取服务器卡片，`POST /v1/join/{networkId}` 提交完整 offer 并取回完整 answer），再按 answer 里的 ICE 候选通过 UDP 建立 ICE、DTLS、SCTP。

- **信令。** `GET /v1/join` 原样转发后端的服务器卡片，设置 `motd` 时替换其中的 `name`。`POST` 时先删掉 offer 中的全部 ICE 候选再转给后端，后端只能从代理发来的连通性检查中得知对端地址，因此只会把媒体发给代理；后端的非 2xx 响应原样返回给客户端。
- **answer 改写。** 记下 answer 的 `ice-ufrag` 和后端 UDP 候选，把全部候选替换为 `advertise` 中每个 IP 加通告端口的 host 候选。`a=fingerprint` 与 `a=identity` 一字不改，所以 DTLS、玩家身份断言、服务器 TOFU 校验和游戏加密都仍是客户端与后端端到端，代理看不到内容，也无需任何账号。
- **媒体。** 所有玩家共用一个 UDP 端口。来自未知地址的包必须是 STUN Binding Request，且 USERNAME 前半段是某个会话的后端 ufrag，才会绑定到该会话；之后该地址的所有包都转给后端，后端回包发给该会话当前的客户端地址。其余包直接丢弃，代理只会向后端 answer 指定或信令实际连接的地址发包，不会被利用为向任意地址发包的跳板。
- **会话回收。** 返回 answer 后 `bind_timeout` 内没有客户端绑定、或双向无流量超过 `idle_timeout` 的会话会被关闭。

后端看到的玩家地址都是代理的地址。

### 配置（`[bedrock]`）

| 键 | 默认值 | 说明 |
|---|---:|---|
| `listen` | `":19132"` | TCP 信令监听地址，即玩家填写的端口。 |
| `media_listen` | 同 `listen` | UDP 媒体监听地址。 |
| `advertise` | 必填 | 写进 answer 的代理地址，必须是玩家能访问到的地址。可写 IP 或域名：域名在每次加入时解析（缓存 30 秒，解析失败沿用上次结果），解析出的全部地址都写进 answer；合计最多 16 个，可同时给 IPv4 与 IPv6。 |
| `advertise_port` | `0` | 通告的 UDP 端口；0 表示取 `media_listen` 的端口。代理前面还有端口映射时才需要设置。 |
| `tls_cert` / `tls_key` | `""` | 同时设置时以 HTTPS 提供信令。证书需匹配玩家填写的域名；客户端经 HTTPS 信令时以 TLS 证书为信任锚，不弹出首次连接的服务器公钥确认。 |
| `backend` | 必填 | 后端信令 `host:port`。 |
| `backend_tls` | `false` | 后端使用 HTTPS 信令时设为 true。 |
| `host` | `""` | 覆盖发往后端的 Host 头和 TLS SNI；留空使用 `backend` 的主机名。 |
| `backend_ips` | `[]` | 后端 IP 池；非空时信令拨号到最近一次探测成功的 IP，端口沿用 `backend`，Host 与 SNI 不变。 |
| `media_target` | `"auto"` | 媒体发往何处，见下文。 |
| `dial_timeout` | `5s` | 连接后端信令的时限（含 TLS 握手）。 |
| `signaling_timeout` | `10s` | 一次信令请求（含等待后端 answer）的总时限。 |
| `bind_timeout` | `15s` | 返回 answer 后等待客户端第一个 STUN 包的时限。 |
| `idle_timeout` | `60s` | 会话双向无流量的回收时限。 |
| `scan_interval` / `scan_timeout` | `2s` / `1s` | IP 池的探测间隔与初始探测预算，含义同 Java 版。 |
| `max_sessions` | `1024` | 同时存在的会话上限，超出时新加入返回 503。 |
| `motd` | `""` | 非空时替换服务器卡片中的名称。 |

`media_target` 决定后端媒体地址：

- `candidate`：使用后端 answer 中的 UDP 候选，优先 srflx，其次可公网路由的 host 候选。后端正确配置了 `server-udp-ports` / `server-public-ip` 时就是它对外的地址。
- `signaling`：使用信令实际连到的 IP，加上候选中的端口。配合 `backend_ips` 时用这个，让媒体与信令走同一个入口 IP。
- `auto`（默认）：候选地址不可公网路由而信令 IP 可以时按 `signaling`，否则按 `candidate`。

### 部署

在代理机上放行 TCP `listen` 端口和 UDP `media_listen` 端口，`advertise` 填代理机的公网 IP（机器本身在 NAT 后面时填映射后的公网 IP，必要时设置 `advertise_port`）。玩家添加服务器时填写代理的地址和端口；用域名加 `tls_cert` / `tls_key` 提供 HTTPS 信令可以免去首次连接时的确认。

基岩版中继目前只有本地模拟后端的自动化测试，尚未用真实客户端与服务器验证。

## 验证

```sh
go test -race ./...
go vet ./...
go test -run '^$' -bench BenchmarkRelay -benchmem ./internal/java
```

`BenchmarkRelay` 在本机回环 TCP 上测量 32 字节往返，分别比较 `buffer_kb=0/128` 与 `nodelay=false/true` 的四种组合。基准报告 `ns/op` 与 `allocs/op`；计时器精度允许时也报告 p50、p95、p99。运行结果只反映该回环测试条件，可用于对比配置，不代表公网链路或真实游戏负载的表现。

## 目录结构

```
cmd/ihproxy/        命令行入口
internal/config/    配置文件加载
internal/java/      Java 版代理
internal/bedrock/   基岩版 NetherNet 中继
internal/pool/      后端 IP 池探测
configs/            示例配置
docs/               分析文档
```

## 许可证

[GNU Affero General Public License v3.0](LICENSE)。
