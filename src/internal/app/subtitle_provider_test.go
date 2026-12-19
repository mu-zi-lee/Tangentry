package app

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"tangentry/internal/subtitles"
)

type providerFixture struct {
	name    string
	doc     subtitles.Document
	err     error
	readIDs *[]string
}

func (p providerFixture) ReadSubtitlesLanguage(ctx context.Context, id, _ string) (subtitles.Document, error) {
	return p.ReadSubtitles(ctx, id)
}

type blockingSubtitleProvider struct{}

func (blockingSubtitleProvider) ReadSubtitles(ctx context.Context, _ string) (subtitles.Document, error) {
	<-ctx.Done()
	return subtitles.Document{}, ctx.Err()
}

func (p providerFixture) ReadSubtitles(_ context.Context, id string) (subtitles.Document, error) {
	if p.readIDs != nil {
		*p.readIDs = append(*p.readIDs, id)
	}
	if p.err != nil {
		return p.doc, p.err
	}
	if p.doc.VideoID != "" {
		return p.doc, nil
	}
	return subtitles.Document{VideoID: p.name}, nil
}

func (p providerFixture) ReadYouTubeSubtitles(context.Context, string, string) (subtitles.Document, error) {
	return subtitles.Document{VideoID: p.name}, nil
}

func TestSubtitleProviderRoutesPlatformAndYouTubeToTheirOwnReaders(t *testing.T) {
	provider := subtitleProvider{bilibili: providerFixture{name: "native-bilibili"}, youtube: providerFixture{name: "ytdlp-youtube"}}
	bilibili, err := provider.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || bilibili.VideoID != "native-bilibili" {
		t.Fatalf("B站 was not routed to native reader: %+v, %v", bilibili, err)
	}
	youtube, err := provider.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "en")
	if err != nil || youtube.VideoID != "ytdlp-youtube" {
		t.Fatalf("YouTube was not routed to yt-dlp reader: %+v, %v", youtube, err)
	}
}

func TestSubtitleProviderFallsBackToYTDLPWhenNativeHasNoTracks(t *testing.T) {
	for _, test := range []struct {
		name   string
		native providerFixture
		tool   providerFixture
		status string
	}{
		{name: "native none", native: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "none", Tracks: []subtitles.Track{}}}, tool: providerFixture{doc: providerFallbackDocument()}},
		{name: "native api empty", native: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "api_empty", Tracks: []subtitles.Track{}}}, tool: providerFixture{doc: providerFallbackDocument()}},
		{name: "native languages without body", native: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "error", Languages: []subtitles.Language{{Language: "zh-CN", HasURL: true}}}}, tool: providerFixture{doc: providerFallbackDocument()}, status: "error"},
		{name: "native error", native: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "error", ErrorCode: -101, Tracks: []subtitles.Track{}}}, tool: providerFixture{doc: providerFallbackDocument()}},
		{name: "native rate limited", native: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "rate_limited", ErrorCode: 412, Tracks: []subtitles.Track{}}}, tool: providerFixture{doc: providerFallbackDocument()}},
		{name: "native reader error", native: providerFixture{err: errors.New("fixture native failure")}, tool: providerFixture{doc: providerFallbackDocument()}},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := subtitleProvider{bilibili: test.native, ytdlp: test.tool}
			doc, err := provider.ReadSubtitles(context.Background(), "BV17x411w7KC")
			status := test.status
			if status == "" {
				status = "ai"
			}
			if err != nil || doc.Status != status || status == "error" && doc.ErrorMessage == "" || len(doc.Tracks) != 1 || doc.Tracks[0].Source != "yt-dlp" || !doc.Tracks[0].Automatic {
				t.Fatalf("yt-dlp track did not replace empty native result: %+v %v", doc, err)
			}
			if len(doc.Parts) != 1 || doc.Parts[0].Tracks[0].Source != "yt-dlp" {
				t.Fatalf("fallback part was not updated: %+v", doc.Parts)
			}
		})
	}
}

