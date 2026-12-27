//go:build !(darwin && cgo)

package main

import (
	"log"

	offlinecore "legeclox_offline/offline_core"
)

// The launcher runs next to the game on Windows, so nothing has to be installed or converted.

func resolveHostDirs(exePath string) (gameRoot, offlineDir string) {
	return resolveLayoutDirs(exePath)
}

func installHostFiles(exePath, gameRoot string) error { return nil }

func reportStartupError(err error) { log.Printf("[win_launcher] startup failed: %v", err) }

func configureHost(opts *offlinecore.Options, gameRoot string) {}
