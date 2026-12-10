package sing

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSongsAreSingable(t *testing.T) {
	if len(builtinSongs) == 0 {
		t.Fatal("no songs")
	}
	for _, s := range builtinSongs {
		if s.Name == "" || s.BPM <= 0 || len(s.Notes) == 0 {
			t.Fatalf("bad song %+v", s)
		}
		for i, n := range s.Notes {
			if n.Lyric == "" {
				t.Fatalf("%s note %d has no lyric", s.Name, i)
			}
			if n.MIDI < 48 || n.MIDI > 84 {
				t.Fatalf("%s note %d midi %d out of range", s.Name, i, n.MIDI)
			}
			if n.Beats <= 0 {
				t.Fatalf("%s note %d beats %v", s.Name, i, n.Beats)
			}
		}
		if d := s.TotalDuration(); d > 30*time.Second || d < 5*time.Second {
			t.Fatalf("%s lasts %v", s.Name, d)
		}
	}
}

func TestFind(t *testing.T) {
	if s, ok := Find("小星星"); !ok || s.Name != "小星星" {
		t.Fatalf("exact match failed: %+v %v", s, ok)
	}
	if s, ok := Find("星星"); !ok || s.Name != "小星星" {
		t.Fatalf("substring match failed: %+v %v", s, ok)
	}
	if _, ok := Find("学猫叫"); ok {
		t.Fatal("unknown song matched")
	}
	if _, ok := Find(""); ok {
		t.Fatal("empty name matched")
	}
}

func TestTempoChain(t *testing.T) {
	cases := []struct {
		in   float64
		want []float64
	}{
		{1, nil},
		{0.5, []float64{0.5}},
		{2, []float64{2}},
		{4, []float64{2, 2}},
		{0.25, []float64{0.5, 0.5}},
		{1.5, []float64{1.5}},
	}
	for _, c := range cases {
		got := tempoChain(c.in)
		if len(got) != len(c.want) {
			t.Fatalf("tempoChain(%v) = %v, want %v", c.in, got, c.want)
		}
		for i := range got {
			if diff := got[i] - c.want[i]; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("tempoChain(%v) = %v, want %v", c.in, got, c.want)
			}
		}
	}
}

func TestWavDuration(t *testing.T) {
	// 16-bit mono 44100 Hz, one second of silence.
	const sr = 44100
	data := make([]byte, sr*2)
	header := make([]byte, 44)
	copy(header[0:], "RIFF")
	binary.LittleEndian.PutUint32(header[4:], uint32(36+len(data)))
	copy(header[8:], "WAVE")
	copy(header[12:], "fmt ")
	binary.LittleEndian.PutUint32(header[16:], 16)
	binary.LittleEndian.PutUint16(header[20:], 1)
	binary.LittleEndian.PutUint16(header[22:], 1)
	binary.LittleEndian.PutUint32(header[24:], sr)
	binary.LittleEndian.PutUint32(header[28:], sr*2)
	binary.LittleEndian.PutUint16(header[32:], 2)
	binary.LittleEndian.PutUint16(header[34:], 16)
	copy(header[36:], "data")
	binary.LittleEndian.PutUint32(header[40:], uint32(len(data)))

	path := filepath.Join(t.TempDir(), "x.wav")
	if err := os.WriteFile(path, append(header, data...), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := wavDuration(path)
	if err != nil {
		t.Fatal(err)
	}
	if d < 0.99 || d > 1.01 {
		t.Fatalf("duration %v, want ~1s", d)
	}
}

func TestBuildDiffSingerRequest(t *testing.T) {
	lyrics, notes, durs := BuildDiffSingerRequest(builtinSongs[0])
	if lyrics != "一闪一闪亮晶晶满天都是小星星" {
		t.Fatalf("lyrics = %q", lyrics)
	}
	if !strings.HasPrefix(notes, "C4 | C4 | G4 | G4 | A4 | A4 | G4 |") {
		t.Fatalf("notes = %q", notes)
	}
	// 100 BPM: a one-beat note is 0.6s, the two-beat ones 1.2s.
	if !strings.HasPrefix(durs, "0.600 | 0.600 | 0.600 | 0.600 | 0.600 | 0.600 | 1.200 |") {
		t.Fatalf("durations = %q", durs)
	}
	if strings.Count(notes, "|") != len(builtinSongs[0].Notes)-1 {
		t.Fatalf("note count mismatch: %d", strings.Count(notes, "|")+1)
	}
}

func TestCatalogLoadsAndReloads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "songs.json")
	write := func(extra string) {
		t.Helper()
		body := `{"songs":[{"name":"生日快乐","bpm":120,"notes":[{"midi":60,"beats":1,"lyric":"祝"},{"midi":60,"beats":1,"lyric":"你"}]}` + extra + `]}`
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	if err := InitCatalog(path); err != nil {
		t.Fatal(err)
	}
	if got := len(Songs()); got != len(builtinSongs)+1 {
		t.Fatalf("songs = %d, want %d", got, len(builtinSongs)+1)
	}
	s, ok := Find("生日快乐")
	if !ok || len(s.Notes) != 2 {
		t.Fatalf("find = %+v, %v", s, ok)
	}
	lyrics, _, durs := BuildDiffSingerRequest(s)
	if lyrics != "祝你" || durs != "0.500 | 0.500" {
		t.Fatalf("lyrics=%q durs=%q", lyrics, durs)
	}

	// A second song plus a forced newer mtime must be picked up by ReloadCatalog.
	write(`,{"name":"小蜜蜂","bpm":120,"notes":[{"midi":67,"beats":1,"lyric":"嗡"}]}`)
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	if err := ReloadCatalog(); err != nil {
		t.Fatal(err)
	}
	if _, ok := Find("小蜜蜂"); !ok {
		t.Fatal("reloaded catalog lost 小蜜蜂")
	}
	if err := os.WriteFile(path, []byte(`{"songs":[`), 0o644); err != nil {
		t.Fatal(err)
	}
	future = future.Add(2 * time.Second)
	_ = os.Chtimes(path, future, future)
	if err := ReloadCatalog(); err == nil {
		t.Fatal("broken JSON should fail")
	}
}

