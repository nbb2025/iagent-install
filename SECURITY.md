# iAgent 安全与隐私

## 浏览器到设备的连接

设备绑定登记设备公钥。浏览器为连接生成临时 X25519 密钥，使用 ECDH 与设备协商共享密钥，再用 HKDF-SHA-256 导出各方向的 AES-256-GCM 密钥。协议用这些密钥认证并加密业务帧和 WebRTC 建连信令。WebRTC 直连的 DataChannel 另有 DTLS 保护。[设备端加密](wire.go) · [浏览器传输](ui/transport.js) · [WebRTC](rtc.go) · [设备上行](relay_uplink.go)

回环、云端认证和直连探测并行启动。工作台优先使用可用的同机回环或 WebRTC 直连，局域网和跨网 WebRTC 候选在同一轮 ICE 中协商。直连建立前或断开后，业务可以临时走加密中继。单独的中继转发服务无法解密业务帧里的文件内容、指令和会话明文，但能看到设备路由信息、报文大小和时间。公网工作台还负责账号认证和设备公钥登记，浏览器需要信任它交付的前端代码及设备目录。

## 数据和目录边界

源码及 Git 状态保留在授权项目目录，Pi 的 JSONL 会话和 Paseo 的会话元数据写入设备的用户配置目录。设备私钥、绑定和目录授权使用 `0600` 私有文件，Agent 创建其数据目录时使用 `0700`。这些是 Unix 权限，Windows 的访问控制取决于当前用户配置目录的 ACL。项目文件沿用项目权限，历史记录和备份由本机用户管理。[设备存储](storage.go) · [目录授权](workspace.go)

项目文件和 Git 操作从授权目录按需读取。默认工作区是当前用户的 `iAgent Projects`，也可通过本机目录选择器、`-workspace-root` 或 `iagent-browser allow /绝对路径` 授权具体目录。授权逻辑拒绝文件系统根目录及与 Agent 私有数据目录重叠的路径。项目功能无需全盘扫描或上传完整仓库，常规 Agent 安装无需 root 或管理员权限。交互终端以及获批的 shell 命令以当前系统用户身份运行，该进程可访问操作系统允许它访问的其他路径。需要约束命令可见的宿主机文件时，使用下文的容器方式。

启用云模型时，设备将本轮需要的提示、代码片段或工具输出发送给 iAgent 的模型 API。Responses 请求使用 `store: false`，云模型服务和网络工具各有自己的数据处理边界。已配置的 MCP 服务、外部工具和联网搜索也可能接收所需输入。

## 执行和审批

| 会话模式 | 设备端行为 |
| --- | --- |
| `plan` | 项目工具只读。批准计划后切换到可执行模式。 |
| `agent` | 按工具权限执行交互式任务。 |
| `goal` | 按会话权限运行，使用模型请求次数作为预算，支持暂停、恢复及停止。 |

| 工具权限 | 写入与执行 |
| --- | --- |
| `ask` | 项目工具写入、命令和 MCP 调用进入审批。 |
| `edits` | 可直接修改授权项目文件，命令和 MCP 调用进入审批。 |
| `auto` | 会话工具可按当前模式运行，免逐项审批。 |

审批关联会话和请求 ID，由设备消费并生成回执。工作台断线重连时按版本对齐。同步历史的 SHA-256 摘要覆盖消息及待审批的 ID、命令和目录，用于检测同步数据不一致。摘要本身是无密钥校验，信道完整性由加密传输保护。本机文件完整性仍依赖本机账户和操作系统。[运行设置](runtime/run-settings.mjs) · [设备工具检查](coding.go) · [审批](approvals.go) · [历史核验](history.go)

## 安装、升级和撤销

[安装脚本](install/)和[设备升级逻辑](agent_upgrade.go)在使用下载的 Agent 二进制和运行时包前，按 `sha256.txt` 核验 SHA-256。便携 Node 使用单独的节点校验值。校验依赖通过 HTTPS 获取可信的发行清单，发行清单本身未另行签名。工作台可提示新版本；安装新版本由用户主动发起，失败时可恢复旧版本。

用户可在工作台撤销设备绑定，也可在本机撤销项目授权。使用 [Unix 卸载脚本](install/uninstall.sh) 或 [Windows 卸载脚本](install/uninstall.ps1) 移除 Agent 和启动项，加 `--purge` 或 `-Purge` 同时移除绑定、授权及会话数据。

## Docker 单目录沙箱

用仓库中的 [Dockerfile](Dockerfile) 构建镜像，并在项目根目录运行。

```sh
docker build -t iagent-sandbox .
docker run --rm -it --cap-drop=ALL --security-opt=no-new-privileges -v "$(pwd):/workspace" iagent-sandbox
```

容器使用非 root 用户，默认授权 `/workspace`。首次启动从标准输入读取一次性设备绑定密钥。容器内的 shell 可以访问镜像、自身进程可见的文件和容器网络。宿主机上唯一的绑定挂载是项目目录。项目内的文件和 `.git` 均可由该容器用户读写，写入会反映到宿主机。不要挂载宿主机主目录、密钥或 Docker socket。

## 从源码构建及核验

```sh
npm ci
npm run build:paseo
(cd bin/downloads && sha256sum -c sha256.txt)
```

从 CNB 下载时，将同一版本的二进制、运行时包和 `sha256.txt` 保存到同一目录，再执行 `sha256sum -c sha256.txt`。macOS 可用 `shasum -a 256 -c sha256.txt`；Windows 可用 `Get-FileHash 文件名 -Algorithm SHA256` 对照清单中的对应项。按已公布的发行 tag 获取源码。对照官方包时，使用 Linux amd64、Go 1.25.14、Node.js 24.21.0、GNU tar 和仓库锁文件，并以 `CGO_ENABLED=0 GOFLAGS=-buildvcs=false LC_ALL=C TZ=UTC npm run build:paseo` 构建。

## 报告漏洞

请通过 [GitHub 私密漏洞报告](https://github.com/nbb2025/iagent-install/security/advisories/new) 提交受影响版本、复现步骤和影响范围。请移除账号令牌、绑定密钥、项目源码和会话记录等无关敏感信息。
