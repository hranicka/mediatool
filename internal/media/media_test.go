package media

import (
	"reflect"
	"testing"

	"github.com/hranicka/mediatool/internal/probe"
)

func TestExpandWhitelist(t *testing.T) {
	got := ExpandWhitelist([]string{"CS", "en", "ger", "French", "fre", "fra"})
	want := []string{"cs", "en", "de", "fr"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// full names and every ISO alias spelling collapse to the same code
	got = ExpandWhitelist([]string{"Czech", "cze", "ces", "cz", "English", "eng"})
	if !reflect.DeepEqual(got, []string{"cs", "en"}) {
		t.Errorf("aliases: got %v", got)
	}
}

func TestLangKept(t *testing.T) {
	wl := ExpandWhitelist([]string{"cs", "en"})

	kept := []string{"", "und", "unknown", "cs", "CES", "cze", "cz", "en", "ENG", "eng",
		"English", "english", "Czech", "czech", "qaa", "qtz", "QAA", "qcz"}
	for _, tag := range kept {
		if !LangKept(tag, wl) {
			t.Errorf("tag %q should be kept", tag)
		}
	}
	dropped := []string{"ger", "rus", "jpn", "German", "French", "qua"}
	for _, tag := range dropped {
		if LangKept(tag, wl) {
			t.Errorf("tag %q should be dropped", tag)
		}
	}
}

func TestLangKeptGenericAliases(t *testing.T) {
	wl := ExpandWhitelist([]string{"cs", "en", "fr", "de", "ja"})
	kept := []string{"fr", "FR", "fra", "fre", "French", "french", "de", "deu", "ger", "German",
		"ja", "jpn", "Japanese", "cs", "cze", "cz", "en", "eng"}
	for _, tag := range kept {
		if !LangKept(tag, wl) {
			t.Errorf("tag %q should be kept by %v", tag, wl)
		}
	}
	dropped := []string{"es", "spa", "Spanish", "it", "ita", "Italian", "da", "dan", "Danish"}
	for _, tag := range dropped {
		if LangKept(tag, wl) {
			t.Errorf("tag %q should be dropped by %v", tag, wl)
		}
	}
}

func TestReservedLocal(t *testing.T) {
	reserved := []string{"qaa", "qaz", "qba", "qcz", "qta", "qtz"}
	for _, tag := range reserved {
		if !reservedLocal(tag) {
			t.Errorf("%q is in the qaa..qtz local-use range", tag)
		}
	}
	notReserved := []string{"qua", "qzz", "q", "qaaa", "eng", "und", ""}
	for _, tag := range notReserved {
		if reservedLocal(tag) {
			t.Errorf("%q is outside the qaa..qtz local-use range", tag)
		}
	}
}

func TestCommentary(t *testing.T) {
	yes := []string{"Director's Cut", "Commentary", "Audio comment track", "directors commentary"}
	for _, title := range yes {
		if !Commentary(title) {
			t.Errorf("title %q should be commentary", title)
		}
	}
	no := []string{"", "Original", "DTS-HD MA 5.1", "Behind the scenes"}
	for _, title := range no {
		if Commentary(title) {
			t.Errorf("title %q should not be commentary", title)
		}
	}
}

func TestIsCoverArt(t *testing.T) {
	cases := []struct {
		codec     string
		attached  int
		wantCover bool
	}{
		{"mjpeg", 0, true},
		{"png", 0, true},
		{"h264", 1, true},
		{"h264", 0, false},
		{"hevc", 0, false},
	}
	for _, c := range cases {
		s := probe.Stream{CodecName: c.codec, Disposition: probe.Disposition{AttachedPic: c.attached}}
		if got := IsCoverArt(s); got != c.wantCover {
			t.Errorf("IsCoverArt(%s, attached=%d) = %v, want %v", c.codec, c.attached, got, c.wantCover)
		}
	}
}

func TestLangMatches(t *testing.T) {
	wl := ExpandWhitelist([]string{"cs"})
	for _, tag := range []string{"cs", "CES", "cze", "cz", "Czech", "czech"} {
		if !LangMatches(tag, wl) {
			t.Errorf("tag %q must match the Czech aliases", tag)
		}
	}
	wlFr := ExpandWhitelist([]string{"fr"})
	for _, tag := range []string{"fr", "fra", "fre", "French"} {
		if !LangMatches(tag, wlFr) {
			t.Errorf("tag %q must match the French aliases", tag)
		}
	}
	for _, tag := range []string{"", "und", "unknown", "en", "eng", "English", "ger"} {
		if LangMatches(tag, wl) {
			t.Errorf("tag %q must not match the Czech aliases", tag)
		}
	}
}
