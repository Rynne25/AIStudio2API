package camoufoxnative

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/klauspost/compress/zstd"
)

func extractCamoufoxArchive(ctx context.Context, archivePath string, destination string) error {
	return extractCamoufoxArchiveWithOmniDeflate(ctx, archivePath, destination, false)
}

// extractCamoufoxArchiveWithOmniDeflate 流式解压 .tar.zst
// recompressOmni 为真时先将 omni.ja 落盘至临时文件再以有界并行流水线重压为 ZIP_DEFLATED，并在解码器离开栈帧后立即归还系统内存
func extractCamoufoxArchiveWithOmniDeflate(ctx context.Context, archivePath string, destination string, recompressOmni bool) error {
	pending, err := extractCamoufoxArchiveBody(ctx, archivePath, destination, recompressOmni)
	if recompressOmni {
		// 先释放 zstd 滑动窗口与 tar 解压缓冲，再执行 omni.ja 重压，避免两者内存峰值叠加
		debug.FreeOSMemory()
	}
	if err != nil {
		for _, item := range pending {
			_ = os.Remove(item.rawPath)
		}
		return err
	}
	if len(pending) > 0 {
		for idx, item := range pending {
			repackErr := writeParallelDeflateZipFile(ctx, item.rawPath, item.target, item.mode)
			_ = os.Remove(item.rawPath)
			if repackErr != nil {
				for _, rest := range pending[idx+1:] {
					_ = os.Remove(rest.rawPath)
				}
				debug.FreeOSMemory()
				return repackErr
			}
		}
		debug.FreeOSMemory()
	}
	return nil
}

type pendingOmniRepack struct {
	rawPath string
	target  string
	mode    os.FileMode
}

func extractCamoufoxArchiveBody(ctx context.Context, archivePath string, destination string, recompressOmni bool) ([]pendingOmniRepack, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("打开 Camoufox 压缩包: %w", err)
	}
	defer file.Close()
	decoder, err := zstd.NewReader(
		contextReader{ctx: ctx, reader: file},
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true),
	)
	if err != nil {
		return nil, fmt.Errorf("打开 Camoufox 压缩包: %w", err)
	}
	defer decoder.Close()
	reader := tar.NewReader(decoder)
	buffer := make([]byte, 256*1024)
	var pending []pendingOmniRepack
	for {
		if err := ctx.Err(); err != nil {
			return pending, err
		}
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return pending, ctx.Err()
		}
		if err != nil {
			if ctx.Err() != nil {
				return pending, ctx.Err()
			}
			return pending, fmt.Errorf("打开 Camoufox 压缩包: %w", err)
		}
		target, isRoot, err := safeArchiveTarget(destination, header.Name)
		if err != nil {
			return pending, err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			mode := header.FileInfo().Mode().Perm()
			if mode == 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(target, mode|0o700); err != nil {
				return pending, err
			}
		case tar.TypeReg:
			if isRoot {
				return pending, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return pending, err
			}
			mode := header.FileInfo().Mode().Perm()
			if mode == 0 {
				mode = 0o644
			}
			if recompressOmni && isCamoufoxOmniPath(header.Name) {
				rawPath := target + ".raw.tmp"
				if err := extractCamoufoxFile(ctx, reader, header.Name, rawPath, 0o600, buffer); err != nil {
					_ = os.Remove(rawPath)
					return pending, err
				}
				pending = append(pending, pendingOmniRepack{rawPath: rawPath, target: target, mode: mode})
				continue
			}
			if err := extractCamoufoxFile(ctx, reader, header.Name, target, mode, buffer); err != nil {
				return pending, err
			}
		case tar.TypeSymlink:
			if isRoot || !safeSymlinkTarget(destination, target, header.Linkname) {
				return pending, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return pending, err
			}
			_ = os.Remove(target)
			if err := os.Symlink(header.Linkname, target); err != nil {
				return pending, fmt.Errorf("解压 Camoufox %s: %w", header.Name, err)
			}
		case tar.TypeLink:
			linkTarget, linkIsRoot, err := safeArchiveTarget(destination, header.Linkname)
			if isRoot || err != nil || linkIsRoot {
				return pending, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return pending, err
			}
			_ = os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				return pending, fmt.Errorf("解压 Camoufox %s: %w", header.Name, err)
			}
		default:
			return pending, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
		}
	}
}

// safeArchiveTarget 校验压缩包条目路径位于 destination 之内，拒绝绝对路径与越界父目录
func safeArchiveTarget(destination string, name string) (string, bool, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return "", false, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", name)
	}
	local := filepath.FromSlash(name)
	if filepath.IsAbs(local) || filepath.VolumeName(local) != "" {
		return "", false, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", name)
	}
	target := filepath.Join(destination, local)
	relative, err := filepath.Rel(destination, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", false, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", name)
	}
	return target, relative == ".", nil
}

// safeSymlinkTarget 校验符号链接为相对路径且解析后不越出 destination
func safeSymlinkTarget(destination string, linkPath string, linkName string) bool {
	if linkName == "" || strings.HasPrefix(linkName, "/") || strings.HasPrefix(linkName, "\\") {
		return false
	}
	local := filepath.FromSlash(linkName)
	if filepath.IsAbs(local) || filepath.VolumeName(local) != "" {
		return false
	}
	resolved := filepath.Join(filepath.Dir(linkPath), local)
	relative, err := filepath.Rel(destination, resolved)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func extractCamoufoxFile(ctx context.Context, source io.Reader, name string, target string, mode os.FileMode, buffer []byte) error {
	targetFile, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(targetFile, contextReader{ctx: ctx, reader: source}, buffer)
	closeErr := targetFile.Close()
	if copyErr != nil || closeErr != nil {
		return fmt.Errorf("解压 Camoufox %s: %w", name, firstError(copyErr, closeErr))
	}
	return nil
}

// contextReader 在每次 Read 前检查 ctx 取消
type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (reader contextReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.reader.Read(buffer)
}

func firstError(values ...error) error {
	for _, err := range values {
		if err != nil {
			return err
		}
	}
	return nil
}
