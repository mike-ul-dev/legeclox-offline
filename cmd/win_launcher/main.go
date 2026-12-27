package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	offlinecore "legeclox_offline/offline_core"
)

func detectCoreDataSource(gameRoot, offlineDir string) (string, bool) {
	// 1. Prefer portable core_data.zip in offlineDir, then fallback to gameRoot
	zipCands := []string{filepath.Join(offlineDir, "core_data.zip")}
	if filepath.Clean(gameRoot) != filepath.Clean(offlineDir) {
		zipCands = append(zipCands, filepath.Join(gameRoot, "core_data.zip"))
	}
	for _, zp := range zipCands {
		if fileExists(zp) {
			return zp, true
		}
	}
	// 2. Fallback to dev/repo directory containing generated/master/master_meta.json
	cands := []string{
		gameRoot,
		offlineDir,
		filepath.Dir(gameRoot),
		filepath.Dir(filepath.Dir(gameRoot)),
		os.Getenv("LEGECLO_DATA"),
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(c, "generated", "master", "master_meta.json")); err == nil {
			return c, false
		}
	}
	return gameRoot, false
}

func hasLegacyJPBase(dir string) bool {
	if fi, err := os.Stat(filepath.Join(dir, "pc_jp", "legeclox_cl", "legeclox_cl_Data", "resource", "characters")); err == nil && fi.IsDir() {
		return true
	}
	if fi, err := os.Stat(filepath.Join(dir, "legeclox_cl_Data", "resource", "characters")); err == nil && fi.IsDir() {
		return true
	}
	return false
}

