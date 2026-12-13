#requires -Version 5.1
<#
.SYNOPSIS
  本地自用构建：临时换上小米官方图标，编译结束后无条件还原仓库原创图标。

.DESCRIPTION
  GitHub 仓库只保留 desktop/scripts/gen_icons.py 生成的原创橙色图标。
  小米官方图标放在 desktop/.local-assets/mi-icons/（已被根目录 .gitignore
  排除），只在本地编译时临时覆盖三处构建输入，finally 里一定还原：

    build/appicon.png          窗口图标（Wails 打包进 exe）
    build/windows/icon.ico     Windows 资源图标（任务栏 / 资源管理器）
    frontend/dist/appicon.png  前端顶栏 Logo（index.html 引用 /appicon.png）

  官方图文件命名约定（缺哪个就跳过哪个，png 可代替 ico）：
    appicon.png              官方主图，建议 1024x1024
    icon.ico                 官方多尺寸 ico；没有就用 appicon.png 现场生成
    frontend-appicon.png     官方前端 Logo；没有就复用 appicon.png

.PARAMETER Clean
  给 wails build 传 -clean（清空 build/bin 后重编）。

.PARAMETER NoRestore
  构建结束不还原，保留官方图标。仅调试用，用完自己 git checkout。

.PARAMETER WithExtensionIcons
  顺手把根目录 icons/ 的扩展图标也换成官方版（本地自用扩展包用）。

.PARAMETER CopyToDesktop
  构建成功后把 exe 复制到桌面。

.EXAMPLE
  pwsh -File desktop/scripts/build_local.ps1 -Clean

.EXAMPLE
  pwsh -File desktop/scripts/build_local.ps1 -Clean -CopyToDesktop
