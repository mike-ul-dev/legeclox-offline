//go:build darwin && cgo

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	offlinecore "legeclox_offline/offline_core"
)

// Mach9 is a relocatable Wine build for Apple Silicon with Direct3D 11 on Metal: https://github.com/athei/mach9
// Test a new version with the game before changing these values. Every user downloads it again after an update.
const (
	mach9Version = "v0.9.0"
	mach9File    = "wine-v0.9.0-macos-arm64.tar.xz"
	mach9Size    = 184440984
	mach9SHA256  = "043b890206cb43547be4cb31effba7e85bbf3e89f88212583fb3eb6e37724ae9"
	mach9URL     = "https://github.com/athei/mach9/releases/download/" + mach9Version + "/" + mach9File
)

const prefixSetupTimeout = 3 * time.Minute

// The game needs about four seconds to close on its own. A variable, so that tests do not have to wait.
var gameCloseTimeout = 10 * time.Second

// wineHost runs the Windows game through Mach9, with a runtime and a Wine prefix used by nothing else.
type wineHost struct {
	runtimeRoot string // holds one mach9-<version> directory
	prefix      string
	logPath     string
}

func newWineHost(gameRoot string) *wineHost {
	dataRoot := filepath.Dir(gameRoot)
	return &wineHost{
		runtimeRoot: filepath.Join(dataRoot, "runtime"),
		prefix:      filepath.Join(dataRoot, "prefix"),
		logPath:     filepath.Join(gameRoot, "offline", "wine.log"),
	}
}

func configureHost(opts *offlinecore.Options, gameRoot string) {
	w := newWineHost(gameRoot)
	opts.HostOptions = offlinecore.HostOptions{
		LaunchHostFn: func(exe string, gameArgs []string, ticketEnv func() []string) (int, func(), func() error, error) {
			launching.Store(true)
			defer launching.Store(false)
			pid, wait, stop, err := w.launch(exe, gameArgs, ticketEnv)
			if u := activeUI.Load(); err != nil && u != nil {
				u.Focus() // the page shows the error, but its window may have been closed in the meantime
			}
			return pid, wait, stop, err
		},
		HookPathFn:  winePath,
		KeepHostPID: true,
		HostPacks: []offlinecore.HostPack{{
			Meta: offlinecore.LcpackMeta{
				ID:     "macos-mach9",
				File:   mach9File,
				Label:  "macOS 執行環境（Mach9 " + mach9Version + "）",
				Size:   mach9Size,
				SHA256: mach9SHA256,
			},
			URL:       mach9URL,
			Install:   w.install,
			Installed: func() bool { return fileExists(w.wine()) },
		}},
	}
}

// winePath converts a macOS path to the drive Wine maps to the root directory.
func winePath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return "Z:" + p
}

func (w *wineHost) dir() string { return filepath.Join(w.runtimeRoot, "mach9-"+mach9Version) }

// wine is the entry point Mach9 documents for launchers. Never start or change anything inside wine.app.
func (w *wineHost) wine() string { return filepath.Join(w.dir(), "wine", "bin", "wine") }

// env drops inherited Wine settings, which could point at another prefix or replace the hook library.
func (w *wineHost) env() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "WINE") && !strings.HasPrefix(kv, "LEGECLO_LAUNCH_TOKEN=") && !strings.HasPrefix(kv, "LEGECLO_CONSOLE_PORT=") {
			env = append(env, kv)
		}
	}
	return append(env,
		"WINEPREFIX="+w.prefix,
		"WINEDLLOVERRIDES=version=n,b", // load the hook next to the game instead of Wine's own version.dll
		"WINEDEBUG=fixme-all",
		"WINEMSYNC=1",
	)
}

type countingReader struct {
	r        io.Reader
	progress func(n int64)
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.progress(int64(n))
	return n, err
}

