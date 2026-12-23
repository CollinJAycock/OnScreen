# Build a portable Linux tarball for OnScreen.
#
# Output: dist/onscreen-linux-amd64-<version>.tar.gz
#
# Contents:
#   - server / worker                 (Go binaries, linux/amd64, static; devtoken is not shipped)
#   - ffmpeg/ffmpeg + ffprobe         (ONLY with -BundleFfmpeg; Linux ships
#                                      without it by default — the distro's
#                                      ffmpeg wires up the right VAAPI driver
#                                      per GPU, which a bundled static build
#                                      can miss. `make installer-linux` passes
#                                      -NoFfmpeg; the README tells operators
#                                      to install ffmpeg from their package
#                                      manager.)
#   - start.sh                        (foreground launch)
#   - install-service.sh              (registers systemd unit)
#   - uninstall-service.sh            (removes the unit)
#   - start-deps.sh                   (docker compose up Postgres + Valkey)
#   - onscreen.service                (systemd unit template)
#   - docker-compose.deps.yml         (deps-only stack, mirrors Windows)
#   - .env.example                    (config template, Linux paths)
#   - README.md                       (quickstart)
#
# Cross-builds from Windows or runs natively on Linux. Go's CGO_ENABLED=0
# static build for linux/amd64 works identically from either host. The
# bundled ffmpeg is a static x86_64 build so it runs on glibc 2.17+ and
# musl-based distros without any system deps.
#
# Prereqs on the build host:
#   - Go 1.22+ on PATH
#   - Node.js 20+ + npm
#   - PowerShell 5.1+ (or pwsh 7+) — same shell the Windows installer uses;
#     keeps the build entrypoint identical across the two platforms.
#   - tar (Windows 10+ ships bsdtar at C:\Windows\System32\tar.exe — works
#     out of the box; on Linux it's universal).

[CmdletBinding()]
param(
    [string]$Version = "",
    [switch]$SkipFrontend = $false,
    [switch]$NoFfmpeg = $false   # smaller tarball without bundled ffmpeg
)

$ErrorActionPreference = "Stop"
$root = Resolve-Path "$PSScriptRoot\..\.."
Set-Location $root

# Force TLS 1.2 — Windows PowerShell 5.1 negotiates 1.0/1.1 by default and
# johnvansickle.com / github.com both reject those.
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12 -bor [Net.ServicePointManager]::SecurityProtocol

# ── Pinned third-party downloads ─────────────────────────────────────────────
# Same helper as the Windows build scripts: every download and every CACHED
# copy is checked against a pinned SHA-256 on each build; a mismatch deletes
# the file and fails the build. An empty hash only warns and prints the hash.
function Get-PinnedDownload {
    param([string]$Url, [string]$OutFile, [string]$Sha256)
    if (-not (Test-Path $OutFile)) {
        Write-Host "==> Downloading $Url" -ForegroundColor Cyan
        $partial = "$OutFile.partial"
        Invoke-WebRequest -Uri $Url -OutFile $partial -UseBasicParsing
        Move-Item -Force $partial $OutFile
    }
    $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $OutFile).Hash
    if (-not $Sha256) {
        Write-Warning "UNPINNED download $(Split-Path -Leaf $OutFile): sha256=$actual - verify it and pin the hash."
        return
    }
    if ($actual -ne $Sha256.ToUpperInvariant()) {
        Remove-Item -Force $OutFile
        throw "SHA-256 mismatch for $(Split-Path -Leaf $OutFile): expected $Sha256, got $actual. The file was deleted; re-verify the source before changing the pin."
    }
}

if (-not $Version) {
    # See installer/windows/build.ps1 for why we prefer the VERSION
    # file over `git describe` — the v2.0.0 tag isn't in main's history
    # so describe stamps the wrong major number.
    $verFile = Join-Path $root "VERSION"
    if (Test-Path $verFile) {
        $base = (Get-Content $verFile -Raw).Trim()
        $sha = ""
        try { $sha = (git rev-parse --short HEAD 2>$null).Trim() } catch { }
        $dirty = ""
        try {
            $dirtyOut = (git status --porcelain 2>$null)
            if ($dirtyOut) { $dirty = "-dirty" }
        } catch { }
        if ($sha) { $Version = "$base-$sha$dirty" } else { $Version = $base }
    } else {
        try { $Version = (git describe --tags --always --dirty 2>$null).Trim() } catch { }
        if (-not $Version) { $Version = "dev" }
    }
}

