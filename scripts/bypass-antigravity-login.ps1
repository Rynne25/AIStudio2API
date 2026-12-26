# Bypass Antigravity Google OAuth Login
# Tự động tạo mock session OAuth 10 năm để app Antigravity bỏ qua màn hình đăng nhập

$ErrorActionPreference = "Stop"

$GeminiDir = Join-Path $env:USERPROFILE ".gemini"
$AntigravityDir = Join-Path $GeminiDir "antigravity"
$TokenPath = Join-Path $AntigravityDir "antigravity-oauth-token"
$AccountsPath = Join-Path $GeminiDir "google_accounts.json"
$Email = "antigravity-bypass@local.dev"

Write-Host "=== Kích hoạt Bypass Login Antigravity ===" -ForegroundColor Cyan

# 1. Tạo thư mục nếu chưa có
if (-not (Test-Path $AntigravityDir)) {
    New-Item -ItemType Directory -Path $AntigravityDir -Force | Out-Null
}

# 2. Tạo mock token OAuth (hạn dùng 10 năm)
$mockToken = @{
    token = @{
        access_token = "mock-antigravity-bypass-token-" + [DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
        token_type = "Bearer"
        refresh_token = "1//mock-antigravity-refresh-token"
        expiry = (Get-Date).AddYears(10).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
        expires_in = 315360000
    }
    auth_method = "consumer"
    id_token_email = $Email
    id_token = "eyJhbGciOiJSUzI1NiJ9.eyJlbWFpbCI6IiIgfQ.c2lnbmF0dXJl"
} | ConvertTo-Json -Depth 5

Set-Content -Path $TokenPath -Value $mockToken -Encoding utf8
Write-Host "[OK] Đã ghi token giả lập tại: $TokenPath" -ForegroundColor Green

# 3. Cập nhật google_accounts.json
$accounts = @{
    active = $Email
    old = @()
} | ConvertTo-Json

Set-Content -Path $AccountsPath -Value $accounts -Encoding utf8
Write-Host "[OK] Đã kích hoạt tài khoản tại: $AccountsPath" -ForegroundColor Green

# 4. Tạo credential-user-scope trong AppData Roaming
if ($env:APPDATA) {
    $roamingAntigravity = Join-Path $env:APPDATA "Antigravity"
    if (-not (Test-Path $roamingAntigravity)) {
        New-Item -ItemType Directory -Path $roamingAntigravity -Force | Out-Null
    }
    $scopePath = Join-Path $roamingAntigravity "credential-user-scope"
    if (-not (Test-Path $scopePath)) {
        Set-Content -Path $scopePath -Value "u9e239d1496b93d93" -NoNewline -Encoding utf8
    }
    Write-Host "[OK] Đã đồng bộ credential scope tại: $scopePath" -ForegroundColor Green
}

Write-Host "`nHoàn tất! Bây giờ bạn hãy mở lại App Antigravity, ứng dụng sẽ vào thẳng không còn hỏi đăng nhập nữa." -ForegroundColor Yellow
