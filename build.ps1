# 生成单文件程序。默认只生成 Windows 版；加 -All 生成全部系统。
param([switch]$All)
$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot
$local = Join-Path $PSScriptRoot '.tools\go'
if (Test-Path "$local\bin\go.exe") {
    $env:GOROOT = $local
    $env:GOPATH = Join-Path $PSScriptRoot '.tools\gopath'
    $env:GOCACHE = Join-Path $PSScriptRoot '.tools\cache'
    $env:GOTOOLCHAIN = 'local'
    $env:PATH = "$local\bin;$env:PATH"
}
$env:CGO_ENABLED = '0'

Push-Location frontend
if (-not (Test-Path node_modules)) { npm ci; if ($LASTEXITCODE) { throw '前端依赖安装失败' } }
npm run build
if ($LASTEXITCODE) { throw '前端编译失败' }
Pop-Location

$targets = @('windows/amd64')
if ($All) { $targets += 'linux/amd64', 'linux/arm64', 'darwin/amd64', 'darwin/arm64' }
New-Item -ItemType Directory -Force bin | Out-Null
$names = @()
foreach ($t in $targets) {
    $env:GOOS, $env:GOARCH = $t -split '/'
    $name = "aimarket-$($env:GOOS)-$($env:GOARCH)"
    if ($env:GOOS -eq 'windows') { $name += '.exe' }
    go build -trimpath -ldflags '-s -w' -o "bin\$name" ./cmd/aimarket
    if ($LASTEXITCODE) { throw "编译失败：$t" }
    $names += $name
    '{0}  {1:N1} MB' -f $name, ((Get-Item "bin\$name").Length / 1MB)
}
Remove-Item Env:GOOS, Env:GOARCH
if (Test-Path bin\aimarket-android-arm64.apk) { $names += 'aimarket-android-arm64.apk' }  # 由 build-android.sh 生成
$sums = $names | ForEach-Object { '{0}  {1}' -f (Get-FileHash "bin\$_").Hash.ToLower(), $_ }
[IO.File]::WriteAllText("$PSScriptRoot\bin\SHA256SUMS.txt", ($sums -join "`n") + "`n")  # Linux 的 sha256sum 只认 LF