$buildTime = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
$ldflags = "-X main.version=$Version -X main.buildTime=$buildTime"

$cacheDir = Join-Path $PSScriptRoot ".cache"
$stageDir = Join-Path $PSScriptRoot ".stage"
$distDir  = Join-Path $root "dist"
$bundleName = "onscreen-linux-amd64-$Version"
$tarName  = "$bundleName.tar.gz"
$tarPath  = Join-Path $distDir $tarName

New-Item -ItemType Directory -Path $cacheDir, $distDir -Force | Out-Null
if (Test-Path $stageDir) { Remove-Item -Recurse -Force $stageDir }
$bundleDir = Join-Path $stageDir $bundleName
New-Item -ItemType Directory -Path $bundleDir | Out-Null

# ── Frontend ─────────────────────────────────────────────────────────────────
if (-not $SkipFrontend) {
    Write-Host "==> Building frontend..." -ForegroundColor Cyan
    Push-Location web
    # PowerShell 5.1 wraps native-command stderr lines as ErrorRecords;
    # combined with $ErrorActionPreference="Stop" that promotes any vite
    # warning (e.g. "Unused CSS selector") into a script-killing throw
    # despite npm exiting 0. Relax EAP just for the npm calls so exit
    # codes — not stderr text — decide failure.
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        # npm ci: install exactly the lockfile (with integrity checks).
        npm ci --silent
        if ($LASTEXITCODE -ne 0) { throw "npm ci failed" }
        npm run build
        if ($LASTEXITCODE -ne 0) { throw "npm run build failed" }
    } finally {
        $ErrorActionPreference = $prevEAP
        Pop-Location
    }
    if (Test-Path internal\webui\dist) { Remove-Item -Recurse -Force internal\webui\dist }
    Copy-Item -Recurse web\dist internal\webui\dist

    # TV web app (clients/xbox), served at /tvapp/. Without it the server
    # embeds a placeholder page; when the client is in the tree, a failed
    # build fails the installer rather than shipping that placeholder.
    if (Test-Path clients\xbox\package.json) {
        Write-Host "==> Building TV app..." -ForegroundColor Cyan
        Push-Location clients\xbox
        # Same EAP relaxation as the web build above.
        $prevEAP = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        try {
            npm ci --silent
            if ($LASTEXITCODE -ne 0) { throw "npm ci (clients/xbox) failed" }
            npm run build
            if ($LASTEXITCODE -ne 0) { throw "npm run build (clients/xbox) failed" }
        } finally {
            $ErrorActionPreference = $prevEAP
            Pop-Location
        }
        if (Test-Path internal\tvui\dist) { Remove-Item -Recurse -Force internal\tvui\dist }
        Copy-Item -Recurse clients\xbox\build internal\tvui\dist
        # Only dist\.gitkeep is tracked; put it back so git status stays clean.
        New-Item -ItemType File internal\tvui\dist\.gitkeep | Out-Null
    }
} else {
    Write-Host "==> Skipping frontend build (-SkipFrontend)" -ForegroundColor Yellow
}

# ── Go binaries (linux/amd64, static) ────────────────────────────────────────
Write-Host "==> Building Go binaries (linux/amd64)..." -ForegroundColor Cyan
$env:GOOS = "linux"
$env:GOARCH = "amd64"
$env:CGO_ENABLED = "0"   # static — runs on any glibc + musl distro

