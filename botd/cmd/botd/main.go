// botd is a small QQ chat harness: NapCat OneBot transport + direct LLM calls,
// with web search/fetch tools, voice replies and scheduled prompts.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/robfig/cron/v3"

	"botd/internal/chat"
	"botd/internal/core"
	"botd/internal/llm"
	"botd/internal/media"
	"botd/internal/qq"
	"botd/internal/sing"
	"botd/internal/stickers"
)

type Config struct {
	QQ struct {
		WSURL             string `toml:"ws_url"`
		Token             string `toml:"token"`
		AllowFrom         string `toml:"allow_from"`
		AdminIDs          string `toml:"admin_ids"`
		GroupAllow        string `toml:"group_allow"`
		RequireAt         bool   `toml:"require_at"`
		ShareSession      bool   `toml:"share_session_in_channel"`
		BotPeers          string `toml:"bot_peers"`
		ModerationGroups  string `toml:"moderation_groups"`
		ModerationMuteMax int    `toml:"moderation_mute_max_minutes"`
		DictatorMode      bool   `toml:"dictator_mode"`
		DarkMode          bool   `toml:"dark_mode"`
		VoiceProbability  int    `toml:"voice_probability"`
		ReplyCooldown     int    `toml:"reply_cooldown"`
		ReplyProbability  int    `toml:"reply_probability"`
		ReplyProbMin      int    `toml:"reply_prob_min"`
		ReplyProbMax      int    `toml:"reply_prob_max"`
		ReplyColdBoost    int    `toml:"reply_cold_boost"`
		ReplySkipPenalty  int    `toml:"reply_skip_penalty"`
		ReplyWithQuote    bool   `toml:"reply_with_quote"`
		EmojiLike         bool   `toml:"emoji_like"`
		CheckMute         bool   `toml:"check_mute"`
	} `toml:"qq"`

	LLM struct {
		BaseURL string `toml:"base_url"`
		APIKey  string `toml:"api_key"`
		Model   string `toml:"model"`
		Timeout int    `toml:"timeout_s"`
	} `toml:"llm"`

	TTS struct {
		Enabled     bool   `toml:"enabled"`
		Voice       string `toml:"voice"`
		Probability int    `toml:"probability"`
		MaxChars    int    `toml:"max_chars"`
		BaseURL     string `toml:"base_url"`
		APIKey      string `toml:"api_key"`
	} `toml:"tts"`

	Chat struct {
		Persona            string `toml:"persona"`
		PromptsDir         string `toml:"prompts_dir"`
		SessionsDir        string `toml:"sessions_dir"`
		HistoryMaxTokens   int    `toml:"history_max_tokens"`
		KeepRecentMessages int    `toml:"keep_recent_messages"`
		SummaryMaxChars    int    `toml:"summary_max_chars"`
	} `toml:"chat"`

	Stickers struct {
		Enabled   bool   `toml:"enabled"`
		Dir       string `toml:"dir"`
		Max       int    `toml:"max"`
		AutoLabel bool   `toml:"auto_label"`
	} `toml:"stickers"`

	Sing struct {
		Enabled             bool   `toml:"enabled"`
		Backend             string `toml:"backend"`
		FFmpeg              string `toml:"ffmpeg"`
		CacheDir            string `toml:"cache_dir"`
		MaxSeconds          int    `toml:"max_seconds"`
		CooldownSecs        int    `toml:"cooldown_seconds"`
		SongFile            string `toml:"song_file"`
		DiffSingerDir       string `toml:"diffsinger_dir"`
		DiffSingerPython    string `toml:"diffsinger_python"`
		DiffSingerSteps     int    `toml:"diffsinger_steps"`
		DiffSingerProviders string `toml:"diffsinger_providers"`
		DolceBin            string `toml:"dolce_bin"`
		SoulXURL            string `toml:"soulx_url"`
	} `toml:"sing"`

	Health struct {
		Disabled        bool   `toml:"disabled"`
		IntervalSeconds int    `toml:"interval_seconds"`
		AutoHeal        bool   `toml:"auto_heal"`
		NapCatContainer string `toml:"napcat_container"`
		DockerDesktop   string `toml:"docker_desktop_path"`
	} `toml:"health"`

	Cron []CronJob `toml:"cron"`
}

// CronJob either sends a prompt through the model or a literal message
// (optionally mentioning at).
type CronJob struct {
	Cron    string `toml:"cron"`
	Prompt  string `toml:"prompt"`
	Message string `toml:"message"`
	At      int64  `toml:"at"`
	GroupID int64  `toml:"group_id"`
	Persona string `toml:"persona"`
}

// botsHinter is implemented by transports that learn other bots' commands.
type botsHinter interface {
	BotsHint() string
}

// songSinger renders a named song to audio bytes.
type songSinger interface {
	Songs() []string
	Render(ctx context.Context, name string) ([]byte, error)
}

// omrTranscriber is Dolce (or a test double): score image -> MusicXML.
type omrTranscriber interface {
	MusicXML(ctx context.Context, imagePath string) ([]byte, error)
}

// healthMonitor is implemented by transports that can report whether the
// underlying account is still online and can drop a stale socket.
type healthMonitor interface {
	CheckHealth() (bool, error)
	ForceReconnect()
}

type bot struct {
	cfg        Config
	prompts    *chat.Prompts
	promptsMu  sync.RWMutex
	store      *chat.Store
	client     *llm.Client
	compressor *chat.Compressor
	tts        *media.TTS
	images     *media.ImageFetcher
	stickers   *stickers.Store
	mood       *moodTracker
	tools      []llm.Tool

	// Recent inbound pictures per session, so edit_image can refer back to
	// "the last photo" without the model having to supply a URL.
	imgMu        sync.Mutex
	recentImages map[string][]cachedImage

	// /sing: one render at a time, with a per-session cooldown.
	singer       songSinger
	singFallback songSinger
	songFile     string
	dolce        omrTranscriber
	singMu       sync.Mutex
	singBusy     bool
	singLast     map[string]time.Time

	// Health notifications: dedupe by key so a kick does not spam the desktop.
	notifyMu   sync.Mutex
	lastNotify map[string]time.Time
}

type cachedImage struct {
	mime string
	data []byte
}

var toolDefs = []llm.Tool{
	{Type: "function", Function: llm.ToolFunction{
		Name:        "web_search",
		Description: "搜索网页，返回标题、链接和网页摘要。用于查最新事实、新闻、数据、版本号等拿不准的信息。",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"搜索词，尽量简短直白"}},"required":["query"]}`),
	}},
	{Type: "function", Function: llm.ToolFunction{
		Name:        "web_fetch",
		Description: "抓取一个网页并返回 Markdown 正文。需要读完整文章时使用。",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"http(s) 网页地址"}},"required":["url"]}`),
	}},
	{Type: "function", Function: llm.ToolFunction{
		Name:        "image_search",
		Description: "直接搜索图片，返回可下载的原图直链（Bing+Baidu）。找图优先用它，比翻网页可靠；结果里的 referer 是给防盗链站点用的。",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"图片搜索词"}},"required":["query"]}`),
	}},
	{Type: "function", Function: llm.ToolFunction{
		Name:        "web_images",
		Description: "列出一个网页里的图片直链。想发图但只找到图片所在的页面时，先用它拿到可直接下载的图片 URL。",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"网页地址"}},"required":["url"]}`),
	}},
	{Type: "function", Function: llm.ToolFunction{
		Name:        "read_image",
		Description: "读取一张网络图片里的文字或简谱（下载后交给视觉模型）。搜到简谱图片时用它把音符读成文本，再转成 add_song 的参数；读不清就让用户补谱，不要猜。",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"图片 http(s) 直链"},"hint":{"type":"string","description":"可选：重点想让它读什么，例如「读出简谱的音高和时值」"}},"required":["url"]}`),
	}},
	{Type: "function", Function: llm.ToolFunction{
		Name:        "send_image",
		Description: "把一张网络图片发送到当前聊天。发送前会用视觉模型核对 expect 与图片内容，不符就不发；受防盗链保护的站点可传 referer。",
		Parameters: json.RawMessage(`{"type":"object","properties":{
          "url":{"type":"string","description":"图片的 http(s) 直链"},
          "expect":{"type":"string","description":"必填：这张图应该展示什么，用于发送前核对"},
          "referer":{"type":"string","description":"可选，防盗链站点需要的来源页，例如 https://www.pixiv.net/"}
        },"required":["url","expect"]}`),
	}},
	{Type: "function", Function: llm.ToolFunction{
		Name:        "send_sticker",
		Description: "从群友表情包库里发一张表情。可选 query 按表情标签（如「呲牙」）筛选，不传则随机。",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"可选：表情标签关键词"}}}`),
	}},
	{Type: "function", Function: llm.ToolFunction{
		Name: "add_song",
		Description: "把一首歌加进 /sing 曲库（仅管理员）。只在用户明确要求加歌、且旋律有可靠来源时调用：" +
			"用户给了简谱/MIDI，或你用 web_search 查到了可核对的简谱。查不到或拿不准就不要编，直接说不会。" +
			"每个音对应一个歌词字；一个字拖多个音（拖腔）时，后续音也各写一个音符、lyric 写 \"-\" 表示延续上一个字。",
		Parameters: json.RawMessage(`{"type":"object","properties":{
          "name":{"type":"string","description":"歌名"},
          "artist":{"type":"string","description":"可选，歌手；同名歌不同版本时用它区分"},
          "bpm":{"type":"number","description":"速度，常用 80~140"},
          "transpose":{"type":"integer","description":"可选，整体移调半音数；男声谱常填 -12"},
          "notes":{"type":"array","description":"按时间顺序的音符，每个元素一个音节","items":{"type":"object","properties":{
            "midi":{"type":"integer","description":"MIDI 音高：60=C4、62=D4、64=E4、65=F4、67=G4、69=A4、72=C5"},
            "beats":{"type":"number","description":"时值（拍），常用 0.5、1、2"},
            "lyric":{"type":"string","description":"这个音唱的汉字；拖腔的后续音写 -"}
          },"required":["midi","beats","lyric"]}}
        },"required":["name","bpm","notes"]}`),
	}},
	{Type: "function", Function: llm.ToolFunction{
		Name: "omr_jianpu",
		Description: "用本地识谱引擎（Dolce）把一张简谱图片直接转成曲库条目（仅管理员）。" +
			"比 read_image 准：自动下载、识别音高/时值/歌词、按谱面调号移调、写入曲库。点歌找谱时优先用它。" +
			"只用于简谱（1234567）；五线谱请用 add_song。图片要清晰、最好是带歌词的简谱。",
		Parameters: json.RawMessage(`{"type":"object","properties":{
          "url":{"type":"string","description":"简谱图片：http(s) 直链；用户刚在群里发了图时填 last，用本会话最近一张图"},
          "title":{"type":"string","description":"可选，歌名；不给就用谱面标题"},
          "artist":{"type":"string","description":"可选，歌手；同名歌不同版本时用它区分"},
          "key":{"type":"string","description":"可选，谱面调号，如 1=A、1=G；可带八度如 1=♭D3，不给就从图里认"},
          "bpm":{"type":"number","description":"可选，速度；不给按 72"},
          "transpose":{"type":"integer","description":"可选，整体移调半音数；男声谱常偏低八度，可填 -12"}
        }}`),
	}},
	{Type: "function", Function: llm.ToolFunction{
		Name: "edit_image",
		Description: "裁剪/放大/锐化一张图片，然后把结果发到当前聊天。" +
			"source 默认 \"last\"，指本会话最近收到的一张图；\"last:2\" 指倒数第二张；也可传 http(s) 图片直链。" +
			"crop 用 0~1 的比例框 [x0,y0,x1,y1]；scale 放大 1~4 倍（lanczos）；sharpen 轻微锐化。" +
			"这只是普通图像处理，不是 AI 超分，别承诺无损修复。",
		Parameters: json.RawMessage(`{"type":"object","properties":{
          "source":{"type":"string","description":"可选，默认 last；last、last:N 或 http(s) 图片直链"},
          "crop":{"type":"array","items":{"type":"number"},"minItems":4,"maxItems":4,"description":"可选，[x0,y0,x1,y1]，取值 0~1，相对原图"},
          "scale":{"type":"number","description":"可选，放大倍数 1~4"},
          "sharpen":{"type":"boolean","description":"可选，是否锐化"},
          "format":{"type":"string","enum":["jpeg","png"],"description":"可选，输出格式，默认 jpeg"},
          "expect":{"type":"string","description":"可选，发送前用视觉模型核对内容"}
        }}`),
	}},
}