func TestSubtitleProviderDoesNotDowngradeNativeStateWhenYTDLPConfirmsNoTracks(t *testing.T) {
	for _, status := range []string{"api_empty", "error", "rate_limited"} {
		t.Run(status, func(t *testing.T) {
			native := subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: status, ErrorCode: 412, ErrorMessage: "fixture status", Tracks: []subtitles.Track{}}
			provider := subtitleProvider{
				bilibili: providerFixture{doc: native},
				ytdlp:    providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "none", Tracks: []subtitles.Track{}}},
			}
			doc, err := provider.ReadSubtitles(context.Background(), "BV17x411w7KC")
			if err != nil || doc.Status != status || doc.ErrorCode != 412 || doc.ErrorMessage != "fixture status" {
				t.Fatalf("native state was replaced without dual confirmation: %+v %v", doc, err)
			}
		})
	}
}

func TestSubtitleProviderDoesNotReplaceNativeErrorWithNoPartInformation(t *testing.T) {
	nativeErr := errors.New("fixture native error")
	provider := subtitleProvider{bilibili: providerFixture{err: nativeErr}, ytdlp: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Status: "none", Tracks: []subtitles.Track{}}}}
	doc, err := provider.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if !errors.Is(err, nativeErr) || doc.Status != "" {
		t.Fatalf("native failure was hidden by inconclusive fallback: %+v %v", doc, err)
	}
}

func TestSubtitleProviderKeepsNativeFailureWhenFallbackDoesNotConfirmCaptions(t *testing.T) {
	native := subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "rate_limited", ErrorCode: 412, ErrorMessage: "fixture restriction", Tracks: []subtitles.Track{}}
	provider := subtitleProvider{
		bilibili: providerFixture{doc: native},
		ytdlp:    providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Status: "none", Tracks: []subtitles.Track{}}},
	}
	doc, err := provider.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "rate_limited" || doc.ErrorCode != 412 || doc.ErrorMessage != "fixture restriction" {
		t.Fatalf("native status was not preserved: %+v %v", doc, err)
	}
	provider.ytdlp = providerFixture{err: errors.New("fixture tool failure")}
	doc, err = provider.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "rate_limited" || doc.ErrorMessage != "fixture restriction" {
		t.Fatalf("native status was not preserved after tool failure: %+v %v", doc, err)
	}
}

func TestSubtitleProviderReturnsNoneOnlyWhenBothPathsHaveNoTracks(t *testing.T) {
	provider := subtitleProvider{
		bilibili: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "none", Tracks: []subtitles.Track{}}},
		ytdlp:    providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "none", Tracks: []subtitles.Track{}}},
	}
	doc, err := provider.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || doc.Status != "none" || len(doc.Tracks) != 0 {
		t.Fatalf("confirmed absence was not preserved: %+v %v", doc, err)
	}
}

func TestSubtitleProviderDoesNotConfirmAbsenceWhenFallbackFails(t *testing.T) {
	for _, test := range []struct {
		name string
		tool providerFixture
		want error
	}{
		{"unavailable", providerFixture{err: subtitles.ErrUnavailable}, subtitles.ErrUnavailable},
		{"rate limited", providerFixture{err: subtitles.ErrRestricted}, subtitles.ErrRestricted},
		{"requires login", providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Status: "login_required"}}, subtitles.ErrLogin},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := subtitleProvider{
				bilibili: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "none", Tracks: []subtitles.Track{}}},
				ytdlp:    test.tool,
			}
			for _, read := range []func() (subtitles.Document, error){
				func() (subtitles.Document, error) {
					return provider.ReadSubtitles(context.Background(), "BV17x411w7KC")
				},
				func() (subtitles.Document, error) {
					return provider.ReadSubtitlesLanguage(context.Background(), "BV17x411w7KC", "zh-Hans")
				},
			} {
				doc, err := read()
				if !errors.Is(err, test.want) || len(doc.Tracks) != 0 {
					t.Fatalf("failed fallback falsely confirmed absence: %+v %v", doc, err)
				}
			}
		})
	}
}

