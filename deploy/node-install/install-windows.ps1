<#
.SYNOPSIS
    Installs agent-node as a native Windows service with Wintun prerequisite
    checks, firewall rules, and a locked-down device token file.

.DESCRIPTION
    agent-node.exe implements the Service Control Manager protocol behind the
    `--run-service` flag (cmd/agent-node/service_windows.go). This installer
    registers a real Win32 service, not a scheduled task, so the service starts
    under SCM and no longer fails with Error 1053.

    The service runs as the low-privilege built-in LOCAL SERVICE account by
    default. LOCAL SERVICE already holds the "Log on as a service" right on
    standard Windows installs. If you switch to a custom account you must grant
    that right yourself (secpol.msc -> Local Policies -> User Rights Assignment
    -> "Log on as a service"); the installer cannot do it safely for arbitrary
    accounts and will point at the SCM error number if the account cannot log on.

    If direct Wintun/WireGuard mode needs to create the tunnel adapter, an
    elevated account may still be required; the 443/TCP WSS fallback works
    without it. Do not run the whole node as LocalSystem just for Wintun unless
    you accept that a model-driven tool then inherits local administrator rights.

    This script never embeds secrets. The device token is read at runtime from a
    file whose ACL allows only SYSTEM, Administrators and the service account
    (read-only). Placeholders are written to <ConfigDir>\node.env.sample for
    operators to copy and adjust.

    A service start executes one agent-node turn (the node is a one-shot worker)
    and then exits cleanly; crashes still surface through the service exit code
    and the recovery actions configured below.

.PARAMETER BinarySource
    Path to agent-node.exe.

.PARAMETER StartService
    Start the service after installation. Requires a non-empty token file.

.PARAMETER Uninstall
    Stops and removes the service, firewall rules and installed binary. State and
    token files are kept unless -PurgeData is also supplied.

