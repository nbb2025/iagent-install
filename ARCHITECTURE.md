# iAgent 网页 Coding 工作台架构

用户在工作台登录 `ai.iagent.dev` 账号，通过浏览器操作电脑上授权的项目目录。绑定电脑上的 Pi 管理对话和模型请求，Go 客户端负责设备连接和权限。同一账号的浏览器可以选择或创建项目，在文件树中编辑文本、打开交互终端，以及让 Pi 发起经过确认的本机命令。

**回环和云端连接并行启动，第一条完成设备认证的可用路径即可收发工作区请求。** 局域网和公网直连共享一次 WebRTC 协商。四种路径使用同一套 MessagePack RPC。

## 一、全局架构

```mermaid
flowchart TB
    UI["浏览器 Coding 工作台<br/>对话、模型选择、目录树与终端"]
    Transport["浏览器 Transport<br/>自动选路、会话认证、MessagePack RPC"]
    Go["iAgent Local Client<br/>Go 安全网关、RPC 路由"]

    subgraph Paths["浏览器与电脑之间的工作区连接"]
        Loopback["同机回环<br/>127.0.0.1 WebSocket"]
        Lan["局域网直连<br/>WebRTC DataChannel"]
        Internet["外网打洞直连<br/>WebRTC DataChannel"]
        Relay["云中继<br/>工作台同源 /wire · WSS + E2EE"]
    end

    Signal["工作台同源 /wire<br/>设备在线、配对后信令"]
    Stun["STUN 服务<br/>探测 NAT 映射"]
    Files["授权工作区<br/>文件沙箱、按需目录、fsnotify"]
    Terminal["本地终端<br/>PTY / ConPTY、命令审批"]
    Proxy["本机 Pi AgentSession<br/>Responses · 本地会话 JSONL"]
    Cloud["ai.iagent.dev 云服务<br/>网页、账号、模型路由、号池、计费"]

    UI --> Transport
    Transport <--> Loopback <--> Go
    Transport <--> Lan <--> Go
    Transport <--> Internet <--> Go
    Transport <--> Relay <--> Go
    Transport -.->|跨端建连信令| Signal
    Go -.->|出站 WSS、心跳和信令| Signal
    Internet -.->|建连探测| Stun
    Go --> Files
    Go --> Terminal
    Go --> Proxy
    UI -.->|网页资源、登录| Cloud
    Proxy <-->|HTTPS Responses 和 SSE 响应| Cloud
```

## 二、连接建立与自动选路

用户登录工作台后点击「添加设备」，将带一次性绑定 key 的安装命令复制到目标电脑执行。工作台验证 key 和设备私钥持有证明，登记设备公钥与签发 key 的账号 ID。本机保存绑定信息并启动 Pi 和 Go 客户端。浏览器只列出属于当前账号的在线设备，同机访问优先使用回环连接。电脑通过出站 WSS 注册在线状态，并收发跨端会话信令。

浏览器同时打开本机回环 WebSocket 和工作台同源的云端 WebSocket，并分别向目标设备认证。先就绪的连接可立即处理请求。回环地址由配置中的 `localPort` 决定，本机入口验证请求 Origin。

