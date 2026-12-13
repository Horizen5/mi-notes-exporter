#requires -Version 5.1
<#
.SYNOPSIS
  防误传检查：确认仓库里没有被 Git 跟踪的小米官方图标。

.DESCRIPTION
  原理是给本地专属的官方图标算一份 git blob SHA1 指纹（brand-sha1.txt），
  然后拿仓库里所有被跟踪的 png/ico 逐个比对。命中任意一条就说明官方图
  漏进了索引，直接以退出码 1 结束，适合放在提交前手动跑一遍。

  指纹文件本身在 desktop/.local-assets/ 下，被 .gitignore 排除，不会上传。

.PARAMETER Quiet
  只输出结论，不逐条打印通过项。

.EXAMPLE
  pwsh -File desktop/scripts/check_icons.ps1
#>
[CmdletBinding()]
param(
    [switch]$Quiet
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$DesktopDir = Split-Path -Parent $ScriptDir
$RepoDir = Split-Path -Parent $DesktopDir
$LocalIconDir = Join-Path $DesktopDir '.local-assets\mi-icons'
$PrintFile = Join-Path $LocalIconDir 'brand-sha1.txt'

function Get-GitExe {
    $cmd = Get-Command git -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }

    # PowerShell 的 PATH 不一定带着 Git。WorkBuddy 自带的 PortableGit 路径里
    # 含版本号，按目录名排序取最新的一个。
    $portable = Get-ChildItem -LiteralPath 'D:\Program Files\WorkBuddy\versions' -Directory -ErrorAction SilentlyContinue |
        Sort-Object Name -Descending |
        ForEach-Object {
            Join-Path $_.FullName 'resources\vendor\PortableGit\mingw64\bin\git.exe'
        } |
        Where-Object { Test-Path -LiteralPath $_ } |
        Select-Object -First 1
    if ($portable) { return $portable }

    $candidates = @(
        (Join-Path $env:ProgramFiles 'Git\cmd\git.exe'),
        (Join-Path $env:ProgramFiles 'Git\mingw64\bin\git.exe'),
        (Join-Path $env:LOCALAPPDATA 'Programs\Git\cmd\git.exe')
    )
    foreach ($c in $candidates) {
        if ($c -and (Test-Path -LiteralPath $c)) { return $c }
    }
    return $null
}

$GitExe = Get-GitExe
if (-not $GitExe) {
    Write-Host "找不到 git.exe，无法做指纹比对。把 Git 加进 PATH 再跑。" -ForegroundColor Yellow
    exit 0
}

function Invoke-Git {
    $out = & $script:GitExe -C $RepoDir @args 2>$null
    if ($LASTEXITCODE -ne 0) { return $null }
    return $out
}

if (-not (Test-Path -LiteralPath $LocalIconDir)) {
    Write-Host "找不到 $LocalIconDir，没有官方图标指纹可比对。" -ForegroundColor Yellow
    exit 0
}

# 首次运行时生成指纹，之后复用，避免每次重算
if (-not (Test-Path -LiteralPath $PrintFile)) {
    $prints = @()
    Get-ChildItem -LiteralPath $LocalIconDir -File |
        Where-Object { $_.Extension -in '.png', '.ico' } |
        ForEach-Object {
            $sha = Invoke-Git @('hash-object', '--', $_.FullName)
            if ($sha) { $prints += $sha.Trim() }
        }
    $prints | Sort-Object -Unique | Set-Content -LiteralPath $PrintFile -Encoding ASCII
    if (-not $Quiet) { Write-Host ("已生成官方图标指纹：" + $PrintFile) -ForegroundColor DarkGray }
}

$brandPrints = @(
    Get-Content -LiteralPath $PrintFile -ErrorAction SilentlyContinue |
        Where-Object { $_ -match '^[0-9a-f]{40}$' } |
        ForEach-Object { $_.Trim() }
)