func TestSubtitleProviderDoesNotUseYTDLPWhenNativeHasTracks(t *testing.T) {
	var fallbackCalls []string
	provider := subtitleProvider{
		bilibili: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "ai", Tracks: []subtitles.Track{{Language: "ai-zh", Source: "ai", Automatic: true, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "native"}}}}}},
		ytdlp:    providerFixture{readIDs: &fallbackCalls},
	}
	doc, err := provider.ReadSubtitles(context.Background(), "BV17x411w7KC")
	if err != nil || len(doc.Tracks) != 1 || doc.Tracks[0].Source != "ai" || len(fallbackCalls) != 0 {
		t.Fatalf("yt-dlp ran despite native tracks: %+v %v calls=%v", doc, err, fallbackCalls)
	}
}

func TestSubtitleProviderRecoversPreferredMissingBodyWithoutDowngradingNative(t *testing.T) {
	nativeTrack := subtitles.Track{Language: "ai-zh", Source: "ai", Automatic: true, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "native AI"}}}
	native := subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "ai", Tracks: []subtitles.Track{nativeTrack}, Languages: []subtitles.Language{
		{Language: "zh-Hans", Source: "cc", HasURL: true}, {Language: "ai-zh", Source: "ai", Automatic: true, HasURL: true},
	}}
	for _, language := range []string{"zh-Hans", "en"} {
		t.Run(language, func(t *testing.T) {
			var calls []string
			fallback := subtitles.Document{VideoID: native.VideoID, Tracks: []subtitles.Track{{Language: language, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "tool CC"}}}}}
			provider := subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: providerFixture{doc: fallback, readIDs: &calls}}
			doc, err := provider.ReadSubtitles(context.Background(), native.VideoID)
			if err != nil || len(calls) != 1 {
				t.Fatal("missing preferred body did not trigger fallback", doc, err, calls)
			}
			if language == "en" {
				if len(doc.Tracks) != 1 || doc.Tracks[0].Source != "ai" || doc.Status != "error" || doc.ErrorMessage == "" {
					t.Fatal("lower-priority tool track downgraded native AI", doc)
				}
				return
			}
			if doc.Status != "cc" || len(doc.Tracks) != 2 || doc.Tracks[0].Language != "zh-Hans" || doc.Tracks[0].Source != "yt-dlp" || doc.Tracks[1].Source != "ai" || len(doc.Languages) != 2 || len(doc.Parts) != 1 {
				t.Fatal("preferred recovery lost readable native track or metadata", doc)
			}
		})
	}
}

func TestSubtitleProviderRetainsNativeAIClassificationAcrossToolFallback(t *testing.T) {
	native := subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "error", Languages: []subtitles.Language{{Language: "zh-Hans", Source: "ai", Automatic: true, HasURL: true}}}
	fallback := subtitles.Document{VideoID: native.VideoID, Tracks: []subtitles.Track{{Language: "zh-Hans", Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "AI caption from inline SRT"}}}}}
	provider := subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: providerFixture{doc: fallback}}
	for _, read := range []func() (subtitles.Document, error){
		func() (subtitles.Document, error) {
			return provider.ReadSubtitles(context.Background(), native.VideoID)
		},
		func() (subtitles.Document, error) {
			return provider.ReadSubtitlesLanguage(context.Background(), native.VideoID, "zh-Hans")
		},
	} {
		doc, err := read()
		if err != nil || doc.Status != "ai" || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || !doc.Languages[0].Automatic || doc.Tracks[0].Source != "yt-dlp" {
			t.Fatal("tool fallback promoted known AI to manual CC", doc, err)
		}
	}
	if fallback.Tracks[0].Automatic {
		t.Fatal("fallback provider result mutated")
	}
}

