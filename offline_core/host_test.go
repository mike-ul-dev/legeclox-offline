package offlinecore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newHostGameState(t *testing.T, host HostOptions, launch func(string) (int, func(), func() error, error)) *GameState {
	t.Helper()
	tmp := t.TempDir()
	exe := filepath.Join(tmp, "app", "legeclox_cl.exe")
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("exe"), 0o644); err != nil {
		t.Fatal(err)
	}
	gs, err := NewGameState(Options{
		Platform:       "winr",
		Port:           19124,
		CoreDataSource: createMinimalCoreDir(t),
		AssetsRoot:     filepath.Join(tmp, "assets"),
		SaveDir:        filepath.Join(tmp, "save"),
		GameExe:        exe,
		ExeDir:         filepath.Dir(exe),
		LaunchGameFn:   launch,
		HostOptions:    host,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gs.Close() })
	return gs
}

func readHookIni(t *testing.T, gs *GameState) string {
	t.Helper()
	gs.EnsureHookIniSynced()
	raw, err := os.ReadFile(gs.HookIniPath())
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestHostHookPathOnlyChangesIniPaths(t *testing.T) {
	plain := newHostGameState(t, HostOptions{}, nil)
	if ini := readHookIni(t, plain); !strings.Contains(ini, "\nassets_root="+plain.AssetsRoot+"\n") {
		t.Fatalf("paths must stay as they are without HookPathFn:\n%s", ini)
	}

	host := newHostGameState(t, HostOptions{HookPathFn: func(p string) string { return "Z:" + p }}, nil)
	ini := readHookIni(t, host)
	if !strings.Contains(ini, "\nassets_root=Z:"+host.AssetsRoot+"\n") {
		t.Fatalf("assets_root was not converted:\n%s", ini)
	}
	if !strings.Contains(ini, "\narchive_dir=\n") {
		t.Fatalf("an empty path must stay empty:\n%s", ini)
	}
	if strings.Contains(host.AssetsRoot, "Z:") {
		t.Fatal("the core must keep using host paths")
	}
}

func ticketFromEnv(t *testing.T, env []string) (token string) {
	t.Helper()
	port := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "LEGECLO_LAUNCH_TOKEN="); ok {
			token = v
		}
		if v, ok := strings.CutPrefix(kv, "LEGECLO_CONSOLE_PORT="); ok {
			port = v
		}
	}
	if len(env) != 2 || token == "" || port != "19124" {
		t.Fatalf("unexpected ticket environment: %v", env)
	}
	return token
}

func TestHostLaunchIssuesTicketAfterRuntimeIsReady(t *testing.T) {
	const hostPID, gamePID = 4242, 88
	for _, keep := range []bool{true, false} {
		var gs *GameState
		now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
		stop := make(chan struct{})
		launchGameFnCalled := false
		gs = newHostGameState(t, HostOptions{
			KeepHostPID: keep,
			LaunchHostFn: func(exe string, args []string, ticketEnv func() []string) (int, func(), func() error, error) {
				if filepath.Base(exe) != "legeclox_cl.exe" {
					t.Errorf("unexpected exe %q", exe)
				}
				if want := []string{"/open_id=100001", "/pf_access_token=offline-token"}; !reflect.DeepEqual(args, want) {
					t.Errorf("game arguments = %v, want %v", args, want)
				}
				if n := len(gs.launchTickets); n != 0 {
					t.Errorf("%d ticket(s) issued before the runtime was ready", n)
				}
				now = now.Add(5 * time.Minute) // a first start prepares the Wine prefix, far longer than a ticket lives
				token := ticketFromEnv(t, ticketEnv())
				if ok, code := gs.ConsumeLaunchTicket(token, gamePID); !ok {
					t.Errorf("ticket rejected: %s", code)
				}
				if ok, _ := gs.ConsumeLaunchTicket(token, gamePID); ok {
					t.Error("a ticket must work only once")
				}
				return hostPID, func() { <-stop }, func() error { return nil }, nil
			},
		}, func(string) (int, func(), func() error, error) {
			launchGameFnCalled = true
			return 0, nil, nil, errors.New("must not be used")
		})
		gs.nowFn = func() time.Time { return now }
		seedCompleteWinrAssetsForTest(t, gs)

		pid, _, _, err := gs.LaunchOrRestartGame(false)
		if err != nil || pid != hostPID || launchGameFnCalled {
			t.Fatalf("launch: pid=%d err=%v launchGameFnCalled=%v", pid, err, launchGameFnCalled)
		}
		// The game may also report its PID after the launcher has stored the host PID.
		if ok, code := gs.ConsumeLaunchTicket(gs.IssueLaunchTicket(), gamePID); !ok {
			t.Fatalf("second ticket rejected: %s", code)
		}
		want := gamePID
		if keep {
			want = hostPID
		}
		if _, got, _ := gs.GameProcessStatus(); got != want {
			t.Fatalf("KeepHostPID=%v: tracked PID %d, want %d", keep, got, want)
		}
		close(stop)
	}
}

