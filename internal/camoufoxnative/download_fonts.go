package camoufoxnative

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

func camoufoxReleaseTag() string {
	return "v" + camoufoxRelease
}

func camoufoxBrowserDownloadURL(target string) string {
	return fmt.Sprintf("%s/%s/camoufox-%s-%s.tar.zst", camoufoxDownloadBaseURL, camoufoxReleaseTag(), camoufoxRelease, target)
}

// camoufoxWinFontsDownloadURL 返回独立 Windows 指纹字体分包的下载地址
func camoufoxWinFontsDownloadURL() string {
	return fmt.Sprintf("%s/%s/%s", camoufoxDownloadBaseURL, camoufoxWinFontsRelease, camoufoxWinFontsAsset)
}

func camoufoxWinFontsDir(runtimeDir string) string {
	return filepath.Join(runtimeDir, "camoufox-win-fonts", camoufoxWinFontsRelease)
}

// manualDownloadHint 构造下载失败后的手动下载指引：Windows 提示主包，Linux 与 macOS 同时提示浏览器主包与 Windows 字体分包的地址与解压目录
func manualDownloadHint(err error, browserAddress string, browserRoot string, hostOS string) error {
	if hostOS == "linux" || hostOS == "darwin" {
		fontsRoot := camoufoxWinFontsDir(filepath.Dir(browserRoot))
		return fmt.Errorf("%w；在 .env 的 PROXY 设置能访问 GitHub 的代理后重试，或手动下载 %s 解压到 %s，并下载 %s 解压到 %s", err, browserAddress, browserRoot, camoufoxWinFontsDownloadURL(), fontsRoot)
	}
	return fmt.Errorf("%w；在 .env 的 PROXY 设置能访问 GitHub 的代理后重试，或手动下载 %s 解压到 %s", err, browserAddress, browserRoot)
}

// windowsFontsDirForExecutable 返回可执行文件所在浏览器包应存放 Windows 字体的目录
func windowsFontsDirForExecutable(executable string, hostOS string) string {
	switch hostOS {
	case "linux":
		return filepath.Join(filepath.Dir(executable), "fonts")
	case "darwin":
		return filepath.Join(filepath.Dir(filepath.Dir(executable)), "Resources", "fonts")
	default:
		return ""
	}
}

// hasWindowsFontsInDir 检查指定浏览器字体目录是否已备齐 Windows 指纹字体；非 Linux/macOS 直接返回 true
func hasWindowsFontsInDir(fontsDir string, hostOS string) bool {
	switch hostOS {
	case "linux":
		data, err := os.ReadFile(filepath.Join(fontsDir, "groups.json"))
		if err != nil {
			return false
		}
		var groups struct {
			ReadBy map[string][]string `json:"readBy"`
		}
		if err := json.Unmarshal(data, &groups); err != nil || len(groups.ReadBy["win"]) == 0 {
			return false
		}
		for _, group := range groups.ReadBy["win"] {
			entries, err := os.ReadDir(filepath.Join(fontsDir, group))
			if err != nil || len(entries) == 0 {
				return false
			}
		}
		return true
	case "darwin":
		if _, err := os.Stat(filepath.Join(fontsDir, "TwemojiMozilla.ttf")); err != nil {
			return false
		}
		entries, err := os.ReadDir(fontsDir)
		return err == nil && len(entries) >= 2
	default:
		return true
	}
}

// ensureExecutableWindowsFonts 在 Linux 与 macOS 上按需补齐已有浏览器缺失的 Windows 指纹字体
func ensureExecutableWindowsFonts(ctx context.Context, executable string, proxy string, hostOS string) error {
	if hostOS != "linux" && hostOS != "darwin" {
		return nil
	}
	dstFonts := windowsFontsDirForExecutable(executable, hostOS)
	if hasWindowsFontsInDir(dstFonts, hostOS) {
		return nil
	}
	root, err := camoufoxInstallRoot()
	if err != nil {
		return err
	}
	fontsRoot, err := ensureWindowsFonts(ctx, filepath.Dir(root), proxy)
	if err != nil {
		return err
	}
	return linkWindowsFontsToDir(fontsRoot, dstFonts, hostOS)
}