func main() {
	configPath := flag.String("config", "config.toml", "path to config.toml")
	relabel := flag.Bool("relabel-stickers", false, "re-tag every stored sticker with the vision model, then exit")
	flag.Parse()

	var cfg Config
	if _, err := toml.DecodeFile(*configPath, &cfg); err != nil {
		slog.Error("config", "error", err)
		os.Exit(1)
	}
	if cfg.LLM.APIKey == "" {
		slog.Error("llm.api_key is required")
		os.Exit(1)
	}

	prompts, err := chat.LoadPrompts(cfg.Chat.PromptsDir)
	if err != nil {
		slog.Error("prompts", "error", err)
		os.Exit(1)
	}
	store, err := chat.NewStore(cfg.Chat.SessionsDir)
	if err != nil {
		slog.Error("sessions", "error", err)
		os.Exit(1)
	}
	client := llm.New(llm.Config{
		BaseURL: cfg.LLM.BaseURL,
		APIKey:  cfg.LLM.APIKey,
		Model:   cfg.LLM.Model,
		Timeout: time.Duration(cfg.LLM.Timeout) * time.Second,
	})

	moodPath := ""
	if d := strings.TrimSpace(cfg.Chat.SessionsDir); d != "" {
		moodPath = filepath.Join(filepath.Dir(d), "mood.json")
	}
	b := &bot{
		cfg:     cfg,
		prompts: prompts,
		store:   store,
		client:  client,
		images:  media.NewImageFetcher(false),
		mood:    newMoodTracker(moodPath),
		tools:   toolDefs,
	}
	if cfg.Chat.HistoryMaxTokens > 0 {
		b.compressor = &chat.Compressor{
			Summarizer:      client,
			MaxTokens:       cfg.Chat.HistoryMaxTokens,
			KeepRecent:      cfg.Chat.KeepRecentMessages,
			SummaryMaxChars: cfg.Chat.SummaryMaxChars,
		}
	}
	if cfg.TTS.Enabled {
		key := cfg.TTS.APIKey
		if key == "" {
			key = cfg.LLM.APIKey
		}
		base := cfg.TTS.BaseURL
		if base == "" {
			base = cfg.LLM.BaseURL
		}
		b.tts = media.NewTTS(key, base, cfg.TTS.Voice)
	}
	if cfg.Sing.Enabled && b.tts != nil {
		ffmpeg := strings.TrimSpace(cfg.Sing.FFmpeg)
		if ffmpeg == "" {
			ffmpeg, _ = exec.LookPath("ffmpeg")
		}
		if ffmpeg == "" {
			slog.Warn("sing: ffmpeg not found, /sing disabled")
		} else {
			dir := strings.TrimSpace(cfg.Sing.CacheDir)
			if dir == "" {
				dir = filepath.Join("data", "songs")
			}
			// 0 means "no length cap"; long songs just take longer to render.
			maxSeconds := float64(cfg.Sing.MaxSeconds)
			songFile := strings.TrimSpace(cfg.Sing.SongFile)
			if songFile == "" {
				songFile = filepath.Join("data", "songs", "songs.json")
			}
			if abs, aerr := filepath.Abs(songFile); aerr == nil {
				songFile = abs
			}
			b.songFile = songFile
			if err := sing.InitCatalog(songFile); err != nil {
				slog.Warn("sing: song file not loaded", "file", songFile, "error", err)
			}
			ttsSinger := &sing.Renderer{
				TTS: b.tts, FFmpeg: ffmpeg, Dir: dir,
				Voice: cfg.TTS.Voice, MaxSeconds: maxSeconds,
			}
			b.singer = ttsSinger
			b.singLast = map[string]time.Time{}
			if strings.EqualFold(strings.TrimSpace(cfg.Sing.Backend), "diffsinger") {
				base := strings.TrimSpace(cfg.Sing.DiffSingerDir)
				if base == "" {
					base = filepath.Join("data", "diffsinger", "onnx-infer")
				}
				if abs, err := filepath.Abs(base); err == nil {
					base = abs
				}
				py := strings.TrimSpace(cfg.Sing.DiffSingerPython)
				if py == "" {
					py = filepath.Join("data", "diffsinger", "venv", "bin", "python")
				}
				if abs, err := filepath.Abs(py); err == nil {
					py = abs
				}
				exe, _ := os.Executable()
				script := filepath.Join(filepath.Dir(exe), "internal", "sing", "diffsinger_worker.py")
				if _, err := os.Stat(py); err != nil {
					slog.Warn("sing: diffsinger python not found, falling back to tts", "path", py)
				} else {
					b.singer = &sing.DiffSinger{
						Python: py, Script: script, WorkDir: base,
						FFmpeg: ffmpeg, Dir: dir, Steps: cfg.Sing.DiffSingerSteps,
						Providers: cfg.Sing.DiffSingerProviders,
					}
					b.singFallback = ttsSinger
					slog.Info("sing ready", "backend", "diffsinger", "dir", base, "cache", dir, "steps", cfg.Sing.DiffSingerSteps, "providers", cfg.Sing.DiffSingerProviders)
				}
			} else if strings.EqualFold(strings.TrimSpace(cfg.Sing.Backend), "soulx") {
				url := strings.TrimSpace(cfg.Sing.SoulXURL)
				if url == "" {
					url = "http://127.0.0.1:9898"
				}
				b.singer = &sing.SoulX{URL: url, FFmpeg: ffmpeg, Dir: dir}
				b.singFallback = ttsSinger
				slog.Info("sing ready", "backend", "soulx", "url", url, "cache", dir)
			} else {
				slog.Info("sing ready", "backend", "tts", "ffmpeg", ffmpeg, "cache", dir)
			}
			if bin := strings.TrimSpace(cfg.Sing.DolceBin); bin != "" {
				if abs, err := filepath.Abs(bin); err == nil {
					bin = abs
				}
				d := &sing.Dolce{Bin: bin, Dir: filepath.Dir(bin), FFmpeg: ffmpeg, Timeout: 90 * time.Second}
				if d.Enabled() {
					b.dolce = d
					slog.Info("omr ready", "bin", bin)
				} else {
					slog.Warn("omr: dolce binary not found", "path", bin)
				}
			}
		}
	}
	if cfg.Stickers.Enabled {
		dir := cfg.Stickers.Dir
		if dir == "" {
			dir = "data/stickers"
		}
		st, err := stickers.NewStore(dir, cfg.Stickers.Max)
		if err != nil {
			slog.Error("stickers", "error", err)
			os.Exit(1)
		}
		b.stickers = st
		slog.Info("stickers loaded", "count", st.Count(), "dir", dir)
	}
	if *relabel {
		if b.stickers == nil {
			slog.Error("relabel-stickers: sticker library is disabled")
			os.Exit(1)
		}
		b.relabelAllStickers()
		return
	}

	dataDir := ""
	if d := strings.TrimSpace(cfg.Chat.SessionsDir); d != "" {
		dataDir = filepath.Dir(d)
	}
	opts := map[string]any{
		"cc_data_dir":                 dataDir,
		"cc_project":                  "botd",
		"ws_url":                      cfg.QQ.WSURL,
		"token":                       cfg.QQ.Token,
		"allow_from":                  cfg.QQ.AllowFrom,
		"admin_ids":                   cfg.QQ.AdminIDs,
		"group_allow":                 cfg.QQ.GroupAllow,
		"require_at":                  cfg.QQ.RequireAt,
		"share_session_in_channel":    cfg.QQ.ShareSession,
		"bot_peers":                   cfg.QQ.BotPeers,
		"moderation_groups":           cfg.QQ.ModerationGroups,
		"moderation_mute_max_minutes": cfg.QQ.ModerationMuteMax,
		"dictator_mode":               cfg.QQ.DictatorMode,
		"dark_mode":                   cfg.QQ.DarkMode,
		"voice_probability":           cfg.QQ.VoiceProbability,
		"reply_cooldown":              cfg.QQ.ReplyCooldown,
		"reply_probability":           cfg.QQ.ReplyProbability,
		"reply_prob_min":              cfg.QQ.ReplyProbMin,
		"reply_prob_max":              cfg.QQ.ReplyProbMax,
		"reply_cold_boost":            cfg.QQ.ReplyColdBoost,
		"reply_skip_penalty":          cfg.QQ.ReplySkipPenalty,
		"reply_with_quote":            cfg.QQ.ReplyWithQuote,
		"emoji_like":                  cfg.QQ.EmojiLike,
		"check_mute":                  cfg.QQ.CheckMute,
		// Private chats are the operator's workspace; non-admin DMs are dropped
		// by the transport before they reach the model.
		"tool_admin_only": true,
	}
	platform, err := qq.New(opts)
	if err != nil {
		slog.Error("qq platform", "error", err)
		os.Exit(1)
	}
	// NapCat refuses the websocket while QQ is logged out, so a fresh start
	// right after a kick would otherwise exit and depend on the supervisor to
	// retry. Wait for the login instead.
	for attempt := 1; ; attempt++ {
		err := platform.Start(b.handle)
		if err == nil {
			break
		}
		slog.Warn("start: qq not ready, retrying", "attempt", attempt, "error", err)
		time.Sleep(10 * time.Second)
	}
	// A kicked QQ session leaves the websocket open and silent; poll the
	// transport so the bot notices instead of waiting for a failed send.
	if !cfg.Health.Disabled {
		go b.watchHealth(platform)
	}
	scheduler := b.startCron(platform, cfg.Cron)
	slog.Info("botd is running", "project", cfg.Chat.Persona, "tts", cfg.TTS.Enabled, "cron_jobs", len(cfg.Cron))
	if cfg.Stickers.AutoLabel && b.stickers != nil {
		go b.backfillStickerLabels()
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	if scheduler != nil {
		scheduler.Stop()
	}
	_ = platform.Stop()
}

// watchHealth polls the transport for account liveness. NapCat keeps the
// websocket open after QQ kicks the session, so without this the bot looks
// alive while no event arrives and the first symptom is a send failing hours
// later. On a dead socket it forces a reconnect; on "QQ offline" it only
// notifies, because reconnecting while logged out cannot help.
func (b *bot) watchHealth(p core.Platform) {
	hm, ok := p.(healthMonitor)
	if !ok {
		return
	}
	interval := 60 * time.Second
	if s := b.cfg.Health.IntervalSeconds; s > 0 {
		interval = time.Duration(s) * time.Second
	}
	failures := 0
	offline := false
	var lastHeal time.Time
	heal := func(reason string) {
		if !b.cfg.Health.AutoHeal || time.Since(lastHeal) < 2*time.Minute {
			return
		}
		lastHeal = time.Now()
		slog.Info("botd: auto-heal", "reason", reason)
		b.healNapCat()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for range ticker.C {
		online, err := hm.CheckHealth()
		switch {
		case err != nil:
			failures++
			if failures == 2 {
				b.notify("health-dead", "botd: 连不上 NapCat", err.Error())
				hm.ForceReconnect()
				heal("napcat-unreachable")
			}
			continue
		case !online:
			failures = 0
			if !offline {
				offline = true
				b.notify("health-offline", "botd: QQ 掉线了", "QQ 不在线，需要重新登录 NapCat WebUi。")
				heal("qq-offline")
			}
			continue
		}
		failures = 0
		if offline {
			offline = false
			b.notify("health-back", "botd: QQ 恢复了", "QQ 重新在线，bot 正在重连。")
			hm.ForceReconnect()
		}
	}
}

// notify shows a desktop notification (macOS) and logs it. Repeated calls with
// the same key are suppressed for ten minutes.
func (b *bot) notify(key, title, message string) {
	const cooldown = 10 * time.Minute
	b.notifyMu.Lock()
	if b.lastNotify == nil {
		b.lastNotify = map[string]time.Time{}
	}
	if t, ok := b.lastNotify[key]; ok && time.Since(t) < cooldown {
		b.notifyMu.Unlock()
		return
	}
	b.lastNotify[key] = time.Now()
	b.notifyMu.Unlock()

	slog.Warn("botd: notification", "title", title, "message", message)
	if err := notifyDesktop(title, message); err != nil {
		slog.Warn("botd: notification failed", "error", err)
	}
}

// handle is called for every message the transport accepted (allowlist, scope
// and reply throttle already applied).
func (b *bot) handle(p core.Platform, msg *core.Message) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	sess, err := b.store.Load(msg.SessionKey)
	if err != nil {
		slog.Error("session load", "error", err)
		return
	}
	if sess.Persona == "" {
		sess.Persona = b.cfg.Chat.Persona
		if sess.Persona == "" {
			sess.Persona = "大肥鱼"
		}
	}
	// Facts belong to the chat, not to one thread, so they survive /new.
	// The file is authoritative even when empty: otherwise a /forget of the
	// last fact would be undone by the copy embedded in the session snapshot.
	if facts, ok := b.store.LoadFacts(msg.SessionKey); ok {
		sess.Facts = facts
	} else if len(sess.Facts) > 0 {
		// Old snapshots kept facts inline; migrate once.
		_ = b.store.SaveFacts(msg.SessionKey, sess.Facts)
	}
	// /mode changes the rules; continuing in the old conversation made
	// the model apply them to stale context, so start a fresh thread.
	if rs, ok := p.(core.ModeResetter); ok && rs.ConsumeModeReset(msg.SessionKey) {
		ns, err := b.store.NewSession(msg.SessionKey, "")
		if err != nil {
			slog.Error("mode switch: new session", "error", err)
		} else {
			ns.Persona = sess.Persona
			ns.Facts = sess.Facts
			_ = b.store.Save(ns)
			sess = ns
			slog.Info("mode switch: started new session", "session", msg.SessionKey, "id", ns.ID)
		}
	}
	// Learn memes from the group: sticker images are kept in a local library.
	if b.stickers != nil && isGroupSession(msg.SessionKey) {
		for _, img := range msg.Images {
			if !img.Sticker {
				continue
			}
			id, added, err := b.stickers.Add(img.MimeType, img.Data, img.Label)
			if err != nil {
				slog.Warn("sticker add failed", "error", err)
			} else if added {
				slog.Info("sticker saved", "label", img.Label, "count", b.stickers.Count())
				if b.cfg.Stickers.AutoLabel && needsAutoLabel(img.Label) {
					// Async so the chat turn is not delayed by the vision call.
					go b.autoLabelSticker(id, img)
				}
			}
		}
	}

	b.rememberImages(msg.SessionKey, msg.Images)

	text := strings.TrimSpace(msg.Content)
	if cmd, ok := strings.CutPrefix(text, "/"); ok {
		if b.handleCommand(ctx, p, msg, sess, cmd) {
			return
		}
		// A command may hand the turn back to the model with a rewritten
		// request (e.g. /sing <unknown> → find the score and add it).
		text = strings.TrimSpace(msg.Content)
	}

	var state core.ChatState
	if csp, ok := p.(core.ChatStateProvider); ok {
		state = csp.ChatState(msg.SessionKey)
	}
	var modes []string
	if state.Dictator {
		modes = append(modes, "dictator")
	}
	if state.Dark {
		modes = append(modes, "dark")
	}
	mood := ""
	if state.Dictator {
		// Dictator mode judges requests by the group's recent atmosphere:
		// praise lifts the mood, insults sour it.
		mood = "一般"
		if gid, ok := groupIDOf(msg.SessionKey); ok && b.mood != nil {
			mood = b.mood.Current(gid)
		}
	}
	stateNow := time.Now()
	// The system prompt stays byte-identical for the whole session; only the
	// volatile state rides with the current user message. That keeps the
	// system + history prefix cacheable across turns.
	system := b.promptsSnapshot().System(groupKey(msg.SessionKey), sess.Persona, modes)

	var turns []llm.Message
	if mem := sess.MemoryPrompt(); mem != "" {
		turns = append(turns, llm.Message{Role: "system", Content: mem})
	}
	for _, m := range sess.Messages {
		content := m.Content
		if m.Role == "user" {
			content = renderUserLine(m.Name, m.UserID, content, m.Images)
		}
		turns = append(turns, llm.Message{Role: m.Role, Content: content})
	}

	current := stateLine(msg.SessionKey, state, mood, stateNow)
	if bh, ok := p.(botsHinter); ok && isGroupSession(msg.SessionKey) {
		if hint := bh.BotsHint(); hint != "" {
			current += " " + hint
		}
	}
	current += " " + renderUserLine(msg.UserName, msg.UserID, text, len(msg.Images))
	var images []llm.Image
	for _, img := range msg.Images {
		images = append(images, llm.Image{MimeType: img.MimeType, Data: img.Data})
	}
	turns = append(turns, llm.Message{Role: "user", Content: current, Images: images})

	turnStart := time.Now()
	reply, usage, err := b.generate(ctx, system, turns, p, msg.ReplyCtx, msg.SessionKey, msg.UserID)
	if err != nil {
		slog.Error("chat", "error", err, "session", msg.SessionKey)
		_ = p.Reply(ctx, msg.ReplyCtx, "刚才走神了，再说一遍？")
		return
	}
	slog.Info("chat turn",
		"session", msg.SessionKey, "persona", sess.Persona,
		"input_tokens", usage.InputTokens,
		"cached_tokens", usage.CachedTokens,
		"output_tokens", usage.OutputTokens,
		"duration", time.Since(turnStart).Round(time.Millisecond))
	// The model decides its own mood through a hidden marker; strip it before
	// anything is stored, spoken or sent.
	reply, moodDelta := parseMoodMarker(reply)
	if gid, ok := groupIDOf(msg.SessionKey); ok && b.mood != nil {
		b.mood.Apply(gid, moodDelta)
	}
	if reply == "" || strings.EqualFold(reply, "NO_REPLY") {
		return
	}

	// A game turn is a command exchange with another bot: strip any analysis in
	// front of the command, then make sure the peer is addressed even when the
	// model forgets the marker on a later guess.
	reply = gameCommandOnly(p, msg.SessionKey, reply)
	reply = ensureGameMention(p, msg.SessionKey, reply)

	if !b.sendReply(ctx, p, msg, sess, reply) {
		slog.Error("send failed", "session", msg.SessionKey)
	}

	now := time.Now()
	sess.Messages = append(sess.Messages,
		chat.Msg{Role: "user", Name: msg.UserName, UserID: msg.UserID, Content: text, Images: len(msg.Images), At: now},
		chat.Msg{Role: "assistant", Content: stripControlMarkers(reply), At: now},
	)
	sess.LastPromptTokens = usage.InputTokens
	if b.compressor != nil {
		if changed, cerr := b.compressor.Maybe(context.Background(), sess); cerr != nil {
			slog.Warn("compress", "error", cerr, "session", msg.SessionKey)
		} else if changed {
			slog.Info("compress: summarized old turns", "session", msg.SessionKey)
		}
	}
	if err := b.store.Save(sess); err != nil {
		slog.Error("session save", "error", err)
	}
}

// generate runs the tool-calling loop until the model produces plain text.
func (b *bot) generate(ctx context.Context, system string, turns []llm.Message, p core.Platform, replyCtx any, sessionKey, senderID string) (string, llm.Usage, error) {
	const maxRounds = 8
	var usage llm.Usage
	sentAttachment := false
	for round := 0; round <= maxRounds; round++ {
		resp, err := b.client.ChatWithTools(ctx, system, turns, b.tools)
		if err != nil {
			return "", usage, err
		}
		usage = resp.Usage
		if len(resp.ToolCalls) == 0 {
			return strings.TrimSpace(resp.Content), usage, nil
		}
		turns = append(turns, llm.Message{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls})
		for _, tc := range resp.ToolCalls {
			out := b.runTool(ctx, tc, p, replyCtx, sessionKey, senderID)
			if strings.HasPrefix(out, "图片已发送") || strings.HasPrefix(out, "已发送表情") {
				sentAttachment = true
			}
			slog.Info("tool call", "name", tc.Name,
				"args", truncateRunes(tc.Arguments, 120),
				"result", truncateRunes(out, 120))
			turns = append(turns, llm.Message{Role: "tool", ToolCallID: tc.ID, Content: out})
		}
	}
	if sentAttachment {
		// The images already went out; a short confirmation beats the generic
		// "something went wrong" fallback.
		return "图发你了 🐋", usage, nil
	}
	return "", usage, fmt.Errorf("tool loop exceeded %d rounds", maxRounds)
}

func (b *bot) runTool(ctx context.Context, tc llm.ToolCall, p core.Platform, replyCtx any, sessionKey, senderID string) string {
	switch tc.Name {
	case "web_search":
		var args struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil || strings.TrimSpace(args.Query) == "" {
			return "参数错误：需要 query"
		}
		results, err := b.client.Search(ctx, args.Query, 8, true)
		if err != nil {
			return "搜索失败：" + err.Error()
		}
		if len(results) == 0 {
			return "没有搜到结果"
		}
		var sb strings.Builder
		for i, r := range results {
			body := r.Content
			if body == "" {
				body = r.Summary
			}
			if body == "" {
				body = r.Snippet
			}
			fmt.Fprintf(&sb, "[%d] %s\n%s\n%s\n\n", i+1, r.Title, r.URL, truncateRunes(body, 1200))
		}
		return truncateRunes(sb.String(), 6000)
	case "web_fetch":
		var args struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil || strings.TrimSpace(args.URL) == "" {
			return "参数错误：需要 url"
		}
		title, content, err := b.client.Fetch(ctx, args.URL)
		if err != nil {
			return "抓取失败：" + err.Error()
		}
		return truncateRunes("# "+title+"\n\n"+content, 6000)
	case "image_search":
		var args struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil || strings.TrimSpace(args.Query) == "" {
			return "参数错误：需要 query"
		}
		results, err := b.images.SearchImages(ctx, args.Query, 10)
		if err != nil {
			return "搜图失败：" + err.Error()
		}
		var sb strings.Builder
		for i, r := range results {
			title := r.Title
			if title == "" {
				title = "图片"
			}
			fmt.Fprintf(&sb, "%d. %s\n   %s\n   referer: %s\n", i+1, title, r.URL, r.Referer)
		}
		return truncateRunes(sb.String(), 4000)
	case "web_images":
		var args struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil || strings.TrimSpace(args.URL) == "" {
			return "参数错误：需要 url"
		}
		finalURL, body, err := b.images.FetchHTML(ctx, args.URL)
		if err != nil {
			return "抓取网页失败：" + err.Error()
		}
		urls := media.ExtractImageURLs(finalURL, body, 10)
		if len(urls) == 0 {
			return "这个页面里没有找到图片直链"
		}
		var sb strings.Builder
		for i, u := range urls {
			fmt.Fprintf(&sb, "%d. %s\n", i+1, u)
		}
		return "图片直链：\n" + strings.TrimSpace(sb.String())
	case "read_image":
		var args struct {
			URL  string `json:"url"`
			Hint string `json:"hint"`
		}
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil || strings.TrimSpace(args.URL) == "" {
			return "缺少 url"
		}
		mime, data, err := b.images.Fetch(ctx, args.URL, "")
		if err != nil {
			return "读图失败：" + err.Error()
		}
		// Long sheet-music strips make the vision call slow; shrink first.
		if w, h, ok := media.ImageSize(data); ok && (w > 1600 || h > 1600) {
			if small, terr := media.ThumbnailJPEG(ctx, data, 1600); terr == nil {
				data, mime = small, "image/jpeg"
			}
		}
		prompt := "如果这是简谱，逐行读出音高与时值（用 1-7 和 -），并注明调号和拍号；读不清的地方标“不确定”，不要猜。如果是其他图片，把里面的文字和关键内容读出来。"
		if h := strings.TrimSpace(args.Hint); h != "" {
			prompt = h
		}
		vctx, cancel := context.WithTimeout(ctx, 75*time.Second)
		defer cancel()
		out, err := b.client.ReadImageText(vctx, mime, data, prompt)
		if err != nil {
			slog.Warn("read_image failed", "url", args.URL, "error", err)
			return "读图超时或失败：换一张更清楚的图，或让用户直接发文字简谱。"
		}
		return truncateRunes(out, 4000)

	case "send_image":
		var args struct {
			URL     string `json:"url"`
			Expect  string `json:"expect"`
			Referer string `json:"referer"`
		}
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil || strings.TrimSpace(args.URL) == "" {
			return "参数错误：需要 url"
		}
		if strings.TrimSpace(args.Expect) == "" {
			return "参数错误：需要 expect（描述这张图应该展示什么）"
		}
		mime, data, err := b.images.Fetch(ctx, args.URL, strings.TrimSpace(args.Referer))
		if err != nil {
			return "发图失败：" + err.Error()
		}
		// Check the picture before sending it. Send a small thumbnail so a 1.5MB
		// original does not turn into a huge verification request.
		verifyMime, verifyData := mime, data
		if thumb, terr := media.ThumbnailJPEG(ctx, data, 512); terr == nil {
			verifyMime, verifyData = "image/jpeg", thumb
		}
		match, desc, verr := b.client.VerifyImage(ctx, verifyMime, verifyData, args.Expect)
		if verr != nil {
			slog.Warn("image verify failed, sending anyway", "error", verr)
		} else if !match {
			slog.Info("image rejected by verifier", "expect", args.Expect, "actual", desc)
			return "图片内容不符，未发送：" + desc
		} else {
			slog.Info("image verified", "expect", args.Expect, "actual", desc)
		}
		sender, ok := p.(core.ImageSender)
		if !ok {
			return "当前平台不支持发图"
		}
		if err := sender.SendImage(ctx, replyCtx, core.ImageAttachment{MimeType: mime, Data: data}); err != nil {
			return "发图失败：" + err.Error()
		}
		slog.Info("image sent", "url", args.URL, "mime", mime, "bytes", len(data))
		return "图片已发送"
	case "send_sticker":
		if b.stickers == nil || b.stickers.Count() == 0 {
			return "表情库还是空的"
		}
		var args struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal([]byte(tc.Arguments), &args)
		entry, data, ok := b.stickers.Find(args.Query)
		if !ok {
			return "没有可用的表情"
		}
		sender, ok := p.(core.ImageSender)
		if !ok {
			return "当前平台不支持发图"
		}
		if err := sender.SendImage(ctx, replyCtx, core.ImageAttachment{MimeType: entry.Mime, Data: data}); err != nil {
			return "发表情失败：" + err.Error()
		}
		label := entry.Label
		if label == "" {
			label = entry.ID
		}
		slog.Info("sticker sent", "label", entry.Label, "count", b.stickers.Count())
		return "已发送表情 " + label
	case "add_song":
		if !b.isAdmin(senderID) {
			return "只有管理员能加歌"
		}
		if strings.TrimSpace(b.songFile) == "" {
			return "曲库文件没配置（config.toml [sing] song_file）"
		}
		var args struct {
			Name      string  `json:"name"`
			Artist    string  `json:"artist"`
			BPM       float64 `json:"bpm"`
			Transpose int     `json:"transpose"`
			Notes     []struct {
				MIDI  float64 `json:"midi"`
				Beats float64 `json:"beats"`
				Lyric string  `json:"lyric"`
			} `json:"notes"`
		}
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
			return "参数错误：" + err.Error()
		}
		song := sing.Song{Name: strings.TrimSpace(args.Name), Artist: strings.TrimSpace(args.Artist), BPM: args.BPM, Transpose: args.Transpose}
		for _, n := range args.Notes {
			song.Notes = append(song.Notes, sing.Note{
				MIDI:  int(n.MIDI + 0.5),
				Beats: n.Beats,
				Lyric: strings.TrimSpace(n.Lyric),
			})
		}
		if err := sing.AddSong(b.songFile, song); err != nil {
			return "加歌失败：" + err.Error()
		}
		var seconds float64
		for _, n := range song.Notes {
			seconds += n.Beats * 60 / song.BPM
		}
		slog.Info("song added", "name", song.Name, "notes", len(song.Notes), "seconds", seconds)
		return fmt.Sprintf("加好了：《%s》，%d 个音，约 %.1f 秒。现在可以 /sing %s 试", song.Name, len(song.Notes), seconds, song.Name)
	case "omr_jianpu":
		if !b.isAdmin(senderID) {
			return "只有管理员能加歌"
		}
		if b.dolce == nil {
			return "识谱工具没配置（config.toml [sing] dolce_bin）"
		}
		if strings.TrimSpace(b.songFile) == "" {
			return "曲库文件没配置（config.toml [sing] song_file）"
		}
		var args struct {
			URL       string  `json:"url"`
			Title     string  `json:"title"`
			Artist    string  `json:"artist"`
			Key       string  `json:"key"`
			BPM       float64 `json:"bpm"`
			Transpose int     `json:"transpose"`
		}
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
			return "参数不对：" + err.Error()
		}
		url := strings.TrimSpace(args.URL)
		var data []byte
		switch {
		case url == "" || strings.EqualFold(url, "last") || strings.EqualFold(url, "attach") ||
			strings.EqualFold(url, "attachment") || url == "附件" || url == "群图":
			img, ok := b.recentImage(sessionKey, 1)
			if !ok {
				return "这个会话里还没收到过图片，没法识谱；让对方发一张简谱图，或给 http 直链"
			}
			data = img.data
		default:
			_, body, err := b.images.Fetch(ctx, url, "")
			if err != nil {
				return "下载简谱失败：" + err.Error()
			}
			data = body
		}
		path, cleanup, err := b.writeScoreImage(ctx, data)
		if err != nil {
			return "写临时图片失败：" + err.Error()
		}
		defer cleanup()
		xmlData, err := b.dolce.MusicXML(ctx, path)
		if err != nil {
			return "识谱失败：" + err.Error()
		}
		key := strings.TrimSpace(args.Key)
		bpm := args.BPM
		if bpm <= 0 || key == "" {
			if k, v := b.readScoreHeader(ctx, path); k != "" || v > 0 {
				if key == "" {
					key = k
				}
				if bpm <= 0 {
					bpm = v
				}
			}
		}
		song, err := sing.ParseMusicXML(xmlData, sing.MusicXMLOptions{Name: args.Title, Artist: args.Artist, BPM: bpm, Key: key})
		if err == nil {
			song.Transpose = args.Transpose
		}
		if err != nil {
			return "识谱结果解析失败：" + err.Error()
		}
		autoShift := 0
		if song.Transpose == 0 {
			if t := sanityTranspose(song); t != 0 {
				song.Transpose = t
				autoShift = t
			}
		}
		if err := sing.AddSong(b.songFile, song); err != nil {
			return "加歌失败：" + err.Error()
		}
		var seconds float64
		for _, n := range song.Notes {
			seconds += n.Beats * 60 / song.BPM
		}
		slog.Info("song omr", "name", song.Name, "notes", len(song.Notes), "seconds", seconds)
		midis := make([]int, 0, len(song.Notes))
		for _, n := range song.Notes {
			midis = append(midis, n.MIDI+song.Transpose)
		}
		sort.Ints(midis)
		median := ""
		if len(midis) > 0 {
			median = sing.MIDIName(midis[len(midis)/2])
		}
		auto := ""
		if autoShift != 0 {
			auto = fmt.Sprintf("（最高音越界，已自动移调 %+d）", autoShift)
		}
		return fmt.Sprintf("识谱完成：《%s》，%d 个音，约 %.1f 秒，中位音高 %s，最高 %s，transpose %d%s。直接 /sing %s 试；音高不对就调 transpose（男声谱常填 -12）",
			song.Name, len(song.Notes), seconds, median, sing.MIDIName(midis[len(midis)-1]), song.Transpose, auto, song.Name)
	case "edit_image":
		var args struct {
			Source  string    `json:"source"`
			Crop    []float64 `json:"crop"`
			Scale   float64   `json:"scale"`
			Sharpen bool      `json:"sharpen"`
			Format  string    `json:"format"`
			Expect  string    `json:"expect"`
		}
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
			return "参数错误：" + err.Error()
		}
		source := strings.TrimSpace(args.Source)
		if source == "" {
			source = "last"
		}
		var mime string
		var data []byte
		switch {
		case strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://"):
			var ferr error
			mime, data, ferr = b.images.Fetch(ctx, source, "")
			if ferr != nil {
				return "取图失败：" + ferr.Error()
			}
		case source == "last" || strings.HasPrefix(source, "last:"):
			n := 1
			if i := strings.Index(source, ":"); i >= 0 {
				v, perr := strconv.Atoi(source[i+1:])
				if perr != nil || v < 1 {
					return "参数错误：source 应为 last、last:N 或图片链接"
				}
				n = v
			}
			ci, ok := b.recentImage(sessionKey, n)
			if !ok {
				return "没找到最近的图片；让群里先发一张，或直接给图片直链"
			}
			mime, data = ci.mime, ci.data
		default:
			return "参数错误：source 应为 last、last:N 或图片链接"
		}
		var crop *[4]float64
		if args.Crop != nil {
			if len(args.Crop) != 4 {
				return "参数错误：crop 需要 4 个 0~1 的数"
			}
			box := [4]float64{args.Crop[0], args.Crop[1], args.Crop[2], args.Crop[3]}
			crop = &box
		}
		// Keep PNG/GIF sources as PNG so transparent stickers don't get a
		// black background from JPEG encoding.
		format := strings.ToLower(strings.TrimSpace(args.Format))
		if format == "" && (strings.Contains(mime, "png") || strings.Contains(mime, "gif")) {
			format = "png"
		}
		outMime, outData, err := media.EditImage(ctx, data, media.EditOptions{
			Crop: crop, Scale: args.Scale, Sharpen: args.Sharpen, Format: format,
		})
		if err != nil {
			return "处理失败：" + err.Error()
		}
		if expect := strings.TrimSpace(args.Expect); expect != "" {
			vm, vd := outMime, outData
			if thumb, terr := media.ThumbnailJPEG(ctx, outData, 512); terr == nil {
				vm, vd = "image/jpeg", thumb
			}
			match, desc, verr := b.client.VerifyImage(ctx, vm, vd, expect)
			if verr != nil {
				slog.Warn("edited image verify failed, sending anyway", "error", verr)
			} else if !match {
				return "处理后的图对不上，未发送：" + desc
			}
		}
		sender, ok := p.(core.ImageSender)
		if !ok {
			return "当前平台不支持发图"
		}
		if err := sender.SendImage(ctx, replyCtx, core.ImageAttachment{MimeType: outMime, Data: outData}); err != nil {
			return "发图失败：" + err.Error()
		}
		w, h, _ := media.ImageSize(outData)
		slog.Info("image edited", "source", source, "mime", outMime, "bytes", len(outData), "size", fmt.Sprintf("%dx%d", w, h))
		return fmt.Sprintf("图片已发送（%dx%d）", w, h)
	}
	return "未知工具：" + tc.Name
}