func TestHostLaunchErrorLeavesGameStopped(t *testing.T) {
	gs := newHostGameState(t, HostOptions{
		LaunchHostFn: func(string, []string, func() []string) (int, func(), func() error, error) {
			return 0, nil, nil, errors.New("runtime is broken")
		},
	}, nil)
	seedCompleteWinrAssetsForTest(t, gs)
	if _, _, _, err := gs.LaunchOrRestartGame(false); err == nil || err.Error() != "runtime is broken" {
		t.Fatalf("err = %v", err)
	}
	if gs.IsGameRunning() || len(gs.launchTickets) != 0 {
		t.Fatalf("running=%v tickets=%d after a failed launch", gs.IsGameRunning(), len(gs.launchTickets))
	}
}

type hostPackFixture struct {
	gs        *GameState
	payload   []byte
	served    atomic.Pointer[[]byte]
	installed atomic.Bool
	installs  atomic.Int32
	gate      chan struct{} // when set, the server waits for it before sending the body
}

func newHostPackFixture(t *testing.T) *hostPackFixture {
	t.Helper()
	fx := &hostPackFixture{payload: bytes.Repeat([]byte("runtime"), 4096)}
	fx.served.Store(&fx.payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mirror/runtime.tar.xz" {
			t.Errorf("unexpected download path %q", r.URL.Path)
		}
		if fx.gate != nil && r.Method == http.MethodGet {
			select {
			case <-fx.gate:
			case <-r.Context().Done():
				return
			}
		}
		http.ServeContent(w, r, "runtime.tar.xz", time.Time{}, bytes.NewReader(*fx.served.Load()))
	}))
	t.Cleanup(srv.Close)

	sum := sha256.Sum256(fx.payload)
	gs := newTestPackGameState(t)
	gs.host.HostPacks = []HostPack{{
		Meta: LcpackMeta{ID: "host-runtime", File: "runtime.tar.xz", Label: "Runtime", Size: int64(len(fx.payload)), SHA256: hex.EncodeToString(sum[:])},
		URL:  srv.URL + "/mirror/runtime.tar.xz",
		Install: func(archive string, progress func(int64)) error {
			raw, err := os.ReadFile(archive)
			if err != nil || !bytes.Equal(raw, fx.payload) {
				t.Errorf("Install got a bad archive (%d bytes, err=%v)", len(raw), err)
			}
			progress(int64(len(raw)))
			fx.installs.Add(1)
			fx.installed.Store(true)
			return nil
		},
		Installed: fx.installed.Load,
	}}
	gs.Packs.SetManifest(LcpackManifest{Version: 1, ReleaseURL: "https://example.invalid/releases"})
	fx.gs = gs
	return fx
}

func (fx *hostPackFixture) download(t *testing.T) PackDownloadSnapshot {
	t.Helper()
	if err := fx.gs.Packs.StartDownload("", nil); err != nil {
		t.Fatal(err)
	}
	return fx.waitIdle(t)
}

func (fx *hostPackFixture) waitIdle(t *testing.T) PackDownloadSnapshot {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		fx.gs.Packs.mu.RLock()
		idle := fx.gs.Packs.activeDone == nil
		fx.gs.Packs.mu.RUnlock()
		if idle {
			return fx.gs.Packs.Status()
		}
	}
	t.Fatal("the download did not finish")
	return PackDownloadSnapshot{}
}