// install unpacks the verified archive next to its final place, so that a failed or interrupted
// installation never looks complete, and then removes older runtimes.
func (w *wineHost) install(archive string, progress func(n int64)) error {
	in, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(w.runtimeRoot, 0o755); err != nil {
		return err
	}
	w.removeRuntimes(".unpack-*") // left behind when the launcher was ended during an installation
	tmp, err := os.MkdirTemp(w.runtimeRoot, ".unpack-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	tar := exec.Command("/usr/bin/tar", "-xJf", "-", "-C", tmp)
	tar.Stdin = countingReader{in, progress}
	if out, err := tar.CombinedOutput(); err != nil {
		return fmt.Errorf("unpacking %s failed: %w: %s", mach9File, err, strings.TrimSpace(string(out)))
	}
	if !fileExists(filepath.Join(tmp, "wine", "bin", "wine")) {
		return fmt.Errorf("%s does not contain wine/bin/wine", mach9File)
	}
	if err := os.RemoveAll(w.dir()); err != nil {
		return err
	}
	if err := os.Rename(tmp, w.dir()); err != nil {
		return err
	}
	w.removeRuntimes("mach9-*")
	return nil
}

// removeRuntimes deletes matching directories except the runtime in use.
func (w *wineHost) removeRuntimes(pattern string) {
	found, _ := filepath.Glob(filepath.Join(w.runtimeRoot, pattern))
	for _, p := range found {
		if p != w.dir() {
			_ = os.RemoveAll(p)
		}
	}
}

// preparePrefix creates the Wine prefix, or updates it after the runtime changed. This takes much longer
// than a launch ticket lives, so it has to finish before the ticket is issued.
func (w *wineHost) preparePrefix(logFile *os.File) error {
	marker := filepath.Join(w.prefix, ".legeclo_runtime")
	if have, err := os.ReadFile(marker); err == nil && string(have) == mach9SHA256 {
		return nil
	}
	if err := os.MkdirAll(w.prefix, 0o755); err != nil {
		return err
	}
	log.Printf("[mac_launcher] preparing the Wine prefix for Mach9 %s", mach9Version)
	ctx, cancel := context.WithTimeout(context.Background(), prefixSetupTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.wine(), "wineboot", "--init")
	cmd.Env = w.env()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("preparing Wine failed, see %s: %w", w.logPath, err)
	}
	return os.WriteFile(marker, []byte(mach9SHA256), 0o644)
}

func (w *wineHost) launch(exe string, gameArgs []string, ticketEnv func() []string) (int, func(), func() error, error) {
	if !fileExists(w.wine()) {
		return 0, nil, nil, errors.New("the Mach9 runtime is not installed")
	}
	// The core has no running game now. One left behind by a launcher that was ended early would use the same files.
	_ = w.killAll()
	logFile, err := os.Create(w.logPath)
	if err != nil {
		return 0, nil, nil, err
	}
	defer logFile.Close() // the child process keeps its own copy
	if err := w.preparePrefix(logFile); err != nil {
		return 0, nil, nil, err
	}
	cmd := exec.Command(w.wine(), append([]string{filepath.Base(exe)}, gameArgs...)...)
	cmd.Dir = filepath.Dir(exe)
	cmd.Env = append(w.env(), ticketEnv()...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return 0, nil, nil, err
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		log.Printf("[mac_launcher] game process ended: %v", cmd.ProcessState)
		close(exited)
	}()
	stop := func() error { return w.stop(filepath.Base(exe), exited) }
	return cmd.Process.Pid, func() { <-exited }, stop, nil
}

// stop asks the game to close its window, then ends every process in the prefix if it has not reacted.
func (w *wineHost) stop(exeName string, exited <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), gameCloseTimeout)
	defer cancel()
	ask := exec.CommandContext(ctx, w.wine(), "taskkill", "/IM", exeName)
	ask.Env = w.env()
	_ = ask.Run()
	select {
	case <-exited:
		return nil
	case <-ctx.Done():
	}
	log.Printf("[mac_launcher] the game did not close in time; stopping Wine")
	return w.killAll()
}

// killAll ends every process in the prefix and returns once they are gone.
func (w *wineHost) killAll() error {
	cmd := exec.Command(filepath.Join(filepath.Dir(w.wine()), "wineserver"), "-k")
	cmd.Env = w.env()
	return cmd.Run()
}
