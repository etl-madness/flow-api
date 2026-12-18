<#
.SYNOPSIS
    Installs or updates the native Windows Service for ETL Madness FlowAPI.

.DESCRIPTION
    FlowAPI.exe natively implements the Windows Service Control Manager (SCM)
    dispatcher (no NSSM or third-party wrapper required).
    This script:
      1. Creates C:\ProgramData\ETL Madness\Flow API\{data,logs} and seeds flow-api.env if missing.
      2. Grants read/modify ACLs on C:\ProgramData\ETL Madness\Flow API\ to the chosen service account.
      3. Registers (or updates) the 'FlowAPI' Windows Service with automatic delayed start
         and automatic failure recovery (restart after 5s / 10s / 30s).
      4. Supports NT AUTHORITY\NetworkService (default), LocalSystem, gMSA (DOMAIN\gmsa$),
         or an Active Directory domain user (DOMAIN\svc_flowapi) for Windows Integrated SQL Auth.

.EXAMPLE
    # Run from an elevated (Administrator) PowerShell prompt:
    .\Install-FlowAPIService.ps1 -Start

.EXAMPLE
    # Run as an Active Directory domain user for Windows Integrated SQL Server Auth:
    $cred = Get-Credential "RSYSLAB\svc_flowapi"
    .\Install-FlowAPIService.ps1 -Credential $cred -Dsn "sqlserver://sqlhost.rsyslab.com:1433?database=FLOW_DB&trustServerCertificate=true" -Start
#>
[CmdletBinding()]
param(
    [string]$ServiceName = "FlowAPI",

    [string]$DisplayName = "ETL Madness FlowAPI Service",

    [string]$BinaryPath = "",

    [string]$ProgramDataDir = "$env:ProgramData\ETL Madness\Flow API",

    [string]$ListenAddr = ":8080",

    [string]$Dsn = "",

    [ValidateSet("NetworkService", "LocalSystem", "LocalService", "Custom")]
    [string]$BuiltInAccount = "NetworkService",

    [System.Management.Automation.PSCredential]$Credential = $null,

    [string]$GroupManagedServiceAccount = "",

    [switch]$Start
)

$ErrorActionPreference = "Stop"

$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) {
    throw "Administrator privileges are required to register or modify a Windows Service. Re-run in an elevated PowerShell prompt."
}

if ([string]::IsNullOrWhiteSpace($BinaryPath)) {
    $scriptRoot = Split-Path -Parent $MyInvocation.MyCommand.Path
    $relativeCandidate = Join-Path (Split-Path -Parent (Split-Path -Parent (Split-Path -Parent $scriptRoot))) "bin\FlowAPI.exe"
    $msiCandidate = "$env:ProgramFiles\ETL Madness\Flow API\bin\FlowAPI.exe"
    $cmdCandidate = Get-Command FlowAPI.exe -ErrorAction SilentlyContinue

    if (Test-Path $relativeCandidate) {
        $BinaryPath = (Resolve-Path $relativeCandidate).Path
    }
    elseif (Test-Path $msiCandidate) {
        $BinaryPath = $msiCandidate
    }
    elseif ($cmdCandidate) {
        $BinaryPath = $cmdCandidate.Source
    }
    else {
        throw "Could not locate FlowAPI.exe. Pass -BinaryPath 'C:\path\to\FlowAPI.exe'."
    }
}

if (-not (Test-Path $BinaryPath)) {
    throw "Binary not found at: $BinaryPath"
}

$dataDir = Join-Path $ProgramDataDir "data"
$defaultJobsDir = Join-Path $dataDir "jobs"
$logsDir = Join-Path $ProgramDataDir "logs"
$envFile = Join-Path $ProgramDataDir "flow-api.env"
$logFile = Join-Path $logsDir "flow-api.log"

New-Item -ItemType Directory -Path $ProgramDataDir, $dataDir, $defaultJobsDir, $logsDir -Force | Out-Null

