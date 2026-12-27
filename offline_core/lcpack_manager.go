package offlinecore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultAssetsReleaseURL = "https://github.com/hot-YUser/legeclox-offline/releases/download/v6.0-assets"
	rangeWorkers            = 6
	minRangeSize            = 4 << 20               // 4 MiB
	maxLcpackSize     int64 = (22 * (1 << 30)) / 10 // 2.2 GiB safety cap

	speedWindowDuration = 8 * time.Second
	speedSampleInterval = 500 * time.Millisecond
	etaWarmupDuration   = 2 * time.Second
)

var errRangeNotSupported = errors.New("server ignored Range header and returned 200 OK")

// LcpackMeta describes one .lcpack artifact in lcpack_manifest.json.
type LcpackMeta struct {
	ID        string   `json:"id"`
	File      string   `json:"file"`
	Platform  string   `json:"platform"` // "common", "winr", "dgs"
	Tier      string   `json:"tier"`     // unpack subdir: "common", "winr", "dgs"
	Scope     string   `json:"scope,omitempty"`
	Lang      string   `json:"lang,omitempty"`
	Size      int64    `json:"size"`
	SHA256    string   `json:"sha256"`
	FileCount int      `json:"file_count"`
	Label     string   `json:"label,omitempty"`
	Files     []string `json:"files,omitempty"`
}

// LcpackManifest is the semantic pack index shared across Windows and Android.
type LcpackManifest struct {
	Version    int          `json:"version"`
	AssetTag   string       `json:"asset_tag"` // e.g. "v6.0-assets"
	ReleaseURL string       `json:"release_url,omitempty"`
	Packs      []LcpackMeta `json:"packs"`
}

// LcpackInstalledRecord persists verified installed pack state on disk.
type LcpackInstalledRecord struct {
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	FileCount   int    `json:"file_count"`
	InstalledAt int64  `json:"installed_at"`
}

// PackDownloadSnapshot is returned by /console/api/packs/status for unified progress bars.
type PackDownloadSnapshot struct {
	State                  string         `json:"state"` // idle | downloading | verifying | extracting | done | error | cancelled
	Platform               string         `json:"platform"`
	Ready                  bool           `json:"ready"`
	BaseReady              bool           `json:"base_ready"`
	LegacyAssets           bool           `json:"legacy_assets"`
	NeedsPrompt            bool           `json:"needs_prompt"`
	ReleaseBaseURL         string         `json:"release_base_url"`
	ActivePack             string         `json:"active_pack"`
	ActivePackLabel        string         `json:"active_pack_label"`
	ActivePackProgress     float64        `json:"active_pack_progress"`
	InstalledPacks         int            `json:"installed_packs"`
	TotalPacks             int            `json:"total_packs"`
	CompletedPacks         int            `json:"completed_packs"`
	QueuedPacks            int            `json:"queued_packs"`
	InstalledBytes         int64          `json:"installed_bytes"`
	OverallDownloadedBytes int64          `json:"overall_downloaded_bytes"`
	OverallTotalBytes      int64          `json:"overall_total_bytes"`
	RemainingBytes         int64          `json:"remaining_bytes"`
	DownloadedBytes        int64          `json:"downloaded_bytes"`
	TotalBytes             int64          `json:"total_bytes"`
	SpeedBps               int64          `json:"speed_bps"`
	ETASeconds             int64          `json:"eta_seconds"` // -1 means calculating / unavailable
	Error                  string         `json:"error,omitempty"`
	Packs                  []PackViewItem `json:"packs"`
}

type PackViewItem struct {
	ID        string `json:"id"`
	File      string `json:"file"`
	Platform  string `json:"platform"`
	Lang      string `json:"lang,omitempty"`
	Label     string `json:"label,omitempty"`
	Size      int64  `json:"size"`
	FileCount int    `json:"file_count"`
	Installed bool   `json:"installed"`
}

type speedSample struct {
	t     time.Duration
	bytes int64
}

