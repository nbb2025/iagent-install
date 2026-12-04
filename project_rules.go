package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Read rules through the same confined root as the file tools.
func projectRules(root *os.Root, target string, nested bool) (string, error) {
	dir, err := relPath(target)
	if err != nil {
		return "", err
	}
	var dirs []string
	if !nested {
		dirs = []string{"."}
	}
	if dir != "." {
		prefix := "."
		for _, part := range strings.Split(dir, string(filepath.Separator)) {
			prefix = filepath.Join(prefix, part)
			dirs = append(dirs, prefix)
		}
	}
	var out strings.Builder
	for _, directory := range dirs {
		if out.Len() >= 32*1024 {
			break
		}
		for _, name := range []string{"AGENTS.override.md", "AGENTS.md"} {
			path := filepath.Join(directory, name)
			info, err := root.Stat(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				// A symlink to another project must not import rules from it.
				link, linkErr := root.Lstat(path)
				if linkErr == nil && link.Mode()&fs.ModeSymlink != 0 {
					continue
				}
				return "", err
			}
			if !info.Mode().IsRegular() {
				continue
			}
			file, err := root.Open(path)
			if err != nil {
				return "", err
			}
			body, err := io.ReadAll(io.LimitReader(file, int64(32*1024-out.Len())))
			file.Close()
			if err != nil {
				return "", err
			}
			text := strings.TrimSpace(strings.ToValidUTF8(string(body), "�"))
			if text == "" {
				continue
			}
			out.WriteString("\n[" + filepath.ToSlash(path) + "]\n" + text + "\n")
			if info.Size() > int64(len(body)) {
				out.WriteString("[项目规则过长，仅加载前段]\n")
			}
			break
		}
	}
	return out.String(), nil
}
