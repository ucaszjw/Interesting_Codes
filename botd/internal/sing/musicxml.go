package sing

import (
	"encoding/xml"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// MusicXMLOptions controls how an OMR-generated MusicXML file becomes a Song.
type MusicXMLOptions struct {
	Name   string  // override the title from the file
	Artist string  // optional performer, disambiguates same-titled songs
	BPM    float64 // 0 means "use 72"
	Key    string  // printed key, e.g. "1=A4"; empty means read it from the file
	Shift  int     // extra semitones, applied after the key correction
}

type xmlScore struct {
	Work    xmlWork     `xml:"work"`
	Credits []xmlCredit `xml:"credit"`
	Parts   []xmlPart   `xml:"part"`
}

type xmlWork struct {
	Title string `xml:"work-title"`
}

type xmlCredit struct {
	Type  string `xml:"credit-type"`
	Words string `xml:"credit-words"`
}

type xmlPart struct {
	ID       string       `xml:"id,attr"`
	Measures []xmlMeasure `xml:"measure"`
}

type xmlMeasure struct {
	Attributes xmlAttr   `xml:"attributes"`
	Notes      []xmlNote `xml:"note"`
}

type xmlAttr struct {
	Divisions int `xml:"divisions"`
	Key       struct {
		Fifths int `xml:"fifths"`
	} `xml:"key"`
}

type xmlNote struct {
	Grace  *struct{}  `xml:"grace"`
	Chord  *struct{}  `xml:"chord"`
	Rest   *struct{}  `xml:"rest"`
	Pitch  xmlPitch   `xml:"pitch"`
	Dur    int        `xml:"duration"`
	Ties   []xmlTie   `xml:"tie"`
	Tieds  []xmlTie   `xml:"notations>tied"`
	Slurs  []xmlSlur  `xml:"notations>slur"`
	Lyrics []xmlLyric `xml:"lyric"`
}

type xmlSlur struct {
	Type string `xml:"type,attr"`
}

type xmlPitch struct {
	Step   string `xml:"step"`
	Alter  int    `xml:"alter"`
	Octave int    `xml:"octave"`
}

type xmlTie struct {
	Type string `xml:"type,attr"`
}

type xmlLyric struct {
	Number   string `xml:"number,attr"`
	Syllabic string `xml:"syllabic"`
	Text     string `xml:"text"`
}

var keyRE = regexp.MustCompile(`(?i)[=＝]\s*([#♯b♭]?)\s*([A-G])\s*([#♯b♭]?)\s*([0-9])?`)

// ParseMusicXML turns a MusicXML score (as written by Dolce) into a Song.
// It keeps the first lyric verse, merges ties into one long note, and drops
// grace notes, chords and rests. The printed key is taken from a "1=A" style
// caption, because OMR tools normally write every score as if it were in C.
func ParseMusicXML(data []byte, opts MusicXMLOptions) (Song, error) {
	var score xmlScore
	if err := xml.Unmarshal(data, &score); err != nil {
		return Song{}, fmt.Errorf("MusicXML 解析失败：%w", err)
	}
	if len(score.Parts) == 0 {
		return Song{}, fmt.Errorf("MusicXML 里没有 part")
	}

	// Piano reductions can contain several parts; the sung line is the one
	// with the most syllables.
	part := score.Parts[0]
	best := -1
	for _, p := range score.Parts {
		n := 0
		for _, m := range p.Measures {
			for _, note := range m.Notes {
				if note.Grace == nil && note.Chord == nil && note.Rest == nil && lyricOf(note) != "" {
					n++
				}
			}
		}
		if n > best {
			best, part = n, p
		}
	}

	divisions := 0
	for _, m := range part.Measures {
		if m.Attributes.Divisions > 0 {
			divisions = m.Attributes.Divisions
			break
		}
	}
	if divisions <= 0 {
		return Song{}, fmt.Errorf("MusicXML 缺少 divisions")
	}

	var notes []Note
	last := -1
	inSlur := false
	for _, m := range part.Measures {
		for _, n := range m.Notes {
			if n.Grace != nil || n.Chord != nil || n.Rest != nil || n.Dur <= 0 {
				continue
			}
			midi := n.Pitch.midi()
			if midi < 0 {
				continue
			}
			beats := float64(n.Dur) / float64(divisions)
			// A tie continuation belongs to the previous syllable.
			if hasTie(n, "stop") && last >= 0 && notes[last].MIDI == midi {
				if notes[last].Beats+beats <= 16 {
					notes[last].Beats += beats
				}
				continue
			}
			lyric := lyricOf(n)
			if lyric == "" && inSlur && last >= 0 {
				// Inside a slur with no new syllable: a melisma continuation.
				// Keep its own pitch and mark it "-" so the singer carries the
				// vowel across the note instead of re-articulating the word.
				notes = append(notes, Note{MIDI: midi, Beats: beats, Lyric: "-"})
				last = len(notes) - 1
			} else if lyric == "" {
				// Intro notes and OCR fragments (e.g. stray Latin letters) have
				// no singable syllable: hold the previous one instead.
				if last >= 0 && notes[last].Beats+beats <= 16 {
					notes[last].Beats += beats
				}
				continue
			} else {
				notes = append(notes, Note{MIDI: midi, Beats: beats, Lyric: lyric})
				last = len(notes) - 1
			}
			for _, sl := range n.Slurs {
				if sl.Type == "stop" {
					inSlur = false
				}
			}
			for _, sl := range n.Slurs {
				if sl.Type == "start" {
					inSlur = true
				}
			}
		}
	}
	if len(notes) == 0 {
		return Song{}, fmt.Errorf("没有识别出带歌词的音符")
	}

	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = score.title()
	}
	if name == "" {
		name = "未命名"
	}
	bpm := opts.BPM
	if bpm <= 0 {
		bpm = 72
	}

	keyText := strings.TrimSpace(opts.Key)
	if keyText == "" {
		keyText = score.keyText()
	}
	shift := opts.Shift
	if tonic, ok := parseKeyMidi(keyText); ok {
		shift += tonic - 60
	}
	transpose(notes, shift)

	return Song{Name: name, Artist: strings.TrimSpace(opts.Artist), BPM: bpm, Notes: notes}, nil
}

