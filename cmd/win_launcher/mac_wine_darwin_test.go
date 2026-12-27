//go:build darwin && cgo

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	offlinecore "legeclox_offline/offline_core"
)

// fakeWine stands in for Mach9: it records its calls and keeps the "game" running until it is stopped.
const fakeWine = `#!/bin/sh
D="$(dirname "$WINEPREFIX")"
echo "$*" >> "$D/calls"
case "$1" in
wineboot) if [ -f "$D/broken" ]; then echo "no space left"; exit 3; fi ;;
taskkill) if [ -f "$D/polite" ]; then kill "$(cat "$D/game.pid")"; fi ;;
*) env > "$D/game.env"; echo $$ > "$D/game.pid"; exec sleep 30 ;;
esac
`

const fakeWineserver = `#!/bin/sh
D="$(dirname "$WINEPREFIX")"
echo "wineserver $*" >> "$D/calls"
kill "$(cat "$D/game.pid")"
`

func newFakeWineHost(t *testing.T) (w *wineHost, exe string) {
	t.Helper()
	gameRoot := filepath.Join(t.TempDir(), "game")
	w = newWineHost(gameRoot)
	bin := filepath.Dir(w.wine())
	writeTestFile(t, w.wine(), fakeWine)
	writeTestFile(t, filepath.Join(bin, "wineserver"), fakeWineserver)
	for _, name := range []string{"wine", "wineserver"} {
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exe = filepath.Join(gameRoot, "legeclox_cl.exe")
	writeTestFile(t, exe, "exe")
	writeTestFile(t, filepath.Join(gameRoot, "offline", "legeclo_offline.ini"), "")
	return w, exe
}

func (w *wineHost) testFile(name string) string { return filepath.Join(filepath.Dir(w.prefix), name) }

// waitForGame returns once the fake game runs with the PID that launch reported.
func waitForGame(t *testing.T, w *wineHost, pid int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if raw, _ := os.ReadFile(w.testFile("game.pid")); strings.TrimSpace(string(raw)) == strconv.Itoa(pid) {
			return
		}
	}
	t.Fatalf("the game does not run with the reported PID %d", pid)
}

func TestMacLaunchPreparesWineBeforeTicket(t *testing.T) {
	t.Setenv("WINEPREFIX", "/somewhere/else")
	t.Setenv("WINEDLLOVERRIDES", "version=b")
	t.Setenv("WINE_COMPATDB_APP_PID", "1")
	t.Setenv("LEGECLO_LAUNCH_TOKEN", "stale")
	w, exe := newFakeWineHost(t)
	writeTestFile(t, w.testFile("polite"), "")

	for run := 1; run <= 2; run++ {
		_ = os.Remove(w.testFile("calls"))
		var callsBeforeTicket string
		pid, wait, stop, err := w.launch(exe, []string{"/open_id=1"}, func() []string {
			raw, _ := os.ReadFile(w.testFile("calls"))
			callsBeforeTicket = string(raw)
			return []string{"LEGECLO_LAUNCH_TOKEN=fresh", "LEGECLO_CONSOLE_PORT=18590"}
		})
		if err != nil {
			t.Fatal(err)
		}
		wantBefore := "wineserver -k\nwineboot --init\n"
		if run == 2 {
			wantBefore = "wineserver -k\n" // the prefix is ready, so later starts are immediate
		}
		if callsBeforeTicket != wantBefore {
			t.Fatalf("run %d: calls before the ticket = %q, want %q", run, callsBeforeTicket, wantBefore)
		}
		waitForGame(t, w, pid)
		env := strings.Split(readTestFile(t, w.testFile("game.env")), "\n")
		for _, want := range []string{
			"WINEPREFIX=" + w.prefix, "WINEDLLOVERRIDES=version=n,b", "LEGECLO_LAUNCH_TOKEN=fresh", "LEGECLO_CONSOLE_PORT=18590",
		} {
			key := want[:strings.IndexByte(want, '=')+1]
			if n := len(slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return !strings.HasPrefix(kv, key) })); n != 1 || !slices.Contains(env, want) {
				t.Errorf("run %d: want exactly one %s in the game environment", run, want)
			}
		}
		if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "WINE_COMPATDB") }) {
			t.Error("inherited WINE_COMPATDB variable reached the game")
		}

		began := time.Now()
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		wait()
		if calls := readTestFile(t, w.testFile("calls")); strings.Count(calls, "wineserver") != 1 || time.Since(began) > gameCloseTimeout {
			t.Fatalf("a game that closes when asked must not be killed: %s", calls)
		}
	}
}

func TestMacLaunchEndsLeftoverGame(t *testing.T) {
	w, exe := newFakeWineHost(t)
	noTicket := func() []string { return nil }
	pid, wait, _, err := w.launch(exe, nil, noTicket)
	if err != nil {
		t.Fatal(err)
	}
	waitForGame(t, w, pid)
	ended := make(chan struct{})
	go func() { wait(); close(ended) }()

	pid, _, stop, err := newWineHost(filepath.Dir(exe)).launch(exe, nil, noTicket) // as after a launcher crash
	if err != nil {
		t.Fatal(err)
	}
	waitForGame(t, w, pid)
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Error("the old game is still running next to the new one")
	}
	writeTestFile(t, w.testFile("polite"), "")
	_ = stop()
}

