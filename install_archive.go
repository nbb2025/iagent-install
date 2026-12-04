package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func runtimeArchivePath(name string) (string, error) {
	name = strings.TrimSuffix(strings.TrimPrefix(name, "./"), "/")
	top, _, _ := strings.Cut(name, "/")
	if top != "runtime" && top != "node_modules" {
		return "", fmt.Errorf("运行时包包含无效路径 %q", name)
	}
	return filepath.Localize(name)
}

func extractUpgradeRuntime(ctx context.Context, archive, build string) error {
	return extractRuntimePart(ctx, archive, build, "")
}

func extractRuntimePart(ctx context.Context, archive, build, top string) error {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer compressed.Close()
	root, err := os.OpenRoot(build)
	if err != nil {
		return err
	}
	defer root.Close()

	// The release packager dereferences symlinks and can emit hard links.
	type link struct{ source, dest string }
	var links []link
	reader := tar.NewReader(compressed)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, err := runtimeArchivePath(header.Name)
		if err != nil {
			return err
		}
		if top != "" && name != top && !strings.HasPrefix(name, top+string(filepath.Separator)) {
			return fmt.Errorf("拆分运行时包包含无效路径 %q", name)
		}
		if header.Typeflag == tar.TypeDir {
			if err := root.MkdirAll(name, 0700); err != nil {
				return err
			}
			continue
		}
		if err := root.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeReg:
			mode := 0600 | os.FileMode(header.Mode)&0100
			dest, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(dest, reader)
			if err = errors.Join(err, dest.Close()); err != nil {
				return err
			}
		case tar.TypeLink:
			source, err := runtimeArchivePath(header.Linkname)
			if err != nil {
				return err
			}
			if top != "" && !strings.HasPrefix(source, top+string(filepath.Separator)) {
				return fmt.Errorf("拆分运行时包包含无效链接 %q", header.Linkname)
			}
			links = append(links, link{source, name})
		default:
			return fmt.Errorf("运行时包包含不支持的文件条目 %q", header.Name)
		}
	}
	if _, err := io.Copy(io.Discard, compressed); err != nil {
		return err // Read the gzip trailer to validate the complete stream.
	}
	for _, link := range links {
		if info, err := root.Lstat(link.source); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("运行时包的硬链接目标无效 %q", link.source)
		}
		if err := root.Link(link.source, link.dest); err != nil {
			return err
		}
	}
	return nil
}

func (i installation) checkStagedUpgrade(next installRelease, stage string) error {
	root, err := os.OpenRoot(i.root)
	if err != nil {
		return err
	}
	defer root.Close()
	build := filepath.Join(filepath.Base(stage), "release")
	dest := filepath.Join("releases", filepath.Base(next.Path))
	return verifyExistingUpgrade(root, build, dest)
}

// An existing content-addressed directory might belong to an interrupted install.
// Reuse it only if it matches the release verified from the bound workbench.
func verifyExistingUpgrade(root *os.Root, build, dest string) error {
	info, err := root.Lstat(dest)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return fmt.Errorf("Agent 安装版本目录无效 %s", dest)
	}
	want, err := installTreeDigest(root, build, runtimeCode.marker, runtimeDeps.marker)
	if err != nil {
		return err
	}
	got, err := installTreeDigest(root, dest, runtimeCode.marker, runtimeDeps.marker)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("已缓存的 Agent 版本内容与工作台校验结果不一致 %s", dest)
	}
	return nil
}

func installTreeDigest(root *os.Root, name string, ignored ...string) ([sha256.Size]byte, error) {
	tree, err := root.OpenRoot(name)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer tree.Close()
	hash := sha256.New()
	buffer := make([]byte, 32<<10)
	err = fs.WalkDir(tree.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if slices.Contains(ignored, path) {
			return nil
		}
		if entry.IsDir() {
			fmt.Fprintf(hash, "dir %q\n", path)
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("Agent 版本目录包含无效文件 %q", path)
		}
		fmt.Fprintf(hash, "file %q %d %o\n", path, info.Size(), info.Mode()&0100)
		file, err := tree.FS().Open(path)
		if err != nil {
			return err
		}
		_, err = io.CopyBuffer(hash, struct{ io.Reader }{file}, buffer)
		return errors.Join(err, file.Close())
	})
	return [sha256.Size]byte(hash.Sum(nil)), err
}