.EXAMPLE
    .\install-windows.ps1 -BinarySource .\agent-node.exe -HubURL http://10.66.0.1:7443 `
        -FallbackURL https://hub.example.com -WorkspaceId 11111111-1111-4111-8111-111111111111 `
        -SessionId 22222222-2222-4222-8222-222222222222 -WorktreeId 33333333-3333-4333-8333-333333333333 `
        -WorktreeDir C:\agent-worktrees\example

.EXAMPLE
    .\install-windows.ps1 -Uninstall
    .\install-windows.ps1 -Uninstall -PurgeData
#>
#Requires -RunAsAdministrator
[CmdletBinding()]
param(
    [string]$BinarySource = (Join-Path $PSScriptRoot 'agent-node.exe'),
    [string]$InstallDir = (Join-Path $env:ProgramFiles 'agent-mesh'),
    [string]$ConfigDir = (Join-Path $env:ProgramData 'agent-mesh'),
    [string]$StateDir = (Join-Path $env:ProgramData 'agent-mesh\state'),
    [string]$ServiceName = 'agent-mesh-node',
    # The service runs as this built-in service account (LocalService,
    # NetworkService or LocalSystem). LOCAL SERVICE is unprivileged and cannot
    # log on interactively. A custom account requires an explicit password and a
    # pre-granted "Log on as a service" right.
    [Alias('TaskAccount')]
    [string]$ServiceAccount = 'NT AUTHORITY\LocalService',
    # Internal plane is plaintext h2c over WireGuard; http:// is expected here.
    [string]$HubURL = 'http://10.66.0.1:7443',
    [string]$FallbackURL = '',
    [string]$WorkspaceId = '00000000-0000-0000-0000-000000000000',
    [string]$SessionId = '00000000-0000-0000-0000-000000000000',
    [string]$WorktreeId = '00000000-0000-0000-0000-000000000000',
    [string]$WorktreeDir = 'C:\agent-worktrees\example',
    [string]$ProtocolVersion = 'v1',
    [int]$LeaseSeconds = 60,
    [int]$ExecutionTimeoutSeconds = 300,
    [switch]$StartService,
    [switch]$Uninstall,
    [switch]$PurgeData,
    [switch]$SkipFirewall,
    [switch]$SkipWintunCheck,
    [switch]$Force
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$script:FirewallRuleNames = @(
    'agent-mesh-node-out-443-tcp',
    'agent-mesh-node-out-443-udp',
    'agent-mesh-node-out-7443-tcp',
    'agent-mesh-node-in-deny'
)
$script:TokenFile = Join-Path $ConfigDir 'token'
$script:EnvSample = Join-Path $ConfigDir 'node.env.sample'

# Locale-independent well-known SIDs. icacls with localized group names
# ("Administrators"/"Administratoren"/"管理员") fails on non-English Windows.
$script:SidSystem = 'S-1-5-18'
$script:SidAdministrators = 'S-1-5-32-544'
$script:SidLocalService = 'S-1-5-19'
$script:SidEveryone = 'S-1-1-0'
$script:SidAuthenticatedUsers = 'S-1-5-11'
$script:SidUsers = 'S-1-5-32-545'
$script:ServiceAccountSid = $null

function Write-Step {
    param([string]$Message)
    Write-Host "[agent-mesh] $Message" -ForegroundColor Cyan
}

function Assert-Administrator {
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    $principal = New-Object Security.Principal.WindowsPrincipal($identity)
    if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
        throw 'install-windows.ps1 must run from an elevated PowerShell session.'
    }
}

function Invoke-Sc {
    param([string[]]$Arguments)
    & sc.exe @Arguments | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "sc.exe $($Arguments -join ' ') failed with exit code $LASTEXITCODE"
    }
}

function Invoke-Icacls {
    param([string[]]$Arguments)
    & icacls.exe @Arguments | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "icacls.exe $($Arguments -join ' ') failed with exit code $LASTEXITCODE"
    }
}

function Test-WintunInstalled {
    $candidates = @(
        (Join-Path $env:SystemRoot 'System32\wintun.dll'),
        (Join-Path (Split-Path -Parent $BinarySource) 'wintun.dll')
    )
    foreach ($candidate in $candidates) {
        if (Test-Path -LiteralPath $candidate -PathType Leaf) { return $true }
    }
    $tunnelServices = Get-Service -Name 'WireGuardTunnel$*' -ErrorAction SilentlyContinue
    return [bool]$tunnelServices
}

function Assert-WintunPrerequisites {
    if ($SkipWintunCheck) {
        Write-Warning 'Wintun prerequisite check skipped (-SkipWintunCheck).'
        return
    }
    if (Test-WintunInstalled) {
        Write-Step 'Wintun driver / WireGuard tunnel service detected.'
        return
    }
    $message = @(
        'Wintun driver not found (System32\wintun.dll or alongside agent-node.exe).',
        'Install Wintun from https://www.wintun.net/ or install the WireGuard client, then re-run.',
        'Without Wintun the WireGuard dataplane is unavailable; agent-node can still reach the Hub',
        'through the 443/TCP WSS fallback (-FallbackURL).'
    ) -join [Environment]::NewLine
    if (-not $Force) {
        throw $message
    }
    Write-Warning $message
}

function Assert-ValidHubUrl {
    param([string]$Value, [string]$Name, [switch]$Optional, [switch]$AllowInternalHTTP)
    if ($Optional -and [string]::IsNullOrWhiteSpace($Value)) { return }
    $parsed = $null
    if (-not [Uri]::TryCreate($Value, [UriKind]::Absolute, [ref]$parsed)) {
        throw "$Name is not a valid absolute URL: $Value"
    }
    # HubURL is the WireGuard internal plane, which is plaintext h2c. The public
    # fallback URL is always HTTPS.
    if ($parsed.Scheme -ne 'https' -and -not ($AllowInternalHTTP -and $parsed.Scheme -eq 'http')) {
        throw "$Name must use https (or http for the internal WireGuard plane): $Value"
    }
}

function Resolve-AccountSid {
    param([string]$Account)
    try {
        return (New-Object System.Security.Principal.NTAccount($Account)).Translate(
            [System.Security.Principal.SecurityIdentifier]).Value
    }
    catch {
        throw "Cannot resolve service account '$Account' to a SID: $($_.Exception.Message)"
    }
}

function Remove-AclPrincipal {
    param([string]$Path, [string]$Sid)
    $acl = Get-Acl -LiteralPath $Path
    $present = $false
    foreach ($rule in $acl.Access) {
        $ruleSid = $rule.IdentityReference.Translate(
            [System.Security.Principal.SecurityIdentifier]).Value
        if ($ruleSid -eq $Sid) { $present = $true; break }
    }
    if ($present) {
        Invoke-Icacls @($Path, '/remove', "*${Sid}")
    }
}

function Set-SecureTokenAcl {
    param([string]$Path)
    if (-not (Test-Path -LiteralPath $Path)) {
        New-Item -ItemType File -Path $Path -Force | Out-Null
    }
    Write-Step "Locking down token ACL: $Path"
    Invoke-Icacls @($Path, '/inheritance:r')
    Invoke-Icacls @($Path, '/grant:r',
        "*${script:SidSystem}:(F)",
        "*${script:SidAdministrators}:(F)",
        "*${script:ServiceAccountSid}:(R)")
    foreach ($sid in @($script:SidEveryone, $script:SidAuthenticatedUsers, $script:SidUsers)) {
        Remove-AclPrincipal -Path $Path -Sid $sid
    }
    Assert-TokenAcl -Path $Path
}

function Assert-TokenAcl {
    param([string]$Path)
    $acl = Get-Acl -LiteralPath $Path
    if (-not $acl.AreAccessRulesProtected) {
        throw "Token ACL still inherits permissions: $Path"
    }
    $allowed = @($script:SidSystem, $script:SidAdministrators, $script:ServiceAccountSid)
    foreach ($rule in $acl.Access) {
        if ($rule.AccessControlType -ne [System.Security.AccessControl.AccessControlType]::Allow) {
            throw "Unexpected deny/audit ACE on token file: $rule"
        }
        $sid = $rule.IdentityReference.Translate(
            [System.Security.Principal.SecurityIdentifier]).Value
        if ($allowed -notcontains $sid) {
            throw "Token ACL grants access to unexpected principal $sid ($($rule.IdentityReference))"
        }
    }
    Write-Step 'Token ACL validated (SYSTEM, Administrators, service account only).'
}

function Grant-AccountAccess {
    param([string]$Path, [string]$Rights)
    if (-not (Test-Path -LiteralPath $Path)) { return }
    Invoke-Icacls @($Path, '/grant', "*$script:ServiceAccountSid:(OI)(CI)$Rights")
}

function Install-FirewallRules {
    param([string]$ProgramPath)
    if ($SkipFirewall) {
        Write-Warning 'Firewall rule provisioning skipped (-SkipFirewall).'
        return
    }
    $rules = @(
        @{ Name = 'agent-mesh-node-out-443-tcp'; Direction = 'Outbound'; Action = 'Allow'; Protocol = 'TCP'; Port = 443 },
        @{ Name = 'agent-mesh-node-out-443-udp'; Direction = 'Outbound'; Action = 'Allow'; Protocol = 'UDP'; Port = 443 },
        @{ Name = 'agent-mesh-node-out-7443-tcp'; Direction = 'Outbound'; Action = 'Allow'; Protocol = 'TCP'; Port = 7443 }
    )
    foreach ($rule in $rules) {
        if (Get-NetFirewallRule -DisplayName $rule.Name -ErrorAction SilentlyContinue) {
            continue
        }
        New-NetFirewallRule -DisplayName $rule.Name -Direction $rule.Direction -Action $rule.Action `
            -Protocol $rule.Protocol -RemotePort $rule.Port -Program $ProgramPath -Profile Any | Out-Null
        Write-Step "Firewall rule added: $($rule.Name)"
    }
    if (-not (Get-NetFirewallRule -DisplayName 'agent-mesh-node-in-deny' -ErrorAction SilentlyContinue)) {
        New-NetFirewallRule -DisplayName 'agent-mesh-node-in-deny' -Direction Inbound -Action Block `
            -Program $ProgramPath -Profile Any | Out-Null
        Write-Step 'Firewall rule added: agent-mesh-node-in-deny'
    }
}

function Remove-FirewallRules {
    foreach ($name in $script:FirewallRuleNames) {
        $existing = Get-NetFirewallRule -DisplayName $name -ErrorAction SilentlyContinue
        if ($existing) {
            Remove-NetFirewallRule -DisplayName $name -ErrorAction SilentlyContinue
            Write-Step "Firewall rule removed: $name"
        }
    }
}

function Write-PlaceholderConfig {
    if (Test-Path -LiteralPath $script:EnvSample) {
        return
    }
    $sample = @(
        '# agent-mesh-node runtime environment (PLACEHOLDERS ONLY - do not add secrets here).',
        '# The service is registered with explicit flags; this file documents the supported knobs.',
        '# Device token: write it to the ACL-locked token file and never commit it.',
        "AGENT_MESH_TOKEN_FILE=$script:TokenFile",
        "AGENT_MESH_HUB_URL=$HubURL",
        "AGENT_MESH_WORKSPACE_ID=$WorkspaceId",
        "AGENT_MESH_SESSION_ID=$SessionId",
        "AGENT_MESH_WORKTREE_ID=$WorktreeId",
        "AGENT_MESH_WORKTREE_DIR=$WorktreeDir",
        "AGENT_MESH_STATE_DIR=$StateDir",
        "AGENT_MESH_PROTOCOL_VERSION=$ProtocolVersion",
        '# Weak-network 443/TCP WSS control-plane fallback (empty disables it; direct WireGuard first):',
        "AGENT_MESH_FALLBACK_URL=$FallbackURL",
        'AGENT_MESH_FALLBACK_PATH=/v1/node/tunnel',
        'AGENT_MESH_FALLBACK_HANDSHAKE_TIMEOUT=30s',
        'AGENT_MESH_FALLBACK_PROBE_INTERVAL=5s',
        'AGENT_MESH_FALLBACK_RECOVERY_INTERVAL=30s'
    )
    Set-Content -LiteralPath $script:EnvSample -Value $sample -Encoding UTF8
}

function Build-ServiceArguments {
    param([string]$ServiceName)
    $arguments = @(
        '--run-service',
        "--service-name=$ServiceName",
        "--hub-url=$HubURL",
        "--token-file=$script:TokenFile",
        "--workspace-id=$WorkspaceId",
        "--session-id=$SessionId",
        "--worktree-id=$WorktreeId",
        "--worktree-dir=$WorktreeDir",
        "--state-dir=$StateDir",
        "--protocol-version=$ProtocolVersion",
        "--lease-seconds=$LeaseSeconds",
        "--execution-timeout-seconds=$ExecutionTimeoutSeconds"
    )
    if (-not [string]::IsNullOrWhiteSpace($FallbackURL)) {
        $arguments += "--fallback-url=$FallbackURL"
    }
    $quoted = $arguments | ForEach-Object {
        if ($_ -match '\s') { '"' + $_ + '"' } else { $_ }
    }
    return ($quoted -join ' ')
}

function Install-AgentNode {
    Assert-ValidHubUrl -Value $HubURL -Name 'HubURL' -AllowInternalHTTP
    if (-not [string]::IsNullOrWhiteSpace($FallbackURL)) {
        Assert-ValidHubUrl -Value $FallbackURL -Name 'FallbackURL'
    }
    if (-not (Test-Path -LiteralPath $BinarySource -PathType Leaf)) {
        throw "agent-node.exe not found: $BinarySource"
    }
    $script:ServiceAccountSid = Resolve-AccountSid -Account $ServiceAccount
    Assert-WintunPrerequisites

    foreach ($dir in @($InstallDir, $ConfigDir, $StateDir)) {
        if (-not (Test-Path -LiteralPath $dir)) {
            New-Item -ItemType Directory -Path $dir -Force | Out-Null
        }
    }
    if (-not (Test-Path -LiteralPath $WorktreeDir)) {
        New-Item -ItemType Directory -Path $WorktreeDir -Force | Out-Null
    }

    $binaryTarget = Join-Path $InstallDir 'agent-node.exe'
    Copy-Item -LiteralPath $BinarySource -Destination $binaryTarget -Force
    $wintunBeside = Join-Path (Split-Path -Parent $BinarySource) 'wintun.dll'
    if (Test-Path -LiteralPath $wintunBeside) {
        Copy-Item -LiteralPath $wintunBeside -Destination (Join-Path $InstallDir 'wintun.dll') -Force
    }

    Grant-AccountAccess -Path $InstallDir -Rights '(RX)'
    Grant-AccountAccess -Path $ConfigDir -Rights '(RX)'
    Grant-AccountAccess -Path $StateDir -Rights '(M)'
    Grant-AccountAccess -Path $WorktreeDir -Rights '(M)'

    Set-SecureTokenAcl -Path $script:TokenFile
    Write-PlaceholderConfig

    # Remove the previous scheduled-task install (and an old SCM service) so the
    # service name is free and only one copy runs.
    $existingTask = Get-ScheduledTask -TaskName $ServiceName -ErrorAction SilentlyContinue
    if ($existingTask) {
        Write-Step "Removing legacy scheduled task: $ServiceName"
        if ($existingTask.State -eq 'Running') { Stop-ScheduledTask -TaskName $ServiceName }
        Unregister-ScheduledTask -TaskName $ServiceName -Confirm:$false
    }
    $existingService = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if ($existingService) {
        Write-Step "Replacing existing service: $ServiceName"
        if ($existingService.Status -ne 'Stopped') {
            Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
        }
        Invoke-Sc @('delete', $ServiceName)
    }

    $arguments = Build-ServiceArguments -ServiceName $ServiceName
    $binaryPath = '"' + $binaryTarget + '" ' + $arguments
    Write-Step "Registering Windows service: $ServiceName as $ServiceAccount"
    New-Service -Name $ServiceName -BinaryPathName $binaryPath `
        -DisplayName 'agent-mesh execution node' -StartupType Automatic | Out-Null
    Invoke-Sc @('description', $ServiceName, 'agent-mesh execution node (WireGuard direct plane with 443/TCP WSS fallback)')
    if ($ServiceAccount -ne 'NT AUTHORITY\LocalSystem' -and $ServiceAccount -ne 'LocalSystem') {
        Invoke-Sc @('config', $ServiceName, 'obj=', $ServiceAccount)
    }
    Invoke-Sc @('failure', $ServiceName, 'reset=', '86400', 'actions=', 'restart/60000/restart/60000/restart/60000')
    Invoke-Sc @('failureflag', $ServiceName, '1')

    Install-FirewallRules -ProgramPath $binaryTarget

    if ($StartService) {
        if ((Get-Item -LiteralPath $script:TokenFile).Length -eq 0) {
            throw "Cannot start the service: token file is empty ($script:TokenFile). Write the device token first (as an Administrator) and re-run with -StartService."
        }
        Write-Step "Starting service: $ServiceName"
        try {
            Invoke-Sc @('start', $ServiceName)
        }
        catch {
            throw "Service did not start. If the SCM error is 1069 (logon failure), grant '$ServiceAccount' the 'Log on as a service' right (secpol.msc -> Local Policies -> User Rights Assignment) and retry. Original error: $($_.Exception.Message)"
        }
    }

    Write-Step 'Installation complete (native Windows service).'
    Write-Host "  Service name: $ServiceName (account: $ServiceAccount, startup: Automatic)"
    Write-Host "  Token file (ACL-locked, write the device token here as SYSTEM/Administrator): $script:TokenFile"
    Write-Host "  Placeholder environment sample: $script:EnvSample"
    Write-Host "  Start manually with: sc.exe start $ServiceName"
    Write-Host '  Each service start runs one agent-node turn and exits; crashes are retried by SCM recovery.'
    Write-Host '  A custom (non-built-in) service account also needs the "Log on as a service" right.'
}