func TestSubtitleProviderPreferredRecoveryPreservesReadableNativeBodies(t *testing.T) {
	const id = "BV17x411w7KC"
	nativeCC := subtitles.Track{Language: "en", Source: "cc", Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "verified native CC"}}}
	nativeAI := subtitles.Track{Language: "ai-zh", Source: "ai", Automatic: true, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "readable native AI"}}}
	native := subtitles.Document{
		VideoID: id, Part: 1, Status: "ai", Tracks: []subtitles.Track{nativeAI, nativeCC},
		Languages: []subtitles.Language{{Language: "zh-Hans", Source: "cc", HasURL: true}, {Language: "ai-zh", Source: "ai", Automatic: true, HasURL: true}, {Language: "en", Source: "cc", HasURL: true}},
	}
	fallback := subtitles.Document{VideoID: id, Languages: []subtitles.Language{{Language: "zh-Hans", HasURL: true}, {Language: "en", HasURL: true}, {Language: "ai-zh", Automatic: true, HasURL: true}}, Tracks: []subtitles.Track{
		{Language: "zh-Hans", Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "recovered missing CC"}}},
		{Language: "en", Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "different tool body"}}},
		{Language: "ai-zh", Automatic: true, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "different tool AI"}}},
	}}
	var calls []string
	provider := subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: providerFixture{doc: fallback, readIDs: &calls}}
	doc, err := provider.ReadSubtitles(context.Background(), id)
	if err != nil || doc.Status != "cc" || len(calls) != 1 || len(doc.Tracks) != 3 || doc.Tracks[0].Language != "zh-Hans" || doc.Tracks[0].Source != "yt-dlp" {
		t.Fatalf("preferred recovery failed: status=%s tracks=%d tool=%d err=%v", doc.Status, len(doc.Tracks), len(calls), err)
	}
	for _, expected := range []subtitles.Track{nativeCC, nativeAI} {
		found := false
		for _, track := range doc.Tracks {
			if track.Language == expected.Language && track.Automatic == expected.Automatic {
				found = true
				if track.Source != expected.Source || len(track.Cues) != 1 || track.Cues[0] != expected.Cues[0] {
					t.Fatalf("preferred recovery overwrote readable %s body or provenance", expected.Language)
				}
			}
		}
		if !found {
			t.Fatalf("preferred recovery discarded readable %s body", expected.Language)
		}
		found = false
		for _, language := range doc.Languages {
			if language.Language == expected.Language && language.Automatic == expected.Automatic {
				found = true
				if language.Source != expected.Source || !language.HasURL {
					t.Fatalf("language menu lost readable %s provenance", expected.Language)
				}
			}
		}
		if !found {
			t.Fatalf("language menu lost readable %s identity", expected.Language)
		}
	}
	if len(doc.Parts) != 1 || len(doc.Parts[0].Tracks) != 3 || fallback.Tracks[0].Source != "" || fallback.Tracks[1].Cues[0].Text != "different tool body" || fallback.Languages[1].Source != "" || native.Tracks[0].Source != "ai" {
		t.Fatal("recovery lost part tracks or mutated a provider response")
	}
}

func TestSubtitleProviderSelectedLanguageRecoversMissingSameLanguageCC(t *testing.T) {
	const id, language = "BV17x411w7KC", "zh-Hans"
	ai := subtitles.Track{Language: language, Source: "ai", Automatic: true, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "readable AI"}}}
	toolAI := subtitles.Track{Language: language, Automatic: true, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "different tool AI"}}}
	native := subtitles.Document{VideoID: id, Part: 1, Status: "ai", Tracks: []subtitles.Track{ai}, Languages: []subtitles.Language{
		{Language: language, Source: "cc", HasURL: true},
		{Language: language, Source: "ai", Automatic: true, HasURL: true},
		{Language: "zh-CN", Source: "cc", HasURL: true},
	}}
	for _, test := range []struct {
		name   string
		tool   providerFixture
		status string
	}{
		{"empty", providerFixture{doc: subtitles.Document{VideoID: id, Status: "none"}}, "error"},
		{"restricted", providerFixture{err: subtitles.ErrRestricted}, "rate_limited"},
		{"login", providerFixture{err: subtitles.ErrLogin}, "login_required"},
		{"automatic body", providerFixture{doc: subtitles.Document{VideoID: id, Status: "available", Tracks: []subtitles.Track{toolAI}}}, "error"},
		{"ambiguous inline body", providerFixture{doc: subtitles.Document{VideoID: id, Status: "available", Tracks: []subtitles.Track{{Language: language, Cues: toolAI.Cues}}}}, "error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			tool := test.tool
			tool.readIDs = &calls
			provider := subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: tool}
			doc, err := provider.ReadSubtitlesLanguage(context.Background(), id, language)
			if err != nil || len(calls) != 1 || doc.Status != test.status || doc.ErrorMessage == "" || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || doc.Tracks[0].Source != ai.Source || doc.Tracks[0].Cues[0] != ai.Cues[0] {
				t.Fatal("selected-language AI hid the missing same-language CC", doc, err, calls)
			}
			if native.Status != "ai" || native.Tracks[0].Source != "ai" {
				t.Fatal("native partial result mutated")
			}
		})
	}
	// A CC declaration in another language must not force a retry after the
	// requested language's only declared (automatic) track has been read.
	native.Languages = native.Languages[1:]
	var calls []string
	provider := subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: providerFixture{readIDs: &calls}}
	doc, err := provider.ReadSubtitlesLanguage(context.Background(), id, language)
	if err != nil || len(calls) != 0 || doc.Status != "ai" {
		t.Fatal("unrequested language forced preferred-track recovery", doc, err, calls)
	}
}

