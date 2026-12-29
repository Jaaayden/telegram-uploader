<p align="center">
  <img src="packaging/icon/icon-256.png" alt="Telegram Uploader 图标" width="96" height="96">
</p>

<h1 align="center">Telegram Uploader</h1>

<p align="center">
  一个只做一件事的 macOS / Windows 桌面应用：把本地 MP4 视频和图片放进持久化队列，<br>
  通过 MTProto Bot 按顺序上传到 Telegram 频道——绕过 50&nbsp;MB 限制，支持断点续传、单发或 2–10 项合并相册、相册图/原图切换与自定义 Caption。
</p>

<p align="center">
  <a href="https://github.com/Jaaayden/telegram-uploader/releases/latest"><img src="https://img.shields.io/github/v/release/Jaaayden/telegram-uploader?style=flat-square&amp;label=Release" alt="最新正式版"></a>
  <a href="https://github.com/Jaaayden/telegram-uploader/actions/workflows/build.yml"><img src="https://github.com/Jaaayden/telegram-uploader/actions/workflows/build.yml/badge.svg" alt="构建 CI"></a>
  <img src="https://img.shields.io/badge/Platform-macOS%2012%2B%20%7C%20Windows%2010%2F11-0f172a?style=flat-square" alt="平台：macOS 12+ | Windows 10/11">
  <img src="https://img.shields.io/badge/Go-1.26%2B-00ADD8?style=flat-square&amp;logo=go&amp;logoColor=white" alt="Go 1.26+">
  <img src="https://img.shields.io/badge/UI-%E7%AE%80%E4%BD%93%E4%B8%AD%E6%96%87_(zh--CN)-2f7df6?style=flat-square" alt="界面语言：简体中文 (zh-CN)">
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MITNC--1.1-red.svg?style=flat-square" alt="许可证：MITNC-1.1"></a>
</p>

<p align="center">
  <a href="./README.md">English</a> | <strong>简体中文</strong>
</p>

<p align="center">
  <a href="#为什么选它">核心特点</a> ·
  <a href="#界面预览">界面预览</a> ·
  <a href="#安装与快速开始">下载与上手</a> ·
  <a href="#隐私安全与可靠性">隐私与可靠性</a> ·
  <a href="#常见问题与排错">FAQ</a> ·
  <a href="#参与贡献">参与贡献</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/main-dark.png">
    <img src="docs/screenshots/main-light.png" alt="Telegram Uploader 主队列界面，展示视频与图片缩略图、已完成统计、实时上传进度与超限提示（内置演示数据）" width="900">
  </picture>
  <br>
  <em>安全演示模式（<code>--demo</code>）下的主队列界面，自动跟随系统浅色 / 深色外观。</em>
</p>

> [!NOTE]
> **界面语言说明**：当前桌面应用界面（`internal/webui/index.html`）仅提供**简体中文（`zh-CN`）**，暂无英文界面切换。上方及下方截图均来自真实 `zh-CN` 界面（内置 `--demo` 演示数据，不含任何真实凭据）。

---

## 为什么选它

- **严格顺序与灵活合并相册**：文件逐个按队列顺序上传，频道消息顺序与队列完全一致。默认每项单独一条消息（Caption 为去掉媒体扩展名的文件名）；添加多个文件时可选择合并发送（每组 **2–10 项**可选），也支持在队列中多选后**「合并为一组」**或**「拆分为单发」**。
- **同时支持视频与图片（相册图 / 原图文件）**：支持 `.mp4` 视频以及 `.jpg/.jpeg/.png/.webp/.gif/.bmp/.tif/.tiff/.heic/.heif` 图片，候选弹窗与队列行均展示本地小缩略图。可在添加弹窗切换**相册图**（压缩大图/九宫格，可与视频混排在同一相册）或**原图文件**（无损直传，不受 10 MB/尺寸限制，自动与相册图/视频分组）。当选相册图遇到超 10 MB、宽高之和 > 10,000 px、长宽比 > 20:1、WebP 或 HEIC 时，弹窗提供三种处理：**自动旋正/缩放转为 JPG 相册图 / 改以原图文件 / 跳过受限图片**。
  - **HEIC 跨平台支持**：macOS 调用系统自带 `/usr/bin/sips`；Windows 通过纯 Go COM 调用系统原生 **WIC**（`windowscodecs.dll`，零 CGO）——若 Windows 未安装 HEIF/HEVC 扩展，会自动标示并提示改以原图文件发送或跳过。
