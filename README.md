<p align="center">
  <img src="packaging/icon/icon-256.png" alt="Telegram Uploader icon" width="96" height="96">
</p>

<h1 align="center">Telegram Uploader</h1>

<p align="center">
  A focused macOS &amp; Windows desktop app that queues local MP4 videos and images and uploads them strictly in order to a Telegram channel via MTProto Bot API — bypassing the 50&nbsp;MB limit with resumable chunks, single or multi-item albums (2–10 items), photo/original modes, and custom captions.
</p>

<p align="center">
  <a href="https://github.com/Jaaayden/telegram-uploader/releases/latest"><img src="https://img.shields.io/github/v/release/Jaaayden/telegram-uploader?style=flat-square&amp;label=Release" alt="Latest Release"></a>
  <a href="https://github.com/Jaaayden/telegram-uploader/actions/workflows/build.yml"><img src="https://github.com/Jaaayden/telegram-uploader/actions/workflows/build.yml/badge.svg" alt="Build CI"></a>
  <img src="https://img.shields.io/badge/Platform-macOS%2012%2B%20%7C%20Windows%2010%2F11-0f172a?style=flat-square" alt="Platform: macOS 12+ | Windows 10/11">
  <img src="https://img.shields.io/badge/Go-1.26%2B-00ADD8?style=flat-square&amp;logo=go&amp;logoColor=white" alt="Go 1.26+">
  <img src="https://img.shields.io/badge/UI-%E7%AE%80%E4%BD%93%E4%B8%AD%E6%96%87_(zh--CN)-2f7df6?style=flat-square" alt="UI Language: Simplified Chinese (zh-CN)">
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MITNC--1.1-red.svg?style=flat-square" alt="License: MITNC-1.1"></a>
</p>

<p align="center">
  <strong>English</strong> | <a href="./README.zh-CN.md">简体中文</a>
</p>

<p align="center">
  <a href="#why-this-app">Features</a> ·
  <a href="#screenshots">Screenshots</a> ·
  <a href="#install--quick-start">Download &amp; Setup</a> ·
  <a href="#privacy-security--reliability">Privacy &amp; Reliability</a> ·
  <a href="#troubleshooting--faq">FAQ</a> ·
  <a href="#contributing">Contributing</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/main-dark.png">
    <img src="docs/screenshots/main-light.png" alt="Telegram Uploader main queue window showing sequential video and image uploads with thumbnails, completion stats, live speed, and oversize warning (demo data, zh-CN UI)" width="900">
  </picture>
  <br>
  <em>Main queue running in safe <code>--demo</code> mode (follows system light/dark theme; current desktop UI is Simplified Chinese only).</em>
</p>

> [!NOTE]
> **Desktop UI language:** The application interface (`internal/webui/index.html`) is currently **Simplified Chinese (`zh-CN`) only**, with no English UI toggle yet. All screenshots show the real `zh-CN` interface populated with built-in `--demo` sample data.

---

## Why This App

- **Strict sequential order &amp; flexible albums:** Files upload one after another so channel messages match your queue order. Send individually (default caption: filename without media extension), or group **2–10 items** into one Telegram media group with a combined newline caption (truncated safely at 1,024 UTF-16 code units). You can also **Merge into Group** or **Split to Single** directly inside the queue.
- **Videos and images (photo or original file):** Supports `.mp4` videos and `.jpg`, `.jpeg`, `.png`, `.webp`, `.gif`, `.bmp`, `.tif`, `.tiff`, `.heic`, `.heif` images with lazy list thumbnails. Choose **Photo** (compressed preview/grid, album-compatible with videos) or **Original Document** (lossless, no 10 MB/dimension cap; kept in separate document groups per Telegram rules). Oversize (`> 10 MB`), large (`W+H > 10,000 px`), extreme-ratio (`> 20:1`), WebP, or HEIC images trigger a choice right in the add-queue modal: auto-convert/resize to JPG, send as original document, or skip.
  - **HEIC platform support:** macOS uses built-in `/usr/bin/sips`; Windows uses native **WIC** (`windowscodecs.dll`, pure Go, zero CGO) — when HEIF/HEVC extensions are missing on Windows, the modal flags it cleanly and offers original-document upload or skip.