func TestSubtitleProviderDefaultReadDoesNotTreatSameLanguageAIAsRecoveredManualCaptions(t *testing.T) {
	for _, language := range []string{"en", "zh-Hant"} {
		t.Run(language, func(t *testing.T) {
			const id = "BV17x411w7KC"
			ai := subtitles.Track{Language: language, Source: "ai", Automatic: true, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "readable native AI"}}}
			native := subtitles.Document{VideoID: id, Part: 1, Status: "ai", Tracks: []subtitles.Track{ai}, Languages: []subtitles.Language{
				{Language: language, Source: "cc", HasURL: true},
				{Language: language, Source: "ai", Automatic: true, HasURL: true},
			}}
			for _, test := range []struct {
				name   string
				tool   providerFixture
				status string
			}{
				{"empty", providerFixture{doc: subtitles.Document{VideoID: id, Status: "none"}}, "error"},
				{"restricted", providerFixture{err: subtitles.ErrRestricted}, "rate_limited"},
				{"login", providerFixture{err: subtitles.ErrLogin}, "login_required"},
				{"AI", providerFixture{doc: subtitles.Document{VideoID: id, Tracks: []subtitles.Track{ai}}}, "error"},
				{"ambiguous inline SRT", providerFixture{doc: subtitles.Document{VideoID: id, Tracks: []subtitles.Track{{Language: language, Cues: ai.Cues}}}}, "error"},
			} {
				t.Run(test.name, func(t *testing.T) {
					var calls []string
					tool := test.tool
					tool.readIDs = &calls
					provider := subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: tool}
					doc, err := provider.ReadSubtitles(context.Background(), id)
					if err != nil || len(calls) != 1 || doc.Status != test.status || doc.ErrorMessage == "" || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || doc.Tracks[0].Source != "ai" {
						t.Fatalf("default read hid missing same-language manual captions: status=%s tracks=%d tool=%d err=%v", doc.Status, len(doc.Tracks), len(calls), err)
					}
					if native.Status != "ai" || !native.Tracks[0].Automatic {
						t.Fatal("native provider result mutated")
					}
				})
			}
			var calls []string
			native.Languages = native.Languages[1:]
			provider := subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: providerFixture{readIDs: &calls}}
			if doc, err := provider.ReadSubtitles(context.Background(), id); err != nil || doc.Status != "ai" || len(calls) != 0 {
				t.Fatal("AI-only default language forced undeclared manual-caption recovery")
			}
		})
	}
}