- **只用 Bot 身份、绕过 50 MB 限制**：不登录个人手机号账号，直接通过 Telegram MTProto 上传（基于 `gotd/td`），不走云端 HTTP Bot API；连接后自动查询并显示当前 Bot 实际可用的单文件上限（通常约 2 GiB / 1.95 GiB）。
- **中断不重复发送**：消息提交前的分片或连接异常自动重试 5 次（`2 / 5 / 10 / 20 / 40` 秒退避）并从已确认分片继续；恰好发生在提交消息阶段的中断标为**“待确认”**，由你检查频道后再决定，绝不盲目重发。
- **持久化队列与灵活编辑**：支持拖入文件或文件夹、重复项提醒、拖动排序、统一模板 / 前后缀 / 查找替换批量编辑 Caption（支持 `{name}`、`{index}`、`{total}`）、跨卷安全移动（校验 SHA-256 后删源）、随时暂停 / 定时与关窗后台运行。
- **自适应并发与实时限速**：默认**自动并发**（`2–16` 路按吞吐、延迟和限流信号实时自适应调节），同时保留兼容（4 路）、均衡（8 路）、高速（12 路）固定档位；并发与限速（`MB/s` 或不限）修改均立即生效，包括正在上传的文件。
- **小而快、零外部依赖**：界面使用系统自带 WebView（macOS `WKWebView` / Windows `WebView2`），不监听任何网络端口；无需安装 Go、Python、FFmpeg、TDLib 或本地 Bot API Server。

| 实测指标（基于 `v2026.12.2` Release 与 CI） | macOS（arm64） | macOS（x86_64） | Windows（amd64） |
| :--- | ---: | ---: | ---: |
| 正式版安装包体积 | 6.57 MiB（`6,893,671 B`） | 7.34 MiB（`7,697,889 B`） | 20.97 MiB（`21,992,448 B`） |
| CI 体积预算（`.github/workflows/build.yml`） | 12 MiB | 12 MiB | 30 MiB |
| 分片大小 / 断点续传阈值 | `512 KiB` / `> 10 MiB` | `512 KiB` / `> 10 MiB` | `512 KiB` / `> 10 MiB` |
| 应用内更新 | 支持（`releases/latest`） | 支持（`releases/latest`） | 支持（`releases/latest`） |

```mermaid
flowchart LR
  A["本地视频与图片队列<br/>(自然排序 / JSON 持久化)"] --> B["512 KiB 分片上传<br/>(自动 2–16 / 4 / 8 / 12 路 · 限速)"]
  B -->|"提交前中断"| R["自动重试 5 次<br/>2s → 5s → 10s → 20s → 40s<br/>从已确认分片继续"]
  R --> B
  B -->|"分片就绪"| C{"发送模式"}
  C -->|"单独发送"| S["messages.sendMedia<br/>(携带 random_id)"]
  C -->|"合并发送 (≤10)"| M["messages.uploadMedia<br/>暂存后合并提交"]
  M --> S2["频道消息已发送<br/>(完成时间 · 耗时 · 均速)"]
  S -->|"成功"| S2
  S -->|"分片已清理"| B
  S -->|"结果不明"| U["标为“待确认”<br/>(先检查频道再决定)"]
```

> 任何程序都不能承诺“绝不会被限制”。请只向自己管理的频道上传合法内容，不要同时运行多个使用同一 Bot 的实例，也不要用于 spam。

---

## 界面预览

<p align="center">
  <img src="docs/screenshots/add-files-modal.png" alt="添加文件弹窗，展示视频与图片缩略图、相册图/原图切换以及单发/合并发送（2–10 项）选择（内置演示数据）" width="820">
  <br>
  <em><strong>添加文件弹窗</strong> — 视频与图片混合缩略图、相册图 / 原图切换，以及单发或 2–10 项合并相册选择。</em>
</p>

