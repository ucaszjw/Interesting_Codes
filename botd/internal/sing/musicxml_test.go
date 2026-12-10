package sing

import "testing"

const testScore = `<?xml version="1.0" encoding="UTF-8"?>
<score-partwise version="3.1">
  <work><work-title>1=A4</work-title></work>
  <credit><credit-type>subtitle</credit-type><credit-words>测试歌</credit-words></credit>
  <part-list><score-part id="P1"><part-name>Melody</part-name></score-part></part-list>
  <part id="P1">
    <measure number="1">
      <attributes><divisions>4</divisions><key><fifths>0</fifths></key>
        <time><beats>4</beats><beat-type>4</beat-type></time></attributes>
      <note><grace/><pitch><step>B</step><octave>3</octave></pitch><type>16th</type></note>
      <note><pitch><step>C</step><octave>4</octave></pitch><duration>4</duration><type>quarter</type>
        <lyric number="1"><syllabic>single</syllabic><text>梦</text></lyric>
        <lyric number="2"><syllabic>single</syllabic><text>枕</text></lyric>
      </note>
      <note><chord/><pitch><step>E</step><octave>4</octave></pitch><duration>4</duration></note>
      <note><rest/><duration>4</duration></note>
      <note><pitch><step>D</step><octave>4</octave></pitch><duration>4</duration><type>quarter</type>
        <lyric number="1"><syllabic>single</syllabic><text>中</text></lyric>
      </note>
    </measure>
    <measure number="2">
      <note><pitch><step>E</step><octave>4</octave></pitch><duration>4</duration><type>quarter</type>
        <tie type="start"/><notations><tied type="start" number="1"/></notations>
        <lyric number="1"><syllabic>single</syllabic><text>人</text></lyric>
      </note>
      <note><pitch><step>E</step><octave>4</octave></pitch><duration>8</duration><type>half</type>
        <tie type="stop"/><notations><tied type="stop" number="1"/></notations>
      </note>
      <note><pitch><step>G</step><octave>4</octave></pitch><duration>4</duration><type>quarter</type>
        <lyric number="1"><syllabic>single</syllabic><text>-</text></lyric>
      </note>
    </measure>
  </part>
</score-partwise>`

func TestParseMusicXMLBuildsSong(t *testing.T) {
	song, err := ParseMusicXML([]byte(testScore), MusicXMLOptions{BPM: 65})
	if err != nil {
		t.Fatal(err)
	}
	if song.Name != "测试歌" || song.BPM != 65 {
		t.Fatalf("song = %+v", song)
	}
	if len(song.Notes) != 4 {
		t.Fatalf("notes = %d, want 4: %+v", len(song.Notes), song.Notes)
	}
	// 1=A4: OMR writes the melody as if it were in C, so everything is +9.
	wantMIDI := []int{69, 71, 73, 76}
	wantBeats := []float64{1, 1, 3, 1}
	wantLyric := []string{"梦", "中", "人", "-"}
	for i := range song.Notes {
		n := song.Notes[i]
		if n.MIDI != wantMIDI[i] || n.Beats != wantBeats[i] || n.Lyric != wantLyric[i] {
			t.Errorf("note %d = %+v, want midi=%d beats=%v lyric=%q", i+1, n, wantMIDI[i], wantBeats[i], wantLyric[i])
		}
	}
}

func TestParseMusicXMLKeyOverride(t *testing.T) {
	song, err := ParseMusicXML([]byte(testScore), MusicXMLOptions{Key: "1=C"})
	if err != nil {
		t.Fatal(err)
	}
	if song.Notes[0].MIDI != 60 {
		t.Fatalf("first midi = %d, want 60", song.Notes[0].MIDI)
	}
}

func TestParseMusicXMLRejectsJunk(t *testing.T) {
	if _, err := ParseMusicXML([]byte(`<score-partwise></score-partwise>`), MusicXMLOptions{}); err == nil {
		t.Fatal("expected an error for a score without parts")
	}
	if _, err := ParseMusicXML([]byte(`not xml`), MusicXMLOptions{}); err == nil {
		t.Fatal("expected an error for invalid XML")
	}
}

func TestParseMusicXMLMergesSingletonNonHanLyrics(t *testing.T) {
	xml := `<score-partwise version="4.0">
  <work><work-title>1=A4</work-title></work>
  <part-list><score-part id="P1"><part-name>V</part-name></score-part></part-list>
  <part id="P1">
    <measure number="1">
      <attributes><divisions>1</divisions></attributes>
      <note><pitch><step>A</step><octave>4</octave></pitch><duration>1</duration><lyric><text>梦</text></lyric></note>
      <note><pitch><step>B</step><octave>4</octave></pitch><duration>1</duration><lyric><text>D</text></lyric></note>
      <note><pitch><step>C</step><octave>5</octave></pitch><duration>2</duration><lyric><text>中</text></lyric></note>
    </measure>
  </part>
</score-partwise>`
	song, err := ParseMusicXML([]byte(xml), MusicXMLOptions{Name: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if len(song.Notes) != 2 {
		t.Fatalf("notes = %d, want 2", len(song.Notes))
	}
	if song.Notes[0].Lyric != "梦" || song.Notes[0].Beats != 2 {
		t.Fatalf("first note = %+v, want lyric 梦 beats 2", song.Notes[0])
	}
	if song.Notes[1].Lyric != "中" {
		t.Fatalf("second note lyric = %q, want 中", song.Notes[1].Lyric)
	}
}

func TestParseKeyMidiLeadingFlat(t *testing.T) {
	for _, in := range []string{"1=bD", "1=♭D", "1=Db", "1=D♭"} {
		if got, ok := parseKeyMidi(in); !ok || got != 61 {
			t.Fatalf("parseKeyMidi(%q) = %d,%v want 61,true", in, got, ok)
		}
	}
}