// slidingSpeedMeter computes a smoothed bytes/sec rate across an active-download sliding window.
// Elapsed time is only advanced while state == "downloading", keeping the last smoothed speed
// stable during verifying/extracting phases and across pack boundaries.
type slidingSpeedMeter struct {
	window  time.Duration
	elapsed time.Duration
	samples []speedSample
	speed   int64
}

func newSlidingSpeedMeter(window time.Duration) *slidingSpeedMeter {
	if window <= 0 {
		window = speedWindowDuration
	}
	return &slidingSpeedMeter{window: window}
}

func (m *slidingSpeedMeter) Record(dt time.Duration, totalBytes int64) int64 {
	if dt < 0 {
		dt = 0
	}
	if len(m.samples) == 0 {
		m.samples = append(m.samples, speedSample{t: 0, bytes: totalBytes})
		return m.speed
	}
	m.elapsed += dt
	m.samples = append(m.samples, speedSample{t: m.elapsed, bytes: totalBytes})

	cutoff := m.elapsed - m.window
	if cutoff < 0 {
		cutoff = 0
	}
	keepIdx := 0
	for keepIdx+1 < len(m.samples) && m.samples[keepIdx+1].t <= cutoff {
		keepIdx++
	}
	if keepIdx > 0 {
		m.samples = append([]speedSample(nil), m.samples[keepIdx:]...)
	}

	first := m.samples[0]
	last := m.samples[len(m.samples)-1]
	span := last.t - first.t
	if span <= 0 {
		return m.speed
	}
	delta := last.bytes - first.bytes
	if delta < 0 {
		delta = 0
	}
	m.speed = int64(float64(delta) / span.Seconds())
	return m.speed
}

func computeETASeconds(state string, elapsed time.Duration, hasStart bool, speedBps, remainingBytes int64) int64 {
	if remainingBytes <= 0 {
		return 0
	}
	if state != "downloading" && state != "verifying" && state != "extracting" {
		return -1
	}
	if !hasStart || elapsed < etaWarmupDuration || speedBps <= 0 {
		return -1
	}
	return int64(math.Ceil(float64(remainingBytes) / float64(speedBps)))
}

type PackManager struct {
	mu                 sync.RWMutex
	gs                 *GameState
	manifest           LcpackManifest
	installed          map[string]LcpackInstalledRecord
	runID              uint64
	activeDone         chan struct{}
	state              string
	activePack         string
	activeLabel        string
	activeSize         int64
	activePackBytes    atomic.Int64
	activeExtractBytes atomic.Int64
	donePacks          int
	queuedPacks        int
	dlBytes            atomic.Int64 // session bytes including resumed .part offsets
	sessionNetBytes    atomic.Int64 // actual network bytes read in this session (for speed meter)
	totalBytes         int64
	speedBps           atomic.Int64
	dlStartTime        time.Time
	hasDLStart         bool
	lastErr            string
	cancelFn           context.CancelFunc
	nowFn              func() time.Time
}

func NewPackManager(gs *GameState) *PackManager {
	pm := &PackManager{
		gs:        gs,
		installed: map[string]LcpackInstalledRecord{},
		state:     "idle",
		nowFn:     time.Now,
	}
	pm.loadManifest()
	pm.loadInstalledState()
	return pm
}

func (pm *PackManager) nowTime() time.Time {
	if pm.nowFn != nil {
		return pm.nowFn()
	}
	return time.Now()
}

func (pm *PackManager) loadManifest() {
	if pm.gs.CoreFS == nil {
		return
	}
	b, err := pm.gs.CoreFS.ReadFile("asset_union", "lcpack_manifest.json")
	if err != nil {
		return
	}
	var m LcpackManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return
	}
	pm.SetManifest(m)
}

func (pm *PackManager) SetManifest(m LcpackManifest) {
	m.Packs = pm.gs.withHostPacks(m.Packs)
	pm.mu.Lock()
	pm.manifest = m
	pm.mu.Unlock()
}