<table>
  <tr>
    <td width="50%" align="center">
      <img src="docs/screenshots/settings-connection.png" alt="设置面板的 Telegram 连接与频道绑定区域，已保存凭据不回显" width="100%">
      <br>
      <sub><strong>连接与频道绑定</strong> — 敏感凭据仅存系统凭据库，界面不回显明文。</sub>
    </td>
    <td width="50%" align="center">
      <img src="docs/screenshots/settings-upload.png" alt="设置面板的自动（2–16 路）与固定并发档位、限速档位、Bot 上限与关于更新 v2026.12.2 区域" width="100%">
      <br>
      <sub><strong>上传调优与关于更新</strong> — 自动（2–16 路）与固定并发档位、实时限速、当前 Bot 上限（1.95 GB）与 v2026.12.2 信息。</sub>
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <img src="docs/screenshots/caption-batch.png" alt="批量编辑 Caption 弹窗，使用模板占位符并实时预览每条消息结果" width="100%">
      <br>
      <sub><strong>批量 Caption 编辑</strong> — 支持 <code>{name}</code> / <code>{index}</code> / <code>{total}</code> 模板、前后缀与查找替换并实时预览。</sub>
    </td>
    <td width="50%" align="center">
      <img src="docs/screenshots/logs-panel.png" alt="上传日志侧栏，展示分类筛选、本轮汇总、暂停提示、已上传记录与磁盘持久化开关" width="100%">
      <br>
      <sub><strong>上传日志与隐私开关</strong> — 分类筛选、本轮汇总、一键清除与可选磁盘持久化。</sub>
    </td>
  </tr>
</table>

---

## 安装与快速开始

### 使用 AI Agent 安装（推荐）

把下面这段提示词直接发给你的 AI 助手（Antigravity、Codex、Cursor 等）：

```text
请按 https://github.com/Jaaayden/telegram-uploader/blob/main/docs/agent-setup.md 在本机安装并验证 Telegram Uploader（从最新正式 Release 下载对应平台安装包、校验 SHA256SUMS、处理首次运行提示，并执行安全的 --version / --demo 检查，不要索取或保存任何 Telegram 凭据）。
```

完整可执行剧本见 [`docs/agent-setup.md`](./docs/agent-setup.md)（英文版，含系统检测、校验、Gatekeeper / `/Applications` 提醒、WebView2 检查、排错与脱敏边界）。

### 手动下载与兼容性

