# 建置與發版指南

本文件說明如何從原始碼建置 Windows x64、Android ARM64 與 macOS（Apple Silicon）發行產物。所有建置腳本皆透過環境變數與 `PATH` 解析工具位置，不包含固定本機路徑。

## 必要環境變數

建置時請依平台設定以下環境變數：

| 變數名稱 | 用途 | 必填時機 |
| --- | --- | --- |
| `LEGECLO_ARCHIVE_DIR` | 原始遊戲歸檔根目錄 | 打包資源、同步 Windows 執行檔或建置 APK 時 |
| `LEGECLO_TOOLS_ROOT` | 選用的工具根目錄（可放置 `go/`、`ndk/`、`apktool.jar`、`fonts/subset_cache`） | 工具未加入 `PATH` 時 |
| `LEGECLO_GO_BIN` | Go 編譯器可執行檔路徑 | 不使用系統 `PATH` 中的 `go` 時 |
| `LEGECLO_NDK_DIR` | Android NDK 根目錄（亦相容 `ANDROID_NDK_HOME`、`ANDROID_NDK_ROOT`） | 建置 Android 原生函式庫時 |
| `LEGECLO_KEYSTORE_PATH` | Android 簽章 `.jks` 金鑰庫路徑 | 建置並簽署 APK 時 |
| `LEGECLO_KEYSTORE_PASS` | 金鑰庫密碼（禁止寫入程式碼或提交至 Git） | 建置並簽署 APK 時 |
| `LEGECLO_KEYSTORE_PASS_FILE` | 存放金鑰庫密碼的本機純文字檔路徑（與上一項擇一） | 建置並簽署 APK 時 |
| `LEGECLO_KEY_ALIAS` | 選用的簽章金鑰別名 | 金鑰庫含多把金鑰時 |
| `LEGECLO_ISCC_BIN` | Inno Setup 6 `ISCC.exe` 路徑 | 不使用預設安裝位置或 `PATH` 時 |
| `LEGECLO_FONT_CACHE` | 字型快取目錄 | 建置內建 `data.unity3d` 時 |
| `LEGECLO_APKTOOL_JAR` | `apktool.jar` 路徑 | 建置 APK 時 |
| `LEGECLO_GRADLE_BAT` | Windows `gradle.bat` 路徑 | 從 WSL 呼叫 Gradle 建置控制台時 |
| `LEGECLO_WIN_JAVA_HOME` | Windows JDK 17/21/23 目錄 | 從 WSL 呼叫 Gradle 建置控制台時 |
| `LEGECLO_RELEASE_REPO` | 發佈基底檔的 GitHub repo，格式為 `owner/name` | 在 fork 的 CI 上建置 macOS App，或 git remote 沒有指向該 repo 時 |

Windows 原生編譯另外需要 MSYS2 UCRT64 工具鏈（預設 `C:\msys64\ucrt64\bin`，可透過 `LEGECLO_MSYS2_BIN` 覆寫）與 Inno Setup 6。

## 前置檢查與測試

```bash
go vet ./offline_core/...
go test -race ./offline_core/...

# 在 Mac 上修改啟動器時另外執行
go vet ./cmd/win_launcher
go test -race ./cmd/win_launcher
```

## 建置資料層

需先準備 `LEGECLO_ARCHIVE_DIR` 指向合法的本機歸檔目錄：

```bash
export LEGECLO_ARCHIVE_DIR=/path/to/archive

python3 tools/build_localized_metadata.py
python3 tools/build_localized_unity3d.py
python3 tools/build_winr_overlay.py
python3 tools/build_asset_union.py
python3 tools/build_master_i18n.py
python3 tools/build_server_seed.py
python3 tools/build_lcpacks.py --manifest-only
```

需要重新輸出 API 清單供開發參考時，可執行：

```bash
python3 tools/extract_api_schema.py --out out/api_catalog.json
```

## 建置 Windows x64 發行包

`tools/build_windows.py` 會在 Go 建置階段加上 `-trimpath`，並在 C 編譯階段加上 `-ffile-prefix-map` 與 `-fmacro-prefix-map`，確保輸出二進位不夾帶本機建置路徑。

```bash
python3 tools/build_windows.py --release-version 6.0.5
```

產物位於 `out/`：

- `out/windows_v6.0.5/`：執行期工作目錄
- `out/legeclo-win64-portable.zip`：免安裝版壓縮包
- `out/legeclo-win64-setup.exe`：Inno Setup 6 安裝程式

## 建置 Android ARM64 雙套件 APK

`tools/build_apk.py` 會對 `libv6hook.so` 與 `liblegeclo_core.so` 套用路徑前綴遮蔽與 `-trimpath`，並將版號傳入 `apktool.yml` 與 Gradle。

```bash
LEGECLO_KEYSTORE_PATH=/path/to/release.jks \
LEGECLO_KEYSTORE_PASS_FILE=/path/to/keystore.pass \
python3 tools/build_apk.py --release-version 6.0.5 --version-code 186005
```

