// Package sing makes a very rough "singing" line out of TTS syllables.
//
// It is deliberately dependency-free: every syllable is synthesized with the
// existing TTS client, pitch-shifted to the note's frequency with ffmpeg, then
// stretched/compressed to the note's length and concatenated. The result keeps
// the TTS voice's own tone contour, so it sounds like chanting on pitch rather
// than real singing — good enough for a joke, no model downloads.
package sing

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Synthesizer is the subset of media.TTS that the renderer needs.
type Synthesizer interface {
	Synthesize(ctx context.Context, text string) ([]byte, string, error)
}

// Note is one sung syllable.
type Note struct {
	MIDI  int     `json:"midi"`  // MIDI note number, 60 = C4
	Beats float64 `json:"beats"` // length in beats
	Lyric string  `json:"lyric"` // one or two characters
}

// Song is a hard-coded melody. Artist disambiguates same-titled songs.
type Song struct {
	Name   string  `json:"name"`
	Artist string  `json:"artist,omitempty"`
	BPM    float64 `json:"bpm"`
	Notes  []Note  `json:"notes"`
	// Transpose shifts every note by this many semitones at render time.
	// Male-voice jianpu is often written an octave above the sung register.
	Transpose int `json:"transpose,omitempty"`
}

// MIDIName renders a MIDI number as scientific pitch, e.g. 60 -> "C4".
func MIDIName(m int) string {
	names := [...]string{"C", "C#", "D", "D#", "E", "F", "F#", "G", "G#", "A", "A#", "B"}
	if m < 0 || m > 127 {
		return "?"
	}
	return fmt.Sprintf("%s%d", names[m%12], m/12-1)
}

// Transposed returns s with every note shifted by s.Transpose semitones.
func Transposed(s Song) Song {
	if s.Transpose == 0 {
		return s
	}
	out := s
	out.Notes = append([]Note(nil), s.Notes...)
	for i := range out.Notes {
		out.Notes[i].MIDI += s.Transpose
	}
	return out
}

// Label is how a song is shown and looked up: "title" or "title - artist".
func (s Song) Label() string {
	name := strings.TrimSpace(s.Name)
	artist := strings.TrimSpace(s.Artist)
	if artist == "" {
		return name
	}
	return name + " - " + artist
}

// slug is the label in a form that is safe inside a file name.
func (s Song) slug() string {
	return strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(s.Label())
}

// Renderer turns a Song into an MP3 and caches the result.
type Renderer struct {
	TTS        Synthesizer
	FFmpeg     string // path to the ffmpeg binary
	Dir        string // cache directory, e.g. data/songs
	Voice      string
	BaseHz     float64 // assumed fundamental of the TTS voice, default 330
	MaxSeconds float64 // refuse songs longer than this, default 30
}

const defaultBaseHz = 330.0

var builtinSongs = []Song{
	{
		Name: "小星星",
		BPM:  100,
		Notes: []Note{
			{60, 1, "一"}, {60, 1, "闪"}, {67, 1, "一"}, {67, 1, "闪"},
			{69, 1, "亮"}, {69, 1, "晶"}, {67, 2, "晶"},
			{65, 1, "满"}, {65, 1, "天"}, {64, 1, "都"}, {64, 1, "是"},
			{62, 1, "小"}, {62, 1, "星"}, {60, 2, "星"},
		},
	},
	{
		Name: "两只老虎",
		BPM:  120,
		Notes: []Note{
			{60, 1, "两"}, {62, 1, "只"}, {64, 1, "老"}, {60, 1, "虎"},
			{60, 1, "两"}, {62, 1, "只"}, {64, 1, "老"}, {60, 1, "虎"},
			{64, 1, "跑"}, {65, 1, "得"}, {67, 2, "快"},
			{64, 1, "跑"}, {65, 1, "得"}, {67, 2, "快"},
			{67, 1, "一"}, {69, 1, "只"}, {67, 1, "没"}, {65, 1, "有"}, {64, 1, "耳"}, {60, 1, "朵"},
			{67, 1, "一"}, {69, 1, "只"}, {67, 1, "没"}, {65, 1, "有"}, {64, 1, "尾"}, {60, 1, "巴"},
			{62, 1, "真"}, {67, 1, "奇"}, {60, 2, "怪"},
			{62, 1, "真"}, {67, 1, "奇"}, {60, 2, "怪"},
		},
	},
}

// Songs returns the names of the available songs, in table order.
func (r *Renderer) Songs() []string { return Songs() }