从 [GitHub Releases](https://github.com/Jaaayden/telegram-uploader/releases/latest) 下载对应平台的文件：

| 平台 | 文件 | 最低系统与运行时 |
| :--- | :--- | :--- |
| macOS（Apple 芯片） | `TelegramUploader-macos-arm64.zip` | macOS 12+（系统自带 `WKWebView`） |
| macOS（Intel） | `TelegramUploader-macos-x86_64.zip` | macOS 12+（系统自带 `WKWebView`） |
| Windows（64 位） | `TelegramUploader-windows-amd64.exe` | Windows 10 / 11 + Microsoft Edge WebView2 运行时（Win11 及已更新 Win10 自带；缺失时应用会提示微软官方地址） |
| 校验文件 | `SHA256SUMS` | 核对下载文件完整性 |

- `v*` 为正式版本；`nightly` 为按需通过 `workflow_dispatch`（勾选 `publish_nightly=true`）刷新的滚动预览版。应用内更新仅检查**正式版** `releases/latest`，启动后及每 24 小时检查一次（可在设置中关闭），若启用 `SOCKS5` 代理更新也会走代理；校验通过后暂存旧版本（macOS：`.TelegramUploader.app.previous`；Windows：`*.exe.old`），新版本成功启动后自动清理。
- **自动更新边界**：上传进行中不能重启更新；macOS 请先拖到“应用程序”文件夹再打开（直接在“下载”目录会触发只读的 App Translocation 无法自更新）；安装目录不可写、开发构建或 `--demo` 模式均无法自动更新。

> [!NOTE]
> **从旧版 `TelegramVideoUploader`（≤ `v2026.12.1`）升级**：由于应用包名、可执行文件与 Release 资产已全面更名为 `TelegramUploader`，请先手动下载安装一次 `TelegramUploader` 并删除旧版应用。首次启动会自动迁移本地数据目录（`TelegramVideoUploader` → `TelegramUploader`）和系统凭据库（`telegram-video-uploader` → `telegram-uploader`；macOS 钥匙串可能会弹出 1 次授权确认，点“始终允许”即可）。后续版本恢复应用内一键自动更新。

> [!IMPORTANT]
> **首次打开提示**：应用目前没有 Apple 公证（macOS 为 ad-hoc 签名）和 Windows 代码签名。
> - **macOS**：先把 `TelegramUploader.app` 拖入“应用程序”，右键选择“打开”，或执行 `xattr -dr com.apple.quarantine /Applications/TelegramUploader.app`。
> - **Windows**：SmartScreen 若提示“未知发布者”，选择“更多信息 → 仍要运行”。

### 快速上手

1. **准备 Telegram 凭据**：在 [my.telegram.org](https://my.telegram.org/) 创建应用获取 `API ID` 和 `API Hash`；通过 [BotFather](https://t.me/BotFather) 创建 Bot 获取 `Bot Token`；将 Bot 加入目标频道并设为管理员，只需授予**发布消息**权限。
2. **连接**：打开应用，点左上角连接状态或右上角“设置”，填写三项凭据（可选填 `SOCKS5` 代理），点击**保存并连接**。已保存凭据不回显，留空表示不修改。
3. **绑定频道**：点击**绑定频道**，复制一次性验证码并作为临时消息发到目标频道，应用验证权限后自动保存。
4. **先小规模试一次**：建议先用两个很小的视频或图片验证顺序、Caption 和频道权限，再批量上传大文件。

<details>
<summary><strong>日常使用与进阶功能（点击展开完整说明）</strong></summary>

**添加视频、图片与合并发送**
- 把视频、图片或文件夹直接拖进窗口，或点“添加文件”选择文件 / 文件夹；文件和文件夹可混选、一次多个。
- 文件夹仅读取顶层 `.mp4` 与支持的图片格式，不递归子文件夹，也不跟随 symlink；不支持的文件会忽略并提示数量。
- 候选文件按文件夹、再按文件名自然升序（`2.mp4` 在 `10.mp4` 之前）展示，可全选 / 反选 / 逐项勾选。
- 包含图片时，可在弹窗切换**相册图（九宫格预览）**或**原图文件（无损直传）**；若选相册图且存在受限图片（超 10 MB、宽高之和 > 10,000 px、长宽比 > 20:1、WebP 或 HEIC），可选择自动旋正/缩放转为 JPG 相册图、改以原图文件发送或跳过受限图片。
- 添加 2 个及以上文件时，可在弹窗选择**单独发送**（默认）或**合并发送（每组 2–10 项可选）**：选中的可上传文件按连续顺序自动分组（末尾不足 2 个单独发），超过上限的文件不参与合并并断开连续分组。组内成员先通过 `messages.uploadMedia` 上传暂存，全部完成后统一提交媒体组；默认按行列出文件名（超出 1024 字截断，发在第 1 个成员上）。中途暂停或中断后，已暂存成员无需重传；媒体引用过期也会自动仅重传过期项。
- **重复项提醒**：同路径文件已在队列时，默认**跳过重复的**（保留原条目）；也可选择**重新加入队列**（删旧条目并排到队尾，已发送过的会重发）。正在上传、提交或待确认的条目不能替换。异路径同名同大小文件标为“疑似重复”，默认不勾选。

**管理队列、排序与移动文件**
- 每行展示文件名、进度、状态与操作；已发送条目直接展示完成时间、耗时与均速；底部展示总进度、速度和剩余时间。
- 上方分类：**全部 / 待上传 / 进行中 / 已完成 / 需处理**。支持多选删除及“清理 ▾”菜单中的删除已完成 / 清空队列——仅改本地队列，**不会**删除磁盘文件或 Telegram 消息。
- **灵活移动文件**：工具栏“移动文件”、多选栏和单行“移动”按钮可把超限、失败、需处理、已发送、所选或其他非活动文件安全移到目标目录（不覆盖同名文件，跨卷复制并校验 SHA-256、同步落盘后才删源）。
- **调整顺序**：待传条目可通过左侧抓手（`⋮⋮`）拖动调整位置，或选中后使用上移 / 下移 / 置顶 / 置底（`Alt + ↑ / ↓`）。合并组默认整体移动，也可只拖动组内单个文件调整组内顺序。
- **自定义 Caption**：待传或可恢复条目支持行内“Caption”单条编辑或多选“编辑 Caption”批量编辑——支持 `{name}`、`{index}`、`{total}` 统一模板、批量前后缀 / 查找替换、逐条编辑、留空不发 Caption、一键恢复默认文件名。合并组共享一条 Caption。
- **批量重置**：取消、失败、中断或跳过的任务可通过工具栏“重置任务”按所选 / 按状态 / 全部恢复为“待上传”。待确认、已发送、已移动和超限任务不会被批量重置。

**开始、暂停、继续、定时与后台运行**
- **暂停**：立即停下，之后点“继续上传”从停下的位置接着传；想传完当前再停可点底部“传完当前后暂停”。消息提交瞬间不会被打断。
- **定时**：空闲、已暂停、上传中都能设（上传中设定时 = 立即暂停并在到点后继续）。应用需保持运行（关闭窗口不算）；完全退出后重新打开会恢复尚未执行的计划。
- **后台运行**：关闭窗口（含 macOS `⌘W`）只隐藏窗口，macOS 仅留菜单栏图标，Windows 留在通知区域；再次打开应用会调出已有窗口，不会启动第二个实例。真正退出请用托盘 / 菜单“退出”或 `⌘Q`（任务进行中或有定时会弹窗确认）。系统无可用托盘时自动退回普通关闭退出。

**断点续传与分片补传**
- 大于 `10 MiB` 的文件按 `512 KiB` 分片上传（`upload.saveBigFilePart`）。暂停、断线或重试后使用同一文件标识只补传未确认分片。
- Telegram 只保留分片“几分钟到几小时”（未公布精确时限）。继续时先传剩余部分并提交；若服务端返回 `FILE_PART_*` 缺失（尚未创建消息），只用同一文件标识补传缺失的前段（界面显示“正在补传 xx%”），不会多传字节也不会重复发消息；仅当补传仍失败才丢弃进度全量重传。
- 进度只在状态变化（暂停、取消、失败、退出）时落盘，崩溃时最近一段内存进度会丢失。

**并发档位、限速与应用内更新**
- 默认**自动（`2–16` 路实时自适应）**，根据吞吐、延迟和限流/报错信号动态调整分片并发；同时保留**兼容（4 路）**、**均衡（8 路）**、**高速（12 路）**固定档位用于特殊代理或弱网兜底。不自动上传测速文件以免浪费流量。个人账号 Premium 速度不能等同于 Bot 会话速度。
- 并发档位与限速修改均立即生效（包括正在上传的文件）；限速单位 `MB/s`（留空或 `0` 不限，支持小数，安全上限 1 GiB/s），数据按 512 KiB 分片发送，极低限速下流量呈小段突发属正常现象。
- 更新包来自本仓库 GitHub Release，用 `SHA256SUMS` 校验（HTTPS 下防范截断/损坏，非独立代码签名）；新版本启动失败时把旁边保留的旧版改回原名即可回退。

</details>

<details>
<summary><strong>快捷键与鼠标操作</strong></summary>

| 操作 | 快捷键 | 说明 |
| :--- | :--- | :--- |
| 全选当前视图条目 | <kbd>Ctrl</kbd> / <kbd>⌘</kbd> + <kbd>A</kbd> | 非输入框且无弹窗 / 抽屉时生效 |
| 切换单条选中 | <kbd>Ctrl</kbd> / <kbd>⌘</kbd> + 点击 | 点击行复选框效果相同 |
| 连选范围 | <kbd>Shift</kbd> + 点击 | 从上次锚点行连选 |
| 上移 / 下移选中条目 | <kbd>Alt</kbd> + <kbd>↑</kbd> / <kbd>↓</kbd> | 仅待传可移动条目 |
| 从队列删除选中条目 | <kbd>Delete</kbd> / <kbd>Backspace</kbd> | 仅改本地队列，不删磁盘文件或频道消息 |
| 取消拖动 / 关闭浮层 / 清空选择 | <kbd>Escape</kbd> | 优先关闭弹窗、菜单或侧栏 |
| 复制文件完整路径 | 双击条目行 | 复制到本地剪贴板 |

</details>

---

## 隐私、安全与可靠性

- **本地数据目录**（目录 `0700`、文件 `0600`；开发/演示可用 `TU_DATA_DIR` 覆盖，兼容读取 `TVU_DATA_DIR`）：
  - **macOS**：`~/Library/Application Support/TelegramUploader/`（首次启动自动从 `TelegramVideoUploader/` 迁移）
  - **Windows**：`%AppData%\TelegramUploader\`（首次启动自动从 `TelegramVideoUploader\` 迁移）
- **凭据与会话保护**：`Bot Token`、`API Hash`、代理密码及 32 字节 Base64 `session_key` **只保存在系统凭据库**（`zalando/go-keyring`，服务名 `telegram-uploader`：macOS Keychain / Windows Credential Manager；首次启动自动从 `telegram-video-uploader` 迁移），绝不写入 JSON 文件。`telegram-session.enc` 使用 **AES-256-GCM** 加密（前置 nonce，原子写入 `0600`）。
- **联网范围与遥测**：**零遥测、零统计、零日志自动上传**。常规桌面版不监听任何网络端口（界面从内存加载）。仅连接 Telegram MTProto 服务器（可选 `SOCKS5` 代理）和 GitHub API/Releases 检查更新（可关闭）。
- **日志脱敏与隐私开关**：右上角“日志”面板支持关闭**持久化保存到磁盘（`app.log`）**开关，并可一键**清除日志**（同时清理界面与磁盘历史）。`app.log` 写入前对常见凭据格式（`api_hash`、`bot_token`、`password`、`secret`、`bearer` 与 Bot Token 格式）脱敏，但会记录**媒体文件名**（不含目录）；`crash-<run-id>.log` 为 Go runtime 原样输出，**未经脱敏**，对外分享前请先检查。

<details>
<summary><strong>可靠性与恢复矩阵</strong></summary>

| 场景 | 行为 |
| :--- | :--- |
| 分片或连接在消息提交前中断 | 自动重试 5 次（`2、5、10、20、40` 秒退避），从已确认分片续传；耗尽后标为失败并继续下一条 |
| 取消 / 断线恰好发生在消息提交阶段 | 不盲目重试，标为**“待确认”**；请先检查频道，再选“已送达”或确认重新上传 |
| 进程崩溃或被强制终止 | 上传中任务标为**“中断”**；队列、暂停状态、每条消息的 `random_id` 均通过原子文件持久化 |
| Telegram 要求等待（`FLOOD_WAIT`） | 按服务端要求等待，不启用付费 flood skip，不通过多文件并发绕过 |
| MP4 的 `moov` 完整但末尾 `mdat` 截断 | 显示“源 MP4 尾部结构不完整”警告并原样上传，不修改源文件 |
| 文件超过当前 Bot 上限 | 不上传；可一键安全移动到指定目录（不覆盖同名目标，跨卷校验 SHA-256、同步落盘后删源） |
| 加密 session 损坏或密钥丢失 | 旧文件改名为 `telegram-session.enc.invalid` 并用 Bot Token 自动重登；凭据库临时不可用时不丢弃 session |
| 电脑自动休眠 | 上传期间 macOS 使用 `caffeinate`、Windows 使用 `SetThreadExecutionState` 阻止休眠 |

</details>

<details>
<summary><strong>诊断日志文件与字段</strong></summary>

位于 `<数据目录>/logs/` 下：
- `app.log`：单文件上限 `5 MiB`，最多保留 `3` 份轮转备份。包含关键生命周期记录：`job_start`（`resumed_bytes > 0` 表示续传）、`job_sent`（`finished_at`、`elapsed`、`avg_speed`、`sent_bytes`）、`job_attempt_end`、`queue_stop`（本轮汇总）。
- `crash-<run-id>.log`（`0600`）：捕获 Go runtime 未处理 panic / 致命错误；正常退出且内容为空时自动删除。
- `run-state.json`（`0600`）：记录运行 ID、系统 / 架构、PID 与起止时间，判断上次是否正常关闭。

Windows 上若出现无提示消失且无 Go 崩溃日志，请结合**可靠性监视器**或**事件查看器 → Windows 日志 → 应用程序**排查原生驱动崩溃、系统重启或外部终止。

</details>

---

## 常见问题与排错

<details>
<summary><strong>常见问题（症状 / 平台 / 方案）</strong></summary>

| 现象 | 平台 | 方案 |
| :--- | :--- | :--- |
| 提示“无法验证开发者” | macOS | 拖入“应用程序”，右键 → “打开”，或执行 `xattr -dr com.apple.quarantine /Applications/TelegramUploader.app`。 |
| 更新提示只读 / 临时位置 | macOS | 不要直接在“下载”文件夹运行；先拖到 `/Applications` 再打开，或手动下载 zip 替换。 |
| 缺少 Microsoft Edge WebView2 运行时 | Windows | 按弹窗中的微软官方地址安装 Evergreen WebView2 运行时后重启应用。 |
| SmartScreen 提示“未知发布者” | Windows | 选择“更多信息 → 仍要运行”（当前无代码签名）。 |
| 条目停在“待确认” | 全部 | 先去 Telegram 频道核对是否已发出，再点“已送达”“重新上传”或“跳过”。 |
| 连接 Telegram 或检查更新超时 | 全部 | 在“设置 → Telegram 连接”启用 `SOCKS5` 代理；更新请求会自动复用同一代理。 |
| 新版本无法打开想回退 | macOS / Windows | 把同目录下的旧版备份改回原名（macOS：`.TelegramUploader.app.previous`；Windows：`*.exe.old`）。 |
| 为什么不支持个人账号登录吃 4 GB 上限？ | 全部 | 个人账号 Premium 不转移给 Bot，Telegram 目前也无 Premium Bot；只用 Bot 可降低个人号自动化风控风险。 |

</details>

---

## 开发与参与贡献

<details>
<summary><strong>设计与架构说明</strong></summary>

- **界面（`internal/webui/`）**：纯 HTML / CSS / JS，无构建步骤和第三方前端依赖，通过 `go:embed` 内联到二进制中，由系统 `WKWebView` / `WebView2` 从内存加载，通过消息通道与 Go 通信，不监听网络端口，跟随系统浅色 / 深色外观。
- **逻辑分离**：连接、队列、定时、限速和更新逻辑集中在 `internal/service/` 与 `internal/app/`；队列变化只向界面推送增量差异。
- **图标**：唯一源文件为 `packaging/icon/AppIcon.swift`（Swift CoreGraphics 矢量绘制），其他尺寸/格式生成方式见 [`packaging/icon/README.md`](./packaging/icon/README.md)。

</details>

<details>
<summary><strong>从源码构建与无凭据调试模式</strong></summary>

要求 **Go 1.26+**。macOS 需要 Xcode 命令行工具（窗口含少量 Objective-C 胶水代码）；Windows **无需 C 编译器**（`CGO_ENABLED=0`）。

```bash
# macOS（在 Apple 芯片上加 GOARCH=amd64 可交叉构建 Intel 版本）
./scripts/build.sh
open build/arm64/TelegramUploader.app
```

```powershell
# Windows PowerShell
./scripts/build.ps1
./build/TelegramUploader.exe
```

三种无需 Telegram 凭据的开发运行方式（使用临时目录，绝不碰真实队列、设置或凭据库）：

```bash
go run ./cmd/telegram-uploader --demo                           # 示例视频与图片 + 模拟 Telegram
go run ./cmd/telegram-uploader --demo --dev-http 127.0.0.1:4599 # 浏览器调试（仅限回环地址，无鉴权）
go run ./cmd/telegram-uploader --smoke                          # 自检：开窗确认加载后退出
```

</details>

<details>
<summary><strong>持续集成（CI）与维护者发布流程</strong></summary>

| 检查 | 运行环境 | 内容 |
| :--- | :--- | :--- |
| Lint and test | `ubuntu-24.04` | `check-version.sh`、`gofmt -l .`、`go mod verify`、`go mod tidy -diff`、`go vet ./...`（含交叉检查 Windows）、Windows 交叉编译、`go test -race ./...`、`staticcheck@v0.8.2` |
| macOS | `macos-15`（可选） | 仅 `v*` tag、`test/**` 与手动触发：Darwin 平台 vet/单测，构建 arm64 / x86_64 两个压缩包（12 MiB 预算），运行 `--version` 与 `--smoke` |
| Windows | `windows-2025` | 仅 `v*` tag、`test/**` 与手动触发：`go vet`、`go test`，纯 Go 构建 exe（30 MiB 预算），运行真实 WebView2 `--smoke` |
| Vulnerability scan | `ubuntu-24.04` | 每周及非 PR 运行 `govulncheck@v1.9.0`（覆盖 `windows/amd64` 与 `darwin/arm64`，仅提示不阻塞发版） |

发布流程（维护者）：同步更新 `VERSION` 与 `internal/buildinfo/buildinfo.go`（单测校验一致）→ 需要预览版时手动触发 `workflow_dispatch`（`platforms=all` 且 `publish_nightly=true`）刷新滚动 `nightly` 预发布 → 推送 `vX.Y.Z` tag 自动以 draft → publish 原子方式生成正式 Release 与 `SHA256SUMS`。**勿修改三个资产文件名**，应用内更新依赖它们。

</details>

### 参与贡献

欢迎通过 [GitHub Issues](https://github.com/Jaaayden/telegram-uploader/issues) 反馈 Bug 或提建议；涉及较大改动时建议先开 Issue 讨论。提交 PR 前请在本地跑通以下校验：

```bash
./scripts/check-version.sh && gofmt -l . && go vet ./... && GOOS=windows GOARCH=amd64 go vet ./... && go test -race ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
```

真实 Telegram 端到端测试须由开发者在本机使用自有凭据完成，**切勿提交 Token、API Hash、session 或未检查的 crash 日志**。涉及安全漏洞请勿在公开 Issue 披露，优先通过仓库私密安全通道联系维护者。

---

## 致谢

- [`gotd/td`](https://github.com/gotd/td)（`v0.166.1`，MIT）— 纯 Go Telegram MTProto 客户端与上传器。
- [`Eyevinn/mp4ff`](https://github.com/Eyevinn/mp4ff)（`v0.63.0`，MIT）— MP4 元数据解析与尾部结构诊断。
- [`wailsapp/go-webview2`](https://github.com/wailsapp/go-webview2)（`v1.0.23`，MIT）— 纯 Go Windows WebView2 绑定。
- [`zalando/go-keyring`](https://github.com/zalando/go-keyring)（`v0.2.8`，MIT）— 跨平台系统凭据库集成。
- [`golang.org/x/image`](https://pkg.go.dev/golang.org/x/image)（`v0.49.0`，BSD-3-Clause）— 纯 Go BMP/TIFF/WebP 解码与高质量图片缩放。
- [`golang.org/x/net`](https://pkg.go.dev/golang.org/x/net)（`v0.63.0`，BSD-3-Clause）与 [`golang.org/x/sys`](https://pkg.go.dev/golang.org/x/sys)（`v0.51.0`，BSD-3-Clause）— SOCKS5 代理与系统调用支持。
- 系统 WebView：Apple `WKWebView`（macOS）与 Microsoft Edge `WebView2`（Windows）。
- 应用图标：仓库原创 Swift CoreGraphics 绘制脚本 [`packaging/icon/AppIcon.swift`](./packaging/icon/AppIcon.swift)。

---

## 许可证

本项目采用 [**MIT + No Capture License（`MITNC-1.1`）**](./LICENSE)（`SPDX-License-Identifier: LicenseRef-MITNC-1.1`，源码可见协议，非 OSI 认证开源协议）。除被排除方外，个人与商业用户均可自由使用、复制、修改、分发和商用，只需保留版权声明、完整许可条款与第 2 条；在公开作品上训练通用模型同时实施不对称科研限制或 VIP 门控的 AI 实验室及其抓取/训练用途不在授权范围内。软件按“原样”提供，不附带任何担保。
