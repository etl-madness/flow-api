# WinGet Packaging (`ETLMadness.GoFlowAPI`)

Running [`../scripts/Build-Windows.ps1`](../scripts/Build-Windows.ps1) (on Windows) or [`../scripts/build-windows.sh`](../scripts/build-windows.sh) (on Linux/macOS/FreeBSD) automatically builds Windows artifacts and generates a complete multi-file **WinGet 1.6.0** manifest directory under:

```text
packaging/dist/winget/e/ETLMadness/GoFlowAPI/<version>/
├── ETLMadness.GoFlowAPI.yaml
├── ETLMadness.GoFlowAPI.installer.yaml
└── ETLMadness.GoFlowAPI.locale.en-US.yaml
```

*(Notice the path `manifests/e/ETLMadness/GoFlowAPI/<version>/` matches the exact directory hierarchy required by [`microsoft/winget-pkgs`](https://github.com/microsoft/winget-pkgs).)*

---

## Supported Installers in the Manifest

1. **Portable `.zip` (`InstallerType: zip` + `NestedInstallerType: portable`)**
   - Always built with zero external dependencies (supports both user and machine WinGet scopes automatically).
   - Extracts into `%LOCALAPPDATA%\Microsoft\WinGet\Packages\ETLMadness.GoFlowAPI_...` (or `%ProgramFiles%\WinGet\Packages\...` with `--scope machine`), exposes `go-flowAPI` via WinGet `Links` (at the end of `PATH`), and includes `share\services\windows\Install-GoFlowAPIService.ps1` + SQL initialization scripts (`share\sql\*.sql`).

2. **Windows Installer `.msi` (`InstallerType: wix`)**
   - Builds separate `Scope: machine` and `Scope: user` MSI installers for each architecture when WiX (`wix` or WiX v3 `candle/light`) is installed.
   - The machine MSI retains its existing upgrade identity, installs under `C:\Program Files\ETL Madness\Flow API\`, and appends its `bin\` directory to the end of the machine `PATH`.
   - The current-user MSI installs under `%LOCALAPPDATA%\Programs\ETL Madness\Flow API\` without elevation and appends its `bin\` directory to the end of the current user's `PATH`. Scope-specific upgrade identities prevent cross-scope upgrades. Switching scopes requires installing the other package and uninstalling the original explicitly.

---

## Validating, Testing & Registering the Windows Service Locally

```powershell
# 1. Build Windows .zip, .msi (if WiX installed), and WinGet manifests
.\packaging\scripts\Build-Windows.ps1 -Format all -Arch amd64

# 2. Validate WinGet manifest schema & rules
winget validate --manifest .\packaging\dist\winget\e\ETLMadness\GoFlowAPI\1.3.2\

# 3. Enable local manifest installs (one-time admin setting) & test install
winget settings --enable LocalManifestFiles
winget install --manifest .\packaging\dist\winget\e\ETLMadness\GoFlowAPI\1.3.2\ --scope user --installer-type wix

# Or select the machine MSI (requires an elevated shell)
winget install --manifest .\packaging\dist\winget\e\ETLMadness\GoFlowAPI\1.3.2\ --scope machine --installer-type wix

# 4. (Optional, Elevated PowerShell) Register & start the native Windows Service ('GoFlowAPI'):
& "C:\Program Files\ETL Madness\Flow API\share\services\windows\Install-GoFlowAPIService.ps1" -Start
```

The service command above assumes a machine MSI. For a current-user install,
replace its path with
`$env:LOCALAPPDATA\Programs\ETL Madness\Flow API\share\services\windows\Install-GoFlowAPIService.ps1`.
Registering the Windows service is a separate machine-level operation and still
requires elevation, including when the API files were installed with the current-user MSI.

---

## Prerequisites to Build `.msi`

If WiX is not yet installed on Windows, install WiX v5/v6 via the .NET SDK in one command:

```powershell
dotnet tool install --global wix
```

Or via Chocolatey:

```powershell
choco install wixtoolset -y
```

The Unix cross-build script requires WiX `wix` to produce the two scoped MSIs. It does not use `wixl`, because the user installer requires scope-specific PATH and registry entries.