func (pm *PackManager) stateFilePath() string {
	root := pm.gs.AssetsRoot
	if root == "" {
		root = pm.gs.SaveDir
	}
	return filepath.Join(root, "lcpack_state.json")
}

func (pm *PackManager) loadInstalledState() {
	b, err := os.ReadFile(pm.stateFilePath())
	if err != nil {
		return
	}
	var m map[string]LcpackInstalledRecord
	if err := json.Unmarshal(b, &m); err == nil && m != nil {
		pm.mu.Lock()
		pm.installed = m
		pm.mu.Unlock()
	}
}

func (pm *PackManager) saveInstalledStateLocked() {
	if pm.gs.AssetsRoot == "" {
		return
	}
	_ = os.MkdirAll(pm.gs.AssetsRoot, 0o755)
	b, err := json.MarshalIndent(pm.installed, "", "  ")
	if err != nil {
		return
	}
	_ = writeAtomic(pm.stateFilePath(), b)
}

func (pm *PackManager) effectiveReleaseBaseURLLocked(cfgURL string) string {
	if u := strings.TrimRight(strings.TrimSpace(cfgURL), "/"); u != "" {
		return u
	}
	if u := strings.TrimRight(strings.TrimSpace(pm.manifest.ReleaseURL), "/"); u != "" {
		return u
	}
	return defaultAssetsReleaseURL
}

func (pm *PackManager) effectiveReleaseBaseURL() string {
	pm.gs.mu.RLock()
	cfgURL := pm.gs.Cfg.AssetsBaseURL
	pm.gs.mu.RUnlock()

	pm.mu.RLock()
	res := pm.effectiveReleaseBaseURLLocked(cfgURL)
	pm.mu.RUnlock()
	return res
}

func (pm *PackManager) isPackInstalledLocked(p LcpackMeta, legacyReady bool) bool {
	if hp := pm.gs.hostPack(p.ID); hp != nil {
		return pm.isHostPackInstalledLocked(hp)
	}
	if rec, ok := pm.installed[p.ID]; ok {
		if strings.TrimSpace(p.SHA256) != "" && strings.EqualFold(rec.SHA256, p.SHA256) {
			if p.ID == "common-core" && !isNonEmptyDir(filepath.Join(pm.gs.AssetsRoot, "common")) {
				return false
			}
			if p.ID == pm.gs.Platform+"-ui-core" && !pm.gs.hasUnifiedBaseAssets() {
				return false
			}
			return true
		}
	}
	if legacyReady {
		if p.Platform == "common" || p.Platform == pm.gs.Platform {
			if p.Lang == "" {
				return true
			}
			if p.Lang == "zh-TW" && pm.gs.hasOverlayDir("zh-TW") {
				return true
			}
			if p.Lang == "en" && pm.gs.hasOverlayDir("en") {
				return true
			}
		}
	}
	return false
}

// IsAllPacksInstalled returns true iff the manifest is loaded with at least one pack
// applicable to the current platform and every applicable pack passed SHA-256 verified install.
func (pm *PackManager) IsAllPacksInstalled() bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	plat := pm.gs.Platform
	applicable := 0
	for _, p := range pm.manifest.Packs {
		if p.Platform != "common" && p.Platform != plat {
			continue
		}
		applicable++
		if !pm.isPackInstalledLocked(p, false) {
			return false
		}
	}
	return applicable > 0
}

