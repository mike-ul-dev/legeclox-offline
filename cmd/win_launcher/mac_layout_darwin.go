//go:build darwin && cgo

package main

import (
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
)

const macDataDirName = "LegecloOffline"

// bundledGameDir returns the read-only game files inside the app bundle, or "" for a development build.
func bundledGameDir(exePath string) string {
	if real, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = real
	}
	macOS := filepath.Dir(exePath)
	contents := filepath.Dir(macOS)
	dir := filepath.Join(contents, "Resources", "game")
	if filepath.Base(macOS) == "MacOS" && filepath.Base(contents) == "Contents" && fileExists(filepath.Join(dir, "legeclox_cl.exe")) {
		return dir
	}
	return ""
}

// resolveHostDirs keeps everything writable in Application Support, because an app bundle is read-only
// and replaced as a whole by an update.
func resolveHostDirs(exePath string) (gameRoot, offlineDir string) {
	home, err := os.UserHomeDir()
	if bundledGameDir(exePath) == "" || err != nil {
		return resolveLayoutDirs(exePath)
	}
	gameRoot = filepath.Join(home, "Library", "Application Support", macDataDirName, "game")
	return gameRoot, filepath.Join(gameRoot, "offline")
}

// installHostFiles copies the bundled game files into gameRoot, skipping those that are already current.
// It only ever writes files the bundle contains, so assets, saves, caches, settings and logs survive an update.
func installHostFiles(exePath, gameRoot string) error {
	src := bundledGameDir(exePath)
	if src == "" {
		return nil
	}
	copied := 0
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(gameRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unexpected file type in the app bundle: %s", rel)
		}
		changed, err := updateFile(path, dst)
		if changed {
			copied++
		}
		return err
	})
	if copied > 0 {
		log.Printf("[mac_launcher] installed %d game file(s) into %s", copied, gameRoot)
	}
	return err
}

// updateFile replaces dst when its size or modification time differs from src. The new content is renamed
// into place, so an interrupted copy is repeated on the next start and a running game keeps its old file.
func updateFile(src, dst string) (changed bool, err error) {
	want, err := os.Stat(src)
	if err != nil {
		return false, err
	}
	if have, err := os.Lstat(dst); err == nil && have.Mode().IsRegular() &&
		have.Size() == want.Size() && have.ModTime().Unix() == want.ModTime().Unix() {
		return false, nil
	}
	in, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*.tmp")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err = io.Copy(tmp, in); err == nil {
		err = tmp.Chmod(0o644)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chtimes(tmp.Name(), want.ModTime(), want.ModTime())
	}
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	return err == nil, err
}
