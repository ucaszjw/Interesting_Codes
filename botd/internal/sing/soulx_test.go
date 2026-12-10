package sing

import "testing"

func TestBuildSoulXSyllablesCarriesMelismaPitch(t *testing.T) {
	s := Song{Name: "x", BPM: 60, Notes: []Note{
		{MIDI: 60, Beats: 1, Lyric: "啊"},
		{MIDI: 62, Beats: 2, Lyric: "-"},
		{MIDI: 64, Beats: 0.5, Lyric: "哦"},
	}}
	got := BuildSoulXSyllables(s)
	if len(got) != 3 {
		t.Fatalf("syllables = %d, want 3: %+v", len(got), got)
	}
	if got[0].Ch != "啊" || got[0].MIDI != 60 || got[0].MS != 1000 {
		t.Fatalf("first syllable = %+v, want {啊 60 1000}", got[0])
	}
	if got[1].Ch != "啊" || got[1].MIDI != 62 || got[1].MS != 2000 {
		t.Fatalf("melisma syllable = %+v, want {啊 62 2000}", got[1])
	}
	if got[2].Ch != "哦" || got[2].MS != 500 {
		t.Fatalf("second syllable = %+v", got[2])
	}
}
