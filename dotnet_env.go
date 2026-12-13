package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func dotnetHomeEnvKey() string {
	if runtime.GOOS == "windows" {
		return "USERPROFILE"
	}
	return "HOME"
}

func isWritableDotnetSubdir(baseDir string) bool {
	trimmed := strings.TrimSpace(baseDir)
	if trimmed == "" {
		return false
	}
	cleaned := filepath.Clean(trimmed)
	if runtime.GOOS != "windows" {
		switch cleaned {
		case "/", "/nonexistent", "/var/empty", "/dev/null":
			return false
		}
	}
	dotnetDir := filepath.Join(cleaned, ".dotnet")
	if err := os.MkdirAll(dotnetDir, 0700); err != nil {
		return false
	}
	probe, err := os.CreateTemp(dotnetDir, ".flow_probe_*")
	if err != nil {
		return false
	}
	probePath := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probePath)
	return true
}

func appendPathIfDirExists(dir string) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return
	}
	info, err := os.Stat(trimmed)
	if err != nil || !info.IsDir() {
		return
	}
	curPath := os.Getenv("PATH")
	for _, part := range filepath.SplitList(curPath) {
		if runtime.GOOS == "windows" {
			if strings.EqualFold(filepath.Clean(part), filepath.Clean(trimmed)) {
				return
			}
		} else if filepath.Clean(part) == filepath.Clean(trimmed) {
			return
		}
	}
	if curPath == "" {
		_ = os.Setenv("PATH", trimmed)
	} else {
		_ = os.Setenv("PATH", curPath+string(os.PathListSeparator)+trimmed)
	}
}

// ensureDotnetRuntimeEnv configures non-interactive .NET CLI flags, appends standard
// dotnet-script tool locations to PATH, and ensures the daemon's fallback HOME is not
// '/' or unwritable. DOTNET_CLI_HOME and NUGET_PACKAGES are intentionally left unset
// unless explicitly configured by the operator so that flow confines them inside each
// pipeline run's temporary <data-dir>/<user_login>/<pid>-<run_id>/.dotnet_home directory.
func ensureDotnetRuntimeEnv(dataDir string) string {
	homeKey := dotnetHomeEnvKey()
	origHome := strings.TrimSpace(os.Getenv(homeKey))

	resolvedHome := origHome
	if !isWritableDotnetSubdir(origHome) {
		var candidates []string
		if strings.TrimSpace(dataDir) != "" {
			if info, err := os.Stat(dataDir); err == nil && info.IsDir() {
				candidates = append(candidates, filepath.Join(dataDir, ".dotnet-daemon"))
			}
		}
		if uid := os.Getuid(); uid >= 0 {
			candidates = append(candidates, filepath.Join(os.TempDir(), fmt.Sprintf("flow-dotnet-%d", uid)))
		} else {
			candidates = append(candidates, filepath.Join(os.TempDir(), "flow-dotnet"))
		}
		for _, cand := range candidates {
			if isWritableDotnetSubdir(cand) {
				resolvedHome = filepath.Clean(cand)
				_ = os.Setenv(homeKey, resolvedHome)
				break
			}
		}
	}

	if origHome != "" {
		appendPathIfDirExists(filepath.Join(origHome, ".dotnet", "tools"))
	}
	if resolvedHome != "" && resolvedHome != origHome {
		appendPathIfDirExists(filepath.Join(resolvedHome, ".dotnet", "tools"))
	}
	if runtime.GOOS != "windows" {
		appendPathIfDirExists("/opt/dotnet-tools")
		appendPathIfDirExists("/usr/local/bin")
	}

	if strings.TrimSpace(os.Getenv("DOTNET_SKIP_FIRST_TIME_EXPERIENCE")) == "" {
		_ = os.Setenv("DOTNET_SKIP_FIRST_TIME_EXPERIENCE", "1")
	}
	if strings.TrimSpace(os.Getenv("DOTNET_NOLOGO")) == "" {
		_ = os.Setenv("DOTNET_NOLOGO", "1")
	}
	if strings.TrimSpace(os.Getenv("DOTNET_CLI_TELEMETRY_OPTOUT")) == "" {
		_ = os.Setenv("DOTNET_CLI_TELEMETRY_OPTOUT", "1")
	}
	if strings.TrimSpace(os.Getenv("MSBUILDDISABLENODEREUSE")) == "" {
		_ = os.Setenv("MSBUILDDISABLENODEREUSE", "1")
	}
	if strings.TrimSpace(os.Getenv("DOTNET_CLI_DO_NOT_USE_MSBUILD_SERVER")) == "" {
		_ = os.Setenv("DOTNET_CLI_DO_NOT_USE_MSBUILD_SERVER", "1")
	}

	return resolvedHome
}