- **Bot-only MTProto upload (no 50 MB cap):** Never logs into a personal phone account. Uploads directly over Telegram MTProto via `gotd/td` and displays the Bot's real server-reported file size limit (typically ~2 GiB / 1.95 GiB).
- **No duplicate posts on interruption:** Failures during chunk transfer retry automatically (5 times, `2/5/10/20/40s` backoff) from confirmed `512 KiB` parts. Interruptions at the final message-submission step stop as **"待确认" (Needs Confirmation)** instead of retrying blindly.
- **Persistent queue with full control:** Drag-and-drop files or folders, duplicate detection, drag-to-reorder, batch Caption templates (`{name}`, `{index}`, `{total}`), safe cross-volume file moving (SHA-256 verified before removing source), pause/resume, scheduled start, and background menu bar / tray operation.
- **Tunable throughput without wasting quota:** Defaults to adaptive **Auto** concurrency (`2–16` parts, adjusts live to throughput, latency, and rate/flood signals), with fixed Compatibility (`4`), Balanced (`8`), and Fast (`12`) presets, plus a live upload rate limit (`MB/s` or unlimited) — both effective immediately including active uploads.
- **Tiny, self-contained native footprint:** Uses the OS WebView (`WKWebView` on macOS, `WebView2` on Windows) with zero bundled Chromium, zero network listeners, and no Go/Python/FFmpeg/TDLib/Local Bot API Server prerequisites.

| Metric (measured from `v2026.12.2` Release &amp; CI) | macOS (arm64) | macOS (x86_64) | Windows (amd64) |
| :--- | ---: | ---: | ---: |
| Release artifact size | 6.57 MiB (`6,893,671 B`) | 7.34 MiB (`7,697,889 B`) | 20.97 MiB (`21,992,448 B`) |
| CI size budget (`.github/workflows/build.yml`) | 12 MiB | 12 MiB | 30 MiB |
| Part size / Resume threshold | `512 KiB` / `> 10 MiB` | `512 KiB` / `> 10 MiB` | `512 KiB` / `> 10 MiB` |
| Automatic in-app updates | Yes (`releases/latest`) | Yes (`releases/latest`) | Yes (`releases/latest`) |

```mermaid
flowchart LR
  A["Local Video &amp; Image Queue<br/>(Natural sort, JSON)"] --> B["Upload 512 KiB Parts<br/>(Auto 2–16 / 4 / 8 / 12, Rate limit)"]
  B -->|"Intermittent error"| R["Auto Retry (5x)<br/>2s → 5s → 10s → 20s → 40s<br/>Resume from confirmed parts"]
  R --> B
  B -->|"Parts ready"| C{"Submit Mode"}
  C -->|"Single"| S["messages.sendMedia<br/>(with random_id)"]
  C -->|"Album (≤10)"| M["messages.uploadMedia<br/>then messages.sendMultiMedia"]
  M --> S2["Channel Message Sent<br/>(Time, Elapsed, Avg Speed)"]
  S -->|"Success"| S2
  S -->|"Missing parts error"| B
  S -->|"Unknown outcome"| U["Mark 'Needs Confirmation'<br/>(User checks channel first)"]
```

> No tool can guarantee zero platform restrictions. Upload only content you have the right to share to channels you manage, do not run two instances with the same Bot token, and do not use this app for spam.

---

## Screenshots

<p align="center">
  <img src="docs/screenshots/add-files-modal.png" alt="Add files modal showing mixed video and image candidates with thumbnails, Photo vs Original Document toggle, and Single vs Album (2–10 items) selector (demo data, zh-CN UI)" width="820">
  <br>
  <em><strong>Add Files Modal</strong> — Mixed video &amp; image thumbnails, Photo vs Original Document toggle, and Single or Album (2–10 items) grouping.</em>
</p>

