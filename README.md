# iAgent Coding 工作台

[![CI](https://github.com/nbb2025/iagent-install/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/nbb2025/iagent-install/actions/workflows/ci.yml)

在浏览器连接自己电脑上的 iAgent，跨设备继续本机会话、编辑项目文件、查看 Git 变更并使用终端。工作台支持智能体、只读规划和带请求预算的目标模式。每个会话可以单独设置写入、命令和 MCP 工具的审批策略。

[正式工作台](https://ai.iagent.dev/app/coding) · [GitHub 源码](https://github.com/nbb2025/iagent-install) · [CNB 发行包](https://cnb.cool/ai.iagent.dev/iagent-install) · [安全与隐私](SECURITY.md) · [技术架构](ARCHITECTURE.md)

## 安装和升级

在 [Coding 工作台](https://ai.iagent.dev/app/coding) 登录，选择 **添加设备**，把对应系统的命令复制到保存项目的电脑上执行。命令含一次性绑定密钥，请只在自己的设备上使用。安装完成后，回到工作台点击 **连接**，再选择项目目录和模型。

Agent 支持 macOS、Linux 和 Windows 的 ARM64 与 x86-64，安装在当前用户目录。Windows 需要支持 ConPTY 的 Windows 10 1809 或更新版本。升级时在工作台点击 **升级 Agent**，或执行工作台提供的升级命令。覆盖升级会保留绑定、会话和目录授权。可在 [CNB 发行页](https://cnb.cool/ai.iagent.dev/iagent-install/-/releases) 下载二进制、运行时包和 SHA-256 校验清单。

## 卸载

在安装 Agent 的系统账号下执行。

macOS 或 Linux

```sh
curl -fsSLo uninstall.sh https://ai.iagent.dev/site-api/coding/uninstall.sh
sh ./uninstall.sh
```

Windows PowerShell

```powershell
Invoke-WebRequest 'https://ai.iagent.dev/site-api/coding/uninstall.ps1' -OutFile uninstall.ps1
.\uninstall.ps1
```

默认卸载会停止 Agent 并移除启动项和已安装版本。加 `--purge`（PowerShell 使用 `-Purge`）会一并删除本机绑定、目录授权记录和会话。项目文件会保留。在工作台删除设备可撤销其远程访问。

## 从源码构建

需要 Git、Go 1.25 或更新版本及 Node.js 22.19 或更新版本。发行构建使用 Node.js 24 和 GNU tar。

```sh
git clone https://github.com/nbb2025/iagent-install.git
cd iagent-install
npm ci
npm run build:paseo
(cd bin/downloads && sha256sum -c sha256.txt)
go test ./...
npm run test:unit
```

macOS 上可用 `shasum -a 256 -c sha256.txt` 核验产物。主机程序位于 `bin/iagent-browser`（Windows 为 `bin/iagent-browser.exe`），六个平台的二进制和运行时包位于 `bin/downloads/`。仅构建内嵌页面时，运行 `npm run build:web`。运行 `npm run dev` 可从本机浏览器打开工作台（默认 `http://127.0.0.1:17880/`）。具备 Chrome 时可运行 `npm run test:browser` 执行浏览器集成测试。

## Docker 单目录沙箱

在源码目录构建镜像，再进入要授权给 Agent 的项目目录运行容器。

```sh
docker build -t iagent-sandbox .
docker run --rm -it --cap-drop=ALL --security-opt=no-new-privileges -v "$(pwd):/workspace" iagent-sandbox
```

首次启动时，粘贴工作台安装命令中的绑定密钥，然后在工作台连接容器设备。镜像使用非 root 用户，只把当前宿主机目录挂载到 `/workspace`，容器通过出站网络连接工作台。Linux 上请确保宿主机项目允许容器用户（UID 1000）读写。容器退出后自动清理容器层。若需保留绑定和会话，可额外挂载 Docker 管理的命名卷，例如 `-v iagent-state:/home/node/.config`。项目外的宿主机路径、Docker socket 和宿主机凭据应留在容器外。详见[隔离边界与校验步骤](SECURITY.md)。

## 许可证

本项目按 [GNU Affero General Public License v3.0](LICENSE) 发布。