// Status returns a snapshot of installed packs and live unified download progress.
func (pm *PackManager) Status() PackDownloadSnapshot {
	// Acquire GameState checks and config before pm.mu to keep global lock order gs.mu -> pm.mu.
	legacy := pm.gs.hasLegacyBaseAssets()
	ready := pm.gs.IsFullAssetsReady()
	pm.gs.mu.RLock()
	cfgURL := pm.gs.Cfg.AssetsBaseURL
	pm.gs.mu.RUnlock()

	pm.mu.RLock()
	defer pm.mu.RUnlock()

	plat := pm.gs.Platform
	items := make([]PackViewItem, 0, len(pm.manifest.Packs))
	var installedPacks int
	var installedBytes, overallTotal int64
	for _, p := range pm.manifest.Packs {
		if p.Platform != "common" && p.Platform != plat {
			continue
		}
		inst := pm.isPackInstalledLocked(p, legacy)
		if inst {
			installedPacks++
			installedBytes += p.Size
		}
		overallTotal += p.Size
		items = append(items, PackViewItem{
			ID:        p.ID,
			File:      p.File,
			Platform:  p.Platform,
			Lang:      p.Lang,
			Label:     p.Label,
			Size:      p.Size,
			FileCount: p.FileCount,
			Installed: inst,
		})
	}
	totalPacks := len(items)

	activeSize := pm.activeSize
	activePackDL := pm.activePackBytes.Load()
	activeExtract := pm.activeExtractBytes.Load()

	var overallDL int64
	var activeProg float64
	switch pm.state {
	case "downloading":
		if activeSize > 0 && activePackDL > activeSize {
			activePackDL = activeSize
		}
		if activePackDL < 0 {
			activePackDL = 0
		}
		overallDL = installedBytes + activePackDL
		if activeSize > 0 {
			activeProg = float64(activePackDL) / float64(activeSize)
		}
	case "verifying":
		overallDL = installedBytes + activeSize
		activeProg = 1.0
	case "extracting":
		overallDL = installedBytes + activeSize
		if activeSize > 0 {
			activeProg = float64(activeExtract) / float64(activeSize)
			if activeProg > 1.0 {
				activeProg = 1.0
			}
			if activeProg < 0 {
				activeProg = 0
			}
		} else {
			activeProg = 1.0
		}
	default:
		overallDL = installedBytes
		activeProg = 0
	}

	if overallTotal > 0 && overallDL > overallTotal {
		overallDL = overallTotal
	}
	if overallDL < 0 {
		overallDL = 0
	}
	remainingBytes := overallTotal - overallDL
	if remainingBytes < 0 {
		remainingBytes = 0
	}

	if legacy && ready {
		installedPacks = totalPacks
		installedBytes = overallTotal
		overallDL = overallTotal
		remainingBytes = 0
		activeProg = 0
	}

	speed := pm.speedBps.Load()
	var elapsed time.Duration
	if pm.hasDLStart {
		elapsed = pm.nowTime().Sub(pm.dlStartTime)
	}
	etaSec := computeETASeconds(pm.state, elapsed, pm.hasDLStart, speed, remainingBytes)

	needsPrompt := !ready && totalPacks > 0 && pm.state == "idle"
	return PackDownloadSnapshot{
		State:                  pm.state,
		Platform:               plat,
		Ready:                  ready,
		BaseReady:              ready,
		LegacyAssets:           legacy,
		NeedsPrompt:            needsPrompt,
		ReleaseBaseURL:         pm.effectiveReleaseBaseURLLocked(cfgURL),
		ActivePack:             pm.activePack,
		ActivePackLabel:        pm.activeLabel,
		ActivePackProgress:     activeProg,
		InstalledPacks:         installedPacks,
		TotalPacks:             totalPacks,
		CompletedPacks:         pm.donePacks,
		QueuedPacks:            pm.queuedPacks,
		InstalledBytes:         installedBytes,
		OverallDownloadedBytes: overallDL,
		OverallTotalBytes:      overallTotal,
		RemainingBytes:         remainingBytes,
		DownloadedBytes:        pm.dlBytes.Load(),
		TotalBytes:             pm.totalBytes,
		SpeedBps:               speed,
		ETASeconds:             etaSec,
		Error:                  pm.lastErr,
		Packs:                  items,
	}
}

