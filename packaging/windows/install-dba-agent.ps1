<#
.SYNOPSIS
  dba-agent를 Windows 서비스로 설치·갱신·제거합니다 (docs/windows-mssql.md 3.2).

.DESCRIPTION
  관리자 PowerShell에서 실행합니다.
  - 저장소에서 설치: -RepoUrl 의 windows/dba-agent1/LATEST 가 가리키는 zip을 받아
    SHA256SUMS로 확인한 뒤 설치합니다.
  - 받아 둔 zip으로 설치: -ZipPath 와 같은 폴더의 SHA256SUMS로 확인합니다.
  처음 설치이면 -Controller -Env -Token -CaFingerprint 로 C:\ProgramData\dba-agent\agent.yaml 을
  만듭니다. 이미 있으면 그대로 둡니다(갱신).
  폴더 ACL은 SYSTEM·Administrators만 접근하게 걸고, 서비스 dba-agent(LocalSystem, 자동 시작,
  실패 시 다시 시작)를 등록해 시작합니다.

.EXAMPLE
  .\install-dba-agent.ps1 -RepoUrl https://dba-repo.example -Controller https://dba-controller.example:8443 `
      -Env prod -Token <등록 토큰> -CaFingerprint <지문>

.EXAMPLE
  .\install-dba-agent.ps1 -ZipPath .\dba-agent-1.2.3-x86_64.zip -Controller ... -Env dev -Token ... -CaFingerprint ...

.EXAMPLE
  .\install-dba-agent.ps1 -Uninstall      # 서비스와 프로그램을 지우고 C:\ProgramData\dba-agent 는 남김