<table>
  <tr>
    <td width="50%" align="center">
      <img src="docs/screenshots/settings-connection.png" alt="Settings panel showing Telegram Bot connection form with non-echoed secret placeholders, bound demo channel, and concurrency selector" width="100%">
      <br>
      <sub><strong>Connection &amp; Channel Binding</strong> — Secrets stay in the OS keyring and are never echoed back.</sub>
    </td>
    <td width="50%" align="center">
      <img src="docs/screenshots/settings-upload.png" alt="Settings panel showing adaptive Auto (2–16) and fixed concurrency presets (4/8/12), rate limit input and presets, real-time Bot file size limit, About v2026.12.2, and disk log toggle" width="100%">
      <br>
      <sub><strong>Upload Tuning &amp; About</strong> — Auto (2–16) &amp; fixed concurrency presets, live rate limiter, Bot limit (1.95 GB), and v2026.12.2 updater.</sub>
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <img src="docs/screenshots/caption-batch.png" alt="Batch Caption editor modal applying template with index, total, and name placeholders and showing live per-item preview" width="100%">
      <br>
      <sub><strong>Batch Caption Editor</strong> — Templates (<code>{name}</code>, <code>{index}</code>, <code>{total}</code>), prefix/suffix, find/replace, and live preview.</sub>
    </td>
    <td width="50%" align="center">
      <img src="docs/screenshots/logs-panel.png" alt="In-app Upload Logs drawer with category filters, copy/clear buttons, disk persistence toggle, run summary, pause notice, and completed upload record" width="100%">
      <br>
      <sub><strong>Upload Logs &amp; Privacy Toggle</strong> — Filterable history, run summary, one-click clear, and optional disk persistence.</sub>
    </td>
  </tr>
</table>

---

## Install & Quick Start

### Setup with an AI Agent (Recommended)

Copy this prompt into your AI coding agent (Antigravity, Codex, Cursor, etc.):

```text
Follow https://github.com/Jaaayden/telegram-uploader/blob/main/docs/agent-setup.md to install and verify Telegram Uploader on this machine (download the latest stable release asset, verify SHA256SUMS, handle OS first-launch warnings, and run a safe --version / --demo check without requesting or saving any Telegram credentials).
```

See [`docs/agent-setup.md`](./docs/agent-setup.md) for the step-by-step agent playbook (OS detection, checksum verification, macOS `/Applications` placement, Windows WebView2 check, troubleshooting, and redaction boundaries).

### Manual Download & Compatibility