func TestSplitForChunksKeepsOrderAndBudget(t *testing.T) {
	s := Song{Name: "long", BPM: 100}
	for i := 0; i < 30; i++ {
		s.Notes = append(s.Notes, Note{MIDI: 48 + i, Beats: 1, Lyric: "啊"})
	}
	chunks := splitForChunks(s, maxChunkSeconds)
	if len(chunks) < 2 {
		t.Fatalf("chunks = %d, want at least 2", len(chunks))
	}
	var total float64
	var got []Note
	for _, c := range chunks {
		var d float64
		for _, n := range c.Notes {
			d += n.Beats * 60 / c.BPM
		}
		if d > maxChunkSeconds {
			t.Fatalf("chunk lasts %.2fs, over budget %.1fs", d, maxChunkSeconds)
		}
		total += d
		got = append(got, c.Notes...)
	}
	if math.Abs(total-18) > 1e-9 {
		t.Fatalf("total = %.3fs, want 18s", total)
	}
	if len(got) != len(s.Notes) {
		t.Fatalf("notes = %d, want %d", len(got), len(s.Notes))
	}
	for i := range got {
		if got[i].MIDI != s.Notes[i].MIDI {
			t.Fatalf("note %d = %d, want %d", i, got[i].MIDI, s.Notes[i].MIDI)
		}
	}
}

func TestAddSongAppendsAndRejectsDuplicates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "songs.json")
	if err := InitCatalog(path); err != nil {
		t.Fatal(err)
	}
	song := Song{Name: "测试歌", BPM: 120, Notes: []Note{
		{MIDI: 60, Beats: 1, Lyric: "一"},
		{MIDI: 62, Beats: 1, Lyric: "二"},
	}}
	if err := AddSong(path, song); err != nil {
		t.Fatal(err)
	}
	if _, ok := Find("测试歌"); !ok {
		t.Fatal("song not in catalog after AddSong")
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "测试歌") {
		t.Fatalf("file = %q, %v", data, err)
	}
	if err := AddSong(path, song); err == nil || !strings.Contains(err.Error(), "已经有") {
		t.Fatalf("duplicate err = %v", err)
	}
	// Built-in names are reserved too.
	if err := AddSong(path, Song{Name: "小星星", BPM: 100, Notes: song.Notes}); err == nil {
		t.Fatal("built-in name should be rejected")
	}
	// Length is no longer capped: long songs are accepted and just render in
	// more chunks.
	long := Song{Name: "很长", BPM: 60, Notes: make([]Note, 120)}
	for i := range long.Notes {
		long.Notes[i] = Note{MIDI: 60, Beats: 1, Lyric: "啊"}
	}
	if err := AddSong(path, long); err != nil {
		t.Fatalf("long song should be accepted: %v", err)
	}
	if got := Duration(Song{BPM: 60, Notes: long.Notes}); got != 120 {
		t.Fatalf("Duration = %v, want 120", got)
	}
}

func TestBuildDiffSingerRequestSlur(t *testing.T) {
	s := Song{Name: "melisma", BPM: 100, Notes: []Note{
		{MIDI: 67, Beats: 1, Lyric: "梦"},
		{MIDI: 69, Beats: 1, Lyric: "-"},
		{MIDI: 71, Beats: 0.5, Lyric: "-"},
		{MIDI: 60, Beats: 1, Lyric: "中"},
	}}
	lyrics, notes, durs := BuildDiffSingerRequest(s)
	if lyrics != "梦中" {
		t.Fatalf("lyrics = %q, want 梦中", lyrics)
	}
	if notes != "G4 A4 B4 | C4" {
		t.Fatalf("notes = %q, want G4 A4 B4 | C4", notes)
	}
	if durs != "0.600 0.600 0.300 | 0.600" {
		t.Fatalf("durations = %q", durs)
	}
}