func TestSubtitleProviderReportsFailedPreferredRecoveryWithoutDiscardingTracks(t *testing.T) {
	for _, test := range []struct {
		name   string
		tool   providerFixture
		status string
	}{
		{"restricted", providerFixture{err: subtitles.ErrRestricted}, "rate_limited"},
		{"login error", providerFixture{err: subtitles.ErrLogin}, "login_required"},
		{"login document", providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Status: "login_required"}}, "login_required"},
		{"unavailable", providerFixture{err: subtitles.ErrUnavailable}, "error"},
		{"preferred still missing", providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Status: "none"}}, "error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			track := subtitles.Track{Language: "ai-zh", Automatic: true, Source: "ai", Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "readable AI fallback"}}}
			languages := []subtitles.Language{{Language: "zh-Hans", Source: "cc", HasURL: true}, {Language: "ai-zh", Source: "ai", Automatic: true, HasURL: true}}
			native := subtitles.Document{
				VideoID: "BV17x411w7KC", Part: 1, Status: "ai", Tracks: []subtitles.Track{track}, Languages: languages,
				Parts: []subtitles.Part{{CID: 11, Page: 1, Status: "ai", Tracks: []subtitles.Track{track}, Languages: languages}, {CID: 22, Page: 2, Status: "none"}},
			}
			provider := subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: test.tool}
			doc, err := provider.ReadSubtitles(context.Background(), native.VideoID)
			if err != nil || doc.Status != test.status || doc.ErrorMessage == "" || len(doc.Tracks) != 1 || doc.Tracks[0].Cues[0].Text != track.Cues[0].Text || len(doc.Languages) != 2 || len(doc.Parts) != 2 || doc.Parts[0].Status != test.status || doc.Parts[0].ErrorMessage != doc.ErrorMessage || doc.Parts[1].Status != "none" {
				t.Fatalf("preferred recovery failure hidden or readable fallback lost: %+v %v", doc, err)
			}
			if native.Status != "ai" || native.Parts[0].Status != "ai" || native.Parts[0].ErrorMessage != "" {
				t.Fatal("native provider result mutated")
			}
		})
	}
}

func TestSubtitleProviderToolBodyDoesNotConfirmMissingPreferredCaption(t *testing.T) {
	for _, status := range []string{"api_empty", "error", "none"} {
		t.Run(status, func(t *testing.T) {
			const id = "BV17x411w7KC"
			native := subtitles.Document{
				VideoID: id, Part: 1, Status: status,
				Languages: []subtitles.Language{{Language: "zh-Hans", Source: "cc", HasURL: true}, {Language: "ai-zh", Source: "ai", Automatic: true, HasURL: true}},
				Parts:     []subtitles.Part{{CID: 11, Page: 1, Status: status}, {CID: 22, Page: 2, Status: "none"}},
			}
			fallback := subtitles.Document{VideoID: id, Status: "available", Tracks: []subtitles.Track{{Language: "ai-zh", Automatic: true, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "readable tool AI fallback"}}}}}
			var calls []string
			provider := subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: providerFixture{doc: fallback, readIDs: &calls}}
			doc, err := provider.ReadSubtitles(context.Background(), id)
			if err != nil || len(calls) != 1 || doc.Status != "error" || doc.ErrorMessage == "" || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || doc.Tracks[0].Source != "yt-dlp" || len(doc.Languages) != 2 || len(doc.Parts) != 2 || doc.Parts[0].Status != "error" || doc.Parts[0].ErrorMessage != doc.ErrorMessage || doc.Parts[1].Status != "none" {
				t.Fatalf("tool AI body hid missing preferred CC: %+v err=%v calls=%d", doc, err, len(calls))
			}
			if native.Status != status || native.Parts[0].Status != status || fallback.Tracks[0].Source != "" {
				t.Fatal("provider response was mutated during partial recovery")
			}
			doc, err = provider.ReadSubtitlesLanguage(context.Background(), id, "ai-zh")
			if err != nil || doc.Status != "ai" || doc.ErrorMessage != "" || len(doc.Tracks) != 1 || doc.Tracks[0].Language != "ai-zh" {
				t.Fatal("explicit AI selection was blocked by an unrequested CC track")
			}
		})
	}
}