// ensureWindowsFonts 定位或下载并解压 Linux 与 macOS 跨版本复用的 Windows 指纹字体分包
func ensureWindowsFonts(ctx context.Context, runtimeDir string, proxy string) (string, error) {
	fontsRoot := camoufoxWinFontsDir(runtimeDir)
	if _, err := os.Stat(filepath.Join(fontsRoot, "groups.json")); err == nil {
		if _, err := os.Stat(filepath.Join(fontsRoot, "TwemojiMozilla.ttf")); err == nil {
			return fontsRoot, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(fontsRoot), 0o755); err != nil {
		return "", fmt.Errorf("创建 Camoufox 字体目录: %w", err)
	}
	partPath := filepath.Join(runtimeDir, camoufoxWinFontsAsset+".part")
	address := camoufoxWinFontsDownloadURL()
	if err := downloadCamoufoxArchive(ctx, address, partPath, proxy); err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		if target, targetErr := camoufoxTarget(); targetErr == nil {
			return "", manualDownloadHint(err, camoufoxBrowserDownloadURL(target), filepath.Join(runtimeDir, "camoufox"), "linux")
		}
		return "", fmt.Errorf("%w；在 .env 的 PROXY 设置能访问 GitHub 的代理后重试，或手动下载 %s 解压到 %s", err, address, fontsRoot)
	}
	if camoufoxWinFontsSHA256 == "" {
		if ctx.Err() == nil {
			os.Remove(partPath)
		}
		return "", fmt.Errorf("校验 Camoufox 压缩包: 缺少字体分包校验值")
	}
	if err := verifyCamoufoxArchive(ctx, partPath, camoufoxWinFontsSHA256); err != nil {
		if ctx.Err() == nil {
			os.Remove(partPath)
		}
		return "", err
	}
	staging, err := os.MkdirTemp(filepath.Dir(fontsRoot), ".fonts-stage-*")
	if err != nil {
		return "", fmt.Errorf("创建 Camoufox 字体临时目录: %w", err)
	}
	defer os.RemoveAll(staging)
	if err := extractCamoufoxArchive(ctx, partPath, staging); err != nil {
		if ctx.Err() == nil {
			os.Remove(partPath)
		}
		return "", err
	}
	if _, err := os.Stat(filepath.Join(staging, "groups.json")); err != nil {
		return "", fmt.Errorf("Camoufox 字体分包缺少 groups.json: %w", err)
	}
	if _, err := os.Stat(filepath.Join(staging, "TwemojiMozilla.ttf")); err != nil {
		return "", fmt.Errorf("Camoufox 字体分包缺少 TwemojiMozilla.ttf: %w", err)
	}
	if err := os.RemoveAll(fontsRoot); err != nil {
		return "", fmt.Errorf("清理旧 Camoufox 字体目录: %w", err)
	}
	if err := os.Rename(staging, fontsRoot); err != nil {
		return "", fmt.Errorf("发布 Camoufox 字体目录: %w", err)
	}
	os.Remove(partPath)
	return fontsRoot, nil
}

// linkWindowsFonts 将共享 Windows 字体分包硬链接（失败时回退复制）到浏览器目录
// Linux 保留分组目录与 groups.json，macOS 扁平放入 Resources/fonts
func linkWindowsFonts(fontsRoot string, browserDir string, hostOS string) error {
	switch hostOS {
	case "linux":
		return linkWindowsFontsToDir(fontsRoot, filepath.Join(browserDir, "fonts"), hostOS)
	case "darwin":
		return linkWindowsFontsToDir(fontsRoot, filepath.Join(browserDir, "Camoufox.app", "Contents", "Resources", "fonts"), hostOS)
	default:
		return nil
	}
}

// linkWindowsFontsToDir 将共享 Windows 字体分包硬链接（不支持硬链接时回退复制）到目标字体目录，最后写入完整性标记文件
func linkWindowsFontsToDir(fontsRoot string, dstFonts string, hostOS string) error {
	switch hostOS {
	case "linux":
		var groupsSrc string
		err := filepath.WalkDir(fontsRoot, func(src string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(fontsRoot, src)
			if err != nil || rel == "." {
				return err
			}
			if rel == "groups.json" {
				groupsSrc = src
				return nil
			}
			dst := filepath.Join(dstFonts, rel)
			if entry.IsDir() {
				return os.MkdirAll(dst, 0o755)
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			if rel == "TwemojiMozilla.ttf" {
				if _, err := os.Stat(dst); err == nil {
					return nil
				}
			}
			_ = os.Remove(dst)
			return linkOrCopyFile(src, dst)
		})
		if err != nil {
			return err
		}
		if groupsSrc != "" {
			if err := os.MkdirAll(dstFonts, 0o755); err != nil {
				return err
			}
			dst := filepath.Join(dstFonts, "groups.json")
			_ = os.Remove(dst)
			return linkOrCopyFile(groupsSrc, dst)
		}
		return nil
	case "darwin":
		if err := os.MkdirAll(dstFonts, 0o755); err != nil {
			return err
		}
		var twemojiSrc string
		err := filepath.WalkDir(fontsRoot, func(src string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() || !entry.Type().IsRegular() {
				return walkErr
			}
			name := entry.Name()
			if name == "groups.json" {
				return nil
			}
			if name == "TwemojiMozilla.ttf" {
				twemojiSrc = src
				return nil
			}
			dst := filepath.Join(dstFonts, name)
			_ = os.Remove(dst)
			return linkOrCopyFile(src, dst)
		})
		if err != nil {
			return err
		}
		if twemojiSrc != "" {
			dst := filepath.Join(dstFonts, "TwemojiMozilla.ttf")
			_ = os.Remove(dst)
			return linkOrCopyFile(twemojiSrc, dst)
		}
		return nil
	default:
		return nil
	}
}

func linkOrCopyFile(src string, dst string) error {
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("读取字体 %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("写入字体 %s: %w", dst, err)
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if err := firstError(copyErr, closeErr); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("复制字体 %s: %w", dst, err)
	}
	return nil
}
