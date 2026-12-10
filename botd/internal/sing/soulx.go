package sing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// SoulX renders a Song with SoulX-Singer (score-conditioned singing synthesis).
// The model runs in WSL2 behind a tiny local HTTP service (soulx_service.py);
// WSL2 forwards 127.0.0.1 into the distro, so the Windows bot just posts the
// syllable list and receives a wav. Keeping the model call in a long-lived
// service also avoids spawning wsl.exe from a Go child, which the WSL launcher
// rejects with Wsl/E_ACCESSDENIED.
type SoulX struct {
	URL     string // e.g. http://127.0.0.1:9898
	FFmpeg  string
	Dir     string // cache directory (Windows side)
	Timeout time.Duration
}

// SoulXSyllable is one sung syllable: one Han character, one MIDI note, one
// duration. Melisma continuations ("-" in the catalog) are folded into the
// previous syllable's duration.
type SoulXSyllable struct {
	Melisma bool   `json:"melisma,omitempty"`
	Ch      string `json:"ch"`
	MIDI    int    `json:"midi"`
	MS      int    `json:"ms"`
}

type soulxRequest struct {
	Syllables []SoulXSyllable `json:"syllables"`
}

// BuildSoulXSyllables flattens a song into syllable tokens. A "-" lyric is
// a melisma continuation: it keeps the previous syllable's character but gets
// its own MIDI pitch, so the model can carry the vowel across a new note
// instead of the pitch change being dropped.
func BuildSoulXSyllables(s Song) []SoulXSyllable {
	bpm := s.BPM
	if bpm <= 0 {
		bpm = 120
	}
	var out []SoulXSyllable
	for _, n := range s.Notes {
		ms := int(math.Round(n.Beats * 60 / bpm * 1000))
		if ms < 30 {
			ms = 30
		}
		if n.Lyric == "-" {
			if len(out) == 0 {
				continue
			}
			out = append(out, SoulXSyllable{Ch: out[len(out)-1].Ch, MIDI: n.MIDI, MS: ms, Melisma: true})
			continue
		}
		out = append(out, SoulXSyllable{Ch: n.Lyric, MIDI: n.MIDI, MS: ms})
	}
	return out
}

// Songs returns the names of the available songs.
func (s *SoulX) Songs() []string { return Songs() }

// Cached reports whether the song's MP3 is already on disk.
func (s *SoulX) Cached(name string) bool {
	song, ok := Find(name)
	if !ok {
		return false
	}
	dir := s.Dir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	_, err := os.Stat(filepath.Join(dir, soulxCacheName(song)))
	return err == nil
}

// soulxCacheVersion is bumped whenever the synthesis semantics change, so old
// renders (e.g. produced before note_type=3 was used for melisma) are ignored.
const soulxCacheVersion = "v2"

func soulxCacheName(s Song) string {
	return s.slug() + "-soulx-" + soulxCacheVersion + ".mp3"
}

// Render produces (and caches) an MP3 for the named song.
func (s *SoulX) Render(ctx context.Context, name string) ([]byte, error) {
	song, ok := Find(name)
	if !ok {
		return nil, fmt.Errorf("没有这首歌：%s", name)
	}
	song = Transposed(song)
	dir := s.Dir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	cache := filepath.Join(dir, soulxCacheName(song))
	if data, err := os.ReadFile(cache); err == nil {
		return data, nil
	}
	if s.URL == "" {
		return nil, fmt.Errorf("SoulX 没配置好（soulx_url 为空）")
	}
	syllables := BuildSoulXSyllables(song)
	if len(syllables) == 0 {
		return nil, fmt.Errorf("这首歌没有可唱的字")
	}
	total := 0
	for _, sy := range syllables {
		total += sy.MS
	}
	if total > 300*1000 {
		return nil, fmt.Errorf("这首歌太长（%ds），先切到 5 分钟内", total/1000)
	}
	body, err := json.Marshal(soulxRequest{Syllables: syllables})
	if err != nil {
		return nil, err
	}

	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	started := time.Now()
	slog.Info("sing: soulx start", "song", song.Name, "syllables", len(syllables), "seconds", total/1000)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.URL, "/")+"/render", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("SoulX 服务连不上（%s 起了吗）：%w", s.URL, err)
	}
	defer resp.Body.Close()
	wav, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("SoulX 渲染失败（%s）：%s", time.Since(started).Round(time.Second), strings.TrimSpace(string(wav)))
	}
	slog.Info("sing: soulx done", "song", song.Name, "elapsed", time.Since(started).Round(time.Second), "wav_bytes", len(wav))

	tmp, err := os.MkdirTemp(dir, "soulxrender-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	wavPath := filepath.Join(tmp, "out.wav")
	if err := os.WriteFile(wavPath, wav, 0o644); err != nil {
		return nil, err
	}
	mp3 := filepath.Join(tmp, "out.mp3")
	conv := exec.CommandContext(ctx, s.FFmpeg, "-y", "-loglevel", "error", "-i", wavPath,
		"-ar", "44100", "-ac", "1", "-b:a", "128k", mp3)
	if out, err := conv.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("转 mp3 失败：%v %s", err, strings.TrimSpace(string(out)))
	}
	data, err := os.ReadFile(mp3)
	if err != nil {
		return nil, err
	}
	_ = os.WriteFile(cache, data, 0o644)
	return data, nil
}
