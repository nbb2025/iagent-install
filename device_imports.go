package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	importFileLimit   = 256 << 10
	importBundleLimit = 1 << 20
	importScanLimit   = 4 << 20
	importItemLimit   = 128
)

type importLocation struct{ path, label string }

type importCandidate struct {
	Source string         `json:"source"`
	Key    string         `json:"key"`
	Entry  map[string]any `json:"entry"`
}

type importScan struct {
	Candidates []importCandidate `json:"candidates"`
	Skipped    int               `json:"skipped"`
	Read       int               `json:"-"`
	Limited    bool              `json:"limited"`
}

func importSources(kind string, project bool) []importLocation {
	if kind == "skill" {
		sources := []importLocation{{".agents/skills", "通用技能"}, {".claude/skills", "Claude 技能"}}
		if project {
			return append(sources, importLocation{".pi/skills", "兼容技能目录"})
		}
		return append(sources, importLocation{".pi/agent/skills", "兼容技能目录"}, importLocation{".codex/skills", "Codex 技能"})
	}
	if project {
		return []importLocation{{".mcp.json", "项目 MCP 配置"}, {".vscode/mcp.json", "VS Code 配置"}, {".cursor/mcp.json", "Cursor 配置"}, {".pi/mcp.json", "兼容工具配置"}}
	}
	return []importLocation{{".claude.json", "Claude 用户配置"}, {".claude/settings.json", "Claude 用户设置"},
		{"Library/Application Support/Claude/claude_desktop_config.json", "Claude 桌面配置"}, {"AppData/Roaming/Claude/claude_desktop_config.json", "Claude 桌面配置"}, {".config/Claude/claude_desktop_config.json", "Claude 桌面配置"}, {".cursor/mcp.json", "Cursor 用户配置"}, {".pi/agent/mcp.json", "兼容工具配置"}}
}

// All reads use a Go directory handle rooted at the device home or the authorized project.
// Both known source paths and skill bundles skip links, hidden resource directories and special files.
func plainImportPath(root *os.Root, path string) (fs.FileInfo, error) {
	current := "."
	var info fs.FileInfo
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		current = filepath.Join(current, part)
		var err error
		info, err = root.Lstat(current)
		if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, errors.New("跳过符号链接")
		}
	}
	return info, nil
}

func (s *importScan) read(root *os.Root, file string) ([]byte, error) {
	info, err := plainImportPath(root, file)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > importFileLimit {
		return nil, errors.New("不支持的配置文件")
	}
	if int64(s.Read)+info.Size() > importScanLimit {
		s.Limited = true
		return nil, errors.New("扫描已达上限")
	}
	f, err := root.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !actual.Mode().IsRegular() {
		return nil, errors.New("无效文件")
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(min(importFileLimit, importScanLimit-s.Read)+1)))
	s.Read += len(b)
	if s.Read > importScanLimit {
		s.Limited = true
	}
	if err != nil || len(b) > importFileLimit || s.Limited || !utf8.Valid(b) || strings.IndexByte(string(b), 0) >= 0 {
		return nil, errors.New("文件超出限制或非文本")
	}
	return b, nil
}

func importEntries(root *os.Root, dir string, limit int) ([]fs.DirEntry, bool, error) {
	info, err := plainImportPath(root, dir)
	if err != nil {
		return nil, false, err
	}
	if !info.IsDir() {
		return nil, false, errors.New("不是目录")
	}
	d, err := root.Open(dir)
	if err != nil {
		return nil, false, err
	}
	defer d.Close()
	entries, err := d.ReadDir(limit + 1)
	if err != nil && err != io.EOF {
		return nil, false, err
	}
	if len(entries) > limit {
		return entries[:limit], true, nil
	}
	return entries, false, nil
}

func (s *importScan) skill(root *os.Root, dir string) (map[string]any, error) {
	// Anchor the traversal again for every skill so a concurrently replaced link cannot
	// redirect its assets elsewhere under the broader user/project root.
	skill, err := root.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer skill.Close()
	body, err := s.read(skill, "SKILL.md")
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	size, visited := len(body), 0
	var collect func(string, int) error
	collect = func(path string, depth int) error {
		if depth > 8 {
			return errors.New("技能目录过深")
		}
		children, truncated, err := importEntries(skill, path, 100)
		if err != nil {
			return err
		}
		if truncated {
			return errors.New("技能目录项目太多")
		}
		for _, entry := range children {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || entry.Type()&os.ModeSymlink != 0 || path == "." && name == "SKILL.md" {
				continue
			}
			visited++
			if visited > 100 {
				return errors.New("技能目录项目太多")
			}
			f := filepath.Join(path, name)
			if entry.IsDir() {
				if err := collect(f, depth+1); err != nil {
					return err
				}
				continue
			}
			if len(files) >= 80 {
				return errors.New("技能附件过多")
			}
			content, err := s.read(skill, f)
			if err != nil {
				return err
			}
			size += len(content)
			if size > importBundleLimit {
				return errors.New("技能附件过大")
			}
			files[filepath.ToSlash(f)] = string(content)
		}
		return nil
	}
	if err = collect(".", 0); err != nil {
		return nil, err
	}
	return map[string]any{"kind": "skill", "body": string(body), "files": files}, nil
}