產物位於 `out/`：

- `out/legeclo-arm64.apk`：標準版
- `out/legeclo-offline-arm64.apk`：共存版

## 建置 macOS App

需要 Apple Silicon Mac、macOS 27 以上、Go 與 Xcode Command Line Tools，不需要 `LEGECLO_ARCHIVE_DIR`：

```bash
xcode-select --install
python3 tools/build_macos.py
```

腳本會下載 v6.0.5 的 Windows 免安裝版 ZIP 並驗證雜湊，從中取得遊戲檔案與資料，再加入由本專案編譯的 Mac 啟動器、最新的控制台文字，以及[維護注意事項](#維護注意事項)列出的資料修正。最後會自動檢查 DMG 的簽章與內容，並確認沒有夾帶本機路徑。

產物位於 `out/`：

- `out/macos_v6.0.5/Legend Clover X Offline.app`：可直接執行的 App
- `out/legeclo-macos-arm64.dmg`：安裝用映像檔，安裝步驟請見 [macOS 版使用說明](MACOS.md)

### 基底檔的下載來源

腳本不固定 repo 名稱，而是依序參考 `LEGECLO_RELEASE_REPO`、GitHub Actions 提供的 `GITHUB_REPOSITORY`，以及 git 的 `upstream` 與 `origin` remote。Fork 不會帶有原 repo 的發行檔，因此在 fork 的 CI 上需要指定 `LEGECLO_RELEASE_REPO`。

也可以事先將檔案放到 `out/release_base/v6.0.5/legeclo-win64-portable.zip`，腳本便不會下載。

### 在 GitHub Actions 上建置

`.github/workflows/macos.yml` 使用 macOS 27 的 runner：

- 推送到 `main` 或對它開 PR 時，檢查並測試 Mac 啟動器。
- 在 Actions 頁面選擇「macOS」並按「Run workflow」時，另外建置並檢查 DMG。完成後可從該次執行頁面的 Artifacts 下載，檔案保留 14 天。

手動建置前請確認：

- workflow 檔案已經在預設分支，否則不會出現「Run workflow」。
- 同版號的 Windows 免安裝版已經發佈，而且 `tools/release_base.py` 已更新為該版本。
- 使用 fork 時，已在 Actions 頁面啟用 workflow，並在 Settings → Secrets and variables → Actions → Variables 新增 `LEGECLO_RELEASE_REPO`。

CI 無法確認遊戲能否執行。請先在 Mac 上安裝並實際遊玩，再將 DMG 加入發行版：

```bash
gh release upload v6.0.5 legeclo-macos-arm64.dmg
```

### 維護注意事項

- `version.dll` 與遊戲資料沿用基底版本。修改 Hook 或資料層腳本後，App 不會包含這些變更，建置時會列出改過的檔案。比對時需要 `v6.0.5` 標籤，淺層 clone 請先執行 `git fetch origin tag v6.0.5`。
- 小幅的資料變更可以寫進 `tools/release_base.py` 的 `core_data_changes()`，直接套用到基底資料，再將對應腳本的 SHA-256 記到 `COVERED_SCRIPTS`，建置時就不會再列出該腳本。目前只套用一項：全滿存檔的霸者之塔由 100 層改為 80 層。
- 基底換成新版時，需一併更新 `tools/release_base.py` 的版號、檔案大小與 SHA-256，並移除新版已經包含的資料變更。
- 更換 Mach9 版本前，請先以新版實際執行遊戲，再更新 `cmd/win_launcher/mac_wine_darwin.go` 開頭的常數。玩家更新 App 後會自動重新下載 Mach9。

### 簽章與公證

預設使用 ad-hoc 簽章，玩家首次開啟時需要手動放行。具備 Apple Developer 帳號時，可改用正式簽章並送交 Apple 公證：

```bash
xcrun notarytool store-credentials legeclo
python3 tools/build_macos.py --sign-identity "Developer ID Application: …" --notary-profile legeclo
```

## 發行驗證與雜湊產出

```bash
# 快速發版（x.y.z 修補版 .z）：建置 APK 可加 --fast（或未改 android_console 時加 --skip-gradle），僅驗關鍵產物、版號、簽章、權限與隱私閘門
python3 tools/verify_release.py --release-version 6.0.5 --fast

# 完整驗證（升級 .y 版本或調整 Master／翻譯層／資源包時執行全部 7 項回歸）
python3 tools/verify_release.py --release-version 6.0.5

# 產出主程式 SHA256SUMS.txt 與繁體中文 Release Notes 草稿
python3 tools/prepare_release.py --release-version 6.0.5 --out-dir out

# 若同時備妥 22 包 .lcpack，可一併驗證並產出 SHA256SUMS-assets.txt
python3 tools/prepare_release.py --release-version 6.0.5 --assets-dir /path/to/lcpacks --out-dir out
```