#>
[CmdletBinding()]
param(
    [switch]$Clean,
    [switch]$NoRestore,
    [switch]$WithExtensionIcons,
    [switch]$CopyToDesktop
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$DesktopDir = Split-Path -Parent $ScriptDir
$RepoDir = Split-Path -Parent $DesktopDir
$LocalIconDir = Join-Path $DesktopDir '.local-assets\mi-icons'
$OutputDir = Join-Path $DesktopDir 'build\bin'

function Fail {
    param([string]$Message)
    Write-Host $Message -ForegroundColor Red
    exit 1
}

function Get-PythonExe {
    $cmd = Get-Command python -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    $cmd = Get-Command py -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    return $null
}

function Get-WailsExe {
    $cmd = Get-Command wails -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    $fallback = 'D:\tools\gopath\bin\wails.exe'
    if (Test-Path -LiteralPath $fallback) { return $fallback }
    return $null
}

if (-not (Test-Path -LiteralPath $LocalIconDir)) {
    Fail "缺少本地图标目录：$LocalIconDir`n先把官方图标按 README 里的命名放进去。"
}

# ---- 组装替换清单 -------------------------------------------------------
$srcMain = Join-Path $LocalIconDir 'appicon.png'
$srcIco = Join-Path $LocalIconDir 'icon.ico'
$srcFront = Join-Path $LocalIconDir 'frontend-appicon.png'

if (-not (Test-Path -LiteralPath $srcMain)) {
    Fail "缺少官方主图：$srcMain"
}
if (-not (Test-Path -LiteralPath $srcFront)) { $srcFront = $srcMain }

$generatedIco = $null
if (-not (Test-Path -LiteralPath $srcIco)) {
    $python = Get-PythonExe
    if (-not $python) {
        Fail "没有 icon.ico，也没找到 python，无法从 appicon.png 生成多尺寸 ico。"
    }
    $generatedIco = Join-Path $env:TEMP ("mi-icons-" + [guid]::NewGuid().ToString('N') + ".ico")
    & $python (Join-Path $ScriptDir 'make_ico.py') $srcMain $generatedIco
    if ($LASTEXITCODE -ne 0 -or -not (Test-Path -LiteralPath $generatedIco)) {
        Fail "生成 ico 失败，检查 Python 是否装了 Pillow。"
    }
    $srcIco = $generatedIco
    Write-Host "已从 appicon.png 生成多尺寸 ico" -ForegroundColor DarkGray
}

$jobs = @(
    [pscustomobject]@{
        Label = '窗口图标'
        Src   = $srcMain
        Dest  = (Join-Path $DesktopDir 'build\appicon.png')
    },
    [pscustomobject]@{
        Label = 'Windows 资源图标'
        Src   = $srcIco
        Dest  = (Join-Path $DesktopDir 'build\windows\icon.ico')
    },
    [pscustomobject]@{
        Label = '前端顶栏 Logo'
        Src   = $srcFront
        Dest  = (Join-Path $DesktopDir 'frontend\dist\appicon.png')
    }
)

if ($WithExtensionIcons) {
    $extMap = @{
        'ext-icon16.png'  = 'icon16.png'
        'ext-icon48.png'  = 'icon48.png'
        'ext-icon128.png' = 'icon128.png'
        'ext-mi_note.png' = 'mi_note.png'
    }
    foreach ($key in $extMap.Keys) {
        $src = Join-Path $LocalIconDir $key
        if (Test-Path -LiteralPath $src) {
            $jobs += [pscustomobject]@{
                Label = "扩展图标 $($extMap[$key])"
                Src   = $src
                Dest  = (Join-Path $RepoDir ('icons\' + $extMap[$key]))
            }
        }
    }
}

# ---- 备份当前（原创）图标 ----------------------------------------------
$backupDir = Join-Path $env:TEMP ("minotes-icon-backup-" + (Get-Date -Format 'yyyyMMdd-HHmmss'))
New-Item -ItemType Directory -Path $backupDir -Force | Out-Null

$manifest = @()
$i = 0
foreach ($job in $jobs) {
    if (-not (Test-Path -LiteralPath $job.Dest)) {
        Fail "构建输入的图标不存在：$($job.Dest)"
    }
    $i++
    $backup = Join-Path $backupDir ("{0:D2}-{1}" -f $i, (Split-Path -Leaf $job.Dest))
    Copy-Item -LiteralPath $job.Dest -Destination $backup -Force
    $manifest += [pscustomobject]@{
        Label  = $job.Label
        Dest   = $job.Dest
        Backup = $backup
        Sha    = (Get-FileHash -LiteralPath $backup -Algorithm SHA256).Hash
    }
}
Write-Host ("已备份 {0} 个原创图标到 {1}" -f $manifest.Count, $backupDir) -ForegroundColor DarkGray

function Restore-OriginalIcons {
    $failed = @()
    foreach ($item in $manifest) {
        try {
            Copy-Item -LiteralPath $item.Backup -Destination $item.Dest -Force
            $now = (Get-FileHash -LiteralPath $item.Dest -Algorithm SHA256).Hash
            if ($now -ne $item.Sha) {
                $failed += "$($item.Dest)（哈希不一致）"
            }
        }
        catch {
            $failed += "$($item.Dest)（$($_.Exception.Message)）"
        }
    }
    if ($failed.Count -gt 0) {
        Write-Host "还原图标失败，先别提交，手动处理：" -ForegroundColor Red
        $failed | ForEach-Object { Write-Host "  $_" -ForegroundColor Red }
        Write-Host "备份还在：$backupDir" -ForegroundColor Yellow
        return $false
    }
    Write-Host ("已还原 {0} 个原创图标，工作区图标回到仓库版本" -f $manifest.Count) -ForegroundColor Green
    Remove-Item -LiteralPath $backupDir -Recurse -Force -ErrorAction SilentlyContinue
    return $true
}

# ---- 构建 ---------------------------------------------------------------
$wailsExe = Get-WailsExe
if (-not $wailsExe) {
    Fail "找不到 wails，PATH 里没有，D:\tools\gopath\bin\wails.exe 也不存在。"
}

$buildOk = $false
$exePath = $null

try {
    foreach ($job in $jobs) {
        Copy-Item -LiteralPath $job.Src -Destination $job.Dest -Force
        Write-Host ("  [{0}] -> {1}" -f $job.Label, $job.Dest) -ForegroundColor DarkGray
    }
    Write-Host "官方图标已就位，开始编译…" -ForegroundColor Cyan

    Push-Location $DesktopDir
    try {
        $env:CGO_ENABLED = '0'
        $env:GOTOOLCHAIN = 'go1.26.0'

        $wailsArgs = @('build')
        if ($Clean) { $wailsArgs += '-clean' }
        $wailsArgs += '-ldflags=-s -w'

        & $wailsExe @wailsArgs
        if ($LASTEXITCODE -ne 0) {
            throw "wails build 退出码 $LASTEXITCODE"
        }
    }
    finally {
        Pop-Location
    }

    $cfgPath = Join-Path $DesktopDir 'wails.json'
    $cfg = Get-Content -LiteralPath $cfgPath -Raw | ConvertFrom-Json
    $exeName = [string]$cfg.outputfilename
    if (-not $exeName.ToLower().EndsWith('.exe')) { $exeName = $exeName + '.exe' }
    $exePath = Join-Path $OutputDir $exeName

    if (-not (Test-Path -LiteralPath $exePath)) {
        throw "编译结束但没找到产物：$exePath"
    }

    $buildOk = $true
    $info = Get-Item -LiteralPath $exePath
    $sha = (Get-FileHash -LiteralPath $exePath -Algorithm SHA256).Hash
    Write-Host ""
    Write-Host ("产物：{0}" -f $exePath) -ForegroundColor Green
    Write-Host ("大小：{0:N0} 字节" -f $info.Length)
    Write-Host ("SHA256：{0}" -f $sha)
}
catch {
    Write-Host ("编译失败：{0}" -f $_.Exception.Message) -ForegroundColor Red
}
finally {
    if ($NoRestore) {
        Write-Host "按 -NoRestore 跳过还原，官方图标仍在工作区，记得手动 git checkout。" -ForegroundColor Yellow
    }
    else {
        $restored = Restore-OriginalIcons
        if ($generatedIco -and (Test-Path -LiteralPath $generatedIco)) {
            Remove-Item -LiteralPath $generatedIco -Force -ErrorAction SilentlyContinue
        }
        if (-not $restored) { $buildOk = $false }
    }
}

if (-not $buildOk) {
    exit 1
}

if ($CopyToDesktop) {
    $desktopFolder = [Environment]::GetFolderPath('Desktop')
    if ($desktopFolder) {
        $dest = Join-Path $desktopFolder (Split-Path -Leaf $exePath)
        Copy-Item -LiteralPath $exePath -Destination $dest -Force
        Write-Host ("已复制到桌面：{0}" -f $dest) -ForegroundColor Green
    }
}

Write-Host "跑一遍防误传检查…" -ForegroundColor Cyan
& (Join-Path $ScriptDir 'check_icons.ps1')
if ($LASTEXITCODE -ne 0) {
    Write-Host "防误传检查未通过，提交前先处理。" -ForegroundColor Red
    exit 1
}

exit 0