主站工作台在打开两个 WebSocket 时也开始收集局域网地址及 STUN 发现的公网映射。跨端信令认证后，双方通过同一轮 ICE 边收集边交换候选地址，并行检查可达性。实际选中的候选对决定界面显示的线路。可达的公网 IPv6 地址也能建立直连。[ICE 建连流程](https://www.rfc-editor.org/rfc/rfc8445.html#section-2) · [Trickle ICE](https://www.rfc-editor.org/rfc/rfc8838.html)

中继先就绪时，可以在直连探测期间收发消息。WebRTC 数据通道完成设备确认后，后续工作区请求切到直连。直连中断时优先恢复到仍然可用的中继。两条都断开后再重连。集成版的中继入口是 `/site-api/coding/wire`，设备服务提供 `/wire`。

跨端会话用已配对的设备身份认证 X25519 密钥交换，使用 AES-GCM 加密 SDP、ICE 候选和经 WSS 中继的业务帧。WebRTC DataChannel 用 DTLS 保护业务数据。Go 网关执行工作区授权和审批，每个浏览器连接各自认证、各自断开。[WebRTC DataChannel 规范](https://www.rfc-editor.org/rfc/rfc8831.html#section-5)

掉线时，Transport 对同一台目标电脑重新选路。浏览器按最后收到的输出序号续接 Go 缓存的终端输出。文件保存比较内容版本，终端按输入 ID 去重，Pi 回复按会话轮次去重。命令审批 ID 只能消费一次。

### 并行连接回归

主站前端构建完成后，在本仓库执行 `node tests/coding-parallel-routes.mjs`。测试使用隔离的账号、工作区和真实 Chromium，分别阻塞回环握手、云端认证和直连协商，验证各路径独立启动。测试还会丢弃一次审批回执，检查中继恢复后命令只执行一次，随后重新升级到直连。另一组用例验证回环晚到时会话与草稿仍可继续。

### 串行版本的双 NAT 验证记录

2026 年 12 月 1 日，Mac 上的 Chromium 使用主站的 `CodingConnection`，连接另一网络中的 Linux 设备。设备的 Go 网关和 Paseo 在独立的私网接口后运行，经过用户态 NAT 访问公网。信令和中继使用临时账号及测试网关。每次连接完成后，浏览器在测试工作区写入并读回 90,037 字节，逐字节比较内容，同时校验读写返回的 SHA-256 版本。

| 场景 | 实际选路 | 文件读写期间浏览器到中继的字节增量（发送 / 接收） |
| --- | --- | --- |
| 两端允许 UDP | 一次直连中，Chromium 选中 `srflx ↔ prflx`。设备 NAT 内外均收到来自对端公网映射的 UDP 包。 | 0 / 0 |
| 仅在设备的测试网络中丢弃外部 UDP | 设备侧丢弃 57 个 UDP 包，浏览器的外网协商约 5.4 秒后超时，自动切换加密中继，完成相同读写。 | 120,642 / 240,596 |

字节计数从文件写入前开始，到读回结束为止。建连信令先于此窗口。正常网络的多次尝试中也出现过自动中继，因此应按每次连接实际选中的候选对和传输路径显示状态。

本地回归可运行 `go test -race -count=1 -run '^TestWebRTCBehindTwoNATs$' -v .`。测试在内存中启动两个独立 NAT、STUN 服务和两个 WebRTC 端点，验证双方选中的公网映射、分片传输完整性，以及屏蔽对端 UDP 后的 ICE 失败。运行期间无需设备账号、公网 STUN 或系统防火墙权限。浏览器的加密中继回归在 `npm run test:browser` 中，使用本地账号夹具验证直连失败后的选路、会话读取和中继密文。

## 三、每种路径有哪些数据经过云端

| 连接方式 | 目录、文件、编辑和终端的路径 | 云端参与的建连和转发 |
| --- | --- | --- |
| **同机回环** | 浏览器 ↔ 电脑本机回环 ↔ Go 客户端 | 工作区会话在本机建立和传输。并行探测会发起云端握手，也可能产生 STUN 地址探测。电脑向云端报告在线状态。 |
| **局域网直连** | 手机或电脑浏览器 ↔ 局域网 ↔ 目标电脑 | 设备在线查询、加密的 WebRTC 建连信令和并行 STUN 地址探测。 |
| **外网打洞直连** | 浏览器 ↔ 公网点对点连接 ↔ 目标电脑 | 设备在线查询、会话路由信息、加密的 WebRTC 信令，以及向 STUN 服务发送的探测报文。STUN 服务能看到探测报文的源地址和端口。 |
| **云中继** | 浏览器 ↔ 云端 WSS 中继 ↔ 目标电脑 | 设备和会话路由信息、直连尝试产生的信令和 STUN 探测，以及端到端加密的工作区请求和响应，包括文件内容、编辑、终端输入输出和经该会话传输的 Pi 请求与响应。中继能看到数据量和传输时间。 |

**网页和账号。** 四种模式打开公网工作台时都会按需从云端加载网页资源、请求登录和账号服务。局域网会话的建连依赖公网 WSS 信令可用。

**云模型推理。** 浏览器经选定路径将提示词交给本机 Pi。Pi 从本机原生会话构造上下文，用所选分组的聊天令牌请求 `ai.iagent.dev/v1/responses`。云端收到本轮推理内容和鉴权信息，处理模型路由、计费并返回 SSE。Pi 持久化完成的消息，Go 将更新推给已连接的浏览器。

## 四、目录同步与 Pi 执行

### 本机 Pi 会话

`AgentSession` 编排每次对话，`SessionManager` 在绑定电脑上保存原生 JSONL。正式发行包在设备端使用 Paseo daemon 管理会话和执行状态，Pi 保留原生 JSONL。网页的改名、归档、恢复和删除均提交到该设备的 Paseo。多个浏览器订阅同一会话，依据版本和摘要补齐遗漏的消息。设备元数据单独保存在本机，Web 服务在内存中维护在线连接。

### 目录加载与增量更新

1. 首屏发送 `files.list(".")`，只返回授权目录第一层。Go 按 `.gitignore` 和默认忽略项过滤目录，例如 `.git` 和 `node_modules`。
2. 用户展开 `src/` 时再发送 `files.list("src")`。编辑器按需读取文件并提交保存，Go 在访问前校验路径是否处于授权工作区内。
3. Go 通过 `fsnotify` 监听文件变化，沿当前连接推送 `fs`，网页局部更新目录树。

### 工具调用与网页审批

1. 用户在网页提交 Coding 任务。绑定电脑上的 Pi 组装上下文，使用本机从 iAgent 取得的分组凭证发起模型请求。
2. Pi 将工具调用交给同机的 Go 网关。网关校验绑定账号和项目权限。网页列出 Pi 请求执行的命令和工作目录。绑定账号可在网页批准这条命令、拒绝或停止。同机与跨设备连接都使用这套流程。
3. 已批准的模型命令通过系统 shell 执行，输出与退出码回给 Pi，并显示在会话中。交互式终端使用 Unix PTY 或 Windows ConPTY，输出按约 5 ms 合批通知 xterm.js。同一标签页重连时可以重放最近 256 KiB。

## 五、组件选型

| 组件 | 技术与职责 |
| --- | --- |
| 网页工作台 | Vue 3 提供账号登录、设备选择、对话和流式显示。文件和终端分别使用 Monaco Editor 和 xterm.js。 |
| 传输 | WebSocket、WebRTC DataChannel、ICE/STUN、MessagePack。Go 端使用 Pion 实现 WebRTC。[Pion WebRTC](https://github.com/pion/webrtc) |
| 云端信令与中继 | Go WebSocket 服务，处理设备注册、心跳、配对后信令和加密帧转发。STUN 服务用于外网直连阶段。 |
| 本地客户端 | Go 网关连接本机 Node.js Pi SDK 进程，Pi 负责 Responses 推理和会话文件。网关负责 `fsnotify`、Unix PTY、Windows ConPTY 与审批。 |