if ($brandPrints.Count -eq 0) {
    Write-Host "指纹文件是空的，先确认 $LocalIconDir 里确实有官方图标。" -ForegroundColor Yellow
    exit 0
}

$tracked = @(
    Invoke-Git @('ls-files') |
        Where-Object { $_ -match '\.(png|ico)$' }
)

$bad = @()
$legacy = @()
$checked = 0

foreach ($path in $tracked) {
    $workSha = Invoke-Git @('hash-object', '--', $path)
    if (-not $workSha) { continue }
    $workSha = $workSha.Trim()

    # rev-parse 的 ":path" / "HEAD:path" 不能被 -- 挡在选项区后面，
    # 否则 git 会把它们当字面量原样打印。取结果时只认 40 位十六进制。
    $indexSha = Invoke-Git @('rev-parse', ":$path")
    if ($indexSha) {
        $indexSha = @($indexSha) | Where-Object { $_ -match '^[0-9a-f]{40}$' } | Select-Object -First 1
    }
    $headSha = Invoke-Git @('rev-parse', "HEAD:$path")
    if ($headSha) {
        $headSha = @($headSha) | Where-Object { $_ -match '^[0-9a-f]{40}$' } | Select-Object -First 1
    }

    $checked++
    $nowHits = @()
    if ($brandPrints -contains $workSha) { $nowHits += '工作区' }
    if ($indexSha -and $brandPrints -contains $indexSha) { $nowHits += '暂存区' }
    $inHead = [bool]($headSha -and $brandPrints -contains $headSha)

    if ($nowHits.Count -gt 0) {
        # 工作区或暂存区命中，下一步提交就会把官方图带上去
        $bad += [pscustomobject]@{ Path = $path; Where = ($nowHits -join '+') }
        Write-Host ("  [命中] {0}  <-- {1}" -f $path, ($nowHits -join '+')) -ForegroundColor Red
    }
    elseif ($inHead) {
        # 只在已提交历史里出现，本次提交覆盖后就干净了
        $legacy += $path
        if (-not $Quiet) {
            Write-Host ("  [历史] {0}  <-- HEAD 里还是官方图，提交后覆盖" -f $path) -ForegroundColor Yellow
        }
    }
    elseif (-not $Quiet) {
        $mark = 'ok'
        if ($headSha -and $headSha -ne $workSha) { $mark = '与 HEAD 不同（未提交改动）' }
        Write-Host ("  [{0}] {1}" -f $mark, $path) -ForegroundColor DarkGray
    }
}

# 未跟踪的 png/ico 也扫一遍，防止手动把官方图放到新路径再 git add
$untracked = @(
    Invoke-Git @('ls-files', '--others', '--exclude-standard') |
        Where-Object { $_ -match '\.(png|ico)$' }
)
foreach ($path in $untracked) {
    if ($path -like '.local-assets/*') { continue }
    $sha = Invoke-Git @('hash-object', '--', $path)
    if ($sha -and ($brandPrints -contains $sha.Trim())) {
        $bad += [pscustomobject]@{ Path = $path; Where = '未跟踪但内容相同' }
        Write-Host ("  [命中] {0}  <-- 未跟踪，但和官方图一致" -f $path) -ForegroundColor Red
    }
}

Write-Host ""
if ($bad.Count -gt 0) {
    Write-Host ("发现 {0} 处官方图标残留，先处理再提交。" -f $bad.Count) -ForegroundColor Red
    exit 1
}

$msg = "检查通过：待提交内容（工作区 + 暂存区）里没有官方图标，共核对 {0} 个跟踪文件、{1} 个未跟踪文件。" -f $checked, $untracked.Count
if ($legacy.Count -gt 0) {
    $msg += "`nHEAD 里还有 {0} 处旧版官方图，提交并推送之后才会从 GitHub 消失。" -f $legacy.Count
}
Write-Host $msg -ForegroundColor Green
exit 0
