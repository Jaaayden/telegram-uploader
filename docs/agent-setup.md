# AI Agent Setup Playbook — Telegram Video Uploader

This guide is written for AI coding agents (Antigravity, Codex, Cursor, etc.) installing or verifying **Telegram Video Uploader** (`Jaaayden/telegram-uploader`) on a user's machine.

> **Language note:** The desktop UI is currently Simplified Chinese (`zh-CN`) only.

## Security & Redaction Boundaries (Read First)

- **Never** ask the user to paste their Telegram `Bot Token`, `API Hash`, `API ID`, or `SOCKS5` proxy password into chat, terminal logs, scripts, or repository files.
- **Never** read, print, upload, or modify the OS keyring namespace `telegram-video-uploader` or the user's real data directory (`~/Library/Application Support/TelegramVideoUploader/` or `%AppData%\TelegramVideoUploader\`) unless the user explicitly asks to inspect a redacted issue.
- Only use official GitHub Releases assets from `https://github.com/Jaaayden/telegram-uploader/releases/latest` and verify them against `SHA256SUMS` from the same release.
- Treat `crash-*.log` files as sensitive (unredacted Go runtime output). Never paste them verbatim without warning the user.

## 1. Detect OS and Architecture

Run a read-only probe:

- **macOS / Linux:** `uname -s && uname -m`
  - `Darwin` + `arm64` → asset `TelegramVideoUploader-macos-arm64.zip` (requires macOS 12+)
  - `Darwin` + `x86_64` → asset `TelegramVideoUploader-macos-x86_64.zip` (requires macOS 12+)
  - `Linux` → no prebuilt GUI release binary exists; stop and explain (source/CI stub only).
- **Windows (PowerShell):** `[Environment]::Is64BitOperatingSystem; $env:PROCESSOR_ARCHITECTURE`
  - `AMD64` (Windows 10/11 64-bit) → asset `TelegramVideoUploader-windows-amd64.exe`

## 2. Download Latest Stable Release & Verify Checksum

Fetch the latest **stable** release (`releases/latest`, not `nightly`):

```bash
# macOS (adjust ASSET to match architecture)
ASSET="TelegramVideoUploader-macos-arm64.zip"
TMPDIR="$(mktemp -d)"
curl -fL "https://github.com/Jaaayden/telegram-uploader/releases/latest/download/$ASSET" -o "$TMPDIR/$ASSET"
curl -fL "https://github.com/Jaaayden/telegram-uploader/releases/latest/download/SHA256SUMS" -o "$TMPDIR/SHA256SUMS"
(cd "$TMPDIR" && grep " $ASSET\$" SHA256SUMS | shasum -a 256 -c -)
```

```powershell
# Windows PowerShell
$Asset = "TelegramVideoUploader-windows-amd64.exe"
$Tmp = New-Item -ItemType Directory -Path (Join-Path $env:TEMP ("tvu-" + [guid]::NewGuid()))
Invoke-WebRequest "https://github.com/Jaaayden/telegram-uploader/releases/latest/download/$Asset" -OutFile "$Tmp\$Asset"
Invoke-WebRequest "https://github.com/Jaaayden/telegram-uploader/releases/latest/download/SHA256SUMS" -OutFile "$Tmp\SHA256SUMS"
$Expected = (Select-String -Path "$Tmp\SHA256SUMS" -Pattern ([regex]::Escape($Asset) + '$')).Line.Split()[0]
$Actual = (Get-FileHash "$Tmp\$Asset" -Algorithm SHA256).Hash.ToLower()
if ($Actual -ne $Expected.ToLower()) { throw "SHA-256 mismatch: $Actual != $Expected" }
```

## 3. Install & Handle First-Launch Warnings

### macOS

1. Extract the zip and move the bundle to `/Applications` (required so in-app updates do not hit read-only App Translocation):
   ```bash
   ditto -x -k "$TMPDIR/$ASSET" "$TMPDIR/out"
   rm -rf /Applications/TelegramVideoUploader.app
   mv "$TMPDIR/out/TelegramVideoUploader.app" /Applications/
   ```
   *(Ask the user before overwriting an existing `/Applications/TelegramVideoUploader.app` if unsure whether it is running.)*
2. Release builds are ad-hoc signed (not Apple-notarized). With the user's approval, clear the quarantine attribute so Gatekeeper allows launch:
   ```bash
   xattr -dr com.apple.quarantine /Applications/TelegramVideoUploader.app
   ```

### Windows

1. Move `$Tmp\TelegramVideoUploader-windows-amd64.exe` to a **user-writable** folder (required for in-app updates, e.g., `$env:LOCALAPPDATA\Programs\TelegramVideoUploader\`).
2. Check that Microsoft Edge WebView2 Runtime is available (built into Windows 11 and updated Windows 10). If missing, direct the user to Microsoft's Evergreen WebView2 Runtime installer; the app also displays the official URL on launch.
3. SmartScreen may warn "Unknown publisher" because releases are not yet code-signed — let the user choose **More info → Run anyway**.

## 4. Safe Read-Only Verification

Verify the installed binary without touching real credentials or queues:

```bash
# macOS
/Applications/TelegramVideoUploader.app/Contents/MacOS/TelegramVideoUploader --version
# Optional safe demo launch (uses isolated temp data dir and in-memory mock secrets):
/Applications/TelegramVideoUploader.app/Contents/MacOS/TelegramVideoUploader --demo
```

```powershell
# Windows
& "$InstallDir\TelegramVideoUploader-windows-amd64.exe" --version
# Optional safe demo launch:
& "$InstallDir\TelegramVideoUploader-windows-amd64.exe" --demo
```

Clean up `$TMPDIR` / `$Tmp` after verification succeeds.

## 5. Hand Back to User for Credentials

Instruct the user to enter their own credentials **directly inside the app** (**设置 → Telegram 连接**):
1. `API ID` and `API Hash` from `https://my.telegram.org/`
2. `Bot Token` from `@BotFather` (`https://t.me/BotFather`)
3. Optional `SOCKS5` proxy (also reused by the in-app updater)
4. Add the Bot as a channel admin with **Post Messages** permission, click **绑定频道**, and send the one-time verification code to the channel.

## 6. Troubleshooting

| Symptom | Platform | Action |
| :--- | :--- | :--- |
| Checksum mismatch | All | Delete downloaded file and retry from `releases/latest`; do not run an unverified binary. |
| "App Translocation" / cannot auto-update | macOS | Ensure the bundle lives in `/Applications`, not `~/Downloads` or a mounted disk image. |
| `xattr` or permission error | macOS | Verify write access to `/Applications` or install under `~/Applications`. |
| Missing WebView2 Runtime | Windows | Install Microsoft's official Evergreen WebView2 Runtime, then relaunch. |
| GitHub download blocked or slow | All | Configure proxy env vars (`HTTPS_PROXY` / `ALL_PROXY`) for download, and configure `SOCKS5` inside the app for runtime updates. |
| Running two instances warning | All | Do not launch two copies for the same Bot; re-opening brings the background window forward. |
