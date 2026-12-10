package sing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DiffSinger renders a Song with a one-shot DiffSinger ONNX worker.
//
// Every call starts a fresh Python process (about 0.5s startup), renders the
// song on CPU (roughly 20-30s for a 10s clip) and exits. Nothing stays
// resident between songs, so the bot does not pay 700MB+ of memory while idle.
type DiffSinger struct {
	Python    string // path to the venv python
	Script    string // path to diffsinger_worker.py
	WorkDir   string // directory holding model/ and infer.py
	FFmpeg    string
	Dir       string // cache directory
	Steps     int
	Providers string // optional ONNX Runtime providers, e.g. CUDAExecutionProvider
	Timeout   time.Duration
}

// diffRequest is the worker's stdin payload.
type diffRequest struct {
	Lyrics    string `json:"lyrics"`
	Notes     string `json:"notes"`
	Durations string `json:"durations"`
	Out       string `json:"out"`
	Steps     int    `json:"steps"`
}

// diffResponse is the worker's stdout payload.
type diffResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

var noteNames = []string{"C", "C#", "D", "D#", "E", "F", "F#", "G", "G#", "A", "A#", "B"}

func midiName(midi int) string {
	return fmt.Sprintf("%s%d", noteNames[((midi%12)+12)%12], midi/12-1)
}

// workerEnv builds the environment for the Python worker. PYTHONUTF8 makes
// Python read the UTF-8 model config and the UTF-8 JSON on stdin as UTF-8;
// without it Windows falls back to the ANSI code page and the worker dies
// before rendering anything.
func workerEnv(providers string) []string {
	env := append(os.Environ(), "PYTHONUTF8=1", "PYTHONIOENCODING=utf-8")
	if providers = strings.TrimSpace(providers); providers != "" {
		env = append(env, "DS_PROVIDERS="+providers)
	}
	return env
}

// BuildDiffSingerRequest turns a song into the three strings the model wants:
// one word per note window, the note names, and their durations in seconds.
//
// A note whose lyric is "-" continues the previous syllable (melisma). The
// model takes that as a slur: the window holds several note names and
// durations, and infer.py repeats the final phoneme with is_slur=1.
func BuildDiffSingerRequest(s Song) (lyrics, notes, durations string) {
	type window struct {
		notes []string
		durs  []string
	}
	var words []string
	var windows []window
	for _, n := range s.Notes {
		dur := strconv.FormatFloat(n.Beats*60/s.BPM, 'f', 3, 64)
		if n.Lyric == "-" {
			if len(windows) == 0 {
				continue
			}
			w := &windows[len(windows)-1]
			w.notes = append(w.notes, midiName(n.MIDI))
			w.durs = append(w.durs, dur)
			continue
		}
		words = append(words, n.Lyric)
		windows = append(windows, window{notes: []string{midiName(n.MIDI)}, durs: []string{dur}})
	}
	ns := make([]string, 0, len(windows))
	ds := make([]string, 0, len(windows))
	for _, w := range windows {
		ns = append(ns, strings.Join(w.notes, " "))
		ds = append(ds, strings.Join(w.durs, " "))
	}
	return strings.Join(words, ""), strings.Join(ns, " | "), strings.Join(ds, " | ")
}

// Songs returns the names of the available songs.
func (d *DiffSinger) Songs() []string { return Songs() }

// Cached reports whether the song's MP3 is already on disk.
func (d *DiffSinger) Cached(name string) bool {
	s, ok := Find(name)
	if !ok {
		return false
	}
	dir := d.Dir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	_, err := os.Stat(filepath.Join(dir, s.slug()+"-diffsinger-v1.mp3"))
	return err == nil
}