func TestHostPackDownloadVerifyInstall(t *testing.T) {
	fx := newHostPackFixture(t)
	pm := fx.gs.Packs
	if st := pm.Status(); st.TotalPacks != 1 || st.InstalledPacks != 0 || st.Packs[0].Label != "Runtime" || st.Packs[0].Platform != "winr" {
		t.Fatalf("the host pack is not listed: %+v", st)
	}

	// A damaged download must never reach Install.
	bad := bytes.Repeat([]byte("RUNTIME"), 4096)
	fx.served.Store(&bad)
	if st := fx.download(t); st.State != "error" || st.Error == "" || fx.installs.Load() != 0 || pm.IsAllPacksInstalled() {
		t.Fatalf("damaged archive: state=%s error=%q installs=%d", st.State, st.Error, fx.installs.Load())
	}
	if left, _ := filepath.Glob(filepath.Join(fx.gs.AssetsRoot, ".lcpack_tmp", "*")); len(left) != 0 {
		t.Fatalf("damaged archive was kept: %v", left)
	}

	fx.served.Store(&fx.payload)
	if st := fx.download(t); st.State != "done" || fx.installs.Load() != 1 || !pm.IsAllPacksInstalled() || !fx.gs.hostPacksInstalled() {
		t.Fatalf("install: state=%s error=%q installs=%d", st.State, st.Error, fx.installs.Load())
	}

	fx.installed.Store(false)
	if pm.IsAllPacksInstalled() || fx.gs.hostPacksInstalled() {
		t.Fatal("a deleted runtime must not count as installed")
	}
	if st := fx.download(t); st.State != "done" || fx.installs.Load() != 2 {
		t.Fatalf("a deleted runtime was not installed again: state=%s installs=%d", st.State, fx.installs.Load())
	}
}

func TestHostPackCancelWhileInstallingKeepsRuntime(t *testing.T) {
	fx := newHostPackFixture(t)
	install := fx.gs.host.HostPacks[0].Install
	fx.gs.host.HostPacks[0].Install = func(archive string, progress func(int64)) error {
		fx.gs.Packs.CancelDownload()
		return install(archive, progress)
	}
	if st := fx.download(t); st.State != "cancelled" || st.InstalledPacks != 1 || !fx.gs.Packs.IsAllPacksInstalled() {
		t.Fatalf("state=%s installed=%d; the finished installation was lost", st.State, st.InstalledPacks)
	}
}

func TestHostPackCancel(t *testing.T) {
	fx := newHostPackFixture(t)
	fx.gate = make(chan struct{})
	if err := fx.gs.Packs.StartDownload("", nil); err != nil {
		t.Fatal(err)
	}
	fx.gs.Packs.CancelDownload()
	st := fx.waitIdle(t)
	if st.State != "cancelled" || fx.installs.Load() != 0 || fx.gs.Packs.IsAllPacksInstalled() {
		t.Fatalf("state=%s installs=%d after cancelling", st.State, fx.installs.Load())
	}
	close(fx.gate)
	if st := fx.download(t); st.State != "done" || fx.installs.Load() != 1 {
		t.Fatalf("retry after cancelling: state=%s error=%q", st.State, st.Error)
	}
}

func TestLegacyArchiveStillNeedsHostPacks(t *testing.T) {
	fx := newHostPackFixture(t)
	gs := fx.gs
	gs.ArchiveDir = t.TempDir()
	for _, p := range []string{
		"legeclox_cl_Data/resource/characters/x",
		"tw_overlay/" + exclusiveGachaBannerSentinel,
	} {
		full := filepath.Join(gs.ArchiveDir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !gs.hasLegacyBaseAssets() {
		t.Skip("archive fixture is not recognised")
	}
	if gs.IsFullAssetsReady() || gs.Packs.Status().Ready {
		t.Fatal("ready without the host runtime")
	}
	fx.download(t)
	if !gs.IsFullAssetsReady() || !gs.Packs.Status().Ready {
		t.Fatal("not ready although archive and runtime are present")
	}
}
