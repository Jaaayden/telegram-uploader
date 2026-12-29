# 应用图标

`AppIcon.swift` 是图标的唯一源文件（macOS CoreGraphics 矢量绘制）：蓝紫连续超椭圆底上的立体白瓷圆角折纸飞机与三道胶囊尾流（薄荷绿主尾流 + 两道半透白伴随尾流），代表视频与图片按顺序队列上传至 Telegram。其余平台产物都由它生成：

| 文件 | 用途 |
| --- | --- |
| `../macos/AppIcon.icns` | macOS 应用包图标（`Info.plist` 的 `CFBundleIconFile`） |
| `../windows/icon.ico` | Windows 图标源文件（裁切外缘留白至 `900×900`，保留底部阴影并在小尺寸下保持清晰体量） |
| `../../cmd/telegram-uploader/rsrc_windows_amd64.syso` | 由 `icon.ico` 生成的 Windows 资源，`go build` 会自动链接进 exe，资源管理器、窗口标题栏和任务栏都用它 |
| `icon-256.png` | README 展示用（完整保留 `1024×1024` 网格与外投影） |

## 重新生成

修改 `AppIcon.swift` 后，在仓库根目录执行（需要 macOS 的 `swift` 与 `iconutil`）：

```bash
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT
swift packaging/icon/AppIcon.swift "$TMP_DIR/icon-1024.png"
mkdir -p "$TMP_DIR/AppIcon.iconset"
ICONSET_DIR="$TMP_DIR/AppIcon.iconset" go run packaging/icon/gen.go -src "$TMP_DIR/icon-1024.png"
iconutil -c icns "$TMP_DIR/AppIcon.iconset" -o packaging/macos/AppIcon.icns
go run github.com/akavel/rsrc@v0.10.2 -arch amd64 -ico packaging/windows/icon.ico -o cmd/telegram-uploader/rsrc_windows_amd64.syso
```

`gen.go` 带有 `//go:build ignore`，不会参与 `go build ./...`；仅使用 Go 标准库与 `go.mod` 中已有的 `golang.org/x/image/draw`（`CatmullRom` 高质量缩放），**无需额外安装依赖**。如只需单独重新生成 `icon-256.png` 和 `icon.ico`，省略 `ICONSET_DIR` 环境变量即可。