// StartDownload starts an async download of all missing packs for the current platform
// (common + gs.Platform). Legacy scope and packIDs arguments are ignored so partial
// installs are no longer produced.
func (pm *PackManager) StartDownload(_ string, _ []string) error {
	legacy := pm.gs.hasLegacyBaseAssets()

	for {
		pm.mu.Lock()
		if pm.state == "downloading" || pm.state == "verifying" || pm.state == "extracting" {
			pm.mu.Unlock()
			return errors.New("download already in progress")
		}
		if prevDone := pm.activeDone; prevDone != nil {
			pm.mu.Unlock()
			<-prevDone
			continue
		}
		break
	}
	plat := pm.gs.Platform

	var queue []LcpackMeta
	var totalBytes int64
	for _, p := range pm.manifest.Packs {
		if p.Platform != "common" && p.Platform != plat {
			continue
		}
		if pm.isPackInstalledLocked(p, legacy) {
			continue
		}
		queue = append(queue, p)
		totalBytes += p.Size
	}

	if len(queue) == 0 {
		pm.runID++
		pm.state = "done"
		pm.lastErr = ""
		pm.activePack = ""
		pm.activeLabel = ""
		pm.activeSize = 0
		pm.activePackBytes.Store(0)
		pm.activeExtractBytes.Store(0)
		pm.donePacks = 0
		pm.queuedPacks = 0
		pm.totalBytes = 0
		pm.dlBytes.Store(0)
		pm.sessionNetBytes.Store(0)
		pm.speedBps.Store(0)
		pm.hasDLStart = false
		pm.cancelFn = nil
		pm.mu.Unlock()
		return nil
	}

	// Download smallest packs first for deterministic ordering and quick initial progress.
	sort.SliceStable(queue, func(i, j int) bool {
		if queue[i].Size != queue[j].Size {
			return queue[i].Size < queue[j].Size
		}
		return queue[i].ID < queue[j].ID
	})

	ctx, cancel := context.WithCancel(context.Background())
	pm.runID++
	myRunID := pm.runID
	doneCh := make(chan struct{})
	pm.activeDone = doneCh
	pm.state = "downloading"
	pm.activePack = queue[0].ID
	pm.activeLabel = queue[0].Label
	pm.activeSize = queue[0].Size
	pm.activePackBytes.Store(0)
	pm.activeExtractBytes.Store(0)
	pm.donePacks = 0
	pm.queuedPacks = len(queue)
	pm.totalBytes = totalBytes
	pm.dlBytes.Store(0)
	pm.sessionNetBytes.Store(0)
	pm.speedBps.Store(0)
	pm.dlStartTime = pm.nowTime()
	pm.hasDLStart = true
	pm.lastErr = ""
	pm.cancelFn = cancel
	pm.mu.Unlock()

	go pm.runDownloadQueue(ctx, myRunID, doneCh, queue)
	return nil
}

func (pm *PackManager) isRunActive(runID uint64) bool {
	pm.mu.RLock()
	active := pm.runID == runID
	pm.mu.RUnlock()
	return active
}

