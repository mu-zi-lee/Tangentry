package subtitles

import "testing"

func TestBilibiliDefaultReadRequiresDeclaredManualBodyInBestReadableLanguage(t *testing.T) {
	for _, language := range []string{"en", "zh", "zh-Hant", "ja"} {
		t.Run(language, func(t *testing.T) {
			automatic := Track{Language: language, Automatic: true, Source: "ai", Cues: []Cue{{Start: 0, End: 1, Text: "readable automatic fixture"}}}
			manual := Track{Language: language, Source: "cc", Cues: []Cue{{Start: 0, End: 1, Text: "readable manual fixture"}}}
			languages := []Language{{Language: language, Source: "cc", HasURL: true}, {Language: language, Source: "ai", Automatic: true, HasURL: true}}
			if !BilibiliPreferredBodyMissing(languages, []Track{automatic}) {
				t.Fatal("same-language automatic body hid missing declared manual captions")
			}
			if BilibiliPreferredBodyMissing(languages, []Track{automatic, manual}) {
				t.Fatal("readable same-language manual captions still marked missing")
			}
			if BilibiliPreferredBodyMissing(languages[1:], []Track{automatic}) {
				t.Fatal("automatic-only language required undeclared manual captions")
			}
		})
	}
}

func TestBilibiliDefaultSameLanguageRecoveryDoesNotChangeCrossLanguagePriority(t *testing.T) {
	automatic := Track{Language: "en", Automatic: true, Source: "ai", Cues: []Cue{{Start: 0, End: 1, Text: "English fixture"}}}
	languages := []Language{{Language: "en", Source: "cc", HasURL: true}, {Language: "de", Source: "cc", HasURL: true}}
	for _, chinese := range []Track{
		{Language: "zh-Hans", Source: "cc", Cues: automatic.Cues},
		{Language: "ai-zh", Automatic: true, Source: "ai", Cues: automatic.Cues},
	} {
		if BilibiliPreferredBodyMissing(languages, []Track{automatic, chinese}) {
			t.Fatal("lower-priority language forced recovery despite readable preferred Chinese captions")
		}
	}
	if BilibiliPreferredBodyMissing(languages[1:], []Track{automatic}) {
		t.Fatal("another equally ranked language forced recovery")
	}
}

func TestBilibiliGenericManualChineseBeatsAutomaticChinese(t *testing.T) {
	if got, want := BilibiliTrackPriority("zh", false), 1; got != want {
		t.Fatalf("generic manual Chinese priority = %d, want %d", got, want)
	}
	if got, want := BilibiliTrackPriority("ai-zh", true), 2; got != want {
		t.Fatalf("generic AI Chinese priority = %d, want %d", got, want)
	}
	languages := []Language{
		{Language: "ai-zh", Source: "ai", Automatic: true, HasURL: true},
		{Language: "zh", Source: "cc", HasURL: true},
	}
	tracks := []Track{{Language: "ai-zh", Source: "ai", Automatic: true, Cues: []Cue{{Start: 0, End: 1, Text: "AI"}}}}
	if !BilibiliPreferredBodyMissing(languages, tracks) {
		t.Fatal("readable ai-zh must not hide a declared generic manual zh body")
	}
	tracks = append(tracks, Track{Language: "zh", Source: "cc", Cues: []Cue{{Start: 0, End: 1, Text: "CC"}}})
	if BilibiliPreferredBodyMissing(languages, tracks) {
		t.Fatal("readable generic manual zh should satisfy the preferred body")
	}
}

func TestBilibiliAILanguageMarkerIsAutomaticWithoutSeparateFlag(t *testing.T) {
	if got, want := BilibiliTrackPriority("ai-zh", false), 2; got != want {
		t.Fatalf("ai-zh without an automatic flag priority = %d, want %d", got, want)
	}
}
