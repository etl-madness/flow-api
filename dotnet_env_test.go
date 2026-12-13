package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureDotnetRuntimeEnv_LeavesDotnetCLIHomeUnsetForPerJobIsolation(t *testing.T) {
	dataDir := t.TempDir()
	blockingFile := filepath.Join(t.TempDir(), "blocked_home")
	if err := os.WriteFile(blockingFile, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}

	homeKey := dotnetHomeEnvKey()
	t.Setenv(homeKey, blockingFile)
	t.Setenv("DOTNET_CLI_HOME", "")
	t.Setenv("NUGET_PACKAGES", "")
	t.Setenv("DOTNET_SKIP_FIRST_TIME_EXPERIENCE", "")
	t.Setenv("DOTNET_NOLOGO", "")
	t.Setenv("DOTNET_CLI_TELEMETRY_OPTOUT", "")

	gotHome := ensureDotnetRuntimeEnv(dataDir)
	wantHome := filepath.Join(dataDir, ".dotnet-daemon")
	if gotHome != wantHome {
		t.Fatalf("resolvedHome = %q; want %q", gotHome, wantHome)
	}
	if got := os.Getenv(homeKey); got != wantHome {
		t.Fatalf("%s = %q; want %q", homeKey, got, wantHome)
	}
	if got := os.Getenv("DOTNET_CLI_HOME"); got != "" {
		t.Fatalf("expected DOTNET_CLI_HOME to remain unset so flow uses per-job workDir, got %q", got)
	}
	if got := os.Getenv("NUGET_PACKAGES"); got != "" {
		t.Fatalf("expected NUGET_PACKAGES to remain unset unless explicitly overridden, got %q", got)
	}
	if os.Getenv("DOTNET_SKIP_FIRST_TIME_EXPERIENCE") != "1" ||
		os.Getenv("DOTNET_NOLOGO") != "1" ||
		os.Getenv("DOTNET_CLI_TELEMETRY_OPTOUT") != "1" {
		t.Fatalf("expected non-interactive DOTNET_* defaults to be set")
	}
}