// Find returns a song by exact name or unique substring.
// Matches returns songs whose label, title or "title artist" matches the query.
// An exact title match wins over substrings, so "白月光" can return two versions.
func Matches(query string) []Song {
	q := matchKey(query)
	if q == "" {
		return nil
	}
	var exact, partial []Song
	for _, s := range allSongs() {
		label := matchKey(s.Label())
		name := matchKey(s.Name)
		switch {
		case label == q || name == q:
			exact = append(exact, s)
		case strings.Contains(label, q), strings.Contains(name, q):
			partial = append(partial, s)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return partial
}

// matchKey folds case and separators so "白月光 张信哲", "白月光-张信哲" and
// "白月光·张信哲" all mean the same thing.
func matchKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.NewReplacer(" ", "", "\t", "", "-", "", "—", "", "–", "", "·", "", "/", "", "／", "", "（", "", "）", "", "(", "", ")", "").Replace(s)
}

// Find returns the one song matching query. Two same-titled songs make it
// ambiguous, so callers should list Matches instead of guessing.
func Find(query string) (Song, bool) {
	m := Matches(query)
	if len(m) != 1 {
		return Song{}, false
	}
	return m[0], true
}

// Render produces an MP3 for the named song, reusing the cache when present.
// Cached reports whether the song's MP3 is already on disk.
func (r *Renderer) Cached(name string) bool {
	s, ok := Find(name)
	if !ok {
		return false
	}
	dir := r.Dir
	if dir == "" {
		dir = filepath.Join("data", "songs")
	}
	_, err := os.Stat(filepath.Join(dir, cacheKey(s, r.Voice)))
	return err == nil
}

func (r *Renderer) Render(ctx context.Context, name string) ([]byte, error) {
	song, ok := Find(name)
	if !ok {
		return nil, fmt.Errorf("sing: unknown song %q", name)
	}
	song = Transposed(song)
	if r.TTS == nil || strings.TrimSpace(r.FFmpeg) == "" {
		return nil, fmt.Errorf("sing: tts or ffmpeg missing")
	}
	if r.Dir == "" {
		r.Dir = filepath.Join("data", "songs")
	}
	if err := os.MkdirAll(r.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("sing: cache dir: %w", err)
	}

	total := songDuration(song)
	if r.MaxSeconds > 0 && total > r.MaxSeconds {
		return nil, fmt.Errorf("sing: song is %.1fs, over the %.0fs limit", total, r.MaxSeconds)
	}
	cache := filepath.Join(r.Dir, cacheKey(song, r.Voice))
	if data, err := os.ReadFile(cache); err == nil && len(data) > 0 {
		return data, nil
	}

	tmp, err := os.MkdirTemp(r.Dir, "render-")
	if err != nil {
		return nil, fmt.Errorf("sing: temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)

	segments := make([]string, 0, len(song.Notes))
	lyrics := singingLyrics(song.Notes)
	for i, note := range song.Notes {
		lyric := lyrics[i]
		audio, format, err := r.TTS.Synthesize(ctx, lyric)
		if err != nil {
			return nil, fmt.Errorf("sing: tts %q: %w", lyric, err)
		}
		seg := filepath.Join(tmp, fmt.Sprintf("note-%02d.wav", i))
		if strings.EqualFold(format, "mp3") {
			// Normalize to WAV so the per-note filter chain is predictable.
			mp3 := filepath.Join(tmp, fmt.Sprintf("tts-%02d.mp3", i))
			if err := os.WriteFile(mp3, audio, 0o644); err != nil {
				return nil, err
			}
			if err := r.run(ctx, "-y", "-i", mp3, "-ar", "44100", "-ac", "1", seg); err != nil {
				return nil, err
			}
		} else if err := os.WriteFile(seg, audio, 0o644); err != nil {
			return nil, err
		}
		if err := r.shape(ctx, seg, note, song.BPM, tmp, i); err != nil {
			return nil, fmt.Errorf("sing: note %d (%s): %w", i, lyric, err)
		}
		segments = append(segments, seg)
	}

	list := filepath.Join(tmp, "list.txt")
	var b strings.Builder
	for _, seg := range segments {
		// The concat demuxer resolves relative paths against the list file,
		// so hand it absolute ones.
		abs, err := filepath.Abs(seg)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "file '%s'\n", strings.ReplaceAll(abs, "'", `'\''`))
	}
	if err := os.WriteFile(list, []byte(b.String()), 0o644); err != nil {
		return nil, err
	}
	out := filepath.Join(tmp, "song.mp3")
	if err := r.run(ctx, "-y", "-f", "concat", "-safe", "0", "-i", list,
		"-c:a", "libmp3lame", "-b:a", "96k", "-ar", "44100", "-ac", "1", out); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("sing: empty mp3")
	}
	if err := os.WriteFile(cache, data, 0o644); err != nil {
		return nil, err
	}
	return data, nil
}

// shape pitch-shifts and time-fits one syllable in place.
func (r *Renderer) shape(ctx context.Context, wav string, note Note, bpm float64, dir string, i int) error {
	d0, _ := wavDuration(wav)
	if d0 <= 0 {
		d0 = 0.45
	}
	target := note.Beats * 60 / bpm
	if target <= 0 {
		target = 0.5
	}
	hz := 440 * math.Pow(2, float64(note.MIDI-69)/12)
	// Shift relative to what this syllable actually sounds like: TTS speech
	// has its own pitch, and a fixed base would leave every note off by the
	// voice's own fundamental.
	base, err := detectF0(wav)
	if err != nil || base < 70 || base > 500 {
		base = r.BaseHz
		if base <= 0 {
			base = defaultBaseHz
		}
	}
	ratio := hz / base
	if ratio <= 0 {
		ratio = 1
	}
	if ratio > 2.2 {
		ratio = 2.2
	}
	if ratio < 0.45 {
		ratio = 0.45
	}

	// asetrate shifts pitch and shortens the clip by ratio; atempo then
	// restores the length and fits it to the note.
	fit := (d0 / ratio) / target
	var filters []string
	filters = append(filters, "aresample=44100")
	if math.Abs(ratio-1) > 0.001 {
		filters = append(filters, fmt.Sprintf("asetrate=%d", int(math.Round(44100*ratio))))
		filters = append(filters, "aresample=44100")
	}
	for _, f := range tempoChain(fit) {
		filters = append(filters, fmt.Sprintf("atempo=%.6f", f))
	}
	filters = append(filters,
		fmt.Sprintf("apad=whole_dur=%.3f", target),
		fmt.Sprintf("atrim=0:%.3f", target),
		"afade=t=in:st=0:d=0.01",
		fmt.Sprintf("afade=t=out:st=%.3f:d=0.02", math.Max(0, target-0.03)),
	)

	out := filepath.Join(dir, fmt.Sprintf("shaped-%02d.wav", i))
	if err := r.run(ctx, "-y", "-i", wav, "-af", strings.Join(filters, ","),
		"-ar", "44100", "-ac", "1", "-c:a", "pcm_s16le", out); err != nil {
		return err
	}
	return os.Rename(out, wav)
}

// tempoChain splits a tempo factor into atempo steps within [0.5, 2].
func tempoChain(f float64) []float64 {
	if f <= 0 || math.Abs(f-1) < 0.001 {
		return nil
	}
	var out []float64
	for f > 2 {
		out = append(out, 2)
		f /= 2
	}
	for f < 0.5 {
		out = append(out, 0.5)
		f /= 0.5
	}
	if math.Abs(f-1) > 0.001 {
		out = append(out, f)
	}
	return out
}

func (r *Renderer) run(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, r.FFmpeg, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		return fmt.Errorf("ffmpeg: %w: %s", err, msg)
	}
	return nil
}