function Uninstall-AgentNode {
    $script:ServiceAccountSid = Resolve-AccountSid -Account $ServiceAccount
    $existingService = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if ($existingService) {
        Write-Step "Stopping service: $ServiceName"
        if ($existingService.Status -ne 'Stopped') {
            Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
        }
        Write-Step "Removing service: $ServiceName"
        Invoke-Sc @('delete', $ServiceName)
    }
    # Migrate cleanly from the old (broken) scheduled-task registration.
    $legacyTask = Get-ScheduledTask -TaskName $ServiceName -ErrorAction SilentlyContinue
    if ($legacyTask) {
        Write-Step "Removing legacy scheduled task: $ServiceName"
        if ($legacyTask.State -eq 'Running') { Stop-ScheduledTask -TaskName $ServiceName }
        Unregister-ScheduledTask -TaskName $ServiceName -Confirm:$false
    }
    Remove-FirewallRules
    $binaryTarget = Join-Path $InstallDir 'agent-node.exe'
    if (Test-Path -LiteralPath $binaryTarget) {
        Remove-Item -LiteralPath $binaryTarget -Force
    }
    $wintunCopy = Join-Path $InstallDir 'wintun.dll'
    if (Test-Path -LiteralPath $wintunCopy) {
        Remove-Item -LiteralPath $wintunCopy -Force
    }
    if ($PurgeData) {
        foreach ($dir in @($StateDir, $ConfigDir)) {
            if (Test-Path -LiteralPath $dir) {
                Write-Step "Removing data: $dir"
                Remove-Item -LiteralPath $dir -Recurse -Force
            }
        }
    }
    else {
        Write-Warning "State/token retained in $ConfigDir. Re-run with -PurgeData to remove them."
    }
    Write-Step 'Uninstall complete. Wintun itself is left installed; remove it via Programs and Features if desired.'
}

Assert-Administrator

if ($Uninstall) {
    Uninstall-AgentNode
    return
}

Install-AgentNode
