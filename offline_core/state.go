package offlinecore

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	// ReleaseVersion is the public release version shared by offline_core and launchers.
	ReleaseVersion = "6.0.5"
	// DefaultCommunityTransURL points to the public rolling community zh-TW translation pack release.
	DefaultCommunityTransURL = "https://github.com/hot-YUser/legeclox-translations/releases/download/community-latest/community_zh_tw.lctrans.gz"
	// DefaultCommunityTransURLEn points to the public rolling community en translation pack release.
	DefaultCommunityTransURLEn = "https://github.com/hot-YUser/legeclox-translations/releases/download/community-latest/community_en.lctrans.gz"
)

// DefaultCommunityTransURLForLang returns the built-in community translation pack URL for lang ("zh-TW" or "en"), or "" otherwise.
func DefaultCommunityTransURLForLang(lang string) string {
	switch normalizeLang(lang) {
	case "zh-TW":
		return DefaultCommunityTransURL
	case "en":
		return DefaultCommunityTransURLEn
	default:
		return ""
	}
}

func isDefaultCommunityTransURL(u string) bool {
	t := strings.TrimSpace(u)
	return t == DefaultCommunityTransURL || t == DefaultCommunityTransURLEn
}

type Config struct {
	Language            string   `json:"language"`                        // "ja", "zh-TW", "en"
	ConsoleLang         string   `json:"console_lang"`                    // "auto", "zh-TW", "ja", "en", "zh-CN"
	SaveMode            string   `json:"save_mode"`                       // "full_max", "part1_clear", "fresh"
	HideRedDots              bool     `json:"hide_red_dots"`                         // always true in offline console
	ShowAllGachas            bool     `json:"show_all_gachas"`                       // always true in offline console
	UnlimitedStamina         bool     `json:"unlimited_stamina"`                     // always true in offline console
	SkipOpeningMovie         bool     `json:"skip_opening_movie"`                    // optional: skip cold-start OP video
	AssetsBaseURL            string   `json:"assets_base_url,omitempty"`             // override GitHub Release v6.0-assets base URL
	SocialServerURL          string   `json:"social_server_url,omitempty"`           // optional future private server for Friend/Guild/Chat/Ranking
	RemoteServerURL          string   `json:"remote_server_url,omitempty"`           // optional future full private server URL
	GachaFilterCategory      string   `json:"gacha_filter_category,omitempty"`       // "", "free", "npick", "select", "pick", "step", "ticket", "sp", "other"
	GachaFilterVersion       string   `json:"gacha_filter_version,omitempty"`        // "", "1.x".."4.x", or exact version e.g. "1.2.0", "4.3.0"
	GachaFilterQuery         string   `json:"gacha_filter_query,omitempty"`          // keyword (pool name / trilingual char name / version / date / ID; space=AND)
	GachaSort                string   `json:"gacha_sort,omitempty"`                  // "", "default", "newest", "oldest", "pinned"
	GachaPinnedIDs           []string `json:"gacha_pinned_ids,omitempty"`            // ordered pinned gacha_group_id list
	GachaJumpTargetID        string   `json:"gacha_jump_target_id,omitempty"`        // one-shot jump target set by console, consumed on entering Gacha page
	TranslationMode          string   `json:"translation_mode,omitempty"`            // "", "official", "community", "ai"
	CommunityTransURL        string   `json:"community_trans_url"`                   // remote URL for community_<lang>.lctrans.gz (empty when cleared or ja)
	CommunityTransURLCleared bool     `json:"community_trans_url_cleared,omitempty"` // true when user explicitly cleared community_trans_url
}

func DefaultConfig(sysLang, sysConsoleLang string) Config {
	gl := normalizeLang(sysLang)
	if gl == "" {
		gl = "ja"
	}
	cl := "auto"
	if norm := normalizeConsoleLang(sysConsoleLang); norm != "" && sysConsoleLang != "" {
		cl = "auto"
	}
	commURL := DefaultCommunityTransURLForLang(gl)
	return Config{
		Language:            gl,
		ConsoleLang:         cl,
		SaveMode:            "full_max",
		HideRedDots:         true,
		ShowAllGachas:       true,
		UnlimitedStamina:  true,
		SkipOpeningMovie:  false,
		TranslationMode:   "ai",
		CommunityTransURL: commURL,
	}
}

func normalizeConsoleLang(lang string) string {
	s := strings.ToLower(strings.TrimSpace(lang))
	switch {
	case s == "" || s == "auto":
		return ""
	case strings.HasPrefix(s, "zh-cn") || strings.HasPrefix(s, "zh_cn") || strings.HasPrefix(s, "zh-hans") || s == "cn":
		return "zh-CN"
	case strings.HasPrefix(s, "zh") || s == "tw":
		return "zh-TW"
	case strings.HasPrefix(s, "ja") || s == "jp":
		return "ja"
	case strings.HasPrefix(s, "en"):
		return "en"
	default:
		return ""
	}
}

func normalizeLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "zh-tw", "zh_tw", "tw":
		return "zh-TW"
	case "en":
		return "en"
	case "ja", "jp":
		return "ja"
	default:
		return ""
	}
}

type MasterLangMeta struct {
	GUID    string `json:"guid"`
	ZipFile string `json:"zip_file"`
	Size    int64  `json:"size"`
	MD5     string `json:"md5"`
	Entries int    `json:"entries"`
}

type MasterMeta struct {
	Version   string                    `json:"version"`
	Languages map[string]MasterLangMeta `json:"languages"`
}

type OverlayManifest struct {
	Manifests map[string]struct {
		File    string `json:"file"`
		Size    int64  `json:"size"`
		MD5     string `json:"md5"`
		Swapped int    `json:"swapped"`
		Entries int    `json:"entries"`
	} `json:"manifests"`
	Dgs  map[string][]string          `json:"dgs"`
	Winr map[string]map[string]string `json:"winr"`
}