// rememberImages keeps the newest inbound pictures for each session so
// edit_image can refer back to "the last photo in this chat".
func (b *bot) rememberImages(sessionKey string, imgs []core.ImageAttachment) {
	const maxPerSession = 6
	const maxBytes = 8 << 20
	if len(imgs) == 0 {
		return
	}
	b.imgMu.Lock()
	defer b.imgMu.Unlock()
	if b.recentImages == nil {
		b.recentImages = make(map[string][]cachedImage)
	}
	list := b.recentImages[sessionKey]
	for _, img := range imgs {
		if len(img.Data) == 0 || len(img.Data) > maxBytes {
			continue
		}
		mime := img.MimeType
		if mime == "" {
			mime = "image/jpeg"
		}
		list = append(list, cachedImage{mime: mime, data: img.Data})
	}
	if len(list) > maxPerSession {
		list = list[len(list)-maxPerSession:]
	}
	b.recentImages[sessionKey] = list
}

// recentImage returns the n-th newest inbound picture (1 = newest).
func (b *bot) recentImage(sessionKey string, n int) (cachedImage, bool) {
	b.imgMu.Lock()
	defer b.imgMu.Unlock()
	list := b.recentImages[sessionKey]
	if n < 1 || n > len(list) {
		return cachedImage{}, false
	}
	return list[len(list)-n], true
}