func (s xmlScore) title() string {
	for _, c := range s.Credits {
		if strings.EqualFold(strings.TrimSpace(c.Type), "subtitle") {
			if w := strings.TrimSpace(c.Words); w != "" {
				return w
			}
		}
	}
	for _, c := range s.Credits {
		if strings.EqualFold(strings.TrimSpace(c.Type), "title") {
			if w := strings.TrimSpace(c.Words); w != "" && !looksLikeKey(w) {
				return w
			}
		}
	}
	if w := strings.TrimSpace(s.Work.Title); w != "" && !looksLikeKey(w) {
		return w
	}
	return ""
}

func (s xmlScore) keyText() string {
	if w := strings.TrimSpace(s.Work.Title); looksLikeKey(w) {
		return w
	}
	for _, c := range s.Credits {
		if w := strings.TrimSpace(c.Words); looksLikeKey(w) {
			return w
		}
	}
	return ""
}

func looksLikeKey(s string) bool {
	return keyRE.MatchString(s)
}

func parseKeyMidi(s string) (int, bool) {
	m := keyRE.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	lead, trail := m[1], m[3]
	if lead != "" && trail != "" {
		return 0, false
	}
	acc := trail
	if acc == "" {
		acc = lead
	}
	pc := map[string]int{"C": 0, "D": 2, "E": 4, "F": 5, "G": 7, "A": 9, "B": 11}[strings.ToUpper(m[2])]
	switch acc {
	case "#", "♯":
		pc++
	case "b", "♭":
		pc--
	}
	octave := 4
	if m[4] != "" {
		if v, err := strconv.Atoi(m[4]); err == nil && v >= 0 && v <= 9 {
			octave = v
		}
	}
	return 12*(octave+1) + pc, true
}

func (p xmlPitch) midi() int {
	steps := map[string]int{"C": 0, "D": 2, "E": 4, "F": 5, "G": 7, "A": 9, "B": 11}
	pc, ok := steps[strings.ToUpper(strings.TrimSpace(p.Step))]
	if !ok || p.Octave <= 0 {
		return -1
	}
	return 12*(p.Octave+1) + pc + p.Alter
}

func lyricOf(n xmlNote) string {
	for _, l := range n.Lyrics {
		if l.Number != "" && l.Number != "1" {
			continue
		}
		if s := cleanLyric(l.Text); s != "" {
			return s
		}
	}
	for _, l := range n.Lyrics {
		if s := cleanLyric(l.Text); s != "" {
			return s
		}
	}
	return ""
}

func cleanLyric(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	switch s {
	case "-", "—", "–", "－":
		return "-"
	}
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return string(r)
		}
	}
	return ""
}

func hasTie(n xmlNote, kind string) bool {
	for _, t := range n.Ties {
		if strings.EqualFold(strings.TrimSpace(t.Type), kind) {
			return true
		}
	}
	for _, t := range n.Tieds {
		if strings.EqualFold(strings.TrimSpace(t.Type), kind) {
			return true
		}
	}
	return false
}

func transpose(notes []Note, semitones int) {
	if semitones == 0 {
		return
	}
	for i := range notes {
		notes[i].MIDI += semitones
	}
}