func TestSingingLyricsCarriesMelisma(t *testing.T) {
	notes := []Note{{Lyric: "梦"}, {Lyric: "-"}, {Lyric: "-"}, {Lyric: "中"}}
	got := singingLyrics(notes)
	want := []string{"梦", "梦", "梦", "中"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("lyric %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestValidateSongMelisma(t *testing.T) {
	lead := Song{Name: "坏谱", BPM: 100, Notes: []Note{{MIDI: 60, Beats: 1, Lyric: "-"}}}
	if err := ValidateSong(lead); err == nil || !strings.Contains(err.Error(), "拖腔") {
		t.Fatalf("leading melisma err = %v", err)
	}
	ok := Song{Name: "好谱", BPM: 100, Notes: []Note{
		{MIDI: 60, Beats: 1, Lyric: "梦"},
		{MIDI: 62, Beats: 1, Lyric: "-"},
		{MIDI: 64, Beats: 1, Lyric: "-"},
	}}
	if err := ValidateSong(ok); err != nil {
		t.Fatalf("melisma chain should validate: %v", err)
	}
	two := Song{Name: "坏谱2", BPM: 100, Notes: []Note{{MIDI: 60, Beats: 1, Lyric: "梦中"}}}
	if err := ValidateSong(two); err == nil || !strings.Contains(err.Error(), "单个汉字") {
		t.Fatalf("two-rune err = %v", err)
	}
}

func TestSplitForChunksKeepsSlurTogether(t *testing.T) {
	s := Song{Name: "slur", BPM: 100}
	for i := 0; i < 20; i++ {
		s.Notes = append(s.Notes, Note{MIDI: 60 + i%5, Beats: 1, Lyric: "啊"})
	}
	// The 16th note is the melisma continuation that would otherwise land at
	// the start of a new chunk.
	s.Notes[15].Lyric = "-"
	chunks := splitForChunks(s, maxChunkSeconds)
	if len(chunks) < 2 {
		t.Fatalf("chunks = %d, want at least 2", len(chunks))
	}
	for i, c := range chunks {
		if c.Notes[0].Lyric == "-" {
			t.Fatalf("chunk %d starts with a melisma note", i)
		}
	}
	// Global positions 14 (head) and 15 (continuation) must share a chunk.
	chunkOf := map[int]int{}
	pos := 0
	for i, c := range chunks {
		for range c.Notes {
			chunkOf[pos] = i
			pos++
		}
	}
	if pos != len(s.Notes) {
		t.Fatalf("chunks hold %d notes, want %d", pos, len(s.Notes))
	}
	if chunkOf[14] != chunkOf[15] {
		t.Fatalf("slur split across chunks: head=%d slur=%d", chunkOf[14], chunkOf[15])
	}
}

func TestAddSongDisambiguatesWithArtist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "songs.json")
	if err := InitCatalog(path); err != nil {
		t.Fatal(err)
	}
	notes := []Note{{MIDI: 60, Beats: 1, Lyric: "白"}}
	if err := AddSong(path, Song{Name: "同名", Artist: "甲", BPM: 100, Notes: notes}); err != nil {
		t.Fatal(err)
	}
	if err := AddSong(path, Song{Name: "同名", Artist: "乙", BPM: 100, Notes: notes}); err != nil {
		t.Fatalf("same title with another artist should be allowed: %v", err)
	}
	if err := AddSong(path, Song{Name: "同名", Artist: "甲", BPM: 100, Notes: notes}); err == nil {
		t.Fatal("same title and artist should be rejected")
	}
	if m := Matches("同名"); len(m) != 2 {
		t.Fatalf("matches = %d, want 2", len(m))
	}
	if _, ok := Find("同名"); ok {
		t.Fatal("bare title with two versions must stay ambiguous")
	}
	s, ok := Find("同名 - 乙")
	if !ok || s.Artist != "乙" {
		t.Fatalf("Find(label) = %+v, %v", s, ok)
	}
}

func TestWorkerEnv(t *testing.T) {
	has := func(env []string, kv string) bool {
		for _, got := range env {
			if got == kv {
				return true
			}
		}
		return false
	}
	env := workerEnv("  ")
	if !has(env, "PYTHONUTF8=1") || !has(env, "PYTHONIOENCODING=utf-8") {
		t.Fatalf("utf-8 env missing in %v", env)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "DS_PROVIDERS=") {
			t.Fatalf("unexpected provider in %v", env)
		}
	}
	env = workerEnv("DmlExecutionProvider")
	if !has(env, "DS_PROVIDERS=DmlExecutionProvider") {
		t.Fatalf("provider env missing in %v", env)
	}
}

func TestTransposedShiftsMIDI(t *testing.T) {
	s := Song{Name: "t", BPM: 60, Transpose: -12, Notes: []Note{{MIDI: 72, Beats: 1, Lyric: "啊"}}}
	got := Transposed(s)
	if got.Notes[0].MIDI != 60 {
		t.Fatalf("midi = %d, want 60", got.Notes[0].MIDI)
	}
	if s.Notes[0].MIDI != 72 {
		t.Fatalf("source mutated: %d", s.Notes[0].MIDI)
	}
	if Transposed(Song{Name: "x"}).Notes != nil {
		t.Fatal("zero transpose should not touch notes")
	}
}