// sendReply prefers voice when eligible, falling back to text.
func (b *bot) sendReply(ctx context.Context, p core.Platform, msg *core.Message, sess *chat.Session, reply string) bool {
	if !sess.VoiceOff && b.shouldVoice(p, msg, reply) {
		audio, format, err := b.tts.Synthesize(ctx, reply)
		if err == nil {
			if as, ok := p.(core.AudioSender); ok {
				if err := as.SendAudio(ctx, msg.ReplyCtx, audio, format); err == nil {
					slog.Info("voice reply", "session", msg.SessionKey, "bytes", len(audio))
					return true
				}
			}
		} else {
			slog.Warn("tts failed, falling back to text", "error", err)
		}
	}
	return p.Send(ctx, msg.ReplyCtx, reply) == nil
}

// relabelAllStickers re-tags every entry, ignoring existing labels.
func (b *bot) relabelAllStickers() {
	n := 0
	for _, e := range b.stickers.Entries() {
		entry, data, ok := b.stickers.Read(e.ID)
		if !ok || len(data) == 0 {
			continue
		}
		b.autoLabelSticker(entry.ID, core.ImageAttachment{
			MimeType: entry.Mime, Data: data, Label: entry.Label,
		})
		n++
	}
	slog.Info("stickers relabeled", "count", n)
}

