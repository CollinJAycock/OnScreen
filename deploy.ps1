$ErrorActionPreference = "Stop"
Set-Location $PSScriptRoot

Get-Content .env.dev | ForEach-Object {
    if ($_ -match '^\s*export\s+(\w+)=["'']?(.+?)["'']?\s*$') {
        [Environment]::SetEnvironmentVariable($Matches[1], $Matches[2], "Process")
    }
}

# Prepend TOOLS_PATH (from .env.dev, semicolon-separated) so the server can
# find fpcalc, ffmpeg, etc. Inherited by Start-Process below.
if ($env:TOOLS_PATH) {
    $env:Path = "$env:TOOLS_PATH;$env:Path"
}

Write-Host "==> Building frontend..." -ForegroundColor Cyan
Push-Location web
npm install
npm run build
Pop-Location
if (Test-Path internal\webui\dist) { Remove-Item -Recurse -Force internal\webui\dist }
Copy-Item -Recurse web\dist internal\webui\dist

# TV web app (clients/xbox), served at /tvapp/. A failed TV build only warns:
# the server still deploys, serving whatever internal\tvui\dist already holds
# (the placeholder page when it was never built). Only dist\.gitkeep is
# tracked, so it is recreated after the copy to keep `git status` clean.
if (Test-Path clients\xbox\package.json) {
    Write-Host "==> Building TV app..." -ForegroundColor Cyan
    $tvBuilt = $false
    Push-Location clients\xbox
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        npm install
        if ($LASTEXITCODE -eq 0) { npm run build }
        $tvBuilt = ($LASTEXITCODE -eq 0) -and (Test-Path build\index.html)
    } finally {
        $ErrorActionPreference = $prevEAP
        Pop-Location
    }
    if ($tvBuilt) {
        if (Test-Path internal\tvui\dist) { Remove-Item -Recurse -Force internal\tvui\dist }
        Copy-Item -Recurse clients\xbox\build internal\tvui\dist
        New-Item -ItemType File internal\tvui\dist\.gitkeep | Out-Null
    } else {
        Write-Host "==> TV app build failed; keeping the previous /tvapp/ build" -ForegroundColor Yellow
    }
}

Write-Host "==> Building server..." -ForegroundColor Cyan
# Prefer the VERSION file at repo root — `git describe` falls back to
# v1.1.2 because v2.0.0 was tagged on a sidetrack not in main's
# history, which would stamp the wrong major on the dev binary.
if (Test-Path "VERSION") {
    $base = (Get-Content "VERSION" -Raw).Trim()
    $sha = ""
    try { $sha = (git rev-parse --short HEAD 2>$null).Trim() } catch { }
    $dirty = ""
    try {
        $dirtyOut = (git status --porcelain 2>$null)
        if ($dirtyOut) { $dirty = "-dirty" }
    } catch { }
    if ($sha) { $version = "$base-$sha$dirty" } else { $version = $base }
} else {
    try { $version = git describe --tags --always --dirty 2>$null } catch { }
    if (-not $version) { $version = "dev" }
}
$buildTime = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
go build -ldflags "-X main.version=$version -X main.buildTime=$buildTime" -o bin\server.exe .\cmd\server
if ($LASTEXITCODE -ne 0) { throw "Go build failed" }

Write-Host "==> Running migrations..." -ForegroundColor Cyan
# The DSN without pgxpool's pool_* parameters (pool_max_conns, ...): they size
# the server's pools from the same DATABASE_URL (docs/deployment.md), and
# goose's pgx driver would send them to PostgreSQL, which refuses the
# connection. Same rules as scripts/dsn-without-pool-params.sh: in a URL only
# the query is touched (the user info runs to the first '@' ahead of any '/'),
# and libpq refuses an empty pair.
function Remove-DsnPoolParams([string]$Dsn) {
    if ($Dsn -match '^(postgres(?:ql)?://(?:[^@/]*@)?[^?]*)\?(.*)$') {
        $base = $Matches[1]
        $kept = @($Matches[2] -split '&' | Where-Object { $_ -ne '' -and $_ -cnotlike 'pool_*' })
        if ($kept.Count -eq 0) { return $base }
        return $base + '?' + ($kept -join '&')
    }
    if ($Dsn -match '^postgres(?:ql)?://') { return $Dsn }
    return ($Dsn -creplace '(^|\s)pool_\w+\s*=\s*(''[^'']*''|\S*)', '')
}
# DSN goes to goose via GOOSE_DBSTRING (env), not argv, so the DB password
# never appears in the process command line (visible to process listings).
$env:GOOSE_DBSTRING = Remove-DsnPoolParams $env:DATABASE_URL
try {
    goose -dir internal\db\migrations postgres up
    if ($LASTEXITCODE -ne 0) { throw "Migration failed" }
} finally {
    # Don't leak it into the server process started below.
    Remove-Item Env:\GOOSE_DBSTRING -ErrorAction SilentlyContinue
}

Write-Host "==> Stopping old server..." -ForegroundColor Cyan
$oldProcs = Get-Process -Name server -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "*OnScreen*" }
if ($oldProcs) {
    # Graceful: send Ctrl+C so the Go signal handler runs pool.Close() / server.Shutdown().
    # GenerateConsoleCtrlEvent only works within the same console group, so we use
    # taskkill without /F which sends WM_CLOSE — Go maps this to os.Interrupt on Windows.
    foreach ($p in $oldProcs) {
        taskkill /PID $p.Id 2>$null
    }
    # Wait up to 10 s for the process to exit gracefully.
    $deadline = (Get-Date).AddSeconds(10)
    while ((Get-Date) -lt $deadline) {
        $still = Get-Process -Name server -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "*OnScreen*" }
        if (-not $still) { break }
        Start-Sleep -Milliseconds 500
    }
    # Force-kill if it didn't exit in time.
    Get-Process -Name server -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "*OnScreen*" } | Stop-Process -Force -ErrorAction SilentlyContinue
    Start-Sleep -Milliseconds 500
}

Write-Host "==> Starting server..." -ForegroundColor Cyan
$logPath = Join-Path $PSScriptRoot "bin\server.log"
$proc = Start-Process -FilePath .\bin\server.exe -PassThru -WindowStyle Hidden `
    -RedirectStandardOutput $logPath -RedirectStandardError "$logPath.err"
Start-Sleep -Seconds 3

if (-not $proc.HasExited) {
    Write-Host "==> Server running (PID $($proc.Id)) on :7070" -ForegroundColor Green
    Write-Host "==> Logs: Get-Content $logPath -Wait" -ForegroundColor DarkGray
} else {
    Write-Host "==> Server failed to start!" -ForegroundColor Red
    if (Test-Path $logPath)      { Write-Host "--- stdout ---"; Get-Content $logPath -Tail 40 }
    if (Test-Path "$logPath.err"){ Write-Host "--- stderr ---"; Get-Content "$logPath.err" -Tail 40 }
    exit 1
}
