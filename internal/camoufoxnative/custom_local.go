package camoufoxnative

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

func DetectLocalInstallations() LocalCatalog {
	return detectLocalInstallationsForOS(runtime.GOOS)
}

func detectLocalInstallationsForOS(hostOS string) LocalCatalog {
	catalog := LocalCatalog{
		BuiltinVersion: camoufoxRelease,
		FirefoxMajor:   camoufoxFirefoxMajor,
		Installations:  make([]LocalInstallation, 0),
	}
	seen := make(map[string]struct{})
	addCandidate := func(path string, source string) {
		if path == "" {
			return
		}
		exe, build, err := validateExecutablePathForOS(path, hostOS)
		if err != nil {
			return
		}
		key := exe
		if hostOS == "windows" {
			key = normalizeWindowsPath(exe)
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		catalog.Installations = append(catalog.Installations, LocalInstallation{
			Path:                exe,
			Dir:                 filepath.Dir(exe),
			Version:             build.Version,
			Source:              source,
			Builtin:             build.Builtin,
			SameMajor:           build.SameMajor,
			FirefoxMajor:        build.FirefoxMajor,
			Warning:             build.Warning,
			UnavailableFeatures: build.UnavailableFeatures,
		})
	}
	scanSubdirs := func(parent string, source string) {
		if parent == "" {
			return
		}
		addCandidate(parent, source)
		entries, err := os.ReadDir(parent)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			addCandidate(filepath.Join(parent, entry.Name()), source)
		}
	}

	// 1. 本产品 runtime/camoufox 与 runtime/camoufox-versions
	var runtimeDirs []string
	if abs, err := filepath.Abs("runtime"); err == nil {
		runtimeDirs = append(runtimeDirs, abs)
	}
	if self, err := os.Executable(); err == nil {
		if abs, err := filepath.Abs(filepath.Join(filepath.Dir(self), "runtime")); err == nil && !slices.Contains(runtimeDirs, abs) {
			runtimeDirs = append(runtimeDirs, abs)
		}
	}
	for _, runtimeDir := range runtimeDirs {
		addCandidate(filepath.Join(runtimeDir, "camoufox"), "builtin")
		scanSubdirs(filepath.Join(runtimeDir, camoufoxVersionsDirName), "managed_version")
	}

	// 2. CAMOUFOX_INSTALL_DIR（camoufox-js 等工具自定义目录）
	if envDir := strings.TrimSpace(os.Getenv("CAMOUFOX_INSTALL_DIR")); envDir != "" {
		scanSubdirs(envDir, "env")
	}

	// 3. Python 与 npm 包的默认下载目录（各版本在 browsers/<来源>/<版本>）与 Playwright 缓存目录
	for _, dir := range camoufoxDefaultCacheDirs(hostOS) {
		scanSubdirs(dir, "camoufox_cache")
		scanSubdirs(filepath.Join(dir, "versions"), "camoufox_cache")
		sources, _ := filepath.Glob(filepath.Join(dir, "browsers", "*"))
		for _, source := range sources {
			scanSubdirs(source, "camoufox_cache")
		}
	}
	for _, dir := range playwrightDefaultCacheDirs(hostOS) {
		scanSubdirs(dir, "playwright_cache")
	}

	// 4. 系统 PATH
	for _, name := range camoufoxExecutableNames(hostOS) {
		if found, err := exec.LookPath(name); err == nil {
			addCandidate(found, "path")
		}
	}
	return catalog
}

func camoufoxDefaultCacheDirs(hostOS string) []string {
	var dirs []string
	for _, name := range camoufoxNames {
		switch hostOS {
		case "windows":
			if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
				dirs = append(dirs, filepath.Join(local, name, name, "Cache"))
			}
		case "darwin":
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				dirs = append(dirs, filepath.Join(home, "Library", "Caches", name))
			}
		default:
			if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
				dirs = append(dirs, filepath.Join(xdg, name))
			} else if home, err := os.UserHomeDir(); err == nil && home != "" {
				dirs = append(dirs, filepath.Join(home, ".cache", name))
			}
		}
	}
	return dirs
}

func playwrightDefaultCacheDirs(hostOS string) []string {
	var dirs []string
	if env := strings.TrimSpace(os.Getenv("PLAYWRIGHT_BROWSERS_PATH")); env != "" && env != "0" {
		dirs = append(dirs, env)
	}
	switch hostOS {
	case "windows":
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			dirs = append(dirs, filepath.Join(local, "ms-playwright"))
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, "Library", "Caches", "ms-playwright"))
		}
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
			dirs = append(dirs, filepath.Join(xdg, "ms-playwright"))
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, ".cache", "ms-playwright"))
		}
	}
	return dirs
}