func (pm *PackManager) CancelDownload() {
	pm.mu.Lock()
	cancel := pm.cancelFn
	pm.cancelFn = nil
	if pm.state == "downloading" || pm.state == "verifying" || pm.state == "extracting" {
		pm.state = "cancelled"
	}
	pm.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (pm *PackManager) runDownloadQueue(ctx context.Context, runID uint64, doneCh chan struct{}, queue []LcpackMeta) {
	defer func() {
		pm.mu.Lock()
		if pm.activeDone == doneCh {
			pm.activeDone = nil
		}
		pm.mu.Unlock()
		close(doneCh)
	}()

	baseURL := pm.effectiveReleaseBaseURL()
	tmpDir := filepath.Join(pm.gs.AssetsRoot, ".lcpack_tmp")
	_ = os.MkdirAll(tmpDir, 0o755)

	// Background 8-second sliding-window speed meter (sampled every 500ms while downloading).
	meterStop := make(chan struct{})
	meterDone := make(chan struct{})
	go func() {
		defer close(meterDone)
		meter := newSlidingSpeedMeter(speedWindowDuration)
		meter.Record(0, pm.sessionNetBytes.Load())
		ticker := time.NewTicker(speedSampleInterval)
		defer ticker.Stop()
		prevTime := pm.nowTime()
		for {
			select {
			case <-meterStop:
				if pm.isRunActive(runID) {
					pm.speedBps.Store(0)
				}
				return
			case <-ticker.C:
				now := pm.nowTime()
				dt := now.Sub(prevTime)
				prevTime = now
				pm.mu.RLock()
				ok := pm.runID == runID && pm.state == "downloading"
				pm.mu.RUnlock()
				if ok {
					cur := pm.sessionNetBytes.Load()
					pm.speedBps.Store(meter.Record(dt, cur))
				}
			}
		}
	}()
	defer func() {
		close(meterStop)
		<-meterDone
	}()

	for _, p := range queue {
		if ctx.Err() != nil || !pm.isRunActive(runID) {
			pm.finishWith(runID, "cancelled", "")
			return
		}
		pm.mu.Lock()
		if pm.runID != runID {
			pm.mu.Unlock()
			return
		}
		already := pm.isPackInstalledLocked(p, false)
		if !already {
			pm.state = "downloading"
			pm.activePack = p.ID
			pm.activeLabel = p.Label
			pm.activeSize = p.Size
			pm.activePackBytes.Store(0)
			pm.activeExtractBytes.Store(0)
		} else {
			pm.donePacks++
		}
		pm.mu.Unlock()
		if already {
			continue
		}

		if err := pm.fetchAndInstallPack(ctx, runID, baseURL, tmpDir, p); err != nil {
			if ctx.Err() != nil || !pm.isRunActive(runID) {
				pm.finishWith(runID, "cancelled", "")
				return
			}
			pm.finishWith(runID, "error", err.Error())
			return
		}
	}

	if ctx.Err() != nil || !pm.isRunActive(runID) {
		pm.finishWith(runID, "cancelled", "")
		return
	}

	// Ensure local root manifest (winr / dgs) is seeded right after unpacking.
	pm.gs.SeedLocalRootManifest()
	pm.finishWith(runID, "done", "")
}

func (pm *PackManager) finishWith(runID uint64, st, errMsg string) {
	pm.mu.Lock()
	if pm.runID != runID {
		pm.mu.Unlock()
		return
	}
	pm.state = st
	pm.lastErr = errMsg
	if st != "error" {
		pm.activePack = ""
		pm.activeLabel = ""
	}
	pm.activeSize = 0
	pm.activePackBytes.Store(0)
	pm.activeExtractBytes.Store(0)
	pm.hasDLStart = false
	pm.cancelFn = nil
	pm.mu.Unlock()
	if st != "downloading" {
		pm.speedBps.Store(0)
	}
}

func (pm *PackManager) fetchAndInstallPack(ctx context.Context, runID uint64, baseURL, tmpDir string, p LcpackMeta) error {
	url := strings.TrimRight(baseURL, "/") + "/" + p.File
	hostPack := pm.gs.hostPack(p.ID)
	if hostPack != nil {
		url = hostPack.URL
	}
	if err := validateExternalURL(url); err != nil {
		return fmt.Errorf("invalid asset download URL: %w", err)
	}
	partPath := filepath.Join(tmpDir, p.File+".part")

	if err := pm.downloadFileHighSpeed(ctx, url, partPath, p.Size, true); err != nil {
		return err
	}

	pm.mu.Lock()
	if pm.runID != runID || ctx.Err() != nil {
		pm.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Canceled
	}
	pm.state = "verifying"
	pm.activePackBytes.Store(p.Size)
	pm.mu.Unlock()

	if err := VerifyFileSHA256(partPath, p.SHA256); err != nil {
		_ = os.Remove(partPath)
		return err
	}

	pm.mu.Lock()
	if pm.runID != runID || ctx.Err() != nil {
		pm.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Canceled
	}
	pm.state = "extracting"
	pm.activeExtractBytes.Store(0)
	pm.mu.Unlock()

	onProgress := func(n int64) {
		if pm.isRunActive(runID) {
			pm.activeExtractBytes.Add(n)
		}
	}
	var count int
	var err error
	if hostPack != nil {
		err = hostPack.Install(partPath, onProgress)
	} else {
		count, err = UnpackLcpack(partPath, pm.gs.AssetsRoot, pm.gs.Platform, onProgress)
	}
	if err != nil {
		return err
	}
	_ = os.Remove(partPath)

	// Atomically record installed state and clear active counters under one lock
	// so overall_downloaded_bytes never dips or double-counts.
	pm.mu.Lock()
	if pm.runID != runID || ctx.Err() != nil {
		pm.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Canceled
	}
	pm.installed[p.ID] = LcpackInstalledRecord{
		SHA256:      p.SHA256,
		Size:        p.Size,
		FileCount:   count,
		InstalledAt: pm.nowTime().Unix(),
	}
	pm.activePackBytes.Store(0)
	pm.activeExtractBytes.Store(0)
	pm.activeSize = 0
	pm.donePacks++
	pm.saveInstalledStateLocked()
	pm.mu.Unlock()
	return nil
}

func (pm *PackManager) downloadFileHighSpeed(ctx context.Context, url, dstPath string, expectedSize int64, trackGlobal bool) error {
	client := getDownloadHTTPClient()

	// Check if server supports Range and verify HEAD Content-Length matches manifest p.Size
	var headLen int64 = -1
	supportsRange := false
	if req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil); err == nil {
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				headLen = resp.ContentLength
				if strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes") {
					supportsRange = true
				}
			}
		}
	}

	if supportsRange && expectedSize >= minRangeSize && expectedSize <= maxLcpackSize && headLen == expectedSize {
		err := pm.downloadParallelRange(ctx, client, url, dstPath, expectedSize, trackGlobal)
		if errors.Is(err, errRangeNotSupported) {
			_ = os.Remove(dstPath)
			return pm.downloadSingleStream(ctx, client, url, dstPath, expectedSize, trackGlobal)
		}
		return err
	}
	return pm.downloadSingleStream(ctx, client, url, dstPath, expectedSize, trackGlobal)
}

