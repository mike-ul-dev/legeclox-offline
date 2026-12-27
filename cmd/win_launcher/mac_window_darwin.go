//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -fobjc-arc
#cgo LDFLAGS: -framework Cocoa -framework WebKit
#include <stdlib.h>
#include "mac_window_darwin.h"
*/
import "C"

import (
	"log"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	offlinecore "legeclox_offline/offline_core"
)

const (
	macWindowWidth     = 980
	macWindowHeight    = 740
	macWindowMinWidth  = 680
	macWindowMinHeight = 560
)

func init() {
	runtime.LockOSThread() // AppKit only works on the first thread, which is where main() runs
}

type launcherUI struct {
	gs       *offlinecore.GameState
	url      string
	running  atomic.Bool // the AppKit run loop is active
	quitCh   chan struct{}
	quitOnce sync.Once
	fallback sync.Once
}

// activeUI is what the AppKit callbacks below act on.
var activeUI atomic.Pointer[launcherUI]

// launching is set while the game is being started, which takes a while when Wine has to be set up first.
var launching atomic.Bool

func newLauncherUI() *launcherUI {
	return &launcherUI{quitCh: make(chan struct{})}
}

func (u *launcherUI) Focus() {
	if u.running.Load() {
		C.legecloShow()
	}
}

func (u *launcherUI) HideForGame() {
	if u.running.Load() {
		_, pid, _ := u.gs.GameProcessStatus()
		C.legecloHideForGame(C.int(pid))
	}
}

func (u *launcherUI) ShowAndWake() {
	if u.running.Load() {
		C.legecloWake()
	}
}

func (u *launcherUI) RequestQuit() {
	u.quitOnce.Do(func() { close(u.quitCh) })
	if u.running.Load() {
		C.legecloQuit()
	}
}

func (u *launcherUI) Run(url string, gs *offlinecore.GameState, userDataDir string, noBrowser bool) {
	if noBrowser {
		<-u.quitCh
		return
	}
	u.gs, u.url = gs, url
	activeUI.Store(u)
	u.running.Store(true)
	select {
	case <-u.quitCh: // the server failed or a shutdown was requested before the window existed
		return
	default:
	}
	cURL, cLang := C.CString(url), C.CString(consoleLanguage())
	defer C.free(unsafe.Pointer(cURL))
	defer C.free(unsafe.Pointer(cLang))
	C.legecloRunApp(cURL, cLang, macWindowWidth, macWindowHeight, macWindowMinWidth, macWindowMinHeight)
	u.running.Store(false)
}

func consoleLanguage() string {
	_, lang := detectWindowsSystemLocales()
	return lang
}

func macPreferredLanguage() string {
	p := C.legecloPreferredLanguage()
	if p == nil {
		return ""
	}
	defer C.free(unsafe.Pointer(p))
	return C.GoString(p)
}

func focusProcessWindow(pid int) bool {
	u := activeUI.Load()
	return pid > 0 && u != nil && u.running.Load() && C.legecloActivate(C.int(pid)) != 0
}

func reportStartupError(err error) {
	log.Printf("[mac_launcher] startup failed: %v", err)
	msg := C.CString(err.Error())
	defer C.free(unsafe.Pointer(msg))
	C.legecloShowError(msg)
}

//export legecloGoGameRunning
func legecloGoGameRunning() C.int {
	if u := activeUI.Load(); u != nil && u.gs.IsGameRunning() {
		return 1
	}
	return 0
}

// legecloGoKeepRunning reports whether closing the window must only hide it, because the game needs this process.
//
//export legecloGoKeepRunning
func legecloGoKeepRunning() C.int {
	if launching.Load() {
		return 1
	}
	return legecloGoGameRunning()
}

//export legecloGoStopGame
func legecloGoStopGame() {
	if u := activeUI.Load(); u != nil {
		u.gs.StopGameProcess(5 * time.Second)
	}
}

//export legecloGoPageLoaded
func legecloGoPageLoaded() {
	if u := activeUI.Load(); u != nil {
		u.gs.SetEmbeddedWebView(true)
	}
}

//export legecloGoPageFailed
func legecloGoPageFailed(reason *C.char) {
	u := activeUI.Load()
	if u == nil {
		return
	}
	log.Printf("[mac_launcher] the console page failed to load: %s", C.GoString(reason))
	u.fallback.Do(func() {
		u.gs.SetEmbeddedWebView(false)
		_ = exec.Command("/usr/bin/open", u.url).Start()
	})
}