type RequestLogEntry struct {
	Time   string `json:"time"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Status int    `json:"status"`
}

type Options struct {
	Platform          string // "winr" (Windows) or "dgs" (Android)
	Port              int
	CoreDataSource    string // directory (with generated/ or core_data.zip) OR path to base.apk / core_data.zip
	DataDir           string // optional dev directory containing generated/core_lang or generated/*_overlay
	AssetsRoot        string // unified writable assets root containing common/, winr/ or dgs/, lcpack_state.json
	ArchiveDir        string // optional read-only external archive directory (e.g. via LEGECLO_ARCHIVE_DIR)
	SaveDir           string // writable save/config directory
	LocalResDir       string // game-local writable resource dir for seeding root manifest ("winr" / "dgs")
	ClientResourceDir string // game-local resource cache dir for PurgeStaleCachedOverlayFiles (defaults to LocalResDir)
	GameExe           string // Windows legeclox_cl.exe path (empty on Android)
	SysGameLang       string // optional system default game language
	SysConsoleLang    string // optional system default console language
	WebView2Ready     *bool  // optional Windows WebView2 Runtime availability (Android always true)
	EmbeddedWebView   bool   // true when hosted inside native desktop WebView2 window
	ExeDir            string // game root directory (Windows)
	OfflineDir        string // optional directory for runtime hook config legeclo_offline.ini (defaults to GameExe/ExeDir)
	OnOpenDir         func(dir string) error
	OnShutdown        func()
	OnGameStarted     func(pid int)
	OnGameExited      func()
	OnFocus           func()
	OnFocusGame       func() bool
	LaunchGameFn      func(exe string) (pid int, waitFn func(), killFn func() error, err error)
	HostOptions
	csrfToken string
}

type GameState struct {
	mu                sync.RWMutex
	Platform          string // "winr" or "dgs"
	CoreFS            *CoreDataFS
	BaseDir           string // display/legacy directory root (or zip path)
	DataDir           string // optional dev directory containing core_lang / overlays
	AssetsRoot        string // unified .lcpack extract directory
	ArchiveDir        string // legacy read-only archive/shared root
	SaveDir           string // writable save/config directory
	LocalResDir       string // writable local resource dir for root manifest
	ClientResourceDir string // writable local resource dir for stale overlay cache purge
	GameExe           string // path to legeclox_cl.exe (Windows only)
	ExeDir            string // game root directory (Windows only)
	OfflineDir        string // optional directory for runtime hook config legeclo_offline.ini (Windows only)
	Port              int
	SysConsoleLang    string // OS/device default console locale ("zh-TW", "ja", "en", "zh-CN")
	WebView2Ready     bool
	embeddedWebView   bool
	OnOpenDir         func(dir string) error
	OnShutdown        func()
	OnGameStarted     func(pid int)
	OnGameExited      func()
	OnFocus           func()
	OnFocusGame       func() bool
	LaunchGameFn      func(exe string) (pid int, waitFn func(), killFn func() error, err error)
	host              HostOptions
	csrfToken         string

	launchTickets   map[string]time.Time
	launchTicketTTL time.Duration
	nowFn           func() time.Time

	launchMu         sync.Mutex
	gameProcMu       sync.Mutex
	gameRunning      bool
	gamePID          int
	gameKillFn       func() error
	gameDoneCh       chan struct{}
	gameSuppressExit *atomic.Bool
	needsGameRestart bool

	GachaGen      uint64 // monotonically bumped on gacha filter/pin/jump/lang/active-slot changes
	cfgWriteMu    sync.Mutex
	cfgSaveSeq    uint64
	cfgWrittenSeq uint64

	Cfg                 Config
	MasterMeta     MasterMeta
	Overlay        OverlayManifest
	DgsOverlay     map[string]map[string]bool
	UserData       map[string]any // root object matching {"result": { ... }}
	GachaHist      []any
	Catalog        map[string]any
	StatusTables   *StatusTables  // exact JP 5.1.0 progression & status tables
	Era            *EraCatalog    // auto-derived Guild Ex 1-57 schedules, char/equip/amulet versions, 125 events
	GachaIdx         *GachaIndex       // auto-derived 976-pool trilingual + exact-version gacha finder index
	gachaOverlayMu   sync.RWMutex
	gachaOverlayView *gachaOverlayView
	EditorCat      *EditorCatalog // auto-derived trilingual Save Progress Editor catalog
	fullMaxTpl     map[string]any // lazy-cached authoritative full_max_user_data.json result map
	Slots          *SlotsIndex    // multi-slot save manager index
	GachaRatios map[string]any // bundled 92 live-captured official gacha providing ratios
	ActiveBtl           map[string]string // battleId -> questId
	LastBattleWinQID    string            // questId just cleared by battle/win so trailing quest/end does not double-count
	LastClearedQuest    map[string]any    // populated by battle/win for immediate user/update_user_data sync
	PendingAchievements []any
	PendingTrials       []any
	PendingUnlocks      []int
	LogBuf              []RequestLogEntry
	MasterCache         map[string][]byte // cacheKey -> raw master_load_{lang}.json bytes
	Packs               *PackManager
	I18n                *TranslationOverlayManager
	MinMutationRTT      time.Duration // selective minimum RTT for client state-transition mutations (0 during go test)
	TutorialGachaRTT    time.Duration // minimum RTT for Other_Tutorial1 gacha roll (0 during go test)
}

func NewGameState(opts Options) (*GameState, error) {
	if opts.SaveDir == "" {
		return nil, fmt.Errorf("SaveDir is required")
	}
	if err := os.MkdirAll(opts.SaveDir, 0o755); err != nil {
		return nil, err
	}
	plat := strings.ToLower(opts.Platform)
	if plat != "dgs" {
		plat = "winr"
	}
	coreFS, err := OpenCoreData(opts.CoreDataSource)
	if err != nil {
		return nil, fmt.Errorf("open core data %q: %w", opts.CoreDataSource, err)
	}
	assetsRoot := opts.AssetsRoot
	if assetsRoot == "" {
		assetsRoot = opts.ArchiveDir
	}
	localResDir := opts.LocalResDir
	if localResDir == "" {
		localResDir = opts.ClientResourceDir
	}
	if localResDir == "" && opts.GameExe != "" {
		localResDir = filepath.Join(filepath.Dir(opts.GameExe), "legeclox_cl_Data", "resource")
	}
	clientResDir := opts.ClientResourceDir
	if clientResDir == "" {
		clientResDir = localResDir
	}
	dataDir := opts.DataDir
	if dataDir == "" {
		dataDir = coreFS.DirRoot()
	}
	wv2Ready := true
	if plat == "winr" && opts.WebView2Ready != nil {
		wv2Ready = *opts.WebView2Ready
	}
	if opts.EmbeddedWebView {
		wv2Ready = true
	}
	exeDir := opts.ExeDir
	if exeDir == "" && opts.GameExe != "" {
		exeDir = filepath.Dir(opts.GameExe)
	}

	sysCL := normalizeConsoleLang(opts.SysConsoleLang)
	if sysCL == "" {
		sysCL = "zh-TW"
	}
	minMutRTT := 240 * time.Millisecond
	tutGachaRTT := 400 * time.Millisecond
	if testing.Testing() {
		minMutRTT = 0
		tutGachaRTT = 0
	}
	csrfTok, err := generateCSRFToken()
	if err != nil {
		_ = coreFS.Close()
		return nil, err
	}
	gs := &GameState{
		Platform:          plat,
		CoreFS:            coreFS,
		BaseDir:           coreFS.SourceDesc(),
		DataDir:           dataDir,
		AssetsRoot:        assetsRoot,
		ArchiveDir:        opts.ArchiveDir,
		SaveDir:           opts.SaveDir,
		LocalResDir:       localResDir,
		ClientResourceDir: clientResDir,
		GameExe:           opts.GameExe,
		ExeDir:            exeDir,
		OfflineDir:        strings.TrimSpace(opts.OfflineDir),
		Port:              opts.Port,
		SysConsoleLang:    sysCL,
		WebView2Ready:     wv2Ready,
		embeddedWebView:   opts.EmbeddedWebView,
		OnOpenDir:         opts.OnOpenDir,
		OnShutdown:        opts.OnShutdown,
		OnGameStarted:     opts.OnGameStarted,
		OnGameExited:      opts.OnGameExited,
		OnFocus:           opts.OnFocus,
		OnFocusGame:       opts.OnFocusGame,
		LaunchGameFn:      opts.LaunchGameFn,
		host:              opts.HostOptions,
		csrfToken:         csrfTok,
		launchTickets:     map[string]time.Time{},
		launchTicketTTL:   45 * time.Second,
		nowFn:             time.Now,
		Cfg:               DefaultConfig(opts.SysGameLang, opts.SysConsoleLang),
		DgsOverlay:        map[string]map[string]bool{},
		GachaHist:         []any{},
		ActiveBtl:         map[string]string{},
		LogBuf:            make([]RequestLogEntry, 0, 200),
		MasterCache:       map[string][]byte{},
		GachaGen:          1,
		MinMutationRTT:    minMutRTT,
		TutorialGachaRTT:  tutGachaRTT,
	}

	// Load master_meta.json
	if b, err := coreFS.ReadFile("master", "master_meta.json"); err == nil {
		_ = json.Unmarshal(b, &gs.MasterMeta)
	}

	// Load overlay_manifest.json
	if b, err := coreFS.ReadFile("asset_union", "overlay_manifest.json"); err == nil {
		_ = json.Unmarshal(b, &gs.Overlay)
		for lang, paths := range gs.Overlay.Dgs {
			m := make(map[string]bool, len(paths))
			for _, p := range paths {
				m[p] = true
			}
			gs.DgsOverlay[lang] = m
		}
	}

	// Load game_catalog.json, era_catalog.json & gacha_ratios_bundle.json
	if b, err := coreFS.ReadFile("seed", "game_catalog.json"); err == nil {
		_ = json.Unmarshal(b, &gs.Catalog)
		gs.StatusTables = parseStatusTablesFromCatalog(gs.Catalog)
	}
	if b, err := coreFS.ReadFile("seed", "era_catalog.json"); err == nil {
		var era EraCatalog
		if json.Unmarshal(b, &era) == nil {
			gs.Era = &era
		}
	}
	if b, err := coreFS.ReadFile("seed", "gacha_index.json"); err == nil {
		var gi GachaIndex
		if json.Unmarshal(b, &gi) == nil {
			gi.buildLookup()
			gs.GachaIdx = &gi
		}
	}
	if b, err := coreFS.ReadFile("seed", "editor_catalog.json"); err == nil {
		var ec EditorCatalog
		if json.Unmarshal(b, &ec) == nil {
			ec.buildLookup()
			gs.EditorCat = &ec
		}
	}
	if b, err := coreFS.ReadFile("seed", "gacha_ratios_bundle.json"); err == nil {
		_ = json.Unmarshal(b, &gs.GachaRatios)
	}

	// Load config.json if exists
	cfgPath := filepath.Join(opts.SaveDir, "config.json")
	if b, err := os.ReadFile(cfgPath); err == nil {
		_ = json.Unmarshal(b, &gs.Cfg)
		gs.Cfg.Language = gs.langKey(gs.Cfg.Language)
		gs.Cfg.CommunityTransURL = strings.TrimSpace(gs.Cfg.CommunityTransURL)
		if defURL := DefaultCommunityTransURLForLang(gs.Cfg.Language); defURL != "" && !gs.Cfg.CommunityTransURLCleared {
			if gs.Cfg.CommunityTransURL == "" || isDefaultCommunityTransURL(gs.Cfg.CommunityTransURL) {
				gs.Cfg.CommunityTransURL = defURL
			}
		}
		if gs.Cfg.SaveMode != "fresh" && gs.Cfg.SaveMode != "part1_clear" {
			gs.Cfg.SaveMode = "full_max"
		}
		if gs.Cfg.ConsoleLang == "" {
			gs.Cfg.ConsoleLang = "auto"
		}
		gs.Cfg.HideRedDots = true
		gs.Cfg.ShowAllGachas = true
		gs.Cfg.UnlimitedStamina = true
		gs.Cfg.TranslationMode = normalizeTranslationMode(gs.Cfg.TranslationMode)
		if gs.Cfg.TranslationMode == "" {
			gs.Cfg.TranslationMode = "ai"
		}
	} else {
		_ = gs.saveConfigLocked()
	}

	// Initialize multi-slot save system
	if err := gs.initSlotsLocked(); err != nil {
		_ = coreFS.Close()
		return nil, err
	}

	gs.Packs = NewPackManager(gs)
	gs.I18n = NewTranslationOverlayManager(gs)
	gs.writeHookIniLocked()
	gs.SeedLocalRootManifest()
	gs.PurgeStaleCachedOverlayFiles("")
	return gs, nil
}

func (gs *GameState) Close() error {
	if gs.Packs != nil {
		gs.Packs.CancelDownload()
	}
	if gs.CoreFS != nil {
		return gs.CoreFS.Close()
	}
	return nil
}

// NewHandler returns the unified HTTP router serving Game API, Assets, Master, and Console API/UI.
func (gs *GameState) NewHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/" || p == "/ui" || p == "/ui/":
			gs.handleConsoleUI(w, r)
		case strings.HasPrefix(p, "/console/api/"):
			gs.handleConsoleAPI(w, r)
		case strings.HasPrefix(p, "/offline/i18n/"):
			gs.handleOfflineI18nAPI(w, r)
		case strings.HasPrefix(p, "/offline/"):
			gs.handleOfflineInGameAPI(w, r)
		case strings.HasPrefix(p, "/v1/") || strings.Contains(p, "/v1/"):
			gs.handleV1(w, r)
		case strings.HasPrefix(p, "/assets/"):
			gs.serveAssets(w, r)
		case strings.HasPrefix(p, "/master/") || isRootMasterZipPath(p):
			gs.serveMasterZip(w, r)
		case strings.HasPrefix(p, "/misc/"):
			gs.serveMisc(w, r)
		case strings.HasPrefix(p, "/notification/"):
			gs.serveNotification(w, r)
		case strings.HasPrefix(p, "/graphql"):
			gs.handleGraphQL(w, r)
		default:
			gs.addLog(r.Method, p, 404)
			http.NotFound(w, r)
		}
	})
	return mux
}

const wsAcceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// isRootMasterZipPath matches single-segment root Master ZIP requests such as
// "/9f0ff3da-7043-4e68-bf14-ba3b48bb0f4a.zip" issued by the game client,
// while still rejecting arbitrary nested ".zip" paths.
func isRootMasterZipPath(p string) bool {
	return len(p) > 5 && strings.HasPrefix(p, "/") && strings.HasSuffix(p, ".zip") && !strings.Contains(p[1:], "/")
}

// handleGraphQL serves standard JSON for HTTP requests and performs a zero-dependency
// RFC 6455 WebSocket 101 handshake for /graphql and /graphql/ so HybridWebSocket stays clean.
func (gs *GameState) handleGraphQL(w http.ResponseWriter, r *http.Request) {
	wsKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") && wsKey != "" {
		hj, ok := w.(http.Hijacker)
		if !ok {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "hijack unsupported"})
			return
		}
		sum := sha1.Sum([]byte(wsKey + wsAcceptGUID))
		accept := base64.StdEncoding.EncodeToString(sum[:])

		subproto := ""
		if rawProto := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Protocol")); rawProto != "" {
			if first := strings.TrimSpace(strings.Split(rawProto, ",")[0]); first != "" {
				subproto = first
			}
		}

		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		var hdr strings.Builder
		hdr.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
		hdr.WriteString("Upgrade: websocket\r\n")
		hdr.WriteString("Connection: Upgrade\r\n")
		hdr.WriteString("Sec-WebSocket-Accept: " + accept + "\r\n")
		if subproto != "" {
			hdr.WriteString("Sec-WebSocket-Protocol: " + subproto + "\r\n")
		}
		hdr.WriteString("\r\n")
		if _, err := rw.WriteString(hdr.String()); err != nil {
			_ = conn.Close()
			return
		}
		if err := rw.Flush(); err != nil {
			_ = conn.Close()
			return
		}
		gs.addLog(r.Method, r.URL.Path+" [ws]", http.StatusSwitchingProtocols)
		go serveGraphQLWebSocket(conn, rw.Reader)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{}})
}

func writeWSControlFrame(conn net.Conn, opcode byte, payload []byte) error {
	if len(payload) > 125 {
		payload = payload[:125]
	}
	frame := make([]byte, 2+len(payload))
	frame[0] = 0x80 | (opcode & 0x0F)
	frame[1] = byte(len(payload))
	copy(frame[2:], payload)
	_, err := conn.Write(frame)
	return err
}

func serveGraphQLWebSocket(conn net.Conn, br *bufio.Reader) {
	defer conn.Close()
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return
		}
		opcode := hdr[0] & 0x0F
		masked := (hdr[1] & 0x80) != 0
		plen := uint64(hdr[1] & 0x7F)
		switch plen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(br, ext[:]); err != nil {
				return
			}
			plen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(br, ext[:]); err != nil {
				return
			}
			plen = binary.BigEndian.Uint64(ext[:])
		}
		if plen > 1<<20 {
			return
		}
		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(br, maskKey[:]); err != nil {
				return
			}
		}
		var payload []byte
		if plen > 0 {
			payload = make([]byte, plen)
			if _, err := io.ReadFull(br, payload); err != nil {
				return
			}
			if masked {
				for i := range payload {
					payload[i] ^= maskKey[i%4]
				}
			}
		}
		switch opcode {
		case 0x9: // Ping -> Pong
			if err := writeWSControlFrame(conn, 0xA, payload); err != nil {
				return
			}
		case 0x8: // Close -> echo Close and exit
			var closePayload []byte
			if len(payload) >= 2 {
				closePayload = payload[:2]
			}
			_ = writeWSControlFrame(conn, 0x8, closePayload)
			return
		default:
			// Silently ignore Text/Binary/Continuation/Pong frames
		}
	}
}

func (gs *GameState) langKey(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "zh-tw", "zh_tw", "tw":
		return "zh-TW"
	case "en":
		return "en"
	default:
		return "ja"
	}
}

func (gs *GameState) langFileSuffix(lang string) string {
	switch gs.langKey(lang) {
	case "zh-TW":
		return "zh_tw"
	case "en":
		return "en"
	default:
		return "ja"
	}
}

func (gs *GameState) resolvedConsoleLangLocked(acceptLang string) string {
	if cl := normalizeConsoleLang(gs.Cfg.ConsoleLang); cl != "" {
		return cl
	}
	if acceptLang != "" {
		for _, tok := range strings.Split(acceptLang, ",") {
			tag := strings.TrimSpace(strings.Split(tok, ";")[0])
			if cl := normalizeConsoleLang(tag); cl != "" {
				return cl
			}
		}
	}
	if gs.SysConsoleLang != "" {
		return gs.SysConsoleLang
	}
	return "zh-TW"
}

func (gs *GameState) loadFullMaxTemplateLocked() (map[string]any, error) {
	if gs.fullMaxTpl != nil {
		return gs.fullMaxTpl, nil
	}
	b, err := gs.CoreFS.ReadFile("seed", "full_max_user_data.json")
	if err != nil {
		return nil, fmt.Errorf("read full_max_user_data.json: %w", err)
	}
	var root map[string]any
	if err := json.Unmarshal(b, &root); err != nil {
		return nil, fmt.Errorf("parse full_max_user_data.json: %w", err)
	}
	res, _ := root["result"].(map[string]any)
	if res == nil {
		res = root
	}
	gs.fullMaxTpl = res
	return res, nil
}

func (gs *GameState) loadSeedLocked(mode string) error {
	seedFile := "full_max_user_data.json"
	if mode == "fresh" || mode == "part1_clear" {
		seedFile = "fresh_start_user_data.json"
	}
	b, err := gs.CoreFS.ReadFile("seed", seedFile)
	if err != nil {
		return fmt.Errorf("read seed %s: %w", seedFile, err)
	}
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		return fmt.Errorf("parse seed %s: %w", seedFile, err)
	}
	gs.UserData = obj
	if mode == "part1_clear" {
		if err := gs.applyPart1ClearPresetLocked(); err != nil {
			return err
		}
	}
	res := gs.resultMapLocked()
	res["offline_needs_player_name"] = true
	gs.enforceInfiniteCapsLocked()
	return gs.saveUserDataLocked()
}

func (gs *GameState) bumpGachaGenLocked() {
	gs.GachaGen++
}

func (gs *GameState) snapshotConfigForSaveLocked() (Config, uint64) {
	gs.cfgSaveSeq++
	snap := gs.Cfg
	if snap.GachaPinnedIDs != nil {
		snap.GachaPinnedIDs = append([]string(nil), snap.GachaPinnedIDs...)
	}
	return snap, gs.cfgSaveSeq
}

func (gs *GameState) writeConfigSnapshot(cfg Config, seq uint64) error {
	gs.cfgWriteMu.Lock()
	defer gs.cfgWriteMu.Unlock()
	if seq < gs.cfgWrittenSeq {
		return nil
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(gs.SaveDir, "config.json"), b); err != nil {
		return err
	}
	gs.cfgWrittenSeq = seq
	return nil
}

func (gs *GameState) saveConfigLocked() error {
	snap, seq := gs.snapshotConfigForSaveLocked()
	return gs.writeConfigSnapshot(snap, seq)
}

func (gs *GameState) saveUserDataLocked() error {
	b, err := json.Marshal(gs.UserData)
	if err != nil {
		return err
	}
	target := gs.activeSlotSavePathLocked()
	_ = os.MkdirAll(filepath.Dir(target), 0o755)
	if err := writeAtomic(target, b); err != nil {
		return err
	}
	if gs.Slots != nil {
		gs.refreshActiveSlotSummaryLocked()
		_ = gs.saveSlotsIndexLocked()
	}
	return nil
}

func (gs *GameState) saveGachaHistLocked() error {
	b, err := json.Marshal(gs.GachaHist)
	if err != nil {
		return err
	}
	target := gs.activeSlotGachaPathLocked()
	_ = os.MkdirAll(filepath.Dir(target), 0o755)
	return writeAtomic(target, b)
}

func isNonEmptyDir(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	if err != nil || !st.IsDir() {
		return false
	}
	entries, err := os.ReadDir(p)
	return err == nil && len(entries) > 0
}

func hasCoreOrOverlayDataDir(dir string) bool {
	if dir == "" {
		return false
	}
	for _, sub := range []string{
		filepath.Join(dir, "generated", "core_lang"),
		filepath.Join(dir, "core_lang"),
		filepath.Join(dir, "generated", "winr_overlay"),
		filepath.Join(dir, "generated", "dgs_overlay"),
	} {
		if isNonEmptyDir(sub) {
			return true
		}
	}
	return false
}

// validDataDir returns a directory that actually contains localized core_lang or overlays,
// strictly decoupled from portable CoreDataSource (core_data.zip).
func (gs *GameState) validDataDir() string {
	cands := []string{gs.DataDir}
	if gs.CoreFS != nil {
		if dr := gs.CoreFS.DirRoot(); dr != "" && dr != gs.DataDir {
			cands = append(cands, dr)
		}
	}
	if gs.GameExe != "" {
		cands = append(cands, filepath.Dir(gs.GameExe))
	}
	for _, c := range cands {
		if hasCoreOrOverlayDataDir(c) {
			return c
		}
	}
	return ""
}

func (gs *GameState) hookIniPathLocked() string {
	dir := strings.TrimSpace(gs.OfflineDir)
	if dir == "" {
		if gs.GameExe != "" {
			dir = filepath.Dir(gs.GameExe)
		} else if gs.ExeDir != "" {
			dir = gs.ExeDir
		}
	}
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "legeclo_offline.ini")
}

// HookIniPath returns the resolved path where legeclo_offline.ini is written.
func (gs *GameState) HookIniPath() string {
	gs.mu.RLock()
	defer gs.mu.RUnlock()
	return gs.hookIniPathLocked()
}

func (gs *GameState) writeHookIniLocked() {
	iniPath := gs.hookIniPathLocked()
	if iniPath == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(iniPath), 0o755); err != nil {
		log.Printf("[offline_core] WARN writeHookIni mkdir(%s) failed: %v", filepath.Dir(iniPath), err)
		return
	}
	dataDir := gs.validDataDir()
	hookPath := gs.host.hookPath
	content := fmt.Sprintf(
		"port=%d\nlang=%s\nhide_red_dots=%d\nskip_opening_movie=%d\nassets_root=%s\narchive_dir=%s\ndata_dir=%s\n",
		gs.Port, gs.langKey(gs.Cfg.Language), boolToInt(gs.Cfg.HideRedDots),
		boolToInt(gs.Cfg.SkipOpeningMovie), hookPath(gs.AssetsRoot), hookPath(gs.ArchiveDir), hookPath(dataDir),
	)
	if err := writeAtomic(iniPath, []byte(content)); err != nil {
		log.Printf("[offline_core] WARN writeHookIni(%s) failed: %v", iniPath, err)
	}
}

// EnsureHookIniSynced atomically writes the latest legeclo_offline.ini (including the bound port).
func (gs *GameState) EnsureHookIniSynced() {
	gs.mu.Lock()
	gs.writeHookIniLocked()
	gs.mu.Unlock()
}

// SetEmbeddedWebView updates whether the console is hosted inside the native WebView2 window.
func (gs *GameState) SetEmbeddedWebView(v bool) {
	gs.mu.Lock()
	gs.embeddedWebView = v
	if v {
		gs.WebView2Ready = true
	}
	gs.mu.Unlock()
}

func (gs *GameState) nowTime() time.Time {
	if gs.nowFn != nil {
		return gs.nowFn()
	}
	return time.Now()
}

// IssueLaunchTicket mints a one-time 128-bit hex launch ticket valid for 45 seconds.
func (gs *GameState) IssueLaunchTicket() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		h := sha256.Sum256([]byte(fmt.Sprintf("%d-%p", time.Now().UnixNano(), gs)))
		copy(raw[:], h[:16])
	}
	token := hex.EncodeToString(raw[:])
	now := gs.nowTime()
	gs.mu.Lock()
	ttl := gs.launchTicketTTL
	if ttl <= 0 {
		ttl = 45 * time.Second
	}
	if gs.launchTickets == nil {
		gs.launchTickets = map[string]time.Time{}
	}
	for k, exp := range gs.launchTickets {
		if now.After(exp) {
			delete(gs.launchTickets, k)
		}
	}
	gs.launchTickets[token] = now.Add(ttl)
	gs.mu.Unlock()
	return token
}

// ConsumeLaunchTicket atomically validates and deletes a one-time launch ticket,
// verifies base assets are ready, and updates gamePID when pid > 0.
func (gs *GameState) ConsumeLaunchTicket(token string, pid int) (bool, string) {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return false, "MISSING_TOKEN"
	}
	now := gs.nowTime()
	gs.mu.Lock()
	exp, ok := gs.launchTickets[tok]
	if ok {
		delete(gs.launchTickets, tok)
	}
	for k, e := range gs.launchTickets {
		if now.After(e) {
			delete(gs.launchTickets, k)
		}
	}
	gs.mu.Unlock()
	if !ok {
		return false, "INVALID_TOKEN"
	}
	if now.After(exp) {
		return false, "TOKEN_EXPIRED"
	}
	if !gs.IsFullAssetsReady() {
		return false, "ASSETS_NOT_READY"
	}
	if pid > 0 && !gs.host.KeepHostPID {
		gs.gameProcMu.Lock()
		gs.gamePID = pid
		gs.gameProcMu.Unlock()
	}
	return true, ""
}

func fileSHA256(p string) ([32]byte, error) {
	var zero [32]byte
	f, err := os.Open(p)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return zero, err
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

func filesEqualSHA256(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	sa, err1 := os.Stat(a)
	sb, err2 := os.Stat(b)
	if err1 != nil || err2 != nil || sa.IsDir() || sb.IsDir() {
		return false
	}
	if sa.Size() != sb.Size() {
		return false
	}
	ha, err1 := fileSHA256(a)
	hb, err2 := fileSHA256(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return ha == hb
}

// SeedLocalRootManifest copies the platform root manifest ("winr" or "dgs") into
// the game's writable local resource directory whenever its SHA-256 content differs.
func (gs *GameState) SeedLocalRootManifest() {
	if gs.LocalResDir == "" {
		return
	}
	rootName := gs.Platform // "winr" or "dgs"
	cands := []string{
		filepath.Join(gs.AssetsRoot, rootName, rootName),
	}
	if rootName == "winr" {
		if gs.ArchiveDir != "" {
			cands = append(cands,
				filepath.Join(gs.ArchiveDir, "pc_jp", "legeclox_cl", "legeclox_cl_Data", "resource", "winr"),
				filepath.Join(gs.ArchiveDir, "legeclox_cl_Data", "resource", "winr"),
			)
		}
	} else {
		if gs.ArchiveDir != "" {
			cands = append(cands,
				filepath.Join(gs.ArchiveDir, "jp_dgs", "dgs"),
				filepath.Join(gs.ArchiveDir, "android_jp_dmm", "data", "dgs"),
				filepath.Join(gs.ArchiveDir, "data", "dgs"),
			)
		}
	}
	dst := filepath.Join(gs.LocalResDir, rootName)
	for _, src := range cands {
		if src == "" {
			continue
		}
		stSrc, err := os.Stat(src)
		if err != nil || stSrc.IsDir() || stSrc.Size() == 0 {
			continue
		}
		if filesEqualSHA256(dst, src) {
			return
		}
		if raw, err3 := os.ReadFile(src); err3 == nil {
			if err4 := writeAtomic(dst, raw); err4 != nil {
				log.Printf("[offline_core] WARN SeedLocalRootManifest(%s) failed: %v", dst, err4)
			}
			return
		}
	}
}

// PurgeStaleCachedOverlayFiles removes cached fileInfo and stale overlay files under
// resourceDir (defaulting to gs.ClientResourceDir) that do not match the current language.
func (gs *GameState) PurgeStaleCachedOverlayFiles(resourceDir string) int {
	resDir := strings.TrimSpace(resourceDir)
	if resDir == "" {
		resDir = gs.ClientResourceDir
	}
	if resDir == "" {
		resDir = gs.LocalResDir
	}
	if resDir == "" {
		return 0
	}
	st, err := os.Stat(resDir)
	if err != nil || !st.IsDir() {
		return 0
	}

	gs.mu.RLock()
	plat := gs.Platform
	lang := gs.langKey(gs.Cfg.Language)
	suffix := gs.langFileSuffix(lang)
	overlayTracked := make(map[string]bool)
	if plat == "dgs" {
		for _, m := range gs.DgsOverlay {
			for rel := range m {
				overlayTracked[rel] = true
			}
		}
	} else {
		for _, m := range gs.Overlay.Winr {
			for rel := range m {
				overlayTracked[rel] = true
			}
		}
	}
	gs.mu.RUnlock()

	purged := 0

	// 1. Purge cached fileInfo / fileInfo.json if content mismatches current language's manifest
	expectedFI, fiErr := gs.CoreFS.ReadFile("asset_union", "fileInfo_"+plat+"_"+suffix+".json")
	if fiErr == nil && len(expectedFI) > 0 {
		for _, fiName := range []string{"fileInfo", "fileInfo.json"} {
			p := filepath.Join(resDir, fiName)
			if isFile(p) {
				if raw, rerr := os.ReadFile(p); rerr == nil && !bytes.Equal(raw, expectedFI) {
					if os.Remove(p) == nil {
						purged++
					}
				}
			}
		}
	}

	// 2. Collect .invalidate_cache.txt entries (mirrors Android OfflineBootstrap.purgeStaleCachedOverlayFiles)
	invSet := map[string]bool{}
	markerPaths := []string{
		filepath.Join(resDir, ".invalidate_cache.txt"),
	}
	if gs.AssetsRoot != "" {
		markerPaths = append(markerPaths, filepath.Join(gs.AssetsRoot, plat, ".invalidate_cache.txt"))
	}
	if gs.ArchiveDir != "" {
		markerPaths = append(markerPaths, filepath.Join(gs.ArchiveDir, plat, ".invalidate_cache.txt"))
	}
	for _, mp := range markerPaths {
		if !isFile(mp) {
			continue
		}
		raw, rerr := os.ReadFile(mp)
		if rerr != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			rel := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(line)), "/")
			if rel == "" || strings.Contains(rel, "..") || rel == plat {
				continue
			}
			invSet[rel] = true
		}
	}

	checkAndPurge := func(rel, cached string, fromMarker bool) {
		if !isFile(cached) {
			return
		}
		expected := gs.resolveAssetOnDisk(plat, lang, rel)
		if expected != "" {
			if filepath.Clean(expected) != filepath.Clean(cached) && !filesEqualSHA256(cached, expected) {
				if os.Remove(cached) == nil {
					purged++
				}
			}
			return
		}
		if lang == "ja" {
			if fromMarker {
				if os.Remove(cached) == nil {
					purged++
				}
				return
			}
			// If cached file matches a known TW/EN overlay while running in ja, purge it.
			for _, ovLang := range []string{"zh-TW", "en"} {
				if ovPath := gs.resolveAssetOnDisk(plat, ovLang, rel); ovPath != "" &&
					filepath.Clean(ovPath) != filepath.Clean(cached) &&
					filesEqualSHA256(cached, ovPath) {
					if os.Remove(cached) == nil {
						purged++
					}
					return
				}
			}
		}
	}

	for rel := range invSet {
		checkAndPurge(rel, filepath.Join(resDir, filepath.FromSlash(rel)), true)
	}

	// 3. Walk cached files inside resDir and purge any tracked overlay files that mismatch current lang
	if len(overlayTracked) > 0 {
		_ = filepath.WalkDir(resDir, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			relFS, rerr := filepath.Rel(resDir, path)
			if rerr != nil {
				return nil
			}
			rel := filepath.ToSlash(relFS)
			if rel == plat || rel == "fileInfo" || rel == "fileInfo.json" || rel == ".invalidate_cache.txt" || invSet[rel] {
				return nil
			}
			if overlayTracked[rel] {
				checkAndPurge(rel, path, false)
			}
			return nil
		})
	}

	if purged > 0 {
		log.Printf("[offline_core] purged %d stale cached overlay file(s) from %s (lang=%s)", purged, resDir, lang)
	}
	return purged
}

const exclusiveGachaBannerSentinel = "ui/gacha/banner/gch_sp99999.png"

// hasExclusiveGachaBanners reports whether the 73 TW/EN-exclusive gacha banners
// referenced by fileInfo_*_ja.json (verified via sentinel gch_sp99999.png) are resolvable on disk.
func (gs *GameState) hasExclusiveGachaBanners() bool {
	return gs.resolveAssetOnDisk(gs.Platform, "ja", exclusiveGachaBannerSentinel) != ""
}

func (gs *GameState) hasLegacyBaseAssets() bool {
	if gs.ArchiveDir == "" {
		return false
	}
	baseFound := false
	if gs.Platform == "dgs" {
		for _, p := range []string{
			filepath.Join(gs.ArchiveDir, "jp_dgs", "dgs"),
			filepath.Join(gs.ArchiveDir, "android_jp_dmm", "data", "dgs"),
			filepath.Join(gs.ArchiveDir, "data", "dgs"),
		} {
			if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Size() > 0 {
				baseFound = true
				break
			}
		}
	} else {
		for _, p := range []string{
			filepath.Join(gs.ArchiveDir, "pc_jp", "legeclox_cl", "legeclox_cl_Data", "resource", "characters"),
			filepath.Join(gs.ArchiveDir, "legeclox_cl_Data", "resource", "characters"),
		} {
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				baseFound = true
				break
			}
		}
	}
	if !baseFound {
		return false
	}
	// A bare raw JP archive lacking overlays or the 73 exclusive gacha banners must NOT report ready.
	if !gs.hasExclusiveGachaBanners() {
		return false
	}
	if !gs.hasOverlayDir("zh-TW") && !gs.hasOverlayDir("en") {
		return false
	}
	return true
}

func (gs *GameState) hasUnifiedBaseAssets() bool {
	if gs.AssetsRoot == "" {
		return false
	}
	rootFile := filepath.Join(gs.AssetsRoot, gs.Platform, gs.Platform)
	if st, err := os.Stat(rootFile); err != nil || st.IsDir() || st.Size() == 0 {
		return false
	}
	return gs.hasExclusiveGachaBanners()
}

// IsFullAssetsReady returns true when legacy complete archive assets exist, or when
// every applicable manifest pack is SHA-256 verified installed alongside the unified
// platform root manifest, exclusive banners, and a non-empty AssetsRoot/common directory.
func (gs *GameState) IsFullAssetsReady() bool {
	if gs.hasLegacyBaseAssets() {
		return gs.Packs == nil || gs.Packs.hostPacksInstalled()
	}
	return gs.Packs != nil &&
		gs.Packs.IsAllPacksInstalled() &&
		gs.hasUnifiedBaseAssets() &&
		isNonEmptyDir(filepath.Join(gs.AssetsRoot, "common"))
}

func (gs *GameState) IsBaseAssetsReady() bool {
	return gs.IsFullAssetsReady()
}

func (gs *GameState) hasOverlayDir(lang string) bool {
	sub := "tw_overlay"
	if lang == "en" {
		sub = "en_overlay"
	}
	ovRoot := "winr_overlay"
	if gs.Platform == "dgs" {
		ovRoot = "dgs_overlay"
	}
	cands := []string{}
	if gs.AssetsRoot != "" {
		cands = append(cands, filepath.Join(gs.AssetsRoot, gs.Platform, sub))
	}
	if dir := gs.validDataDir(); dir != "" {
		cands = append(cands, filepath.Join(dir, "generated", ovRoot, sub))
	}
	if gs.ArchiveDir != "" {
		cands = append(cands, filepath.Join(gs.ArchiveDir, sub))
	}
	for _, c := range cands {
		if isNonEmptyDir(c) {
			return true
		}
	}
	return false
}

// GameProcessStatus returns whether the tracked desktop game executable is running, its PID,
// and whether a restart is recommended because language or skip_opening_movie changed while running.
func (gs *GameState) GameProcessStatus() (running bool, pid int, needsRestart bool) {
	gs.gameProcMu.Lock()
	defer gs.gameProcMu.Unlock()
	return gs.gameRunning, gs.gamePID, gs.needsGameRestart
}

func (gs *GameState) IsGameRunning() bool {
	gs.gameProcMu.Lock()
	defer gs.gameProcMu.Unlock()
	return gs.gameRunning
}

func (gs *GameState) SetNeedsGameRestart(v bool) {
	gs.gameProcMu.Lock()
	gs.needsGameRestart = v
	gs.gameProcMu.Unlock()
}

// StopGameProcess gracefully terminates a tracked game process and waits up to timeout.
func (gs *GameState) StopGameProcess(timeout time.Duration) {
	gs.gameProcMu.Lock()
	running := gs.gameRunning
	killFn := gs.gameKillFn
	doneCh := gs.gameDoneCh
	gs.gameProcMu.Unlock()
	if !running {
		return
	}
	if killFn != nil {
		_ = killFn()
	}
	if doneCh != nil {
		select {
		case <-doneCh:
		case <-time.After(timeout):
		}
	}
	gs.gameProcMu.Lock()
	if gs.gameDoneCh == doneCh {
		gs.gameRunning = false
		gs.gamePID = 0
		gs.gameKillFn = nil
		gs.gameDoneCh = nil
		gs.gameSuppressExit = nil
		gs.needsGameRestart = false
	}
	gs.gameProcMu.Unlock()
}

func buildChildEnvWithLaunchTicket(base []string, token string, port int) []string {
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		eq := strings.IndexByte(kv, '=')
		if eq > 0 {
			key := kv[:eq]
			if strings.EqualFold(key, "LEGECLO_LAUNCH_TOKEN") || strings.EqualFold(key, "LEGECLO_CONSOLE_PORT") {
				continue
			}
		}
		out = append(out, kv)
	}
	if token != "" {
		out = append(out, "LEGECLO_LAUNCH_TOKEN="+token)
	}
	if port > 0 {
		out = append(out, "LEGECLO_CONSOLE_PORT="+strconv.Itoa(port))
	}
	return out
}

// gameLaunchArgs are the login arguments the DMM launcher would pass to legeclox_cl.exe.
var gameLaunchArgs = []string{"/open_id=100001", "/pf_access_token=offline-token"}

func defaultLaunchGameProcess(exe, token string, port int) (int, func(), func() error, error) {
	cmd := exec.Command(exe, gameLaunchArgs...)
	cmd.Dir = filepath.Dir(exe)
	cmd.Env = buildChildEnvWithLaunchTicket(os.Environ(), token, port)
	if err := cmd.Start(); err != nil {
		return 0, nil, nil, err
	}
	pid := cmd.Process.Pid
	waitFn := func() {
		_ = cmd.Wait()
	}
	killFn := func() error {
		if runtime.GOOS == "windows" {
			// Request graceful WM_CLOSE first via taskkill, then force kill if needed.
			_ = exec.Command("taskkill", "/PID", strconv.Itoa(pid)).Run()
			time.Sleep(800 * time.Millisecond)
			return cmd.Process.Kill()
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			return cmd.Process.Kill()
		}
		time.Sleep(300 * time.Millisecond)
		return cmd.Process.Kill()
	}
	return pid, waitFn, killFn, nil
}

var errAssetsNotReady = errors.New("ASSETS_NOT_READY")

// LaunchOrRestartGame starts the game executable while preventing accidental duplicate instances.
// When restart=true and the game is already running, it gracefully stops the existing process,
// rewrites legeclo_offline.ini, purges stale cached overlay files, and launches a fresh instance.
func (gs *GameState) LaunchOrRestartGame(restart bool) (pid int, restarted bool, alreadyRunning bool, err error) {
	gs.launchMu.Lock()
	defer gs.launchMu.Unlock()

	if !gs.IsFullAssetsReady() {
		return 0, false, false, errAssetsNotReady
	}

	gs.mu.RLock()
	exe := gs.GameExe
	port := gs.Port
	launchFn := gs.LaunchGameFn
	if gs.host.LaunchHostFn != nil {
		launchFn = gs.launchOnHost
	}
	onStarted := gs.OnGameStarted
	onExitedFallback := gs.OnGameExited
	gs.mu.RUnlock()
	if exe == "" {
		return 0, false, false, errors.New("game executable not configured")
	}

	running, curPID, _ := gs.GameProcessStatus()
	if running {
		if !restart {
			return curPID, false, true, nil
		}
		// Suppress the outgoing process's OnGameExited popup during an intentional restart.
		gs.gameProcMu.Lock()
		if gs.gameSuppressExit != nil {
			gs.gameSuppressExit.Store(true)
		}
		gs.gameProcMu.Unlock()
		gs.StopGameProcess(5 * time.Second)
		restarted = true
	}

	gs.mu.Lock()
	gs.writeHookIniLocked()
	gs.mu.Unlock()
	gs.PurgeStaleCachedOverlayFiles("")

	token := ""
	if gs.host.LaunchHostFn == nil {
		token = gs.IssueLaunchTicket()
	}
	var (
		newPID int
		waitFn func()
		killFn func() error
		lerr   error
	)
	if launchFn != nil {
		newPID, waitFn, killFn, lerr = launchFn(exe)
	} else {
		newPID, waitFn, killFn, lerr = defaultLaunchGameProcess(exe, token, port)
	}
	if lerr != nil {
		if restarted && onExitedFallback != nil {
			onExitedFallback()
		}
		return 0, restarted, false, lerr
	}

	done := make(chan struct{})
	suppressExit := &atomic.Bool{}
	gs.gameProcMu.Lock()
	gs.gameRunning = true
	gs.gamePID = newPID
	gs.gameKillFn = killFn
	gs.gameDoneCh = done
	gs.gameSuppressExit = suppressExit
	gs.needsGameRestart = false
	gs.gameProcMu.Unlock()

	if onStarted != nil {
		go func(p int, doneCh <-chan struct{}) {
			delay := 180 * time.Millisecond
			if testing.Testing() {
				delay = 10 * time.Millisecond
			}
			select {
			case <-doneCh:
				return
			case <-time.After(delay):
			}
			onStarted(p)
		}(newPID, done)
	}

	go func() {
		if waitFn != nil {
			waitFn()
		}
		gs.gameProcMu.Lock()
		if gs.gameDoneCh == done {
			gs.gameRunning = false
			gs.gamePID = 0
			gs.gameKillFn = nil
			gs.gameDoneCh = nil
			gs.gameSuppressExit = nil
			gs.needsGameRestart = false
		}
		gs.gameProcMu.Unlock()

		gs.mu.Lock()
		if gs.Slots != nil {
			gs.refreshActiveSlotSummaryLocked()
			_ = gs.saveSlotsIndexLocked()
		}
		onExited := gs.OnGameExited
		gs.mu.Unlock()

		close(done)
		if onExited != nil && !suppressExit.Load() {
			onExited()
		}
	}()

	return newPID, restarted, false, nil
}

func (gs *GameState) addLog(method, path string, status int) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if len(gs.LogBuf) >= 200 {
		gs.LogBuf = gs.LogBuf[1:]
	}
	gs.LogBuf = append(gs.LogBuf, RequestLogEntry{
		Time:   time.Now().Format("15:04:05"),
		Method: method,
		Path:   path,
		Status: status,
	})
}

func (gs *GameState) resultMapLocked() map[string]any {
	res, _ := gs.UserData["result"].(map[string]any)
	if res == nil {
		res = map[string]any{}
		gs.UserData["result"] = res
	}
	return res
}

// resultMapReadLocked returns the save "result" map without mutating gs.UserData.
// Safe to call while holding gs.mu.RLock().
func (gs *GameState) resultMapReadLocked() map[string]any {
	if gs.UserData == nil {
		return nil
	}
	res, _ := gs.UserData["result"].(map[string]any)
	return res
}

// resetTransientBattleStateLocked clears in-memory battle/quest transient fields
// whenever the active save slot is switched, created, reset, imported, or reloaded.
func (gs *GameState) resetTransientBattleStateLocked() {
	gs.ActiveBtl = map[string]string{}
	gs.LastBattleWinQID = ""
	gs.LastClearedQuest = nil
	gs.PendingAchievements = nil
	gs.PendingTrials = nil
	gs.PendingUnlocks = nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (gs *GameState) getMasterLoadBytes(lang string) ([]byte, error) {
	k := gs.langKey(lang)
	gs.mu.RLock()
	hideDots := gs.Cfg.HideRedDots
	showAll := gs.Cfg.ShowAllGachas
	cfgMode := gs.Cfg.TranslationMode
	mgr := gs.I18n
	gs.mu.RUnlock()

	effMode := "official"
	overlayHash := ""
	var gachaOv map[string]resolvedGachaEntry
	var charNames map[string]ResolvedCell
	if mgr != nil && k != "ja" {
		effMode, overlayHash, gachaOv, charNames = mgr.resolveMasterLoadOverrides(k, cfgMode)
	}

	cacheKey := fmt.Sprintf("%s|%s|%s|%v|%v", k, effMode, overlayHash, hideDots, showAll)
	gs.mu.RLock()
	cached, ok := gs.MasterCache[cacheKey]
	gs.mu.RUnlock()
	if ok {
		return cached, nil
	}
	b, err := gs.CoreFS.ReadFile("seed", "master_load_"+gs.langFileSuffix(k)+".json")
	if err != nil {
		return nil, err
	}
	needsOverlay := mgr != nil && (len(gachaOv) > 0 || len(charNames) > 0)
	if hideDots || !showAll || needsOverlay {
		var root map[string]any
		if err2 := json.Unmarshal(b, &root); err2 == nil {
			if res, ok := root["result"].(map[string]any); ok {
				if mg, ok := res["master_gacha"].(map[string]any); ok {
					if ggs, ok := mg["gacha_group"].([]any); ok {
						if hideDots {
							for _, it := range ggs {
								if m, ok := it.(map[string]any); ok {
									m["is_free"] = false
								}
							}
						}
						if !showAll && len(ggs) > 25 {
							mg["gacha_group"] = ggs[:25]
						}
					}
				}
			}
			if needsOverlay {
				mgr.applyMasterLoadOverlayToRoot(root, gachaOv, charNames)
			}
			if nb, err3 := json.Marshal(root); err3 == nil {
				b = nb
			}
		}
	}
	gs.mu.Lock()
	gs.MasterCache[cacheKey] = b
	gs.mu.Unlock()
	return b, nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
