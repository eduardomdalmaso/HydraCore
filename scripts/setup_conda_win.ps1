# Setup HydraCore Windows test environment in Miniconda
# Creates/updates the 'hydracore' env (Python 3.11 + deps + m2w64-gcc) and builds _shm_atomic.dll.
param(
    [string]$EnvName = "hydracore"
)

$ErrorActionPreference = "Stop"

function Find-Conda {
    $cmd = Get-Command conda -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    $candidates = @(
        "$env:USERPROFILE\miniconda3\Scripts\conda.exe",
        "$env:USERPROFILE\anaconda3\Scripts\conda.exe",
        "C:\ProgramData\miniconda3\Scripts\conda.exe",
        "C:\ProgramData\anaconda3\Scripts\conda.exe"
    )
    foreach ($c in $candidates) {
        if (Test-Path $c) { return $c }
    }
    return $null
}

$conda = Find-Conda
if (-not $conda) {
    Write-Error "Conda/Miniconda not found. Install Miniconda or add conda.exe to PATH."
    exit 1
}

Write-Host "[1/4] Using conda: $conda" -ForegroundColor Cyan

$envsOut = & $conda env list
if ($envsOut -match "^\s*$EnvName\s") {
    Write-Host "[2/4] Updating existing env '$EnvName'..." -ForegroundColor Cyan
    & $conda env update -n $EnvName -f environment.yml --prune
} else {
    Write-Host "[2/4] Creating env '$EnvName' from environment.yml..." -ForegroundColor Cyan
    & $conda env create -n $EnvName -f environment.yml
}

Write-Host "[3/4] Installing gcc toolchain (conda-forge) for _shm_atomic.dll..." -ForegroundColor Cyan
& $conda install -n $EnvName -c conda-forge -y gcc

Write-Host "[4/4] Building sdk/python/hydrastream/_shm_atomic.dll..." -ForegroundColor Cyan
$src = "sdk/python/hydrastream/_shm_atomic.c"
$out = "sdk/python/hydrastream/_shm_atomic.dll"
& $conda run -n $EnvName gcc -O3 -Wall -Wextra -Werror -shared $src -o $out
if ($LASTEXITCODE -ne 0) {
    Write-Error "Failed to compile $out"
    exit 1
}

Write-Host "Smoke-testing Python SHM v2 reader in '$EnvName'..." -ForegroundColor Cyan
& $conda run -n $EnvName python -c "import sys; sys.path.insert(0, 'sdk/python'); import hydrastream.reader_v2 as r2; print('SHM v2 DLL OK:', r2._ATOMIC_SO_PATH)"
if ($LASTEXITCODE -ne 0) {
    Write-Error "Smoke test failed."
    exit 1
}

Write-Host ""
Write-Host "Checking external tools:" -ForegroundColor Cyan
foreach ($t in @("go", "cargo", "rustc", "ffmpeg", "mediamtx")) {
    $found = Get-Command $t -ErrorAction SilentlyContinue
    if ($found) {
        Write-Host "  [OK] $t -> $($found.Source)" -ForegroundColor Green
    } else {
        Write-Host "  [MISSING] $t" -ForegroundColor Yellow
    }
}

Write-Host ""
Write-Host "Done! Activate with: conda activate $EnvName" -ForegroundColor Green