// backfillStickerLabels tags older entries that only carry a generic QQ
// summary. A few per boot keeps the vision API from being flooded at startup.
func (b *bot) backfillStickerLabels() {
	const perBoot = 20
	n := 0
	for _, e := range b.stickers.Entries() {
		if n >= perBoot {
			break
		}
		if !needsAutoLabel(e.Label) {
			continue
		}
		entry, data, ok := b.stickers.Read(e.ID)
		if !ok || len(data) == 0 {
			continue
		}
		b.autoLabelSticker(entry.ID, core.ImageAttachment{
			MimeType: entry.Mime, Data: data, Label: entry.Label,
		})
		n++
	}
	if n > 0 {
		slog.Info("sticker labels backfilled", "count", n)
	}
}

// autoLabelSticker asks the vision model for a short tag and updates the entry.
func (b *bot) autoLabelSticker(id string, img core.ImageAttachment) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	label, err := b.describeSticker(ctx, img)
	if err != nil {
		slog.Warn("sticker label failed", "error", err)
		return
	}
	if b.stickers.SetLabel(id, label) {
		slog.Info("sticker labeled", "id", id, "label", label)
	}
}

// describeSticker labels one sticker. Animated GIFs go out as a keyframe strip
// so the model sees the motion instead of only frame 1; everything else keeps
// the plain 512px thumbnail path.
func (b *bot) describeSticker(ctx context.Context, img core.ImageAttachment) (string, error) {
	if strings.HasPrefix(img.MimeType, "image/gif") {
		sheet, animated, err := media.StickerKeyframes(img.Data, 4)
		if err != nil {
			slog.Warn("sticker keyframes failed", "error", err)
		} else if animated {
			return b.client.DescribeStickerSheet(ctx, sheet)
		}
	}
	mime, data := img.MimeType, img.Data
	if thumb, err := media.ThumbnailJPEG(ctx, data, 512); err == nil {
		mime, data = "image/jpeg", thumb
	}
	return b.client.DescribeImage(ctx, mime, data)
}

// needsAutoLabel reports whether the QQ summary is too generic to search by.
func needsAutoLabel(label string) bool {
	switch strings.TrimSpace(label) {
	case "", "[动画表情]", "[表情]", "[图片]":
		return true
	}
	return false
}

func (b *bot) shouldVoice(p core.Platform, msg *core.Message, reply string) bool {
	if b.tts == nil || !b.cfg.TTS.Enabled || !isGroupSession(msg.SessionKey) {
		return false
	}
	// Markers trigger actions and only run on the text path.
	if qq.HasActionMarkers(reply) {
		return false
	}
	// A game turn is a command for another bot: speech cannot carry the command
	// and drops the mention, so the whole game stays textual.
	if gp, ok := p.(core.GamePeerProvider); ok {
		if _, active := gp.GamePeer(msg.SessionKey); active {
			return false
		}
	}
	if b.cfg.TTS.MaxChars > 0 && len([]rune(reply)) > b.cfg.TTS.MaxChars {
		return false
	}
	if msg.FromVoice {
		return true
	}
	prob := b.cfg.TTS.Probability
	if prob <= 0 {
		return false
	}
	if prob >= 100 {
		return true
	}
	return rand.Intn(100) < prob
}

// handleCommand returns true when the message was a command and was answered.
// helpEntry is one row of /help: the overview uses usage+desc, /help <cmd>
// prints the longer detail. admin/group entries are hidden when they do not
// apply to the caller.
type helpEntry struct {
	section string
	usage   string
	desc    string
	detail  string
	aliases []string
	admin   bool
	group   bool
}

var helpEntries = []helpEntry{
	// 会话
	{section: "会话", usage: "/new", desc: "开一个新会话",
		detail: "用法：/new\n旧会话不删，还能用 /list 找回；人设和长期记忆会带过去。"},
	{section: "会话", usage: "/reset", desc: "清空当前会话的聊天记录",
		detail: "用法：/reset\n只清消息，人设和长期记忆保留，会话 ID 不变。"},
	{section: "会话", usage: "/list", desc: "列出所有会话", aliases: []string{"sessions"},
		detail: "用法：/list（也可以 /sessions）\n显示序号、ID、名字、消息条数和更新时间，▶ 是当前会话。"},
	{section: "会话", usage: "/switch <序号|ID|名字>", desc: "切换到另一个会话",
		detail: "用法：/switch 2、/switch s3 或 /switch 猜词局\n参数就是 /list 里的序号、会话 ID 或名字。"},
	{section: "会话", usage: "/name <新名字>", desc: "给当前会话改名", aliases: []string{"rename"},
		detail: "用法：/name 猜词局\n只改显示名，不影响会话 ID 和历史。"},
	{section: "会话", usage: "/abs", desc: "查看本群对话摘要", group: true,
		detail: "用法：/abs\n显示最近一次自动压缩生成的群聊摘要；消息超过 history_max_tokens 才会自动压缩，也可以用 /compress 立刻压一次。"},
	{section: "会话", usage: "/status", desc: "看当前会话和运行状态",
		detail: "用法：/status\n显示：会话、人设、消息条数、上次 prompt tokens、长期记忆、摘要、语音开关、模式、群身份、已运行时长。"},

	// 人设与提示词
	{section: "人设／提示词", usage: "/persona [名字]", desc: "查看或切换人设",
		detail: "用法：/persona 列出全部；/persona 猫娘 切换。\n切换会开新会话（旧人设的语气会串进来），长期记忆保留。别名：gf/girlfriend = 女朋友。"},
	{section: "人设／提示词", usage: "/reload", desc: "重读 prompts 目录（管理员）", admin: true,
		detail: "用法：/reload\n改完 core.md、groups、modes、personas 直接生效，不用重启；会话和对局状态不动。"},

	// 记忆
	{section: "记忆", usage: "/facts", desc: "查看长期记忆",
		detail: "用法：/facts\n长期记忆跨会话保留，最多 30 条。"},
	{section: "记忆", usage: "/remember <内容>", desc: "写一条长期记忆（管理员）", admin: true,
		detail: "用法：/remember 张氏喜欢简洁回答\n写满 30 条会挤掉最旧的一条。"},
	{section: "记忆", usage: "/forget <序号|内容>", desc: "删一条长期记忆（管理员）", admin: true,
		detail: "用法：/forget 2 按 /facts 的序号删；/forget 爹 删第一条包含「爹」的记忆。删不存在的会回「没找到这条记忆」。"},

	// 其他
	{section: "其他", usage: "/emo [关键词]", desc: "从表情库发一张表情",
		detail: "用法：/emo 随机发；/emo 无语 按标签挑。\n表情库自动收集群里发的表情和动图（GIF 会按关键帧打标签）。"},
	{section: "其他", usage: "/tts on|off", desc: "开关本会话的语音回复",
		detail: "用法：/tts 看状态；/tts off 之后只发文字。\n开关只影响当前会话并存盘；对局进行中强制文字。"},
	{section: "其他", usage: "/sing [序号或曲名]", desc: "点一首歌（会唱得很抽象）",
		detail: "用法：/sing 看曲库（带序号、标注是否已生成）；/sing 2 或 /sing 小星星 直接出歌。\n同名歌按「歌名 - 歌手」区分：只报歌名又有多个版本时，会列出候选让你选；也可以直接 /sing 歌名 - 歌手。曲库里没有的名字，会让 bot 先搜简谱图、用本地识谱引擎（Dolce）识别后加进曲库（只有管理员能加），识别不了再退回读图/文字谱。\n有 SoulX/DiffSinger 后端时是真正的歌声合成（SoulX 按谱面音高唱，DiffSinger 走 ONNX），没有就退化成逐字变调念唱；长短都能生成（长的会久一点），群内 60 秒冷却，失败会回文字。"},
	{section: "其他", usage: "/compress", desc: "立刻把旧消息压成摘要", aliases: []string{"compact"},
		detail: "用法：/compress\n不等 token 超限，直接把旧消息交给模型总结，保留最近若干条原文。"},
	{section: "其他", usage: "/help [命令]", desc: "命令列表或单条细节",
		detail: "用法：/help 看全部；/help mute 看某一条的用法、权限和示例。"},

	// 群聊
	{section: "群聊", usage: "/scope all|group|private", desc: "限定生效范围（管理员）", admin: true, group: true,
		detail: "用法：/scope 看当前；/scope group 只回群聊；/scope private 只回私聊；/scope all 都回。"},
	{section: "群聊", usage: "/mode normal|dict|dark", desc: "切换行为模式（管理员）", admin: true, group: true,
		detail: "用法：/mode 看当前；/mode dict 独裁；/mode dark 黑暗（不说脏话就禁言）。\n切模式会给所有受管群排一次新会话。"},
	{section: "群聊", usage: "/game [end]", desc: "查看或结束与其他 bot 的对局（管理员）", admin: true, group: true,
		detail: "用法：/game 看对手和剩余时间；/game end 手动结束。\n对局靠回复里 @ 对方，或 [game:start:QQ] 开局。"},
	{section: "群聊", usage: "/bots", desc: "看学到的其他机器人命令（管理员）", admin: true, group: true,
		detail: "用法：/bots\n显示自动学到的别的 bot 会什么命令：谁被 @ 之后用了哪条斜杠命令。每个 bot 的命令都去重保留，越新的排越前；结果存盘、重启不丢，也会随当前消息一并给模型参考。"},

	// 管理
	{section: "管理", usage: "/mute <QQ> [分钟]", desc: "禁言群成员（管理员）", admin: true, group: true,
		detail: "用法：/mute 3432346905 5\n只在开了管理的群生效；默认 10 分钟，最多 10 分钟；动不了群主和管理员。"},
	{section: "管理", usage: "/unmute <QQ>", desc: "解除禁言（管理员）", admin: true, group: true,
		detail: "用法：/unmute 3432346905\n同样只在开了管理的群生效。"},
}