# cmd/devtoken is NOT shipped: it mints admin tokens from SECRET_KEY and is a
# developer tool, not part of the product.
$binaries = @(
    @{ Pkg = "./cmd/server";   Out = "server" }
    @{ Pkg = "./cmd/worker";   Out = "worker" }
)
foreach ($b in $binaries) {
    $outPath = Join-Path $bundleDir $b.Out
    Write-Host "    -> $($b.Out)" -ForegroundColor Gray
    go build -ldflags "$ldflags" -o $outPath $b.Pkg
    if ($LASTEXITCODE -ne 0) { throw "go build $($b.Pkg) failed" }
}

# ── ffmpeg ───────────────────────────────────────────────────────────────────
if (-not $NoFfmpeg) {
    # John Van Sickle's static build — has NVENC, VAAPI, libsvtav1, libdav1d.
    # Single static tarball; we extract just ffmpeg + ffprobe binaries. The
    # "release" channel is preferred over "git" for predictability — release
    # is tied to a numbered upstream version, not a moving HEAD.
    $ffmpegUrl = "https://johnvansickle.com/ffmpeg/releases/ffmpeg-release-amd64-static.tar.xz"
    $ffmpegArchive = Join-Path $cacheDir "ffmpeg-release-amd64-static.tar.xz"
    # UNPINNED on purpose: this URL is a moving "latest release" alias, so any
    # fixed hash breaks on the next upstream release, and the vendor publishes
    # only an MD5 from the same host. The helper still prints the hash so it
    # can be recorded. Opt-in only (`make installer-linux` passes -NoFfmpeg).
    Get-PinnedDownload -Url $ffmpegUrl -OutFile $ffmpegArchive -Sha256 ""
    $ffmpegStage = Join-Path $cacheDir "ffmpeg-extract"
    if (Test-Path $ffmpegStage) { Remove-Item -Recurse -Force $ffmpegStage }
    New-Item -ItemType Directory -Path $ffmpegStage | Out-Null
    Write-Host "==> Extracting ffmpeg..." -ForegroundColor Cyan
    # bsdtar (shipped with Windows 10+ at System32\tar.exe) handles .tar.xz
    # natively — same on every Linux distro. -C extracts into the target.
    tar -xf $ffmpegArchive -C $ffmpegStage
    if ($LASTEXITCODE -ne 0) { throw "tar extract failed for $ffmpegArchive" }
    $extractedBin = Get-ChildItem -Path $ffmpegStage -Recurse -Filter "ffmpeg" -File | Where-Object { $_.Name -eq "ffmpeg" } | Select-Object -First 1
    if (-not $extractedBin) { throw "ffmpeg binary not found inside johnvansickle tarball" }
    $bundledFfmpegDir = Join-Path $bundleDir "ffmpeg"
    New-Item -ItemType Directory -Path $bundledFfmpegDir -Force | Out-Null
    Copy-Item (Join-Path $extractedBin.DirectoryName "ffmpeg")  $bundledFfmpegDir
    Copy-Item (Join-Path $extractedBin.DirectoryName "ffprobe") $bundledFfmpegDir
} else {
    Write-Host "==> Skipping ffmpeg bundle (-NoFfmpeg)" -ForegroundColor Yellow
}

# ── goose + migrations ───────────────────────────────────────────────────────
# The server does not auto-migrate; it gates readiness on goose_db_version
# matching the embedded migration count. Bundle goose + the SQL files so
# start.sh / install-service.sh can run `goose up` before booting the server.
$gooseVersion = "v3.27.1"
$gooseUrl = "https://github.com/pressly/goose/releases/download/$gooseVersion/goose_linux_x86_64"
$gooseCache = Join-Path $cacheDir "goose_linux_x86_64_$gooseVersion"
# Vendor-verified: matches the v3.27.1 release's own checksums.txt and GitHub's
# asset digest for goose_linux_x86_64. Update together with $gooseVersion.
$gooseSha256 = "C5F1E5CD3B8E5DA05592C2714B079D78EC846DDC7EC1F70D474C0449E79F6AB4"
Get-PinnedDownload -Url $gooseUrl -OutFile $gooseCache -Sha256 $gooseSha256
Copy-Item $gooseCache (Join-Path $bundleDir "goose")

