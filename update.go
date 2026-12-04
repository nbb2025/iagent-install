package main

func (h *hub) updateCommands() map[string]string {
	return map[string]string{
		"command": `printf '%s\n' '正在下载升级脚本…' >&2; iagent_update=$(curl -fsS` + pinnedDownload(h.installPin, shellArg) + " " +
			shellArg(h.installSite+"/update.sh") + `) && sh -c "$iagent_update"`,
		"windowsCommand": powershellBootstrap(h.installSite+"/update.ps1", h.installPin, ""),
	}
}

func (h *hub) uninstallCommands() map[string]string {
	return map[string]string{
		"command": `iagent_uninstall=$(curl -fsS` + pinnedDownload(h.installPin, shellArg) + " " +
			shellArg(h.installSite+"/uninstall.sh") + `) && sh -c "$iagent_uninstall" iagent-uninstall`,
		"windowsCommand": `& { param([switch]$Purge) $file = [IO.Path]::GetTempFileName(); try { curl.exe -fsS` +
			pinnedDownload(h.installPin, powershellArg) + " " + powershellArg(h.installSite+"/uninstall.ps1") +
			` -o $file; if ($LASTEXITCODE -ne 0) { throw '无法下载 Agent 卸载脚本。' }; & ([scriptblock]::Create([IO.File]::ReadAllText($file))) -Purge:$Purge } finally { [IO.File]::Delete($file) } }`,
	}
}

func (h *hub) updateScript() string {
	args := shellArg(h.installSite)
	if h.installPin != "" {
		args += " " + shellArg(h.installPin)
	}
	// Parse the whole installer before executing it, including when piped into sh.
	return "#!/bin/sh\n(\nIAGENT_UPDATE=1\nunset IAGENT_BIND_KEY\nset -- " + args +
		"\n" + installer + "\n)\n"
}

func (h *hub) updateScriptWindows() string {
	args := " -Site " + powershellArg(h.installSite) + " -Update"
	if h.installPin != "" {
		args += " -Pin " + powershellArg(h.installPin)
	}
	return "& {\n" + installerWindows + "\n}" + args + "\n"
}