// singingLyrics resolves "-" melisma notes to the syllable they continue.
// Backend A cannot slur, so it re-articulates that syllable at the new pitch.
func singingLyrics(notes []Note) []string {
	out := make([]string, len(notes))
	last := ""
	for i, n := range notes {
		if n.Lyric != "-" {
			last = n.Lyric
		}
		out[i] = last
	}
	return out
}

func songDuration(s Song) float64 {
	var total float64
	for _, n := range s.Notes {
		total += n.Beats * 60 / s.BPM
	}
	return total
}

// cacheVersion changes whenever the rendering recipe changes, so stale
// renders are not reused.
const cacheVersion = "v2"

func cacheKey(s Song, voice string) string {
	voice = strings.TrimSpace(voice)
	if voice == "" {
		voice = "default"
	}
	return fmt.Sprintf("%s-%s-%s.mp3", s.slug(), voice, cacheVersion)
}

// wavDuration reads the duration out of a WAV file without decoding it.
func wavDuration(path string) (float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return 0, fmt.Errorf("not a wav")
	}
	var byteRate, dataLen int
	off := 12
	for off+8 <= len(data) {
		id := string(data[off : off+4])
		size := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		off += 8
		if size < 0 || off > len(data) {
			break
		}
		switch id {
		case "fmt ":
			if size >= 12 && off+12 <= len(data) {
				byteRate = int(binary.LittleEndian.Uint32(data[off+8 : off+12]))
			}
		case "data":
			dataLen = size
			if dataLen > len(data)-off {
				dataLen = len(data) - off
			}
		}
		off += size
		if size%2 == 1 {
			off++
		}
		if id == "data" {
			break
		}
	}
	if byteRate <= 0 || dataLen <= 0 {
		return 0, fmt.Errorf("bad wav header")
	}
	return float64(dataLen) / float64(byteRate), nil
}

