//go:build !windows && !(darwin && cgo)

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	offlinecore "legeclox_offline/offline_core"
)

func detectWindowsSystemLocales() (gameLang, consoleLang string) {
	for _, env := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		v := strings.ToLower(strings.TrimSpace(os.Getenv(env)))
		if v == "" || v == "c" || v == "posix" {
			continue
		}
		v = strings.Split(v, ".")[0]
		v = strings.ReplaceAll(v, "_", "-")
		switch {
		case strings.HasPrefix(v, "zh-cn"), strings.HasPrefix(v, "zh-sg"), strings.HasPrefix(v, "zh-hans"):
			return "zh-TW", "zh-CN"
		case strings.HasPrefix(v, "zh"):
			return "zh-TW", "zh-TW"
		case strings.HasPrefix(v, "en"):
			return "en", "en"
		case strings.HasPrefix(v, "ja"):
			return "ja", "ja"
		}
	}
	return "ja", "ja"
}

func detectWebView2Ready() bool {
	return true
}

func openDirInExplorer(dir string) error {
	return errors.New("explorer.exe is only available on Windows")
}

func acquireSingleInstance(gameRoot, offlineDir string, defaultPort int) (release func(), alreadyRunning bool) {
	return func() {}, false
}

func defaultWebViewUserDataDir(saveDir string) string {
	return filepath.Join(saveDir, "webview2_data")
}

func focusProcessWindow(pid int) bool {
	return false
}

type launcherUI struct {
	quitCh   chan struct{}
	quitOnce sync.Once
}

func newLauncherUI() *launcherUI {
	return &launcherUI{quitCh: make(chan struct{})}
}

func (u *launcherUI) Focus()       {}
func (u *launcherUI) HideForGame() {}
func (u *launcherUI) ShowAndWake() {}
func (u *launcherUI) RequestQuit() {
	u.quitOnce.Do(func() { close(u.quitCh) })
}

func (u *launcherUI) Run(url string, gs *offlinecore.GameState, userDataDir string, noBrowser bool) {
	<-u.quitCh
}
