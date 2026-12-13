param(
    [Parameter(Mandatory = $true)][string]$MachineMsi,
    [Parameter(Mandatory = $true)][string]$UserMsi,
    [string]$BaselineMachineMsi
)

$ErrorActionPreference = "Stop"
$installer = New-Object -ComObject WindowsInstaller.Installer

function Read-MsiRows {
    param($Database, [string]$Query, [int]$Columns)
    $view = $Database.OpenView($Query)
    $view.Execute() | Out-Null
    try {
        while ($record = $view.Fetch()) {
            $row = @()
            for ($i = 1; $i -le $Columns; $i++) {
                $row += $record.StringData($i)
            }
            ,$row
        }
    } finally {
        $view.Close() | Out-Null
    }
}

function Read-Msi {
    param([string]$Path)
    $database = $installer.OpenDatabase((Resolve-Path $Path).Path, 0)
    $properties = @{}
    foreach ($row in Read-MsiRows $database 'SELECT `Property`, `Value` FROM `Property`' 2) {
        $properties[$row[0]] = $row[1]
    }
    $directories = @{}
    foreach ($row in Read-MsiRows $database 'SELECT `Directory`, `Directory_Parent`, `DefaultDir` FROM `Directory`' 3) {
        $directories[$row[0]] = @($row[1], $row[2])
    }
    $components = @{}
    foreach ($row in Read-MsiRows $database 'SELECT `Component`, `ComponentId` FROM `Component`' 2) {
        $components[$row[0]] = $row[1]
    }
    $environment = @(Read-MsiRows $database 'SELECT `Name`, `Value` FROM `Environment`' 2)
    return @{ Database = $database; Properties = $properties; Directories = $directories; Components = $components; Environment = $environment }
}

function Assert-DirectoryChain {
    param($Directories, [string[]]$Expected)
    for ($i = 0; $i -lt $Expected.Count - 1; $i++) {
        if (-not $Directories.ContainsKey($Expected[$i]) -or $Directories[$Expected[$i]][0] -ne $Expected[$i + 1]) {
            throw "Unexpected directory parent for $($Expected[$i])"
        }
    }
}

$machine = Read-Msi $MachineMsi
$user = Read-Msi $UserMsi
if ($machine.Properties.ALLUSERS -ne "1" -or $user.Properties.ALLUSERS) {
    throw "MSI installation contexts are incorrect."
}
if ($machine.Properties.ProductCode -eq $user.Properties.ProductCode -or
    $machine.Properties.UpgradeCode -eq $user.Properties.UpgradeCode) {
    throw "Machine and user product identities must differ."
}
Assert-DirectoryChain $user.Directories @("BinFolder", "INSTALLFOLDER", "VendorFolder", "UserProgramsFolder", "LocalAppDataFolder")
if ($user.Directories.UserProgramsFolder[1] -ne "Programs") {
    throw "User installation must be under LocalAppData\Programs."
}
if ($machine.Directories.VendorFolder[0] -notin @("ProgramFiles6432Folder", "ProgramFiles64Folder")) {
    throw "Machine installation must remain under Program Files."
}
foreach ($test in @(@($machine, "=-*PATH"), @($user, "=-PATH"))) {
    if ($test[0].Environment.Count -ne 1 -or $test[0].Environment[0][0] -ne $test[1] -or
        $test[0].Environment[0][1] -ne '[~];[BinFolder]') {
        throw "MSI PATH scope or append behavior is incorrect."
    }
}
foreach ($id in $machine.Components.Keys) {
    if (-not $user.Components.ContainsKey($id) -or $machine.Components[$id] -eq $user.Components[$id]) {
        throw "Component $id is missing or shares an identity across scopes."
    }
}
if ($machine.Components.Count -ne $user.Components.Count) {
    throw "Machine and user component sets differ."
}

$registry = @{}
foreach ($row in Read-MsiRows $user.Database 'SELECT `Registry`, `Root`, `Component_` FROM `Registry`' 3) {
    $registry[$row[0]] = @($row[1], $row[2])
}
foreach ($row in Read-MsiRows $user.Database 'SELECT `Component`, `Attributes`, `KeyPath` FROM `Component`' 3) {
    if (([int]$row[1] -band 4) -eq 0 -or -not $registry.ContainsKey($row[2]) -or
        $registry[$row[2]][0] -ne "1" -or $registry[$row[2]][1] -ne $row[0]) {
        throw "User component $($row[0]) must have its own HKCU registry key path."
    }
}

$removedDirectories = @(Read-MsiRows $user.Database 'SELECT `DirProperty` FROM `RemoveFile`' 1 | ForEach-Object { $_[0] })
foreach ($directory in @("BinFolder", "DocsFolder", "SqlFolder", "WinServicesFolder", "ServicesFolder", "Man1Folder", "Man5Folder", "ManFolder", "ShareFolder", "INSTALLFOLDER", "VendorFolder")) {
    if ($directory -notin $removedDirectories) { throw "Missing user directory cleanup for $directory." }
}
if ("UserProgramsFolder" -in $removedDirectories -or "LocalAppDataFolder" -in $removedDirectories) {
    throw "Shared user directories must not be removed."
}

if ($BaselineMachineMsi) {
    $baseline = Read-Msi $BaselineMachineMsi
    foreach ($id in $baseline.Components.Keys) {
        if ($machine.Components[$id] -ne $baseline.Components[$id]) {
            throw "Machine component $id changed identity from the baseline MSI."
        }
    }
    if ($machine.Properties.UpgradeCode -ne $baseline.Properties.UpgradeCode) {
        throw "Machine upgrade identity changed from the baseline MSI."
    }
}

$session = $installer.OpenPackage((Resolve-Path $UserMsi).Path)
foreach ($action in @("CostInitialize", "FileCost", "CostFinalize")) {
    $session.DoAction($action) | Out-Null
}
$expected = Join-Path $env:LOCALAPPDATA "Programs\ETL Madness\Flow API"
if ($session.TargetPath("INSTALLFOLDER").TrimEnd('\') -ine $expected.TrimEnd('\')) {
    throw "User MSI resolved to the wrong installation directory."
}
Write-Host "Windows MSI scope checks passed."