// wavSamples decodes 16-bit PCM WAV into mono floats.
func wavSamples(path string) ([]float64, int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, fmt.Errorf("not a wav")
	}
	var (
		format, channels, bits, sampleRate, blockAlign int
		payload                                        []byte
	)
	off := 12
	for off+8 <= len(data) {
		id := string(data[off : off+4])
		size := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		off += 8
		if size < 0 {
			break
		}
		end := off + size
		if end > len(data) {
			end = len(data)
		}
		switch id {
		case "fmt ":
			if end-off >= 16 {
				format = int(binary.LittleEndian.Uint16(data[off:]))
				channels = int(binary.LittleEndian.Uint16(data[off+2:]))
				sampleRate = int(binary.LittleEndian.Uint32(data[off+4:]))
				blockAlign = int(binary.LittleEndian.Uint16(data[off+12:]))
				bits = int(binary.LittleEndian.Uint16(data[off+14:]))
			}
		case "data":
			payload = data[off:end]
		}
		off = end
		if size%2 == 1 {
			off++
		}
	}
	if format != 1 || bits != 16 || channels < 1 || sampleRate <= 0 || blockAlign <= 0 || len(payload) == 0 {
		return nil, 0, fmt.Errorf("unsupported wav (format=%d bits=%d)", format, bits)
	}
	samples := make([]float64, 0, len(payload)/blockAlign)
	for i := 0; i+1 < len(payload); i += blockAlign {
		v := int16(binary.LittleEndian.Uint16(payload[i:]))
		samples = append(samples, float64(v)/32768)
	}
	return samples, sampleRate, nil
}

// detectF0 estimates the fundamental of a short speech clip (YIN).
func detectF0(path string) (float64, error) {
	x, sr, err := wavSamples(path)
	if err != nil {
		return 0, err
	}
	// Drop leading/trailing silence.
	thr := 0.01
	start, end := 0, len(x)-1
	for start < len(x) && math.Abs(x[start]) < thr {
		start++
	}
	for end > start && math.Abs(x[end]) < thr {
		end--
	}
	if end-start < sr/20 {
		return 0, fmt.Errorf("clip too short")
	}
	x = x[start : end+1]
	n := int(0.2 * float64(sr))
	if n > len(x) {
		n = len(x)
	}
	mid := len(x) / 2
	if mid-n/2 > 0 {
		x = x[mid-n/2:]
	}
	if len(x) > n {
		x = x[:n]
	}

	tauMin := sr / 500
	tauMax := sr / 70
	if tauMax > len(x)/2 {
		tauMax = len(x) / 2
	}
	if tauMax <= tauMin {
		return 0, fmt.Errorf("clip too short for f0")
	}
	half := len(x) / 2
	d := make([]float64, tauMax+1)
	for tau := tauMin; tau <= tauMax; tau++ {
		var sum float64
		for i := 0; i < half && i+tau < len(x); i++ {
			diff := x[i] - x[i+tau]
			sum += diff * diff
		}
		d[tau] = sum
	}
	cmnd := make([]float64, tauMax+1)
	var run float64
	for tau := tauMin; tau <= tauMax; tau++ {
		run += d[tau]
		if run <= 0 {
			cmnd[tau] = 1
			continue
		}
		cmnd[tau] = d[tau] * float64(tau-tauMin+1) / run
	}
	best := -1
	for tau := tauMin + 1; tau < tauMax; tau++ {
		if cmnd[tau] < 0.2 {
			for tau+1 <= tauMax && cmnd[tau+1] < cmnd[tau] {
				tau++
			}
			best = tau
			break
		}
	}
	if best < 0 {
		min := math.Inf(1)
		for tau := tauMin + 1; tau < tauMax; tau++ {
			if cmnd[tau] < min {
				min = cmnd[tau]
				best = tau
			}
		}
	}
	if best <= 0 {
		return 0, fmt.Errorf("no f0")
	}
	f := float64(best)
	if best > tauMin+1 && best < tauMax {
		a, b, c := cmnd[best-1], cmnd[best], cmnd[best+1]
		if den := a - 2*b + c; math.Abs(den) > 1e-12 {
			f += (a - c) / (2 * den)
		}
	}
	if f <= 0 {
		return 0, fmt.Errorf("no f0")
	}
	return float64(sr) / f, nil
}

// TotalDuration is exported for tests and config checks.
func (s Song) TotalDuration() time.Duration {
	return time.Duration(songDuration(s) * float64(time.Second))
}