func helpOverview(admin, group bool) string {
	var sb strings.Builder
	sb.WriteString("命令用法（/help <命令> 看细节）：\n")
	section := ""
	for _, e := range helpEntries {
		if e.admin && !admin || e.group && !group {
			continue
		}
		if e.section != section {
			section = e.section
			sb.WriteString("\n【" + section + "】\n")
		}
		fmt.Fprintf(&sb, "%s — %s\n", e.usage, e.desc)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func helpDetail(arg string, admin, group bool) (string, bool) {
	name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(arg), "/")))
	for _, e := range helpEntries {
		if e.admin && !admin || e.group && !group {
			continue
		}
		cmdName := strings.TrimPrefix(strings.Fields(e.usage)[0], "/")
		match := name == cmdName
		for _, a := range e.aliases {
			if name == a {
				match = true
			}
		}
		if match {
			return e.usage + "\n" + e.detail, true
		}
	}
	return "", false
}

// handleSing renders a built-in song in the background and sends it as a
// QQ voice message. Rendering takes tens of seconds, so the command acks first.
func (b *bot) handleSing(ctx context.Context, p core.Platform, msg *core.Message) bool {
	if !b.isAdmin(msg.UserID) {
		_ = p.Reply(ctx, msg.ReplyCtx, "点歌只有管理员能用，想听歌去找管理员。")
		return true
	}
	if b.singer == nil {
		_ = p.Reply(ctx, msg.ReplyCtx, "唱歌没开：tts.enabled 要是 true，机器上还得有 ffmpeg。")
		return true
	}
	if err := sing.ReloadCatalog(); err != nil {
		slog.Warn("sing: song file reload failed", "error", err)
	}
	names := b.singer.Songs()
	arg := strings.TrimSpace(strings.TrimPrefix(msg.Content, "/sing"))
	if arg == "" {
		_ = p.Reply(ctx, msg.ReplyCtx, "点歌：/sing <序号或歌名>\n"+b.songListText())
		return true
	}
	if n, err := strconv.Atoi(arg); err == nil {
		if n < 1 || n > len(names) {
			_ = p.Reply(ctx, msg.ReplyCtx, fmt.Sprintf("序号只有 1~%d，发 /sing 看曲库", len(names)))
			return true
		}
		arg = names[n-1]
	}
	song, ok := sing.Find(arg)
	if !ok {
		if matches := sing.Matches(arg); len(matches) > 1 {
			var sb strings.Builder
			fmt.Fprintf(&sb, "《%s》有好几个版本：\n", arg)
			for _, m := range matches {
				fmt.Fprintf(&sb, "- %s\n", m.Label())
			}
			sb.WriteString("发 /sing 歌名 - 歌手 选一个；也可以先 /sing 看全部序号再按序号点")
			_ = p.Reply(ctx, msg.ReplyCtx, sb.String())
			return true
		}
		_ = p.Reply(ctx, msg.ReplyCtx, fmt.Sprintf("曲库里没有《%s》，我去找谱子，找到就加进曲库；找不到会直说。", arg))
		msg.Content = fmt.Sprintf("我想点《%s》，但曲库里没有。帮我找这首歌的简谱加进去："+
			"先 image_search「%s 简谱 歌词」找干净的歌词简谱图片（六线谱、吉他谱、古筝谱、钢琴双手谱一律不要）；"+
			"找到图直接用 omr_jianpu 识谱加进曲库，它比 read_image 准；只有 omr_jianpu 不可用或图太糊时，才用 read_image 读成音符再 add_song。"+
			"找不到可靠谱子就直说找不到，不要编。", arg, arg)
		return false
	}

	cooldown := time.Duration(b.cfg.Sing.CooldownSecs) * time.Second
	if cooldown <= 0 {
		cooldown = 60 * time.Second
	}
	b.singMu.Lock()
	if b.singBusy {
		b.singMu.Unlock()
		_ = p.Reply(ctx, msg.ReplyCtx, "上一首还在录，等它唱完")
		return true
	}
	if last, seen := b.singLast[msg.SessionKey]; seen {
		if wait := cooldown - time.Since(last); wait > 0 {
			b.singMu.Unlock()
			_ = p.Reply(ctx, msg.ReplyCtx, fmt.Sprintf("刚唱过，%d 秒后再点", int(wait.Seconds())+1))
			return true
		}
	}
	b.singBusy = true
	if b.singLast == nil {
		b.singLast = map[string]time.Time{}
	}
	b.singMu.Unlock()

	replyCtx := msg.ReplyCtx
	sessionKey := msg.SessionKey
	_ = p.Reply(ctx, msg.ReplyCtx, fmt.Sprintf("在录《%s》了，等几十秒 🐋", song.Label()))
	go func() {
		defer func() {
			b.singMu.Lock()
			b.singBusy = false
			b.singMu.Unlock()
		}()
		// Long songs take longer: chunks render sequentially, and slower
		// execution providers (e.g. DirectML) need more headroom.
		limit := 10 * time.Minute
		if need := time.Duration(sing.Duration(song)*4)*time.Second + 5*time.Minute; need > limit {
			limit = need
		}
		bg, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		slog.Info("sing: rendering", "song", song.Label(), "seconds", sing.Duration(song), "limit", limit)
		audio, err := b.singer.Render(bg, song.Label())
		fellBack := false
		if err != nil && b.singFallback != nil {
			slog.Warn("sing: diffsinger failed, falling back", "song", song.Name, "error", err)
			audio, err = b.singFallback.Render(bg, song.Label())
			fellBack = err == nil
		}
		if err != nil {
			slog.Warn("sing: render failed", "song", song.Name, "error", err)
			_ = p.Reply(context.Background(), replyCtx, "唱劈了："+err.Error())
			return
		}
		if fellBack {
			_ = p.Reply(context.Background(), replyCtx, "B 后端没起来，先用念唱版顶一下 🐋")
		}
		sender, ok := p.(core.AudioSender)
		if !ok {
			_ = p.Reply(context.Background(), replyCtx, "这个平台发不了语音")
			return
		}
		if err := sender.SendAudio(context.Background(), replyCtx, audio, "mp3"); err != nil {
			slog.Warn("sing: send failed", "error", err)
			_ = p.Reply(context.Background(), replyCtx, "录好了但没发出去："+err.Error())
			return
		}
		b.singMu.Lock()
		b.singLast[sessionKey] = time.Now()
		b.singMu.Unlock()
		slog.Info("sing: sent", "song", song.Label())
	}()
	return true
}

// songCacher is implemented by backends that can tell whether a song is
// already rendered on disk.
type songCacher interface {
	Cached(name string) bool
}