if (-not (Test-Path $envFile)) {
    $defaultSqlite = ($dataDir -replace '\\', '/') + "/flow_api.db"
    $initialDsn = if ([string]::IsNullOrWhiteSpace($Dsn)) { "sqlite://$defaultSqlite" } else { $Dsn }
    $seedEnv = @"
# ETL Madness FlowAPI — Windows Service Environment Configuration
# Restart service after editing: Restart-Service -Name $ServiceName
FLOW_API_ADDR="$ListenAddr"
FLOW_API_DSN="$initialDsn"
FLOW_API_DEBUG="false"
# Mandatory per-job <user_login>\<pid>-<run_id> sandboxed workspace root (override via --data-dir)
FLOW_API_DATA_DIR="$defaultJobsDir"
# FLOW_SECURE_KEY=""
# Native HTTPS / mTLS & FlowUI SSO Assertion Public Key (generate via 'FlowAPI.exe -gen-sso-keys'):
# FLOW_API_TLS_CERT="C:\ProgramData\ETL Madness\Flow API\tls\api-server.crt"
# FLOW_API_TLS_KEY="C:\ProgramData\ETL Madness\Flow API\tls\api-server.key"
# FLOW_API_TLS_CLIENT_CA="C:\ProgramData\ETL Madness\Flow API\tls\internal-ca.crt"
# FLOW_API_TLS_REQUIRE_CLIENT_CERT="false"
# FLOW_API_TLS_MIN_VERSION="1.2"
# FLOW_API_TLS_SSO_ALLOWED_CNS="ui.example.com"
# FLOW_API_TLS_CRL_PATH="C:\ProgramData\ETL Madness\Flow API\tls\internal-ca.crl"
# FLOW_API_LOGIN_RATE_LIMIT="10"
# FLOW_API_LOGIN_RATE_WINDOW="1m"
# FLOW_API_DISABLE_SWAGGER="false"
# FLOW_API_JWT_SECRET=""
# FLOW_API_TOKEN_TTL="1h"
# FLOW_UI_SSO_PUBLIC_KEY=""
# FLOW_UI_SSO_PUBLIC_KEYS_FILE="C:\ProgramData\ETL Madness\Flow API\tls\sso-public-keys.json"
# AD_DOMAIN=""
"@
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
    [System.IO.File]::WriteAllText($envFile, $seedEnv, $utf8NoBom)
    Write-Host "[INFO] Created initial configuration file: $envFile"
}
elseif (-not [string]::IsNullOrWhiteSpace($Dsn)) {
    Write-Host "[INFO] Existing configuration file preserved at: $envFile (edit manually to change FLOW_API_DSN)"
}

# Determine service account identity for ACLs and sc.exe
$scObj = "NT AUTHORITY\NetworkService"
$aclIdentity = "NT AUTHORITY\NETWORK SERVICE"
$scPasswordArgs = @()

if ($Credential) {
    $scObj = $Credential.UserName
    if ($scObj -notmatch '\\' -and $scObj -notmatch '@') {
        $scObj = ".\$scObj"
    }
    $aclIdentity = $scObj
    $scPasswordArgs = @("password=", $Credential.GetNetworkCredential().Password)
}
elseif (-not [string]::IsNullOrWhiteSpace($GroupManagedServiceAccount)) {
    $scObj = $GroupManagedServiceAccount
    $aclIdentity = $GroupManagedServiceAccount
}
else {
    switch ($BuiltInAccount) {
        "NetworkService" { $scObj = "NT AUTHORITY\NetworkService"; $aclIdentity = "NT AUTHORITY\NETWORK SERVICE" }
        "LocalService" { $scObj = "NT AUTHORITY\LocalService"; $aclIdentity = "NT AUTHORITY\LOCAL SERVICE" }
        "LocalSystem" { $scObj = "LocalSystem"; $aclIdentity = "NT AUTHORITY\SYSTEM" }
    }
}

# Harden directory ACLs: Administrators, SYSTEM, and the service account
& icacls.exe $ProgramDataDir /grant "${aclIdentity}:(OI)(CI)M" | Out-Null

$binCmd = "`"$BinaryPath`" -service-name `"$ServiceName`" -env-file `"$envFile`" -log-file `"$logFile`""

$existing = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if ($existing) {
    if ($existing.Status -ne 'Stopped') {
        Write-Host "[INFO] Stopping existing service '$ServiceName'..."
        Stop-Service -Name $ServiceName -Force
        $existing.WaitForStatus('Stopped', [TimeSpan]::FromSeconds(25))
    }
    Write-Host "[INFO] Updating Windows Service '$ServiceName'..."
    & sc.exe config $ServiceName binPath= $binCmd start= delayed-auto DisplayName= $DisplayName obj= $scObj @scPasswordArgs | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "sc.exe config failed with exit code $LASTEXITCODE" }
}
else {
    Write-Host "[INFO] Creating Windows Service '$ServiceName'..."
    & sc.exe create $ServiceName binPath= $binCmd start= delayed-auto DisplayName= $DisplayName obj= $scObj @scPasswordArgs | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "sc.exe create failed with exit code $LASTEXITCODE" }
}

& sc.exe description $ServiceName "ETL Madness FlowAPI — Unified Artifact CRUD, File Upload, Pipeline Execution & Telemetry REST API" | Out-Null
& sc.exe failure $ServiceName reset= 86400 actions= restart/5000/restart/10000/restart/30000 | Out-Null
& sc.exe failureflag $ServiceName 1 | Out-Null

Write-Host "[INFO] Service '$ServiceName' configured."
Write-Host "       Binary:    $BinaryPath"
Write-Host "       Account:   $scObj"
Write-Host "       Env File:  $envFile"
Write-Host "       Log File:  $logFile"

if ($Start) {
    Write-Host "[INFO] Starting service '$ServiceName'..."
    Start-Service -Name $ServiceName
    $svc = Get-Service -Name $ServiceName
    Write-Host "[INFO] Service '$ServiceName' status: $($svc.Status)"
}
else {
    Write-Host "[INFO] Edit '$envFile' and start the service with: Start-Service -Name $ServiceName"
}
