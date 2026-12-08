package sing

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// songFile is the on-disk format for user songs. Notes are one syllable each,
// exactly like the built-in tables.
type songFile struct {
	Songs []Song `json:"songs"`
}

var (
	catalogMu   sync.RWMutex
	catalog     = builtinSongs
	catalogPath string
	catalogMod  time.Time
)

// InitCatalog loads the built-in songs plus an optional JSON file. A missing
// file is fine; it is created the first time someone wants a new song.
func InitCatalog(path string) error {
	path = strings.TrimSpace(path)
	catalogMu.Lock()
	catalogPath = path
	catalogMod = time.Time{}
	catalogMu.Unlock()
	return ReloadCatalog()
}

// ReloadCatalog re-reads the song file when its mtime changed. It is cheap
// enough to call before every /sing lookup.
func ReloadCatalog() error {
	catalogMu.RLock()
	path, mod := catalogPath, catalogMod
	catalogMu.RUnlock()
	if path == "" {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		setCatalog(builtinSongs, path, time.Time{})
		return nil
	}
	if !mod.IsZero() && !st.ModTime().After(mod) {
		return nil
	}
	extra, err := loadSongFile(path)
	if err != nil {
		return fmt.Errorf("加载曲库 %s：%w", path, err)
	}
	merged := append([]Song{}, builtinSongs...)
	for _, song := range extra {
		replaced := false
		for i := range merged {
			if strings.EqualFold(merged[i].Label(), song.Label()) {
				merged[i] = song
				replaced = true
				break
			}
		}
		if !replaced {
			merged = append(merged, song)
		}
	}
	setCatalog(merged, path, st.ModTime())
	slog.Info("sing: songs loaded", "file", path, "count", len(merged))
	return nil
}

func setCatalog(songs []Song, path string, mod time.Time) {
	catalogMu.Lock()
	catalog = songs
	catalogPath = path
	catalogMod = mod
	catalogMu.Unlock()
}

// allSongs returns a snapshot of the catalog.
func allSongs() []Song {
	catalogMu.RLock()
	defer catalogMu.RUnlock()
	out := make([]Song, len(catalog))
	copy(out, catalog)
	return out
}

// Songs returns the labels ("title" or "title - artist") of all songs.
func Songs() []string {
	all := allSongs()
	names := make([]string, 0, len(all))
	for _, s := range all {
		names = append(names, s.Label())
	}
	return names
}

func loadSongFile(path string) ([]Song, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f songFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("JSON 格式不对：%w", err)
	}
	for i, s := range f.Songs {
		if err := ValidateSong(s); err != nil {
			return nil, fmt.Errorf("第 %d 首（%s）：%w", i+1, s.Name, err)
		}
	}
	return f.Songs, nil
}

// ValidateSong checks that a song can be rendered: sane tempo, notes in MIDI
// range, one lyric per note and a total length that will not tie up the bot.
func ValidateSong(s Song) error {
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("缺少 name")
	}
	if s.BPM <= 0 || s.BPM > 400 {
		return fmt.Errorf("bpm 要在 1~400 之间")
	}
	if len(s.Notes) == 0 {
		return fmt.Errorf("notes 不能为空")
	}
	var started bool
	for j, n := range s.Notes {
		if n.MIDI < 0 || n.MIDI > 127 {
			return fmt.Errorf("第 %d 个音的 midi 要在 0~127 之间", j+1)
		}
		if n.Beats <= 0 || n.Beats > 16 {
			return fmt.Errorf("第 %d 个音的 beats 要在 0~16 之间", j+1)
		}
		lyric := strings.TrimSpace(n.Lyric)
		if lyric == "" {
			return fmt.Errorf("第 %d 个音缺少 lyric", j+1)
		}
		if lyric == "-" {
			// A melisma note: same syllable as the previous one, new pitch.
			if !started {
				return fmt.Errorf("第 %d 个音是拖腔（-），前面没有可延续的字", j+1)
			}
			continue
		}
		if utf8.RuneCountInString(lyric) != 1 {
			return fmt.Errorf("第 %d 个音的 lyric 只能是单个汉字（拖腔写 -）", j+1)
		}
		if r, _ := utf8.DecodeRuneInString(lyric); !unicode.Is(unicode.Han, r) {
			return fmt.Errorf("第 %d 个音的 lyric 必须是汉字（现在是 %q）", j+1, lyric)
		}
		started = true
	}
	if total := songSeconds(s); total > maxSongSeconds {
		return fmt.Errorf("整首 %.1f 秒，超过 %d 秒上限", total, maxSongSeconds)
	}
	return nil
}

// maxSongSeconds caps the total length per song: longer songs would need many
// render chunks and minutes of CPU.
const maxSongSeconds = 60

func songSeconds(s Song) float64 {
	if s.BPM <= 0 {
		return 0
	}
	var total float64
	for _, n := range s.Notes {
		total += n.Beats * 60 / s.BPM
	}
	return total
}

// AddSong appends a song to the on-disk catalog and reloads it. It refuses to
// replace an existing name, built-in or user-provided.
func AddSong(path string, s Song) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("曲库文件没配置")
	}
	s.Name = strings.TrimSpace(s.Name)
	s.Artist = strings.TrimSpace(s.Artist)
	if err := ValidateSong(s); err != nil {
		return err
	}
	for _, existing := range allSongs() {
		if strings.EqualFold(existing.Label(), s.Label()) {
			return fmt.Errorf("已经有《%s》了，换个名字、补个歌手名，或者先删掉旧的", s.Label())
		}
	}
	var f songFile
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &f); err != nil {
			return fmt.Errorf("曲库 JSON 读不懂：%w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, existing := range f.Songs {
		if strings.EqualFold(strings.TrimSpace(existing.Label()), s.Label()) {
			return fmt.Errorf("已经有《%s》了", s.Label())
		}
	}
	f.Songs = append(f.Songs, s)
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".songs-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return ReloadCatalog()
}