func scanDeviceImports(root *os.Root, kind string, project bool) importScan {
	result := importScan{Candidates: []importCandidate{}}
	for _, src := range importSources(kind, project) {
		if result.Limited {
			break
		}
		if kind == "skill" {
			dirs, truncated, err := importEntries(root, src.path, importItemLimit)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					result.Skipped++
				}
				continue
			}
			if truncated {
				result.Skipped++
			}
			for _, d := range dirs {
				if result.Limited || len(result.Candidates) >= importItemLimit {
					result.Limited = true
					break
				}
				if d.Type()&os.ModeSymlink != 0 || strings.HasPrefix(d.Name(), ".") {
					continue
				}
				dir := filepath.Join(src.path, d.Name())
				if _, err := plainImportPath(root, dir); err != nil {
					result.Skipped++
					continue
				}
				var entry map[string]any
				var err error
				if d.IsDir() {
					entry, err = result.skill(root, dir)
				} else if d.Type().IsRegular() && strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
					var body []byte
					body, err = result.read(root, dir)
					entry = map[string]any{"kind": "skill", "body": string(body)}
				} else {
					continue
				}
				if err != nil {
					result.Skipped++
					continue
				}
				result.Candidates = append(result.Candidates, importCandidate{src.label, filepath.ToSlash(dir), entry})
			}
		} else {
			b, err := result.read(root, src.path)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					result.Skipped++
				}
				continue
			}
			var conf struct{ McpServers, Servers map[string]json.RawMessage }
			if json.Unmarshal(b, &conf) != nil {
				result.Skipped++
				continue
			}
			servers := conf.McpServers
			if servers == nil && src.path == ".vscode/mcp.json" {
				servers = conf.Servers
			}
			if len(servers) > importItemLimit {
				result.Skipped++
				continue
			}
			for name, raw := range servers {
				if len(result.Candidates) >= importItemLimit {
					result.Limited = true
					break
				}
				var entry map[string]any
				if json.Unmarshal(raw, &entry) != nil || entry == nil {
					result.Skipped++
					continue
				}
				kind, _ := entry["type"].(string)
				if kind != "" && kind != "stdio" && kind != "http" && kind != "streamable-http" {
					result.Skipped++
					continue
				}
				entry["kind"] = "mcp"
				entry["name"] = name
				if url, ok := entry["url"].(string); ok && url != "" {
					entry["transport"] = "http"
				} else {
					entry["transport"] = "stdio"
				}
				// Only the following fields belong to an import. Never trust source IDs, versions or enablement.
				clean := map[string]any{}
				for _, field := range []string{"kind", "name", "transport", "command", "args", "env", "url", "headers"} {
					if v, ok := entry[field]; ok {
						clean[field] = v
					}
				}
				result.Candidates = append(result.Candidates, importCandidate{src.label, src.path + "/" + name, clean})
			}
		}
	}
	return result
}

func (p *peer) extensionImports(q rpc) (any, error) {
	var input struct {
		Kind string   `json:"kind"`
		IDs  []string `json:"ids"`
	}
	if len(q.Text) > 20<<10 || json.Unmarshal([]byte(q.Text), &input) != nil || (input.Kind != "skill" && input.Kind != "mcp") || len(input.IDs) > importItemLimit {
		return nil, errors.New("导入选项无效")
	}
	var root *os.Root
	var err error
	if q.Project != "" {
		pr, e := p.a.projects.project(q.Project)
		if e != nil {
			return nil, e
		}
		root, err = projectRoot(pr)
	} else {
		var home string
		home, err = os.UserHomeDir()
		if err == nil {
			root, err = os.OpenRoot(home)
		}
	}
	if err != nil {
		return nil, errors.New("无法打开设备配置目录")
	}
	defer root.Close()
	scan := scanDeviceImports(root, input.Kind, q.Project != "")
	return p.a.pi.call(p.ctx, q.Op, map[string]any{"project": q.Project, "scan": scan, "ids": input.IDs})
}
