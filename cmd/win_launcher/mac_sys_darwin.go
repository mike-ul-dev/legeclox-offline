//go:build darwin && cgo

package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// These functions keep the names main.go uses on Windows.

func detectWindowsSystemLocales() (gameLang, consoleLang string) {
	return localesForMacLanguage(macPreferredLanguage())
}

// localesForMacLanguage maps a tag such as "zh-Hant-TW" to the closest game and console languages.
func localesForMacLanguage(tag string) (gameLang, consoleLang string) {
	low := strings.ToLower(strings.ReplaceAll(tag, "_", "-"))
	switch {
	case strings.HasPrefix(low, "zh-hans"), strings.HasPrefix(low, "zh-cn"), strings.HasPrefix(low, "zh-sg"):
		return "zh-TW", "zh-CN"
	case strings.HasPrefix(low, "zh"), strings.HasPrefix(low, "yue"):
		return "zh-TW", "zh-TW"
	case strings.HasPrefix(low, "en"):
		return "en", "en"
	default:
		return "ja", "ja"
	}
}

// detectWebView2Ready hides the "install WebView2" banner, which only makes sense on Windows.
func detectWebView2Ready() bool { return true }

func defaultWebViewUserDataDir(saveDir string) string { return "" }

func openDirInExplorer(dir string) error {
	return exec.Command("/usr/bin/open", dir).Run()
}

// acquireSingleInstance locks a file in offlineDir for the lifetime of the process. When another launcher
// already holds the lock, that launcher is asked to show its window instead.
func acquireSingleInstance(gameRoot, offlineDir string, defaultPort int) (release func(), alreadyRunning bool) {
	if err := os.MkdirAll(offlineDir, 0o755); err != nil {
		return func() {}, false // installHostFiles reports the problem to the user
	}
	f, err := os.OpenFile(filepath.Join(offlineDir, "launcher.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return func() {}, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		return func() { _ = f.Close() }, false
	}
	_ = f.Close()
	client := &http.Client{Timeout: 450 * time.Millisecond}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(120 * time.Millisecond) {
		url := fmt.Sprintf("http://127.0.0.1:%d/console/api/focus", resolveRunningInstancePort(gameRoot, offlineDir, defaultPort))
		resp, err := client.Post(url, "application/json", strings.NewReader("{}"))
		if err != nil {
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return nil, true
		}
	}
	log.Printf("[mac_launcher] another launcher holds the lock but did not answer")
	return nil, true
}