func TestMacStopKillsUnresponsiveGame(t *testing.T) {
	defer func(d time.Duration) { gameCloseTimeout = d }(gameCloseTimeout)
	gameCloseTimeout = 500 * time.Millisecond
	w, exe := newFakeWineHost(t)
	pid, wait, stop, err := w.launch(exe, nil, func() []string { return nil })
	if err != nil {
		t.Fatal(err)
	}
	waitForGame(t, w, pid)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	wait()
	if calls := readTestFile(t, w.testFile("calls")); !strings.HasSuffix(calls, "taskkill /IM legeclox_cl.exe\nwineserver -k\n") {
		t.Fatalf("calls = %q", calls)
	}
}

func TestMacLaunchFailsWithoutTicketWhenWineIsBroken(t *testing.T) {
	w, exe := newFakeWineHost(t)
	writeTestFile(t, w.testFile("broken"), "")
	ticket := func() []string { t.Error("ticket issued although Wine is not ready"); return nil }
	if _, _, _, err := w.launch(exe, nil, ticket); err == nil || !strings.Contains(err.Error(), "wine.log") {
		t.Fatalf("err = %v", err)
	}
	if log := readTestFile(t, w.logPath); !strings.Contains(log, "no space left") {
		t.Fatalf("Wine's output is missing from the log: %q", log)
	}
	_ = os.Remove(w.wine())
	if _, _, _, err := w.launch(exe, nil, ticket); err == nil {
		t.Fatal("expected an error without a runtime")
	}
}

func TestMacWindowOnlyHidesWhileGameStarts(t *testing.T) {
	w, exe := newFakeWineHost(t)
	writeTestFile(t, w.testFile("polite"), "")
	var opts offlinecore.Options
	configureHost(&opts, filepath.Dir(exe))
	if legecloGoKeepRunning() != 0 {
		t.Fatal("closing the window must end an idle launcher")
	}
	pid, wait, stop, err := opts.LaunchHostFn(exe, nil, func() []string {
		if legecloGoKeepRunning() == 0 {
			t.Error("closing the window while the game starts would end the launcher")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if launching.Load() {
		t.Error("still marked as starting after the game has started")
	}
	waitForGame(t, w, pid)
	_ = stop()
	wait()

	_ = os.Remove(w.wine())
	if _, _, _, err := opts.LaunchHostFn(exe, nil, nil); err == nil || launching.Load() {
		t.Fatalf("err = %v, launching = %v after a failed start", err, launching.Load())
	}
}

func TestMacRuntimeInstall(t *testing.T) {
	tmp := t.TempDir()
	w := newWineHost(filepath.Join(tmp, "data", "game"))
	src := filepath.Join(tmp, "src")
	writeTestFile(t, filepath.Join(src, "wine", "bin", "wine"), "new runtime")
	archive := filepath.Join(tmp, "runtime.tar.xz")
	if out, err := exec.Command("/usr/bin/tar", "-cJf", archive, "-C", src, "wine").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v %s", err, out)
	}
	writeTestFile(t, filepath.Join(w.runtimeRoot, "mach9-v0.0.1", "wine", "bin", "wine"), "old runtime")
	writeTestFile(t, filepath.Join(w.runtimeRoot, ".unpack-123", "wine", "half"), "interrupted installation")

	broken := filepath.Join(tmp, "broken.tar.xz")
	writeTestFile(t, broken, "not an archive")
	noWine := filepath.Join(tmp, "nowine.tar.xz")
	_ = exec.Command("/usr/bin/tar", "-cJf", noWine, "-C", tmp, "broken.tar.xz").Run()
	for _, bad := range []string{broken, noWine} {
		if err := w.install(bad, func(int64) {}); err == nil {
			t.Fatalf("%s was accepted", bad)
		}
		left, _ := os.ReadDir(w.runtimeRoot)
		if len(left) != 1 || left[0].Name() != "mach9-v0.0.1" {
			t.Fatalf("a failed installation changed the runtimes: %v", left)
		}
	}

	for range 2 { // installing over an existing copy repairs it
		var done int64
		if err := w.install(archive, func(n int64) { done += n }); err != nil {
			t.Fatal(err)
		}
		if st, _ := os.Stat(archive); done != st.Size() {
			t.Fatalf("progress reported %d of %d bytes", done, st.Size())
		}
		left, _ := os.ReadDir(w.runtimeRoot)
		if len(left) != 1 || readTestFile(t, w.wine()) != "new runtime" {
			t.Fatalf("unexpected runtimes: %v", left)
		}
	}
}

func TestMacWinePath(t *testing.T) {
	if got := winePath("/Users/a b/game/assets"); got != "Z:/Users/a b/game/assets" {
		t.Error(got)
	}
	wd, _ := os.Getwd()
	if got := winePath("archive"); got != "Z:"+wd+"/archive" {
		t.Error(got)
	}
}