func (b *bot) songListText() string {
	names := b.singer.Songs()
	cacher, hasCache := b.singer.(songCacher)
	var sb strings.Builder
	for i, name := range names {
		fmt.Fprintf(&sb, "%d. %s", i+1, name)
		if hasCache && cacher.Cached(name) {
			sb.WriteString("（已生成）")
		}
		if i < len(names)-1 {
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

func (b *bot) handleCommand(ctx context.Context, p core.Platform, msg *core.Message, sess *chat.Session, cmd string) bool {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "abs":
		if !isGroupSession(msg.SessionKey) {
			_ = p.Reply(ctx, msg.ReplyCtx, "摘要只在群聊里有，私聊没有群摘要。")
			return true
		}
		summary := strings.TrimSpace(sess.Summary)
		if summary == "" {
			_ = p.Reply(ctx, msg.ReplyCtx, "本群还没有摘要——聊天超过上下文上限自动压缩时才会生成，也可以 /compress 立刻压一次。")
			return true
		}
		_ = p.Reply(ctx, msg.ReplyCtx, "本群对话摘要：\n"+summary)
		return true
	case "new":
		ns, err := b.store.NewSession(msg.SessionKey, "")
		if err != nil {
			_ = p.Reply(ctx, msg.ReplyCtx, "开会话失败："+err.Error())
			return true
		}
		ns.Persona = sess.Persona
		ns.Facts = sess.Facts
		_ = b.store.Save(ns)
		_ = p.Reply(ctx, msg.ReplyCtx,
			fmt.Sprintf("新会话 %s 开好了 🐋（/list 查看，/switch 切换）", ns.ID))
		return true
	case "reset":
		b.store.Reset(sess)
		_ = b.store.Save(sess)
		_ = p.Reply(ctx, msg.ReplyCtx, "当前会话已清空 🐋")
		return true
	case "reload":
		if !b.isAdmin(msg.UserID) {
			_ = p.Reply(ctx, msg.ReplyCtx, "只有管理员能重载提示词")
			return true
		}
		fresh, err := chat.LoadPrompts(b.cfg.Chat.PromptsDir)
		if err != nil {
			_ = p.Reply(ctx, msg.ReplyCtx, "重载失败："+err.Error())
			return true
		}
		b.promptsMu.Lock()
		b.prompts = fresh
		b.promptsMu.Unlock()
		slog.Info("prompts reloaded", "personas", len(fresh.Personas),
			"groups", len(fresh.Groups), "modes", len(fresh.Modes))
		_ = p.Reply(ctx, msg.ReplyCtx, fmt.Sprintf(
			"提示词已重载：人设 %d、群设定 %d、模式 %d 🐋",
			len(fresh.Personas), len(fresh.Groups), len(fresh.Modes)))
		return true
	case "help":
		admin := b.isAdmin(msg.UserID)
		group := isGroupSession(msg.SessionKey)
		arg := strings.TrimSpace(strings.TrimPrefix(cmd, fields[0]))
		if arg == "" {
			_ = p.Reply(ctx, msg.ReplyCtx, helpOverview(admin, group))
			return true
		}
		if detail, ok := helpDetail(arg, admin, group); ok {
			_ = p.Reply(ctx, msg.ReplyCtx, detail)
		} else {
			_ = p.Reply(ctx, msg.ReplyCtx, "没有这条命令："+strings.TrimPrefix(arg, "/"))
		}
		return true
	case "status":
		label := "会话 " + sess.ID
		if sess.Name != "" {
			label += "「" + sess.Name + "」"
		}
		parts := []string{label, "人设 " + sess.Persona,
			fmt.Sprintf("消息 %d 条", len(sess.Messages))}
		if sess.LastPromptTokens > 0 {
			parts = append(parts, fmt.Sprintf("上次 prompt %d tokens", sess.LastPromptTokens))
		}
		parts = append(parts, fmt.Sprintf("长期记忆 %d 条", len(sess.Facts)))
		if sess.Summary != "" {
			parts = append(parts, fmt.Sprintf("摘要 %d 字", len([]rune(sess.Summary))))
		} else {
			parts = append(parts, "摘要 无")
		}
		voice := "开"
		if sess.VoiceOff {
			voice = "关"
		}
		parts = append(parts, "语音 "+voice)
		if csp, ok := p.(core.ChatStateProvider); ok {
			st := csp.ChatState(msg.SessionKey)
			mode := "正常"
			if st.Dictator {
				mode = "独裁"
			} else if st.Dark {
				mode = "黑暗"
			}
			parts = append(parts, "模式 "+mode)
			role := map[string]string{"owner": "群主", "admin": "管理员", "member": "普通成员"}[st.Role]
			if role != "" {
				parts = append(parts, "身份 "+role)
			}
		}
		parts = append(parts, "已运行 "+time.Since(core.StartTime).Round(time.Minute).String())
		_ = p.Reply(ctx, msg.ReplyCtx, strings.Join(parts, "｜"))
		return true
	case "sing":
		return b.handleSing(ctx, p, msg)
	case "tts":
		arg := ""
		if len(fields) > 1 {
			arg = strings.ToLower(fields[1])
		}
		switch arg {
		case "":
			state := "开"
			if sess.VoiceOff {
				state = "关"
			}
			_ = p.Reply(ctx, msg.ReplyCtx, fmt.Sprintf(
				"语音：%s（概率 %d%%，超过 %d 字或带动作标记时发文字）",
				state, b.cfg.TTS.Probability, b.cfg.TTS.MaxChars))
		case "on":
			if b.tts == nil || !b.cfg.TTS.Enabled {
				_ = p.Reply(ctx, msg.ReplyCtx, "TTS 没在配置里开，先把 tts.enabled 打开")
				return true
			}
			sess.VoiceOff = false
			_ = b.store.Save(sess)
			_ = p.Reply(ctx, msg.ReplyCtx, "语音开了 🐋")
		case "off":
			sess.VoiceOff = true
			_ = b.store.Save(sess)
			_ = p.Reply(ctx, msg.ReplyCtx, "语音关了，只发文字")
		default:
			_ = p.Reply(ctx, msg.ReplyCtx, "用法：/tts on 或 /tts off")
		}
		return true
	case "compress", "compact":
		if b.compressor == nil {
			_ = p.Reply(ctx, msg.ReplyCtx, "没配压缩，history_max_tokens 是 0")
			return true
		}
		before := len(sess.Messages)
		changed, err := b.compressor.Force(ctx, sess)
		if err != nil {
			_ = p.Reply(ctx, msg.ReplyCtx, "压缩失败："+err.Error())
			return true
		}
		if !changed {
			_ = p.Reply(ctx, msg.ReplyCtx, fmt.Sprintf(
				"只有 %d 条，保留最近 %d 条，没什么可压的", before, b.cfg.Chat.KeepRecentMessages))
			return true
		}
		_ = b.store.Save(sess)
		_ = p.Reply(ctx, msg.ReplyCtx, fmt.Sprintf(
			"压好了：%d → %d 条，摘要 %d 字", before, len(sess.Messages), len([]rune(sess.Summary))))
		return true
	case "mute":
		if !b.isAdmin(msg.UserID) {
			_ = p.Reply(ctx, msg.ReplyCtx, "只有管理员能禁言")
			return true
		}
		if len(fields) < 2 {
			_ = p.Reply(ctx, msg.ReplyCtx, "用法：/mute <QQ号> [分钟]")
			return true
		}
		minutes := 0
		if len(fields) > 2 {
			minutes, _ = strconv.Atoi(fields[2])
		}
		mod, ok := p.(core.Moderator)
		if !ok {
			_ = p.Reply(ctx, msg.ReplyCtx, "这个平台不能直接禁言")
			return true
		}
		if err := mod.Mute(ctx, msg.ReplyCtx, fields[1], minutes); err != nil {
			_ = p.Reply(ctx, msg.ReplyCtx, "禁言失败："+err.Error())
			return true
		}
		_ = p.Reply(ctx, msg.ReplyCtx, "已禁言 "+fields[1])
		return true
	case "unmute":
		if !b.isAdmin(msg.UserID) {
			_ = p.Reply(ctx, msg.ReplyCtx, "只有管理员能解禁")
			return true
		}
		if len(fields) < 2 {
			_ = p.Reply(ctx, msg.ReplyCtx, "用法：/unmute <QQ号>")
			return true
		}
		mod, ok := p.(core.Moderator)
		if !ok {
			_ = p.Reply(ctx, msg.ReplyCtx, "这个平台不能直接解禁")
			return true
		}
		if err := mod.Unmute(ctx, msg.ReplyCtx, fields[1]); err != nil {
			_ = p.Reply(ctx, msg.ReplyCtx, "解禁失败："+err.Error())
			return true
		}
		_ = p.Reply(ctx, msg.ReplyCtx, "已解禁 "+fields[1])
		return true
	case "list", "sessions":
		infos := b.store.List(msg.SessionKey)
		var sb strings.Builder
		for i, info := range infos {
			mark := "  "
			if info.ID == sess.ID {
				mark = "▶ "
			}
			name := ""
			if info.Name != "" {
				name = "「" + info.Name + "」"
			}
			fmt.Fprintf(&sb, "%s%d. %s%s · %d 条 · %s\n",
				mark, i+1, info.ID, name, info.Messages, info.UpdatedAt.Format("01-02 15:04"))
		}
		_ = p.Reply(ctx, msg.ReplyCtx, "会话列表：\n"+strings.TrimSpace(sb.String()))
		return true
	case "switch":
		if len(fields) < 2 {
			_ = p.Reply(ctx, msg.ReplyCtx, "用法：/switch 序号|会话ID|名称")
			return true
		}
		ns, err := b.store.Switch(msg.SessionKey, strings.Join(fields[1:], " "))
		if err != nil {
			_ = p.Reply(ctx, msg.ReplyCtx, err.Error())
			return true
		}
		_ = p.Reply(ctx, msg.ReplyCtx,
			fmt.Sprintf("已切到会话 %s（%d 条消息）🐋", ns.ID, len(ns.Messages)))
		return true
	case "name":
		if len(fields) < 2 {
			_ = p.Reply(ctx, msg.ReplyCtx, "用法：/name 会话名称")
			return true
		}
		if err := b.store.Rename(sess, strings.Join(fields[1:], " ")); err != nil {
			_ = p.Reply(ctx, msg.ReplyCtx, "改名失败："+err.Error())
			return true
		}
		_ = p.Reply(ctx, msg.ReplyCtx, "改名好了 🐋")
		return true
	case "persona":
		if len(fields) < 2 {
			_ = p.Reply(ctx, msg.ReplyCtx, "可用人设："+strings.Join(b.promptsSnapshot().PersonaNames(), "、"))
			return true
		}
		name := fields[1]
		if _, ok := b.promptsSnapshot().Personas[name]; !ok {
			_ = p.Reply(ctx, msg.ReplyCtx, "没有这个人设："+name)
			return true
		}
		sess.Persona = name
		// Old turns were written in the previous persona's voice and would keep
		// leaking into answers, so a switch starts a clean conversation.
		b.store.Reset(sess)
		_ = b.store.Save(sess)
		_ = p.Reply(ctx, msg.ReplyCtx, "好，切到 "+name+" 了 🐋")
		return true
	case "emo":
		if b.stickers == nil || b.stickers.Count() == 0 {
			_ = p.Reply(ctx, msg.ReplyCtx, "表情库还是空的，等群友发表情")
			return true
		}
		entries := b.stickers.Entries()
		if len(fields) == 1 {
			const maxList = 100
			var sb strings.Builder
			fmt.Fprintf(&sb, "表情库（%d 张）：\n", len(entries))
			for i, e := range entries {
				if i >= maxList {
					fmt.Fprintf(&sb, "…共 %d 张，只显示前 %d 条\n", len(entries), maxList)
					break
				}
				label := e.Label
				if label == "" {
					label = "未标注"
				}
				fmt.Fprintf(&sb, "%d. %s\n", i+1, label)
			}
			sb.WriteString("用 /emo 序号、/emo 标签 或 /emo rand 发送")
			_ = p.Reply(ctx, msg.ReplyCtx, strings.TrimSpace(sb.String()))
			return true
		}
		query := strings.Join(fields[1:], " ")
		var hit stickers.Entry
		found := false
		switch {
		case strings.EqualFold(query, "rand") || query == "随机":
			hit, found = entries[rand.Intn(len(entries))], true
		default:
			if n, err := strconv.Atoi(query); err == nil {
				if n >= 1 && n <= len(entries) {
					hit, found = entries[n-1], true
				}
			} else {
				for _, e := range entries {
					if strings.Contains(strings.ToLower(e.Label), strings.ToLower(query)) {
						hit, found = e, true
						break
					}
				}
			}
		}
		if !found {
			_ = p.Reply(ctx, msg.ReplyCtx, "没有这个表情，发 /emo 看看清单")
			return true
		}
		entry, data, ok := b.stickers.Read(hit.ID)
		if !ok {
			_ = p.Reply(ctx, msg.ReplyCtx, "这个表情文件丢了，换一个吧")
			return true
		}
		sender, ok := p.(core.ImageSender)
		if !ok {
			_ = p.Reply(ctx, msg.ReplyCtx, "当前平台不支持发图")
			return true
		}
		if err := sender.SendImage(ctx, msg.ReplyCtx, core.ImageAttachment{MimeType: entry.Mime, Data: data}); err != nil {
			_ = p.Reply(ctx, msg.ReplyCtx, "发表情失败："+err.Error())
			return true
		}
		slog.Info("emo sent", "label", entry.Label, "id", entry.ID)
		return true
	case "facts":
		if len(sess.Facts) == 0 {
			_ = p.Reply(ctx, msg.ReplyCtx, "还没有长期记忆")
			return true
		}
		var sb strings.Builder
		for i, f := range sess.Facts {
			fmt.Fprintf(&sb, "%d. %s\n", i+1, f)
		}
		_ = p.Reply(ctx, msg.ReplyCtx, strings.TrimSpace(sb.String()))
		return true
	case "remember":
		if !b.isAdmin(msg.UserID) {
			_ = p.Reply(ctx, msg.ReplyCtx, "只有管理员能写长期记忆")
			return true
		}
		fact := strings.TrimSpace(strings.TrimPrefix(cmd, "remember"))
		if fact == "" {
			_ = p.Reply(ctx, msg.ReplyCtx, "用法：/remember 要记住的事")
			return true
		}
		for _, f := range sess.Facts {
			if f == fact {
				_ = p.Reply(ctx, msg.ReplyCtx, "这条已经记过了")
				return true
			}
		}
		sess.Facts = append(sess.Facts, fact)
		if len(sess.Facts) > 30 {
			sess.Facts = sess.Facts[len(sess.Facts)-30:]
		}
		_ = b.store.SaveFacts(msg.SessionKey, sess.Facts)
		_ = p.Reply(ctx, msg.ReplyCtx, "记下了 🐋")
		return true
	case "forget":
		if !b.isAdmin(msg.UserID) {
			_ = p.Reply(ctx, msg.ReplyCtx, "只有管理员能改长期记忆")
			return true
		}
		arg := strings.TrimSpace(strings.TrimPrefix(cmd, "forget"))
		if arg == "" {
			_ = p.Reply(ctx, msg.ReplyCtx, "用法：/forget 序号或内容")
			return true
		}
		if n, err := parseInt(arg); err == nil && n >= 1 && n <= len(sess.Facts) {
			sess.Facts = append(sess.Facts[:n-1], sess.Facts[n:]...)
			_ = b.store.SaveFacts(msg.SessionKey, sess.Facts)
			_ = p.Reply(ctx, msg.ReplyCtx, "忘了 🐋")
			return true
		}
		kept := sess.Facts[:0]
		removed := false
		for _, f := range sess.Facts {
			if !removed && strings.Contains(f, arg) {
				removed = true
				continue
			}
			kept = append(kept, f)
		}
		sess.Facts = kept
		_ = b.store.SaveFacts(msg.SessionKey, sess.Facts)
		if removed {
			_ = p.Reply(ctx, msg.ReplyCtx, "忘了 🐋")
		} else {
			_ = p.Reply(ctx, msg.ReplyCtx, "没找到这条记忆")
		}
		return true
	}
	return false
}

// promptsSnapshot returns the active prompt set. /reload swaps the pointer
// under promptsMu; the maps themselves are never mutated after a load.
func (b *bot) promptsSnapshot() *chat.Prompts {
	b.promptsMu.RLock()
	defer b.promptsMu.RUnlock()
	return b.prompts
}

func (b *bot) isAdmin(userID string) bool {
	for _, id := range strings.Split(b.cfg.QQ.AdminIDs, ",") {
		if strings.TrimSpace(id) == userID {
			return true
		}
	}
	return false
}

func (b *bot) startCron(p core.Platform, jobs []CronJob) *cron.Cron {
	if len(jobs) == 0 {
		return nil
	}
	c := cron.New()
	for _, job := range jobs {
		job := job
		if job.Cron == "" || job.GroupID == 0 || (job.Prompt == "" && job.Message == "") {
			continue
		}
		if _, err := c.AddFunc(job.Cron, func() { b.runCron(p, job) }); err != nil {
			slog.Error("cron: invalid schedule", "cron", job.Cron, "error", err)
			continue
		}
		slog.Info("cron registered", "cron", job.Cron, "group", job.GroupID, "prompt", job.Prompt)
	}
	c.Start()
	return c
}

func (b *bot) runCron(p core.Platform, job CronJob) {
	sessionKey := fmt.Sprintf("qq:g:%d", job.GroupID)
	reconstructor, ok := p.(core.ReplyContextReconstructor)
	if !ok {
		slog.Error("cron: platform cannot reconstruct reply context")
		return
	}
	replyCtx, err := reconstructor.ReconstructReplyCtx(sessionKey)
	if err != nil {
		slog.Error("cron: reply context", "error", err, "session", sessionKey)
		return
	}
	if job.Message != "" {
		content := job.Message
		if job.At != 0 {
			content = fmt.Sprintf("[at:%d] %s", job.At, content)
		}
		slog.Info("cron firing literal message", "group", job.GroupID, "message", job.Message)
		if err := p.Send(context.Background(), replyCtx, content); err != nil {
			slog.Error("cron: send", "error", err, "group", job.GroupID)
		}
		return
	}
	if job.Persona != "" {
		if sess, err := b.store.Load(sessionKey); err == nil {
			sess.Persona = job.Persona
			_ = b.store.Save(sess)
		}
	}
	slog.Info("cron firing", "group", job.GroupID, "prompt", job.Prompt)
	b.handle(p, &core.Message{
		SessionKey: sessionKey,
		UserID:     "cron",
		UserName:   "定时任务",
		Content:    job.Prompt,
		ReplyCtx:   replyCtx,
	})
}

func isGroupSession(sessionKey string) bool {
	parts := strings.Split(sessionKey, ":")
	return len(parts) == 3 && parts[0] == "qq"
}

// digestPrefix begins a buffered group backlog (see qq's flushBuffer). Every line
// inside it already carries its own "昵称(QQ): " head, so re-attributing the whole
// blob to whoever triggered the flush would be wrong.
const digestPrefix = "以下是你上次回复之后的群聊记录"

// renderUserLine turns one stored user turn back into a model-readable line.
func renderUserLine(name, userID, text string, images int) string {
	if strings.HasPrefix(text, digestPrefix) {
		return text
	}
	line := fmt.Sprintf("%s(%s): %s", name, userID, text)
	if images > 0 && !strings.Contains(text, "[图片]") {
		line += " [图片]"
	}
	return line
}

// controlMarkerRE matches the bracketed directives the QQ adapter consumes when
// sending a reply (emoji reactions, moderation, recall, games). Mentions are
// deliberately kept: the model learns the mention habit from its own history,
// and a game turn recorded without [at:QQ] teaches it to drop the next one.
var controlMarkerRE = regexp.MustCompile(`\[(?:emoji:\d+|mute:\d+:\d+|unmute:\d+|setadmin:\d+|unsetadmin:\d+|recall|game:start:\d+|game:end)\]`)

var spaceRunsRE = regexp.MustCompile(`[ \t]{2,}`)

// slashCommandLineRE matches a line that starts with a slash command, which is
// what a bot-peer game expects as its answer.
var slashCommandLineRE = regexp.MustCompile(`(?m)^\s*/`)

// gameCommandLineRE matches a line whose head is a slash command, optionally
// behind the [at:QQ] mention the peer reads first.
var gameCommandLineRE = regexp.MustCompile(`^(?:\[at:\d+\]\s*)?/`)

// gameCommandTokenRE finds a game command anywhere in a line.
var gameCommandTokenRE = regexp.MustCompile(`/(?:我猜|猜|结束)`)

// gameCommandOnly drops the analysis the model likes to put in front of a guess
// while a peer game runs. The other bot parses the command from the head of the
// message, so "R、A、T 都在…\n\n[at:…] /我猜单词是 trace" is read as chatter and
// the turn is wasted. When a turn carries a command it is reduced to that
// command alone; ordinary chatter is left untouched.
func gameCommandOnly(p core.Platform, sessionKey, reply string) string {
	gp, ok := p.(core.GamePeerProvider)
	if !ok {
		return reply
	}
	if _, active := gp.GamePeer(sessionKey); !active {
		return reply
	}
	kept := make([]string, 0, 2)
	for _, line := range strings.Split(reply, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case gameCommandLineRE.MatchString(line):
			kept = append(kept, line)
		case strings.Contains(line, "[at:") && strings.Contains(line[strings.Index(line, "[at:"):], "/"):
			kept = append(kept, line[strings.Index(line, "[at:"):])
		case gameCommandTokenRE.MatchString(line):
			kept = append(kept, strings.TrimSpace(line[gameCommandTokenRE.FindStringIndex(line)[0]:]))
		}
	}
	if len(kept) == 0 {
		return reply
	}
	return strings.Join(kept, "\n")
}

// ensureGameMention keeps a bot-peer game playable. Later guesses sometimes lose
// the [at:QQ] prefix the peer needs to route the command; without it the peer
// silently ignores the turn and the game stalls. Only command lines are
// addressed, so ordinary chatter during a game is left alone.
func ensureGameMention(p core.Platform, sessionKey, reply string) string {
	gp, ok := p.(core.GamePeerProvider)
	if !ok {
		return reply
	}
	peer, active := gp.GamePeer(sessionKey)
	if !active || peer == 0 {
		return reply
	}
	if qq.HasMention(reply) || !slashCommandLineRE.MatchString(reply) {
		return reply
	}
	return fmt.Sprintf("[at:%d] %s", peer, reply)
}

// stripControlMarkers removes those directives before a reply is stored as
// history: the transport already acted on them, and leaving them in invites the
// model to keep copying its own markup into later turns.
func stripControlMarkers(text string) string {
	out := controlMarkerRE.ReplaceAllString(text, "")
	out = spaceRunsRE.ReplaceAllString(out, " ")
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// stateLine renders the per-message state marker: the bot's rank and mode in
// this conversation, its dictator mood, and the current clock. It goes at the
// front of the current user message (never in the system prompt) so the system
// + history prefix stays cacheable across turns.
func stateLine(sessionKey string, st core.ChatState, mood string, now time.Time) string {
	var parts []string
	if isGroupSession(sessionKey) {
		label := map[string]string{
			"owner": "群主", "admin": "群管理员", "member": "普通群成员",
		}[st.Role]
		if label == "" {
			label = "普通群成员"
		}
		parts = append(parts, "身份="+label)
		mode := "正常"
		if st.Dictator {
			mode = "独裁"
		} else if st.Dark {
			mode = "黑暗"
		}
		parts = append(parts, "模式="+mode)
		if st.Dictator {
			if mood == "" {
				mood = "一般"
			}
			parts = append(parts, "心情="+mood)
		}
	} else {
		parts = append(parts, "场景=私聊")
	}
	weekdays := [...]string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}
	parts = append(parts, "现在="+now.Format("2006-01-02 15:04")+" "+weekdays[now.Weekday()])
	return "[状态：" + strings.Join(parts, "｜") + "]"
}

// groupIDOf extracts the numeric group id from a qq group session key.
func groupIDOf(sessionKey string) (int64, bool) {
	parts := strings.Split(sessionKey, ":")
	if len(parts) != 3 || parts[0] != "qq" {
		return 0, false
	}
	raw := parts[1]
	if raw == "g" {
		raw = parts[2]
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil
}

// groupKey maps a session key to the prompts/groups/<key>.md lookup.
func groupKey(sessionKey string) string {
	parts := strings.Split(sessionKey, ":")
	if len(parts) == 3 && parts[0] == "qq" {
		if parts[1] == "g" {
			return parts[2]
		}
		return parts[1]
	}
	return "private"
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func parseInt(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

// readScoreHeader reads the printed key ("1=A") and tempo ("♩=65") from the
// top of a score image. OMR output has no tempo, and its key is always C.
func (b *bot) readScoreHeader(ctx context.Context, imagePath string) (string, float64) {
	ffmpeg := strings.TrimSpace(b.cfg.Sing.FFmpeg)
	if ffmpeg == "" {
		ffmpeg, _ = exec.LookPath("ffmpeg")
	}
	if ffmpeg == "" {
		return "", 0
	}
	top := strings.TrimSuffix(imagePath, filepath.Ext(imagePath)) + "-head.jpg"
	headCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(headCtx, ffmpeg, "-y", "-loglevel", "error", "-i", imagePath,
		"-vf", "crop=iw:ih*0.25:0:0", "-frames:v", "1", top)
	if err := cmd.Run(); err != nil {
		return "", 0
	}
	defer os.Remove(top)
	data, err := os.ReadFile(top)
	if err != nil {
		return "", 0
	}
	text, err := b.client.ReadImageText(headCtx, "image/jpeg", data,
		"这是乐谱顶部。找出调号（形如 1=A、1=G）和速度（形如 ♩=65）。只回答「1=X N」这样一行，找不到就回答 none。")
	if err != nil {
		return "", 0
	}
	return parseScoreHeader(text)
}

func parseScoreHeader(text string) (string, float64) {
	key := ""
	if m := regexp.MustCompile(`(?i)1\s*[=＝]\s*([A-G][#♯b♭]?)`).FindStringSubmatch(text); m != nil {
		acc := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(m[1][1:]), "♭", "b"), "♯", "#")
		key = "1=" + strings.ToUpper(m[1][:1]) + acc
	}
	bpm := 0
	if m := regexp.MustCompile(`(?:♩|q|BPM)\s*[=＝]?\s*([4-9][0-9]|1[0-9]{2}|2[0-4][0-9])`).FindStringSubmatch(strings.ToUpper(text)); m != nil {
		bpm, _ = strconv.Atoi(m[1])
	} else if m := regexp.MustCompile(`\b([4-9][0-9]|1[0-9]{2}|2[0-4][0-9])\b`).FindStringSubmatch(text); m != nil {
		bpm, _ = strconv.Atoi(m[1])
	}
	return key, float64(bpm)
}

// writeScoreImage stores a downloaded score image in a temp file that Dolce
// can read, converting GIF (unsupported by Dolce) to its first frame.
func (b *bot) writeScoreImage(ctx context.Context, data []byte) (string, func(), error) {
	dir := filepath.Dir(b.songFile)
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	ext := imageExt(data)
	if ext == "" {
		ext = ".png"
	}
	f, err := os.CreateTemp(dir, "omr-*"+ext)
	if err != nil {
		return "", nil, err
	}
	name := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(name)
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", nil, err
	}
	if ext != ".gif" {
		return name, func() { os.Remove(name) }, nil
	}
	ffmpeg := strings.TrimSpace(b.cfg.Sing.FFmpeg)
	if ffmpeg == "" {
		ffmpeg, _ = exec.LookPath("ffmpeg")
	}
	if ffmpeg == "" {
		os.Remove(name)
		return "", nil, fmt.Errorf("GIF 简谱需要 ffmpeg 转成 PNG")
	}
	png := strings.TrimSuffix(name, ".gif") + ".png"
	cmd := exec.CommandContext(ctx, ffmpeg, "-y", "-loglevel", "error", "-i", name, "-frames:v", "1", png)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(name)
		return "", nil, fmt.Errorf("GIF 转 PNG 失败：%v：%s", err, truncateRunes(string(out), 120))
	}
	return png, func() { os.Remove(name); os.Remove(png) }, nil
}