func (pm *PackManager) downloadParallelRange(ctx context.Context, client *http.Client, url, dstPath string, totalSize int64, trackGlobal bool) error {
	if totalSize <= 0 || totalSize > maxLcpackSize {
		return fmt.Errorf("invalid parallel download size: %d", totalSize)
	}
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	succeeded := false
	defer func() {
		_ = f.Close()
		if !succeeded {
			_ = os.Remove(dstPath)
		}
	}()
	if err := f.Truncate(totalSize); err != nil {
		return err
	}

	workers := rangeWorkers
	chunkSize := (totalSize + int64(workers) - 1) / int64(workers)
	var wg sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex
	var added atomic.Int64
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	setErr := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
			cancel()
		}
		errMu.Unlock()
	}

	for i := 0; i < workers; i++ {
		start := int64(i) * chunkSize
		if start >= totalSize {
			break
		}
		end := start + chunkSize - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		wg.Add(1)
		go func(s, e int64) {
			defer wg.Done()
			buf := make([]byte, 128*1024)
			var lastErr error
			for attempt := 0; attempt < 3; attempt++ {
				if wctx.Err() != nil {
					return
				}
				cur := s
				req, rerr := http.NewRequestWithContext(wctx, http.MethodGet, url, nil)
				if rerr != nil {
					lastErr = rerr
					break
				}
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", cur, e))
				resp, derr := client.Do(req)
				if derr != nil {
					lastErr = derr
					time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
					continue
				}
				if resp.StatusCode == http.StatusOK {
					_ = resp.Body.Close()
					setErr(errRangeNotSupported)
					return
				}
				if resp.StatusCode != http.StatusPartialContent {
					_ = resp.Body.Close()
					lastErr = fmt.Errorf("HTTP %d on range %d-%d", resp.StatusCode, cur, e)
					time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
					continue
				}
				var readErr error
				for {
					n, nerr := resp.Body.Read(buf)
					if n > 0 {
						if cur+int64(n) > e+1 {
							n = int(e + 1 - cur)
						}
						if _, werr := f.WriteAt(buf[:n], cur); werr != nil {
							readErr = werr
							break
						}
						cur += int64(n)
						if trackGlobal {
							added.Add(int64(n))
							pm.dlBytes.Add(int64(n))
							pm.sessionNetBytes.Add(int64(n))
							pm.activePackBytes.Add(int64(n))
						}
						if cur > e {
							break
						}
					}
					if nerr != nil {
						if nerr != io.EOF {
							readErr = nerr
						}
						break
					}
				}
				_ = resp.Body.Close()
				if readErr == nil && cur > e {
					return
				}
				if readErr != nil {
					lastErr = readErr
				} else {
					lastErr = fmt.Errorf("short range read: got %d want %d", cur-s, e-s+1)
				}
				// Resume from cur on next retry
				s = cur
				time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
			}
			if lastErr != nil {
				setErr(lastErr)
			}
		}(start, end)
	}
	wg.Wait()
	if firstErr != nil {
		if trackGlobal && errors.Is(firstErr, errRangeNotSupported) {
			if prev := added.Load(); prev > 0 {
				pm.dlBytes.Add(-prev)
				pm.sessionNetBytes.Add(-prev)
			}
			pm.activePackBytes.Store(0)
		}
		return firstErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := f.Sync(); err != nil {
		return err
	}
	succeeded = true
	return nil
}