#>
[CmdletBinding(DefaultParameterSetName = 'Repo')]
param(
    [Parameter(ParameterSetName = 'Repo', Mandatory = $true)][string]$RepoUrl,
    [Parameter(ParameterSetName = 'Zip', Mandatory = $true)][string]$ZipPath,
    [Parameter(ParameterSetName = 'Repo')][Parameter(ParameterSetName = 'Zip')][string]$Controller,
    [Parameter(ParameterSetName = 'Repo')][Parameter(ParameterSetName = 'Zip')][ValidateSet('prod', 'stg', 'dev')][Alias('Env')][string]$AgentEnv,
    [Parameter(ParameterSetName = 'Repo')][Parameter(ParameterSetName = 'Zip')][string]$Token,
    [Parameter(ParameterSetName = 'Repo')][Parameter(ParameterSetName = 'Zip')][string]$CaFingerprint,
    [Parameter(ParameterSetName = 'Repo')][Parameter(ParameterSetName = 'Zip')][string]$HostName = $env:COMPUTERNAME.ToLower(),
    [Parameter(ParameterSetName = 'Uninstall', Mandatory = $true)][switch]$Uninstall
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 3

$ServiceName = 'dba-agent'
$ProgramDir = Join-Path $env:ProgramFiles 'dba-agent'
$DataDir = Join-Path $env:ProgramData 'dba-agent'
$ConfigPath = Join-Path $DataDir 'agent.yaml'
$Exe = Join-Path $ProgramDir 'dba-agent.exe'

function Assert-Admin {
    $id = [Security.Principal.WindowsIdentity]::GetCurrent()
    if (-not ([Security.Principal.WindowsPrincipal]$id).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
        throw '관리자 PowerShell에서 실행하세요.'
    }
}

function Invoke-Sc([string[]]$ScArgs) {
    $out = & sc.exe @ScArgs 2>&1
    if ($LASTEXITCODE -ne 0) { throw "sc.exe $($ScArgs -join ' '): $out" }
}

# Protect-Dir: 상속을 끊고 SYSTEM·Administrators 모두 권한만 남긴다 (secfile 의 DACL과 같은 뜻).
function Protect-Dir([string]$Path) {
    New-Item -ItemType Directory -Force -Path $Path | Out-Null
    $out = & icacls.exe $Path /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' 2>&1
    if ($LASTEXITCODE -ne 0) { throw "icacls $Path : $out" }
}

function Stop-Agent {
    $svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if ($svc -and $svc.Status -ne 'Stopped') {
        Stop-Service -Name $ServiceName -Force
        $svc.WaitForStatus('Stopped', [TimeSpan]::FromSeconds(60))
    }
    return $svc
}

# Get-Package: zip과 SHA256SUMS를 temp 폴더에 두고 zip 경로를 돌려준다.
function Get-Package([string]$Work) {
    if ($PSCmdlet.ParameterSetName -eq 'Repo') {
        if ($RepoUrl -notmatch '^https://' -and $RepoUrl -notmatch '^http://(127\.0\.0\.1|localhost)[:/]') {
            throw 'RepoUrl은 https 여야 합니다 (loopback 제외).'
        }
        $base = $RepoUrl.TrimEnd('/') + '/windows/dba-agent1'
        $c = (Invoke-WebRequest -UseBasicParsing -Uri "$base/LATEST").Content
        if ($c -is [byte[]]) { $c = [Text.Encoding]::UTF8.GetString($c) }
        $ver = $c.Trim()
        if ($ver -notmatch '^[0-9][0-9A-Za-z.\-]*$') { throw "LATEST 내용이 올바르지 않습니다: $ver" }
        $latest = "dba-agent-$ver-x86_64.zip"
        Invoke-WebRequest -UseBasicParsing -Uri "$base/$latest" -OutFile (Join-Path $Work $latest)
        Invoke-WebRequest -UseBasicParsing -Uri "$base/SHA256SUMS" -OutFile (Join-Path $Work 'SHA256SUMS')
        return (Join-Path $Work $latest)
    }
    $zip = (Resolve-Path $ZipPath).Path
    $sums = Join-Path (Split-Path $zip) 'SHA256SUMS'
    if (-not (Test-Path $sums)) { throw "$sums 가 없습니다: zip과 같은 폴더에 두세요." }
    Copy-Item $zip $Work
    Copy-Item $sums $Work
    return (Join-Path $Work (Split-Path $zip -Leaf))
}

function Assert-Sha256([string]$Zip) {
    $name = Split-Path $Zip -Leaf
    $want = $null
    foreach ($line in Get-Content (Join-Path (Split-Path $Zip) 'SHA256SUMS')) {
        $f = $line -split '\s+\*?', 2
        if ($f.Count -eq 2 -and $f[1].Trim() -eq $name) { $want = $f[0].ToLower() }
    }
    if (-not $want) { throw "SHA256SUMS에 $name 이 없습니다." }
    $got = (Get-FileHash -Algorithm SHA256 $Zip).Hash.ToLower()
    if ($got -ne $want) { throw "$name 의 sha256이 다릅니다: $got (기대 $want)" }
}

function Write-Config([string]$Example) {
    if (Test-Path $ConfigPath) {
        Write-Host "설정 유지: $ConfigPath"
        return
    }
    foreach ($p in @{Controller = $Controller; Env = $AgentEnv; Token = $Token; CaFingerprint = $CaFingerprint}.GetEnumerator()) {
        if (-not $p.Value) { throw "처음 설치에는 -$($p.Key) 가 필요합니다." }
    }
    if ($Controller -notmatch '^https://') { throw 'Controller는 https 주소여야 합니다.' }
    $fp = ($CaFingerprint -replace ':', '').ToLower()
    if ($fp -notmatch '^[0-9a-f]{64}$') { throw 'CaFingerprint는 64자리 hex(sha256)여야 합니다.' }
    $repo = ''
    if ($PSCmdlet.ParameterSetName -eq 'Repo') { $repo = $RepoUrl.TrimEnd('/') }
    $text = Get-Content -Raw -Encoding UTF8 $Example
    $set = {
        param($t, $key, $value)
        $quoted = "'" + ($value -replace "'", "''") + "'"
        return [regex]::Replace($t, "(?m)^$key\:[^\r\n#]*", "${key}: $quoted ")
    }
    $text = & $set $text 'controller_url' $Controller
    $text = & $set $text 'env' $AgentEnv
    $text = & $set $text 'hostname' $HostName
    $text = & $set $text 'ca_fingerprint' $fp
    $text = & $set $text 'bootstrap_token' $Token
    $text = & $set $text 'repo_base_url' $repo
    # 빈 파일을 만들어 ACL이 걸린 폴더 안에 둔 다음 내용을 쓴다
    [IO.File]::WriteAllText($ConfigPath, $text, (New-Object Text.UTF8Encoding $false))
    Write-Host "설정 작성: $ConfigPath"
}

function Register-Agent {
    # 경로에 따옴표가 든 binPath를 sc.exe에 넘기면 Windows PowerShell 5.1이 인자를 잘못 나눈다.
    # 서비스 API를 부르는 New-Service와 Win32_Service.Change로 넣는다
    $bin = "`"$Exe`" -config `"$ConfigPath`""
    if (Get-Service -Name $ServiceName -ErrorAction SilentlyContinue) {
        $s = Get-CimInstance -ClassName Win32_Service -Filter "Name='$ServiceName'"
        $r = Invoke-CimMethod -InputObject $s -MethodName Change -Arguments @{PathName = $bin; StartMode = 'Automatic'; StartName = 'LocalSystem'; StartPassword = ''}
        if ($r.ReturnValue -ne 0) { throw "서비스 설정 변경 실패: Win32_Service.Change $($r.ReturnValue)" }
    } else {
        New-Service -Name $ServiceName -BinaryPathName $bin -DisplayName 'DBA Agent' -StartupType Automatic | Out-Null
    }
    Invoke-Sc @('description', $ServiceName, 'DBA agent: inventory, backups and jobs from dba-controller')
    # 실패(0이 아닌 종료 코드 포함) 때 10초·10초·60초 뒤 다시 시작, 하루 지나면 횟수 초기화
    Invoke-Sc @('failure', $ServiceName, 'reset=', '86400', 'actions=', 'restart/10000/restart/10000/restart/60000')
    Invoke-Sc @('failureflag', $ServiceName, '1')
}

Assert-Admin

if ($Uninstall) {
    if (Stop-Agent) { Invoke-Sc @('delete', $ServiceName) }
    if (Test-Path $ProgramDir) { Remove-Item -Recurse -Force $ProgramDir }
    Write-Host "제거함. $DataDir (설정·상태·비밀·로그)는 남겼습니다. 필요 없으면 직접 지우세요."
    return
}

$work = Join-Path ([IO.Path]::GetTempPath()) ("dba-agent-install-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $work | Out-Null
try {
    $zip = Get-Package $work
    Assert-Sha256 $zip
    $unz = Join-Path $work 'unzip'
    Expand-Archive -Path $zip -DestinationPath $unz
    $src = Get-ChildItem -Path $unz -Recurse -Filter 'dba-agent.exe' | Select-Object -First 1
    if (-not $src) { throw 'zip에 dba-agent.exe가 없습니다.' }
    $pkgDir = $src.DirectoryName

    foreach ($d in $DataDir, (Join-Path $DataDir 'state'), (Join-Path $DataDir 'secrets'), (Join-Path $DataDir 'logs')) {
        Protect-Dir $d
    }
    Protect-Dir $ProgramDir
    Write-Config (Join-Path $pkgDir 'agent.yaml.example')

    $had = Stop-Agent
    Copy-Item -Force (Join-Path $pkgDir 'dba-agent.exe') $Exe
    Copy-Item -Force (Join-Path $pkgDir 'install-dba-agent.ps1') $ProgramDir
    if (Test-Path "$Exe.old") { Remove-Item -Force "$Exe.old" }
    Register-Agent
    Start-Service -Name $ServiceName
    $ver = & $Exe -version
    if ($had) { Write-Host "갱신함: dba-agent $ver" } else { Write-Host "설치함: dba-agent $ver" }
    Write-Host "로그: $(Join-Path $DataDir 'logs\dba-agent.log')"
} finally {
    Remove-Item -Recurse -Force $work -ErrorAction SilentlyContinue
}