Download the package matching your system from [GitHub Releases](https://github.com/Jaaayden/telegram-uploader/releases/latest):

| Platform | Release Asset | Min OS &amp; Runtime |
| :--- | :--- | :--- |
| macOS (Apple Silicon) | `TelegramUploader-macos-arm64.zip` | macOS 12+ (`WKWebView`, built-in) |
| macOS (Intel) | `TelegramUploader-macos-x86_64.zip` | macOS 12+ (`WKWebView`, built-in) |
| Windows (64-bit) | `TelegramUploader-windows-amd64.exe` | Windows 10 / 11 + Microsoft Edge WebView2 Runtime (built into Win11 &amp; updated Win10; app shows official install URL if missing) |
| Checksums | `SHA256SUMS` | Verify integrity of downloaded assets |

- `v*` tags are stable releases; `nightly` is a rolling prerelease published on demand via `workflow_dispatch` (with `publish_nightly=true`). The in-app updater only checks **stable** `releases/latest`, checks on launch and every 24 hours (toggleable), uses your configured SOCKS5 proxy, verifies byte size and `SHA256SUMS`, and keeps the previous copy beside the new one until the next healthy launch (macOS: `.TelegramUploader.app.previous`; Windows: `*.exe.old`).
- **Auto-update boundaries:** Updates cannot install while an upload is running, from a read-only folder, or while macOS runs the app via App Translocation (drag the `.app` to `/Applications` first). Development and `--demo` builds disable the updater.

> [!NOTE]
> **Upgrading from `TelegramVideoUploader` (≤ `v2026.12.1`):** Because the app bundle, executable, and release assets were renamed to `TelegramUploader`, please download `TelegramUploader` once manually and remove the old `TelegramVideoUploader.app`/`.exe`. On first launch, your existing data folder (`TelegramVideoUploader` → `TelegramUploader`) and OS keyring entries (`telegram-video-uploader` → `telegram-uploader`) migrate automatically (macOS Keychain may prompt once for permission). Subsequent releases update in-app normally.

> [!IMPORTANT]
> **First launch (unsigned builds):** Release binaries are currently **not** Apple-notarized (macOS uses ad-hoc signing) or Windows code-signed.
> - **macOS:** Move `TelegramUploader.app` into `/Applications`, then right-click → **Open**, or run:
>   `xattr -dr com.apple.quarantine /Applications/TelegramUploader.app`
> - **Windows:** If SmartScreen shows "Unknown publisher", select **More info → Run anyway**.

### Quick Start

1. **Create Telegram credentials:** Get an `API ID` and `API Hash` from [my.telegram.org](https://my.telegram.org/), create a Bot via [BotFather](https://t.me/BotFather) to get a `Bot Token`, and add the Bot as an **Administrator** to your target Channel with only the **Post Messages** permission.
2. **Connect:** Open the app, click the top-left connection status or **设置 (Settings)**, fill in the three credentials (optional `SOCKS5` proxy), and click **保存并连接 (Save &amp; Connect)**. Saved secrets are never echoed back; leave fields blank to keep existing values.
3. **Bind the channel:** Click **绑定频道 (Bind Channel)**, copy the one-time verification code, and post it temporarily to your target channel. The app verifies posting permission and saves the channel automatically.
4. **Test small first:** Drop two tiny MP4 or image files to verify ordering, caption formatting, and channel permissions before queuing a large batch.

<details>
<summary><strong>Daily usage &amp; advanced features</strong></summary>

- **Adding videos, images &amp; albums:** Drag files/folders onto the window or click **添加文件 (Add Files)**. Folders scan only top-level `.mp4` and supported image files (no recursion, no symlinks). Candidates sort naturally (`2.mp4` before `10.mp4`). When images are present, pick **Photo (相册图)** or **Original Document (原图文件)** and choose how to handle restricted photos (auto-convert/resize to JPG, send as original document, or skip). When adding 2+ items, choose **单独发送 (Single)** or **合并发送 (Album, 2–10 items/message)**; trailing single items send individually, and oversize items are excluded and break contiguous runs.
- **Duplicates:** Identical queued paths prompt you to either **跳过重复的 (Skip, default)** or **重新加入队列 (Re-queue at tail; already-sent items will post again)**. Active/sending/confirming items cannot be replaced. Same-name + same-size files in another directory are flagged as suspected duplicates and unchecked by default.
- **Queue management &amp; reordering:** Filter tabs (**全部 / 待上传 / 进行中 / 已完成 / 需处理**), multi-select, batch delete (local queue only — never deletes disk files or Telegram messages), **重置任务 (Reset)** for cancelled/failed/interrupted/skipped jobs, and **移动文件 (Move Files)** for oversize/failed/sent/selected jobs (never overwrites targets; cross-volume moves copy, verify SHA-256, sync, then delete source). Queued items reorder via drag handle (`⋮⋮`) or toolbar buttons.
- **Custom &amp; batch Captions:** Single or batch edit for queued/recoverable items: template placeholders `{name}`, `{index}`, `{total}`, prefix/suffix, find/replace, empty caption (no text), or restore filename default. Album groups share one caption (newline-joined filenames by default, truncated at 1,024 UTF-16 code units).
- **Pause, resume &amp; schedule:** Pause stops immediately and resumes from confirmed parts later; **传完当前后暂停 (Pause after current)** waits for the active file. Scheduling works while idle, paused, or uploading (uploading → pauses now, resumes at scheduled time). Keep the app running in the background; quitting fully prevents automatic wake-up, and pending schedules restore on next launch.
- **Background run &amp; single instance:** Closing the window (`⌘W` / close button) hides it to the macOS menu bar or Windows notification area while uploads/schedules keep running. Re-launching brings the existing window forward instead of spawning a second Bot instance. Quit via tray/menu **退出** or `⌘Q` (prompts if uploading or scheduled).
- **Resumable uploads &amp; missing-part repair:** Files `> 10 MiB` upload in `512 KiB` parts via `upload.saveBigFilePart`. Telegram keeps uploaded parts for an undocumented window ("minutes to hours"). On resume, remaining parts upload first; if Telegram reports `FILE_PART_*` missing on submit (no message created), only the earlier missing parts are re-uploaded under the same file ID (**正在补传 xx%**). Only if that also fails is progress discarded for a full re-upload.
- **Concurrency &amp; rate limiting:** Defaults to **Auto (`2–16` adaptive, recommended)**, dynamically tuning part concurrency by throughput, latency, and rate/flood signals; fixed presets remain available for Compatibility (`4` parts), Balanced (`8` parts), and Fast (`12` parts). No synthetic speed-test uploads are performed. Both concurrency changes and rate limits apply immediately (including active uploads); rate limits act as an average speed over `512 KiB` bursts.

</details>

<details>
<summary><strong>Keyboard shortcuts &amp; mouse actions</strong></summary>

| Action | Shortcut | Notes |
| :--- | :--- | :--- |
| Select all visible items | <kbd>Ctrl</kbd> / <kbd>⌘</kbd> + <kbd>A</kbd> | Active when not typing in an input or modal |
| Toggle item selection | <kbd>Ctrl</kbd> / <kbd>⌘</kbd> + Click | Also works on row checkbox |
| Range select | <kbd>Shift</kbd> + Click | Selects from last anchor row |
| Move selected up / down | <kbd>Alt</kbd> + <kbd>↑</kbd> / <kbd>↓</kbd> | For queued/movable items |
| Remove selected from queue | <kbd>Delete</kbd> / <kbd>Backspace</kbd> | Local queue only; files &amp; channel posts untouched |
| Cancel drag / close overlay / clear selection | <kbd>Escape</kbd> | Closes popovers, drawers, or modals first |
| Copy file path | Double-click row | Copies full local path to clipboard |

</details>

---

## Privacy, Security & Reliability

- **Local data directory** (mode `0700`; files `0600`; override via `TU_DATA_DIR`, legacy fallback `TVU_DATA_DIR`):
  - **macOS:** `~/Library/Application Support/TelegramUploader/` (auto-migrated from `TelegramVideoUploader/`)
  - **Windows:** `%AppData%\TelegramUploader\` (auto-migrated from `TelegramVideoUploader\`)
- **Credentials &amp; session encryption:** `Bot Token`, `API Hash`, `Proxy Password`, and the base64 32-byte `session_key` are stored **only** in the OS keyring (`telegram-uploader` via `zalando/go-keyring`: macOS Keychain / Windows Credential Manager; auto-copied once from `telegram-video-uploader`) — never in JSON files. `telegram-session.enc` is encrypted with **AES-256-GCM** (nonce prepended, atomic `0600` write).
- **Network &amp; telemetry:** **Zero telemetry, zero analytics, zero automatic log uploads.** Normal desktop builds listen on **no network ports** (UI loads from memory via WKWebView / WebView2). Outbound connections go only to Telegram MTProto servers (optionally via your SOCKS5 proxy) and GitHub API/Releases for update checks (toggleable). Update checksums (`SHA256SUMS`) protect against corrupted downloads over HTTPS; they are not an independent code signature.
- **Log privacy &amp; redaction:** Disk logging (`logs/app.log`) can be turned off via the **持久化保存到磁盘** toggle and wiped anytime with **清除日志** (deletes both UI panel and disk backups). `app.log` redacts common credential formats (`api_hash`, `bot_token`, `password`, `secret`, `bearer`, Telegram bot-token patterns), though it records **media basenames** (without folder paths). `crash-<run-id>.log` is raw Go runtime panic output and is **not redacted** — always inspect before sharing.

<details>
<summary><strong>Reliability &amp; recovery matrix</strong></summary>

| Scenario | Behavior |
| :--- | :--- |
| Chunk/connection error before submission | Retries 5 times (`2, 5, 10, 20, 40s` backoff) resuming confirmed parts; marks failed and advances queue if exhausted |
| Disconnect / cancel during message submission | Stops as **待确认 (Needs Confirmation)** without blind retry; user checks channel before marking sent or re-uploading |
| Process crash or force-kill | In-flight jobs restore as **中断 (Interrupted)**; queue, pause state, and per-message `random_id` persist atomically |
| Telegram `FLOOD_WAIT` | Waits the duration requested by the server; no paid flood skip, no parallel-file bypass |
| Truncated trailing `mdat` box in MP4 (valid `moov`) | Shows warning **源 MP4 尾部结构不完整** and uploads as-is without modifying the source file |
| File exceeds current Bot upload limit | Skipped from upload; one-click safe move (never overwrites; cross-volume copy → SHA-256 check → sync → delete source) |
| Corrupt session or deleted keyring key | Renames unreadable file to `telegram-session.enc.invalid` and logs in again with Bot Token (temporary keyring errors keep the file intact) |
| System auto-sleep during uploads | Uses `caffeinate` on macOS and `SetThreadExecutionState` on Windows |

In-flight byte progress and resume checkpoints stay in memory until a state transition (pause/cancel/fail/exit), avoiding per-chunk fsync stalls.

</details>

<details>
<summary><strong>Diagnostic log files &amp; fields</strong></summary>

Inside `<data-dir>/logs/`:
- `app.log`: Low-frequency lifecycle events (`job_start`, `job_sent` with `finished_at`/`elapsed`/`avg_speed`/`sent_bytes`, `job_attempt_end`, `queue_stop`). Max `5 MiB`, keeps up to `3` rotated backups.
- `crash-<run-id>.log`: Captures Go runtime panics / fatal errors (`0600`); deleted automatically if empty on clean exit.
- `run-state.json`: `schema_version`, `run_id`, `started_at`, `ended_at`, `clean`, `goos`, `goarch`, `runtime`, and `pid` to detect unclean exits.

On Windows, if the window closes silently without a Go crash file (e.g., GPU driver crash, OS reboot, or external termination), also check **Reliability Monitor** or **Event Viewer → Windows Logs → Application**.

</details>

---

## Troubleshooting & FAQ

<details>
<summary><strong>Common issues &amp; fixes</strong></summary>

| Symptom | Platform | Fix |
| :--- | :--- | :--- |
| "Developer cannot be verified" | macOS | Move `.app` to `/Applications`, right-click → **Open**, or run `xattr -dr com.apple.quarantine /Applications/TelegramUploader.app`. |
| In-app update says read-only / App Translocation | macOS | Drag the `.app` out of Downloads/DMG into `/Applications` before launching, or download the new zip manually. |
| "Microsoft Edge WebView2 runtime not found" | Windows | Install the official Evergreen WebView2 Runtime linked in the dialog, then relaunch. |
| SmartScreen "Unknown publisher" warning | Windows | Click **More info → Run anyway** (binaries are not yet code-signed). |
| Job stuck in **待确认 (Needs Confirmation)** | All | Open your Telegram channel and check if the file posted, then choose **已送达 (Mark Sent)**, **重新上传 (Re-upload)**, or **跳过 (Skip)**. |
| Update or Telegram connection times out | All | Configure your `SOCKS5` proxy in **设置 → Telegram 连接**; the updater automatically uses the same proxy. |
| Need to roll back a broken update | macOS / Windows | Restore the parked copy beside the app (macOS: `.TelegramUploader.app.previous`; Windows: `*.exe.old`). |
| Why not use a personal account for Premium 4 GB? | All | Telegram does not grant personal Premium limits to Bots, and avoiding user-account automation reduces account-restriction risk. |

</details>

---

## Development & Contributing

<details>
<summary><strong>Architecture &amp; design notes</strong></summary>

- **UI (`internal/webui/`):** Self-contained pure HTML/CSS/JS embedded via `go:embed` with no build step and no third-party frontend dependencies. Talks to Go over the native WebView message channel (`WKWebView` / `WebView2`), never listens on a TCP port in production, and follows system light/dark mode.
- **Core separation:** Connection, queue, scheduling, rate limiting, and updater rules live in `internal/service/` and `internal/app/`; the UI sends requests and receives incremental row diffs.
- **Icon:** `packaging/icon/AppIcon.swift` is the single CoreGraphics vector source; platform icons are generated via [`packaging/icon/README.md`](./packaging/icon/README.md).

</details>

<details>
<summary><strong>Build from source &amp; safe dev flags</strong></summary>

Requires **Go 1.26+**. macOS needs Xcode Command Line Tools (tiny Objective-C `WKWebView` shim); Windows requires **no C compiler** (`CGO_ENABLED=0`).

```bash
# macOS (set GOARCH=amd64 to cross-build Intel on Apple Silicon)
./scripts/build.sh
open build/arm64/TelegramUploader.app
```

```powershell
# Windows PowerShell
./scripts/build.ps1
./build/TelegramUploader.exe
```

Credential-free development modes (use an isolated temp directory; never touch real queues, settings, or keyring):

```bash
go run ./cmd/telegram-uploader --demo                           # Sample videos & images + simulated Telegram
go run ./cmd/telegram-uploader --demo --dev-http 127.0.0.1:4599 # Loopback browser preview (unauthenticated, dev only)
go run ./cmd/telegram-uploader --smoke                          # Open window, confirm UI loads, exit
```

</details>

<details>
<summary><strong>CI matrix &amp; maintainer release notes</strong></summary>

| Job | Runner | Checks |
| :--- | :--- | :--- |
| Lint and test | `ubuntu-24.04` | `check-version.sh`, `gofmt -l .`, `go mod verify`, `go mod tidy -diff`, `go vet ./...` (Linux &amp; Windows), Windows cross-build, `go test -race ./...`, `staticcheck@v0.8.2` |
| macOS | `macos-15` (selectable) | Runs on `v*` tags, `test/**`, and manual dispatch: Darwin vet/tests, builds arm64 &amp; x86_64 zips (12 MiB budget), runs `--version` &amp; `--smoke` |
| Windows | `windows-2025` | Runs on `v*` tags, `test/**`, and manual dispatch: `go vet`, `go test`, pure-Go exe build (30 MiB budget), runs `--smoke` against WebView2 |
| Vulnerability scan | `ubuntu-24.04` | Weekly &amp; non-PR runs `govulncheck@v1.9.0` for `windows/amd64` and `darwin/arm64` (advisory) |

Release steps (maintainers): keep `VERSION` and `internal/buildinfo/buildinfo.go` in sync (checked by tests), trigger `workflow_dispatch` with `platforms=all` and `publish_nightly=true` when you want a rolling `nightly` prerelease, or push tag `vX.Y.Z` to publish a stable release atomically (draft → publish) with `SHA256SUMS`. Keep asset filenames unchanged because the in-app updater depends on them.

</details>

### Contributing

Bug reports and focused feature suggestions are welcome via [GitHub Issues](https://github.com/Jaaayden/telegram-uploader/issues). For larger PRs, please open an Issue first to align on scope. Before submitting a PR, run the CI checks locally:

```bash
./scripts/check-version.sh && gofmt -l . && go vet ./... && GOOS=windows GOARCH=amd64 go vet ./... && go test -race ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
```

Real Telegram end-to-end testing must be performed locally with your own credentials — **never commit tokens, API hashes, sessions, or unredacted crash logs**. For security issues, please avoid posting details in public Issues and report privately via GitHub Security Advisories if enabled, or ask the maintainer for a private channel first.

---

## Acknowledgements

- [`gotd/td`](https://github.com/gotd/td) (`v0.166.1`, MIT) — pure-Go Telegram MTProto client and uploader.
- [`Eyevinn/mp4ff`](https://github.com/Eyevinn/mp4ff) (`v0.63.0`, MIT) — MP4 metadata parsing and container diagnostics.
- [`wailsapp/go-webview2`](https://github.com/wailsapp/go-webview2) (`v1.0.23`, MIT) — pure-Go Windows WebView2 bindings.
- [`zalando/go-keyring`](https://github.com/zalando/go-keyring) (`v0.2.8`, MIT) — cross-platform OS keyring access.
- [`golang.org/x/image`](https://pkg.go.dev/golang.org/x/image) (`v0.49.0`, BSD-3-Clause) — pure-Go BMP/TIFF/WebP decoding and high-quality image resizing.
- [`golang.org/x/net`](https://pkg.go.dev/golang.org/x/net) (`v0.63.0`, BSD-3-Clause) &amp; [`golang.org/x/sys`](https://pkg.go.dev/golang.org/x/sys) (`v0.51.0`, BSD-3-Clause) — SOCKS5 proxy and OS runtime helpers.
- System WebViews: Apple `WKWebView` (macOS) and Microsoft Edge `WebView2` (Windows).
- App icon: original Swift CoreGraphics artwork at [`packaging/icon/AppIcon.swift`](./packaging/icon/AppIcon.swift).

---

## License

Licensed under the [**MIT + No Capture License (`MITNC-1.1`)**](./LICENSE) (`SPDX-License-Identifier: LicenseRef-MITNC-1.1`, source-available — not OSI Open Source). Anyone except an Excluded Party may freely use, copy, modify, distribute, and use this software commercially, provided copyright, license notices, and Section 2 remain intact; AI labs that train on public works while applying asymmetric research restrictions or VIP gating are excluded from license rights and text-and-data-mining uses. Provided "as is", without warranty.