func hasArchiveOverlayOrBanners(dir string) bool {
	for _, p := range []string{
		filepath.Join(dir, "tw_overlay", "ui", "gacha", "banner", "gch_sp99999.png"),
		filepath.Join(dir, "en_overlay", "ui", "gacha", "banner", "gch_sp99999.png"),
		filepath.Join(dir, "tw_overlay"),
		filepath.Join(dir, "en_overlay"),
	} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func detectArchiveDir(exeDir string, isPortable bool) string {
	if env := os.Getenv("LEGECLO_ARCHIVE_DIR"); env != "" && hasLegacyJPBase(env) {
		return env
	}
	if isPortable {
		// In portable standalone mode, never silently mount bare raw pc_jp
		// directories lacking overlays / exclusive gacha banners.
		cands := []string{
			exeDir,
			filepath.Dir(exeDir),
			filepath.Dir(filepath.Dir(exeDir)),
		}
		for _, c := range cands {
			if c != "" && hasLegacyJPBase(c) && hasArchiveOverlayOrBanners(c) {
				return c
			}
		}
		return ""
	}
	cands := []string{
		exeDir,
		filepath.Dir(exeDir),
		filepath.Dir(filepath.Dir(exeDir)),
	}
	for _, c := range cands {
		if c != "" && hasLegacyJPBase(c) {
			return c
		}
	}
	return ""
}

func setupLauncherLog(offlineDir, saveDir string) *os.File {
	cands := []string{
		filepath.Join(offlineDir, "legeclo_launcher.log"),
		filepath.Join(saveDir, "logs", "launcher.log"),
	}
	for _, p := range cands {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			continue
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err == nil {
			log.SetFlags(log.LstdFlags | log.Lmicroseconds)
			if runtime.GOOS == "windows" {
				log.SetOutput(f)
			} else {
				log.SetOutput(io.MultiWriter(os.Stderr, f))
			}
			return f
		}
	}
	return nil
}

func bindLocalListener(preferredPort int) (net.Listener, int, error) {
	if preferredPort > 0 && preferredPort <= 65535 {
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", preferredPort)); err == nil {
			return ln, ln.Addr().(*net.TCPAddr).Port, nil
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, err
	}
	return ln, ln.Addr().(*net.TCPAddr).Port, nil
}

func main() {
	exePath, _ := os.Executable()
	gameRoot, offlineDir := resolveHostDirs(exePath)

	port := flag.Int("port", 18590, "Local HTTP server port")
	baseDir := flag.String("data", "", "Offline core data root (dir or core_data.zip)")
	assetsRoot := flag.String("assets", "", "Unified writable assets directory (for .lcpack unpack)")
	archiveDir := flag.String("archive", "", "Optional read-only legacy archive directory")
	saveDir := flag.String("save", "", "Writable save directory")
	gameExe := flag.String("game", "", "Path to legeclox_cl.exe")
	noBrowser := flag.Bool("no-browser", false, "Do not open launcher window or browser")
	flag.Parse()

	// 1. Single-instance check BEFORE truncating log or binding port
	releaseMutex, alreadyRunning := acquireSingleInstance(gameRoot, offlineDir, *port)
	if alreadyRunning {
		os.Exit(0)
	}
	if releaseMutex != nil {
		defer releaseMutex()
	}
	if err := installHostFiles(exePath, gameRoot); err != nil {
		reportStartupError(err)
		os.Exit(1)
	}

	isPortable := false
	if *baseDir == "" {
		*baseDir, isPortable = detectCoreDataSource(gameRoot, offlineDir)
	} else if st, err := os.Stat(*baseDir); err == nil && !st.IsDir() {
		isPortable = true
	}
	if *archiveDir == "" {
		*archiveDir = detectArchiveDir(gameRoot, isPortable)
	}
	if *assetsRoot == "" {
		*assetsRoot = filepath.Join(gameRoot, "assets")
	}
	if *saveDir == "" {
		*saveDir = filepath.Join(gameRoot, "save_data")
	}
	if *gameExe == "" {
		cand := filepath.Join(gameRoot, "legeclox_cl.exe")
		if _, err := os.Stat(cand); err == nil {
			*gameExe = cand
		}
	}

	if logFile := setupLauncherLog(offlineDir, *saveDir); logFile != nil {
		defer logFile.Close()
	}

	// 2. Bind local TCP listener (preferred port or dynamic fallback)
	ln, actualPort, err := bindLocalListener(*port)
	if err != nil {
		log.Fatalf("listen failed: %v", err)
	}

	clientResDir := filepath.Join(gameRoot, "legeclox_cl_Data", "resource")
	if *gameExe != "" {
		clientResDir = filepath.Join(filepath.Dir(*gameExe), "legeclox_cl_Data", "resource")
	}

	sysGameLang, sysConsoleLang := detectWindowsSystemLocales()
	wv2Ready := detectWebView2Ready()
	ui := newLauncherUI()

	var gs *offlinecore.GameState
	opts := offlinecore.Options{
		Platform:          "winr",
		Port:              actualPort,
		CoreDataSource:    *baseDir,
		AssetsRoot:        *assetsRoot,
		ArchiveDir:        *archiveDir,
		SaveDir:           *saveDir,
		LocalResDir:       clientResDir,
		ClientResourceDir: clientResDir,
		GameExe:           *gameExe,
		ExeDir:            gameRoot,
		OfflineDir:        offlineDir,
		SysGameLang:       sysGameLang,
		SysConsoleLang:    sysConsoleLang,
		WebView2Ready:     &wv2Ready,
		OnOpenDir:         openDirInExplorer,
		OnFocus: func() {
			ui.Focus()
		},
		OnFocusGame: func() bool {
			if gs == nil {
				return false
			}
			_, pid, _ := gs.GameProcessStatus()
			return focusProcessWindow(pid)
		},
		OnGameStarted: func(pid int) {
			if gs != nil && gs.IsGameRunning() {
				ui.HideForGame()
			}
		},
		OnGameExited: func() {
			if gs != nil && !gs.IsGameRunning() {
				ui.ShowAndWake()
			}
		},
		OnShutdown: func() {
			ui.RequestQuit()
		},
	}
	configureHost(&opts, gameRoot)
	gs, err = offlinecore.NewGameState(opts)
	if err != nil {
		_ = ln.Close()
		log.Fatalf("init state failed: %v", err)
	}
	defer gs.Close()

	// Ensure legeclo_offline.ini reflects the actual bound port immediately
	gs.EnsureHookIniSynced()

	addr := fmt.Sprintf("127.0.0.1:%d", actualPort)
	srv := &http.Server{
		Addr:              addr,
		Handler:           gs.NewHandler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	srvErrCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			srvErrCh <- err
			ui.RequestQuit()
		}
		close(srvErrCh)
	}()

	uiURL := fmt.Sprintf("http://%s/ui", addr)
	log.Printf("[LegecloOffline v%s] listening on %s (plat=%s lang=%s sys=%s/%s wv2=%v mode=%s root=%s offline=%s core=%s assets=%s archive=%s)",
		offlinecore.ReleaseVersion, uiURL, gs.Platform, gs.Cfg.Language, sysGameLang, sysConsoleLang, wv2Ready, gs.Cfg.SaveMode, gameRoot, offlineDir, gs.BaseDir, gs.AssetsRoot, gs.ArchiveDir)

	userDataDir := defaultWebViewUserDataDir(*saveDir)
	ui.Run(uiURL, gs, userDataDir, *noBrowser)

	// Graceful HTTP shutdown after UI closes or /console/api/shutdown triggers
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	if srvErr := <-srvErrCh; srvErr != nil {
		log.Fatalf("server error: %v", srvErr)
	}
	log.Printf("[LegecloOffline v%s] exited cleanly", offlinecore.ReleaseVersion)
}
