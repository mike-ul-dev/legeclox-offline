//go:build darwin && cgo

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestMacDirsUseApplicationSupportOnlyInsideBundle(t *testing.T) {
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	contents := filepath.Join(home, "Applications", "Legend Clover X Offline.app", "Contents")
	exe := filepath.Join(contents, "MacOS", "LegecloOffline")
	writeTestFile(t, exe, "")

	if root, _ := resolveHostDirs(exe); root != filepath.Join(contents, "MacOS") {
		t.Fatalf("a bundle without game files must fall back to the portable layout, got %s", root)
	}
	writeTestFile(t, filepath.Join(contents, "Resources", "game", "legeclox_cl.exe"), "exe")
	root, offline := resolveHostDirs(exe)
	want := filepath.Join(home, "Library", "Application Support", "LegecloOffline", "game")
	if root != want || offline != filepath.Join(want, "offline") {
		t.Fatalf("dirs = %s, %s; want %s", root, offline, want)
	}
}

func TestMacInstallUpdatesGameAndKeepsUserFiles(t *testing.T) {
	tmp := t.TempDir()
	bundle := filepath.Join(tmp, "X.app", "Contents", "Resources", "game")
	exe := filepath.Join(tmp, "X.app", "Contents", "MacOS", "LegecloOffline")
	gameRoot := filepath.Join(tmp, "support", "game")
	v1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	bundled := map[string]string{
		"legeclox_cl.exe":                 "exe-1",
		"version.dll":                     "dll-1",
		"offline/core_data.zip":           "data-1",
		"legeclox_cl_Data/data.unity3d":   "unity",
		"legeclox_cl_Data/Plugins/x.dll":  "plugin",
		"legeclox_cl_Data/il2cpp/meta.db": "meta",
	}
	for rel, content := range bundled {
		p := filepath.Join(bundle, rel)
		writeTestFile(t, p, content)
		_ = os.Chtimes(p, v1, v1)
	}
	if err := installHostFiles(exe, gameRoot); err != nil {
		t.Fatal(err)
	}
	for rel, content := range bundled {
		if got := readTestFile(t, filepath.Join(gameRoot, rel)); got != content {
			t.Fatalf("%s = %q, want %q", rel, got, content)
		}
	}

	user := map[string]string{
		"save_data/slots/slot_1.json":             "my save",
		"assets/lcpack_state.json":                "packs",
		"assets/common/big.bin":                   "17 GB",
		"legeclox_cl_Data/resource/winr":          "cache",
		"legeclox_cl_Data/user_data/u":            "user",
		"legeclox_cl_Data/PlayerPrefs/p":          "prefs",
		"offline/legeclo_offline.ini":             "port=1",
		"offline/legeclo_hook.log":                "log",
		"legeclox_cl_Data/Plugins/not-bundled.db": "extra",
	}
	for rel, content := range user {
		writeTestFile(t, filepath.Join(gameRoot, rel), content)
	}

	// An unchanged bundle must not rewrite anything.
	marker := filepath.Join(gameRoot, "version.dll")
	before, _ := os.Stat(marker)
	if err := installHostFiles(exe, gameRoot); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(marker); !os.SameFile(before, after) {
		t.Fatal("an unchanged file was replaced")
	}

	// Update: one file changes with the same size, one was damaged, one was deleted, one became a link.
	v2 := v1.Add(48 * time.Hour)
	writeTestFile(t, filepath.Join(bundle, "version.dll"), "dll-2")
	_ = os.Chtimes(filepath.Join(bundle, "version.dll"), v2, v2)
	writeTestFile(t, filepath.Join(gameRoot, "legeclox_cl.exe"), "truncated by a crash")
	_ = os.Remove(filepath.Join(gameRoot, "legeclox_cl_Data", "data.unity3d"))
	outside := filepath.Join(tmp, "outside")
	writeTestFile(t, outside, "must stay")
	_ = os.Remove(filepath.Join(gameRoot, "offline", "core_data.zip"))
	if err := os.Symlink(outside, filepath.Join(gameRoot, "offline", "core_data.zip")); err != nil {
		t.Fatal(err)
	}
	if err := installHostFiles(exe, gameRoot); err != nil {
		t.Fatal(err)
	}
	bundled["version.dll"] = "dll-2"
	for rel, content := range bundled {
		if got := readTestFile(t, filepath.Join(gameRoot, rel)); got != content {
			t.Fatalf("after update %s = %q, want %q", rel, got, content)
		}
	}
	for rel, content := range user {
		if got := readTestFile(t, filepath.Join(gameRoot, rel)); got != content {
			t.Fatalf("user file %s changed to %q", rel, got)
		}
	}
	if readTestFile(t, outside) != "must stay" {
		t.Fatal("the update wrote through a symbolic link")
	}
	_ = filepath.Walk(gameRoot, func(p string, _ os.FileInfo, _ error) error {
		if strings.HasSuffix(p, ".tmp") {
			t.Errorf("temporary file left behind: %s", p)
		}
		return nil
	})
}

func TestMacInstallReportsUnwritableTarget(t *testing.T) {
	tmp := t.TempDir()
	writeTestFile(t, filepath.Join(tmp, "X.app", "Contents", "Resources", "game", "legeclox_cl.exe"), "exe")
	writeTestFile(t, filepath.Join(tmp, "game"), "a file where the folder should be")
	if err := installHostFiles(filepath.Join(tmp, "X.app", "Contents", "MacOS", "L"), filepath.Join(tmp, "game")); err == nil {
		t.Fatal("expected an error")
	}
}

func TestMacLanguageMapping(t *testing.T) {
	for tag, want := range map[string][2]string{
		"zh-Hant-TW": {"zh-TW", "zh-TW"},
		"zh-Hant-HK": {"zh-TW", "zh-TW"},
		"yue-Hant":   {"zh-TW", "zh-TW"},
		"zh-Hans-CN": {"zh-TW", "zh-CN"},
		"zh_CN":      {"zh-TW", "zh-CN"},
		"en-GB":      {"en", "en"},
		"ja-JP":      {"ja", "ja"},
		"fr-FR":      {"ja", "ja"},
		"":           {"ja", "ja"},
	} {
		if g, c := localesForMacLanguage(tag); g != want[0] || c != want[1] {
			t.Errorf("%q -> %s/%s, want %s/%s", tag, g, c, want[0], want[1])
		}
	}
}