Write-Host "==> Copying migrations..." -ForegroundColor Cyan
$migrationsSrc = Join-Path $root "internal\db\migrations"
$migrationsDst = Join-Path $bundleDir "migrations"
New-Item -ItemType Directory -Path $migrationsDst -Force | Out-Null
Get-ChildItem -Path $migrationsSrc -Filter "*.sql" -File | ForEach-Object {
    Copy-Item $_.FullName $migrationsDst
}

# ── Static templates ─────────────────────────────────────────────────────────
Write-Host "==> Copying templates..." -ForegroundColor Cyan
$templates = @(
    "onscreen.service",
    "start.sh",
    "install-service.sh",
    "uninstall-service.sh",
    "start-deps.sh",
    "migrate.sh",
    "docker-compose.deps.yml",
    ".env.example",
    "README.md"
)
foreach ($t in $templates) {
    $src = Join-Path $PSScriptRoot $t
    if (-not (Test-Path $src)) { throw "missing template: $t" }
    Copy-Item $src $bundleDir
}
# Mounted by docker-compose.deps.yml (init) / run by hand (convert). LF comes
# from .gitattributes.
New-Item -ItemType Directory -Path (Join-Path $bundleDir "postgres") -Force | Out-Null
Copy-Item "$PSScriptRoot\..\..\docker\postgres\*.sql" (Join-Path $bundleDir "postgres")

# ── Normalise line endings on shell + service files ──────────────────────────
# Build hosts are Windows so anything authored or edited locally lands with
# CRLF. Linux bash chokes on a `#!/bin/bash\r` shebang with "bash: not
# found" (looking for the literal `bash\r` interpreter), and systemd is
# similarly fussy about CRLF in unit files. Rewrite as LF before tarring.
$lfNormalize = @("*.sh", "*.service", ".env.example", "docker-compose.deps.yml")
foreach ($pattern in $lfNormalize) {
    Get-ChildItem -Path $bundleDir -Filter $pattern -File | ForEach-Object {
        $raw = Get-Content $_.FullName -Raw
        if ($null -eq $raw) { return }
        $lf = $raw -replace "`r`n", "`n"
        # Write as UTF-8 without BOM, no trailing CRLF appended by Set-Content.
        [System.IO.File]::WriteAllText($_.FullName, $lf, [System.Text.UTF8Encoding]::new($false))
    }
}

# ── Stamp version into README ─────────────────────────────────────────────────
$readmePath = Join-Path $bundleDir "README.md"
(Get-Content $readmePath -Raw) `
    -replace "<VERSION>", $Version `
    -replace "<BUILD_TIME>", $buildTime `
    | Set-Content -Encoding utf8 -NoNewline $readmePath

# ── Tarball ──────────────────────────────────────────────────────────────────
Write-Host "==> Tarballing to $tarPath..." -ForegroundColor Cyan
if (Test-Path $tarPath) { Remove-Item -Force $tarPath }
# Use tar with -C $stageDir so the archive contains the bundle dir as
# its top-level entry (extracts to onscreen-linux-amd64-<ver>/...).
# Pass --owner=0 --group=0 so the archive isn't tagged with the
# build-host's user — keeps install-service.sh's chown step idempotent.
Push-Location $stageDir
# Pass --owner=0 --group=0 so the archive isn't tagged with the
# build-host's user — keeps install-service.sh's chown step idempotent.
#
# Note on file modes: bsdtar on Windows doesn't pick up Unix execute
# bits from NTFS, so .sh and the Go binaries come out 0644 in the
# archive. The README's Quickstart includes the `chmod +x *.sh server
# worker goose ffmpeg/*` step right after extraction. The CRLF
# normalisation above is what actually fixes most of the "not
# recognized" symptoms — wrong line endings in #!/bin/bash break the
# shebang outright; missing exe bits just need one chmod.
tar --owner=0 --group=0 -czf $tarPath $bundleName
Pop-Location
if ($LASTEXITCODE -ne 0) { throw "tar create failed for $tarPath" }

$size = "{0:N1} MB" -f ((Get-Item $tarPath).Length / 1MB)
Write-Host "==> Done." -ForegroundColor Green
Write-Host "    $tarPath  ($size)"