// Render produces (and caches) an MP3 for the named song.
func (d *DiffSinger) Render(ctx context.Context, name string) ([]byte, error) {
	s, ok := Find(name)
	if !ok {
		return nil, fmt.Errorf("没有这首歌：%s", name)
	}
	s = Transposed(s)
	dir := d.Dir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	cache := filepath.Join(dir, s.slug()+"-diffsinger-v1.mp3")
	if data, err := os.ReadFile(cache); err == nil {
		return data, nil
	}
	if d.Python == "" || d.Script == "" || d.WorkDir == "" {
		return nil, fmt.Errorf("DiffSinger 没配置好")
	}
	// cmd.Dir changes the meaning of relative paths, so pin every path first.
	if abs, err := filepath.Abs(d.Python); err == nil {
		d.Python = abs
	}
	if abs, err := filepath.Abs(d.Script); err == nil {
		d.Script = abs
	}
	if abs, err := filepath.Abs(d.WorkDir); err == nil {
		d.WorkDir = abs
	}
	tmp, err := os.MkdirTemp(dir, "dsrender-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	// The exported ONNX uses a 2000-entry position table at 187.5 fps, so a
	// single call can only cover about 10.6s; longer songs are rendered in
	// chunks and stitched with ffmpeg.
	chunks := splitForChunks(s, maxChunkSeconds)
	parts := make([]string, 0, len(chunks))
	for i, chunk := range chunks {
		wav := filepath.Join(tmp, fmt.Sprintf("part%d.wav", i))
		if err := d.renderChunk(ctx, chunk, wav); err != nil {
			return nil, err
		}
		parts = append(parts, wav)
	}

	list := filepath.Join(tmp, "list.txt")
	var sb strings.Builder
	for _, part := range parts {
		fmt.Fprintf(&sb, "file '%s'\n", strings.ReplaceAll(part, "'", "'\\''"))
	}
	if err := os.WriteFile(list, []byte(sb.String()), 0o644); err != nil {
		return nil, err
	}
	mp3 := filepath.Join(tmp, "out.mp3")
	conv := exec.CommandContext(ctx, d.FFmpeg, "-y", "-loglevel", "error", "-f", "concat",
		"-safe", "0", "-i", list, "-ar", "44100", "-ac", "1", "-b:a", "96k", mp3)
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

// maxChunkSeconds keeps every ONNX call under the 2000-frame position table
// (2000/187.5 = 10.66s), with a little headroom.
const maxChunkSeconds = 9.5

// splitForChunks cuts a song into chunks whose duration fits maxChunkSeconds.
// Notes are never split, so the concatenated melody is the original one.
func splitForChunks(s Song, maxSeconds float64) []Song {
	if len(s.Notes) == 0 {
		return nil
	}
	bpm := s.BPM
	if bpm <= 0 {
		bpm = 120
	}
	var chunks []Song
	cur := Song{Name: s.Name, BPM: bpm}
	var dur float64
	for _, n := range s.Notes {
		d := n.Beats * 60 / bpm
		// Never start a chunk on a melisma continuation: "-" must stay in the
		// same window as the syllable it extends.
		if len(cur.Notes) > 0 && n.Lyric != "-" && dur+d > maxSeconds {
			chunks = append(chunks, cur)
			cur = Song{Name: s.Name, BPM: bpm}
			dur = 0
		}
		cur.Notes = append(cur.Notes, n)
		dur += d
	}
	if len(cur.Notes) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

// renderChunk renders one short chunk to out. Each chunk gets its own timeout,
// since a long song is several chunks and a whole-song cap would kill healthy
// renders on slower execution providers (e.g. DirectML).
func (d *DiffSinger) renderChunk(ctx context.Context, s Song, out string) error {
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	slog.Info("sing: chunk start", "notes", len(s.Notes), "timeout", timeout, "providers", d.Providers)
	lyrics, notes, durations := BuildDiffSingerRequest(s)
	body, err := json.Marshal(diffRequest{Lyrics: lyrics, Notes: notes, Durations: durations, Out: out, Steps: d.Steps})
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, d.Python, d.Script)
	cmd.Dir = d.WorkDir
	cmd.Env = workerEnv(d.Providers)
	cmd.Stdin = bytes.NewReader(body)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	started := time.Now()
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		dbg := filepath.Join(d.Dir, "debug-sing.log")
		_ = os.WriteFile(dbg, []byte(fmt.Sprintf("err=%v\nelapsed=%s\nproviders=%q steps=%d\nrequest=%s\nenv=%q\nstdout=%q\nstderr=%q\n", err, time.Since(started).Round(time.Second), d.Providers, d.Steps, body, cmd.Env, stdout.String(), stderr.String())), 0o644)
		return fmt.Errorf("diffsinger 进程失败（%s）：%v %s", time.Since(started).Round(time.Second), err, msg)
	}
	slog.Info("sing: chunk done", "notes", len(s.Notes), "elapsed", time.Since(started).Round(time.Second))
	var resp diffResponse
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil || !resp.OK {
		return fmt.Errorf("diffsinger 返回异常：%s", strings.TrimSpace(stdout.String()))
	}
	return nil
}
