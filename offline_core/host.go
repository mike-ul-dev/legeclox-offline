package offlinecore

import "strings"

// HostOptions lets a desktop launcher run the Windows game through another runtime, such as Wine on macOS.
// Every field is optional; the zero value keeps the Windows and Android behaviour.
type HostOptions struct {
	// LaunchHostFn starts the game instead of LaunchGameFn and the built-in process launcher.
	// Call ticketEnv only once the runtime is ready: it issues the launch ticket, which expires after 45 seconds,
	// and returns the environment entries that carry it to the game.
	LaunchHostFn func(exe string, gameArgs []string, ticketEnv func() []string) (pid int, waitFn func(), killFn func() error, err error)
	// HookPathFn converts a host path to the form the game process understands.
	HookPathFn func(path string) string
	// KeepHostPID ignores the PID the game reports with its launch ticket, which has no meaning on the host.
	KeepHostPID bool
	// HostPacks are downloaded together with the asset packs and must be installed before the game can start.
	HostPacks []HostPack
}

// HostPack is a download the launcher needs besides the asset packs, for example the Wine runtime.
type HostPack struct {
	Meta LcpackMeta // Platform is filled in; Size and SHA256 are verified after the download
	URL  string
	// Install unpacks the verified archive, which is deleted afterwards, and reports its progress in bytes.
	Install func(archive string, progress func(n int64)) error
	// Installed reports whether the unpacked files are still in place. It is called often and must be fast.
	Installed func() bool
}

func (h HostOptions) hookPath(p string) string {
	if p == "" || h.HookPathFn == nil {
		return p
	}
	return h.HookPathFn(p)
}

func (gs *GameState) launchOnHost(exe string) (int, func(), func() error, error) {
	gs.mu.RLock()
	port := gs.Port
	gs.mu.RUnlock()
	return gs.host.LaunchHostFn(exe, gameLaunchArgs, func() []string {
		return buildChildEnvWithLaunchTicket(nil, gs.IssueLaunchTicket(), port)
	})
}

func (gs *GameState) hostPack(id string) *HostPack {
	for i := range gs.host.HostPacks {
		if gs.host.HostPacks[i].Meta.ID == id {
			return &gs.host.HostPacks[i]
		}
	}
	return nil
}

func (gs *GameState) withHostPacks(packs []LcpackMeta) []LcpackMeta {
	if len(gs.host.HostPacks) == 0 {
		return packs
	}
	out := append([]LcpackMeta(nil), packs...)
	for _, hp := range gs.host.HostPacks {
		hp.Meta.Platform = gs.Platform
		out = append(out, hp.Meta)
	}
	return out
}

func (pm *PackManager) isHostPackInstalledLocked(hp *HostPack) bool {
	rec, ok := pm.installed[hp.Meta.ID]
	return ok && strings.EqualFold(rec.SHA256, hp.Meta.SHA256) && (hp.Installed == nil || hp.Installed())
}

func (pm *PackManager) hostPacksInstalled() bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for i := range pm.gs.host.HostPacks {
		if !pm.isHostPackInstalledLocked(&pm.gs.host.HostPacks[i]) {
			return false
		}
	}
	return true
}