func TestSubtitleProviderKeepsFallbackLanguageClassificationConsistentWithBody(t *testing.T) {
	native := subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "error", Languages: []subtitles.Language{{Language: "zh-Hans", Source: "ai", Automatic: true, HasURL: true}}}
	fallback := subtitles.Document{
		VideoID:   native.VideoID,
		Languages: []subtitles.Language{{Language: "zh-Hans", Source: "cc", HasURL: true}},
		Tracks:    []subtitles.Track{{Language: "zh-Hans", Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "known automatic caption"}}}},
	}
	provider := subtitleProvider{bilibili: providerFixture{doc: native}, ytdlp: providerFixture{doc: fallback}}
	doc, err := provider.ReadSubtitles(context.Background(), native.VideoID)
	if err != nil || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || len(doc.Languages) != 1 || !doc.Languages[0].Automatic || doc.Languages[0].Source != "yt-dlp" || len(doc.Parts) != 1 || !doc.Parts[0].Languages[0].Automatic {
		t.Fatalf("caption body and language menu disagree on AI identity: %+v %v", doc, err)
	}
	if fallback.Languages[0].Automatic || fallback.Languages[0].Source != "cc" {
		t.Fatal("fallback provider metadata mutated")
	}
}

func providerFallbackDocument() subtitles.Document {
	return subtitles.Document{VideoID: "BV17x411w7KC", Part: 1, Status: "available", Tracks: []subtitles.Track{{Language: "zh-CN", Label: "简体中文", Automatic: true, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "夹具字幕"}}}}}
}

func TestSubtitleProviderLanguageFallbackUsesBilibiliReaderAndExactLanguage(t *testing.T) {
	for _, language := range []string{"zh-CN", "en"} {
		t.Run(language, func(t *testing.T) {
			var calls []string
			provider := subtitleProvider{
				bilibili: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Status: "error", Languages: []subtitles.Language{{Language: language, HasURL: true}}}},
				ytdlp:    providerFixture{doc: providerFallbackDocument(), readIDs: &calls},
			}
			doc, err := provider.ReadSubtitlesLanguage(context.Background(), "BV17x411w7KC", language)
			if err != nil || len(calls) != 1 || calls[0] != "BV17x411w7KC" {
				t.Fatal("Bilibili fallback not invoked", doc, err, calls)
			}
			if language == "en" {
				if doc.Status != "error" || len(doc.Tracks) != 0 {
					t.Fatal("unrequested language hid native failure", doc)
				}
			} else if len(doc.Tracks) != 1 || doc.Tracks[0].Language != language || doc.Tracks[0].Source != "yt-dlp" {
				t.Fatal("selected body did not use fallback", doc)
			}
		})
	}
}

func TestSubtitleProviderReservesTimeForFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		provider := subtitleProvider{bilibili: blockingSubtitleProvider{}, ytdlp: providerFixture{doc: providerFallbackDocument()}}
		started := time.Now()
		doc, err := provider.ReadSubtitles(ctx, "BV17x411w7KC")
		if err != nil || len(doc.Tracks) != 1 || ctx.Err() != nil || time.Since(started) != 18*time.Second {
			t.Fatal("native reader exhausted fallback budget", doc, err, ctx.Err(), time.Since(started))
		}
	})
}

func TestSubtitleProviderDoesNotRetry429ThroughYTDLP(t *testing.T) {
	var calls []string
	provider := subtitleProvider{
		bilibili: providerFixture{doc: subtitles.Document{VideoID: "BV17x411w7KC", Status: "rate_limited", ErrorCode: 429}},
		ytdlp:    providerFixture{doc: providerFallbackDocument(), readIDs: &calls},
	}
	for _, read := range []func() (subtitles.Document, error){
		func() (subtitles.Document, error) {
			return provider.ReadSubtitles(context.Background(), "BV17x411w7KC")
		},
		func() (subtitles.Document, error) {
			return provider.ReadSubtitlesLanguage(context.Background(), "BV17x411w7KC", "zh-Hans")
		},
	} {
		doc, err := read()
		if err != nil || doc.Status != "rate_limited" || len(calls) != 0 {
			t.Fatal("429 retried through another extractor", doc, err, calls)
		}
	}
}
