package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type runtimePart struct {
	archive, dir, marker string
}

var (
	runtimeCode = runtimePart{runtimeCodeArchive, "runtime", ".code.sha256"}
	runtimeDeps = runtimePart{runtimeDepsArchive, "node_modules", ".deps.sha256"}
)

func runtimeFileMatches(path, digest string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	return err == nil && hex.EncodeToString(hash.Sum(nil)) == digest
}

func (part runtimePart) reuse(ctx context.Context, source, build, digest string) bool {
	if source == "" {
		return false
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return false
	}
	defer root.Close()
	marker, err := root.ReadFile(part.marker)
	fields := strings.Fields(string(marker))
	if err != nil || len(fields) != 2 || fields[0] != digest || len(fields[1]) != 64 {
		return false
	}
	info, err := root.Lstat(part.dir)
	if err != nil || !info.IsDir() {
		return false
	}
	dest := filepath.Join(build, part.dir)
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		return false
	}
	copied := false
	defer func() {
		if !copied {
			_ = os.RemoveAll(dest)
		}
	}()
	err = fs.WalkDir(root.FS(), part.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		target := filepath.Join(build, filepath.FromSlash(path))
		if entry.IsDir() {
			return os.Mkdir(target, 0700)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("无效的缓存文件 %q", path)
		}
		file, err := root.FS().Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600|info.Mode()&0100)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, file)
		return errors.Join(err, out.Close())
	})
	if err != nil {
		return false
	}
	tree, err := part.treeDigest(build)
	if err != nil || hex.EncodeToString(tree[:]) != fields[1] {
		return false
	}
	copied = os.WriteFile(filepath.Join(build, part.marker), marker, 0600) == nil
	return copied
}

func (part runtimePart) treeDigest(build string) ([sha256.Size]byte, error) {
	root, err := os.OpenRoot(build)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer root.Close()
	return installTreeDigest(root, part.dir)
}

func (part runtimePart) extract(ctx context.Context, archive, build, digest string) error {
	if !runtimeFileMatches(archive, digest) {
		return fmt.Errorf("安装包 %s 的 SHA-256 校验失败", part.archive)
	}
	if err := extractRuntimePart(ctx, archive, build, part.dir); err != nil {
		return fmt.Errorf("解包 %s 失败（%w）", part.archive, err)
	}
	tree, err := part.treeDigest(build)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(build, part.marker), fmt.Appendf(nil, "%s %x\n", digest, tree), 0600)
}

func stageInstallerRuntime(ctx context.Context, location installation, stage, name, digest string) error {
	part := runtimeCode
	switch name {
	case "deps":
		part = runtimeDeps
	case "code":
	default:
		return errors.New("无效的拆分运行时组件")
	}
	stage = filepath.Clean(stage)
	build := filepath.Join(stage, "release")
	if len(digest) != 64 || !releaseDigest.MatchString(digest) || installStagePID(filepath.Base(stage)) == 0 ||
		!filepath.IsAbs(stage) || !samePath(filepath.Dir(stage), location.root) {
		return errors.New("无效的拆分运行时暂存参数")
	}
	for _, path := range []string{stage, build} {
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			return errors.New("无效的拆分运行时暂存目录")
		}
	}
	archive := filepath.Join(stage, part.archive)
	if _, err := os.Stat(archive); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		installStatus("正在校验并解压 %s", "Verifying and extracting %s", part.archive)
		return part.extract(ctx, archive, build, digest)
	}
	// A missing/corrupt current pointer or cache just means the script needs to fetch this part.
	installStatus("正在检查本地缓存 %s", "Checking the local cache for %s", part.archive)
	current, _ := location.currentRelease()
	if part.reuse(ctx, current.Path, build, digest) {
		installStatus("复用已校验的本地组件 %s", "Reusing the verified local component %s", part.archive)
	}
	return ctx.Err()
}
