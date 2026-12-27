# macOS 版使用說明

適用於 Apple Silicon Mac（M1 以後）與 macOS 27 以上，Intel Mac 無法使用。

遊戲本體仍是 Windows 版，由 App 透過 [Mach9](https://github.com/athei/mach9) 執行。Mach9 是專為 Apple Silicon 製作的 Wine，不需要 Rosetta，也不必另外安裝 Wine 或 CrossOver。

## 安裝

1. 確認磁碟有 25 GB 以上的可用空間。
2. 打開 `legeclo-macos-arm64.dmg`，將 **Legend Clover X Offline** 拖到「應用程式」。
3. 從「應用程式」開啟 App。

### 首次開啟時被 macOS 阻擋

App 使用 ad-hoc 簽章，沒有經過 Apple 公證。從網路下載的 DMG 會出現「Apple 無法驗證」的提示，請依 [Apple 的說明](https://support.apple.com/zh-tw/102445)放行一次：

1. 在提示視窗按「完成」，不要按「丟到垃圾桶」。
2. 打開「系統設定」→「隱私權與安全性」，向下捲動，按一下「強制打開」。
3. 提示再次出現時，按「打開」。

之後按兩下就能直接開啟。在同一台 Mac 上自行建置的 App 不會出現這個提示。

## 第一次遊玩

1. 開啟 App 後，它會先將遊戲檔案（約 290 MB）複製到資料資料夾，接著顯示啟動器。
2. 按下載按鈕，取得 17 個資源包（約 17.3 GB）與 Mach9（約 184 MB）。中途關閉 App 也沒關係，下次會接著下載。
3. 下載完成後，按鈕會變成「啟動遊戲」。第一次啟動要先建立 Wine 環境，會比之後多等約 10 秒。

遊戲開始後，啟動器視窗會自動隱藏；關閉遊戲後會再次出現。遊戲執行中想使用控制台，按一下 Dock 上的 App 圖示即可。

## 資料位置

所有資料都放在 `~/Library/Application Support/LegecloOffline/`：

| 資料夾 | 內容 |
| --- | --- |
| `game/save_data/` | 存檔與啟動器設定，備份時複製這裡 |
| `game/assets/` | 下載的資源包 |
| `game/legeclox_cl_Data/` | 遊戲程式，以及音量等遊戲內設定 |
| `game/offline/` | 執行設定與記錄檔 |
| `runtime/` | Mach9，刪除後會重新下載 |
| `prefix/` | 遊戲專用的 Wine 環境，刪除後會自動重建 |

## 更新

先關閉遊戲與啟動器，再將新版 App 拖到「應用程式」並取代舊版。存檔、資源包與設定都會保留。

## 移除

1. 想保留進度，先在啟動器匯出存檔。
2. 將 App 丟到垃圾桶。
3. 刪除 `~/Library/Application Support/LegecloOffline`。**這會一併刪除存檔。**

## 已知限制

遊戲內以網頁顯示的內容（例如公告與轉蛋詳情）需要 Microsoft WebView2。Mach9 沒有內建這個元件，因此這些頁面可能無法顯示。

## 疑難排解

| 狀況 | 處理方式 |
| --- | --- |
| 下載速度停在 0 | 按取消後重新下載，已完成的部分會保留 |
| 按「啟動遊戲」後沒有出現遊戲 | 查看 `game/offline/wine.log` 與 `game/offline/legeclo_hook.log` |
| 遊戲反覆無法啟動 | 關閉 App，刪除 `prefix/` 後再試一次，存檔與設定不受影響 |

## 第三方元件

App 本身不包含 Mach9，而是在下載資源時從 [Mach9 v0.9.0 發行頁](https://github.com/athei/mach9/releases/tag/v0.9.0)取得，並驗證 SHA-256：

```text
043b890206cb43547be4cb31effba7e85bbf3e89f88212583fb3eb6e37724ae9  wine-v0.9.0-macos-arm64.tar.xz
```

各元件的授權條款位於 `runtime/mach9-v0.9.0/wine/share/licenses/`。