// imageExt sniffs the most common image formats so the temp file has a suffix
// Dolce recognizes.
func imageExt(data []byte) string {
	switch {
	case len(data) > 8 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G':
		return ".png"
	case len(data) > 3 && data[0] == 0xFF && data[1] == 0xD8:
		return ".jpg"
	case len(data) > 6 && string(data[:3]) == "GIF":
		return ".gif"
	case len(data) > 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return ".webp"
	case len(data) > 2 && data[0] == 'B' && data[1] == 'M':
		return ".bmp"
	case len(data) > 4 && (string(data[:4]) == "II*\x00" || string(data[:4]) == "MM\x00*"):
		return ".tif"
	}
	return ""
}

// sanityTranspose flags songbooks that are obviously written an octave high:
// a pop vocal line peaking at or above C6 is out of range for the vast
// majority of singers, so shift it back down. Returns 0 when plausible.
func sanityTranspose(s sing.Song) int {
	if len(s.Notes) == 0 {
		return 0
	}
	midis := make([]int, 0, len(s.Notes))
	for _, n := range s.Notes {
		midis = append(midis, n.MIDI)
	}
	sort.Ints(midis)
	if midis[len(midis)-1] >= 84 || midis[len(midis)/2] >= 76 {
		return -12
	}
	return 0
}