func (pm *PackManager) downloadSingleStream(ctx context.Context, client *http.Client, url, dstPath string, expectedSize int64, trackGlobal bool) error {
	streamLimit := maxLcpackSize
	if expectedSize > 0 && expectedSize+(1<<20) > streamLimit {
		streamLimit = expectedSize + (1 << 20)
	}

	var existing int64
	if st, err := os.Stat(dstPath); err == nil && st.Size() > 0 {
		if (expectedSize > 0 && st.Size() >= expectedSize) || st.Size() >= streamLimit {
			_ = os.Remove(dstPath)
		} else {
			existing = st.Size()
		}
	}

	var resp *http.Response
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		if existing > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", existing))
		}
		r, err := client.Do(req)
		if err != nil {
			return err
		}
		if r.StatusCode == http.StatusRequestedRangeNotSatisfiable && existing > 0 {
			_ = r.Body.Close()
			_ = os.Remove(dstPath)
			existing = 0
			continue
		}
		resp = r
		break
	}
	if resp == nil {
		return fmt.Errorf("failed downloading %s", url)
	}
	defer resp.Body.Close()

	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	writtenTotal := int64(0)
	if resp.StatusCode == http.StatusPartialContent && existing > 0 {
		flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
		writtenTotal = existing
		if trackGlobal {
			pm.dlBytes.Add(existing)
			pm.activePackBytes.Add(existing)
		}
	} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d downloading %s", resp.StatusCode, url)
	} else {
		existing = 0
	}

	f, err := os.OpenFile(dstPath, flags, 0o644)
	if err != nil {
		return err
	}
	limitExceeded := false
	defer func() {
		_ = f.Close()
		if limitExceeded {
			_ = os.Remove(dstPath)
		}
	}()

	remaining := streamLimit - writtenTotal
	if remaining < 0 {
		limitExceeded = true
		return fmt.Errorf("download exceeds max size limit (%d bytes)", streamLimit)
	}
	lr := io.LimitReader(resp.Body, remaining+1)
	buf := make([]byte, 128*1024)
	for {
		n, rerr := lr.Read(buf)
		if n > 0 {
			writtenTotal += int64(n)
			if writtenTotal > streamLimit {
				limitExceeded = true
				return fmt.Errorf("download exceeded max size limit (%d bytes)", streamLimit)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			if trackGlobal {
				pm.dlBytes.Add(int64(n))
				pm.sessionNetBytes.Add(int64(n))
				pm.activePackBytes.Add(int64(n))
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			return rerr
		}
	}
	return f.Sync()
}
