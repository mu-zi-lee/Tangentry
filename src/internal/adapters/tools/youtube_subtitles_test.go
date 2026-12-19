package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"tangentry/internal/adapters/platforms/youtube"
	"tangentry/internal/config"
	"tangentry/internal/credentials"
	"tangentry/internal/downloads"
	"tangentry/internal/subtitles"
)

type youtubeCaptionRoundTrip func(*http.Request) (*http.Response, error)

func (f youtubeCaptionRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func youtubeCaptionResponse(status int, body string, req *http.Request) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}
}

func TestYouTubeCaptionFailureSeparatesAccessAndRateLimitsWithoutForwardingLogs(t *testing.T) {
	for _, test := range []struct {
		raw  string
		want error
	}{
		{"ERROR: Sign in to confirm you're not a bot. Cookie=private", subtitles.ErrRestricted},
		{"ERROR: HTTP Error 429: Too Many Requests https://private.example", subtitles.ErrRestricted},
		{"ERROR: Sign in to confirm your age", subtitles.ErrLogin},
		{"ERROR: HTTP Error 401: Unauthorized Cookie=private", subtitles.ErrLogin},
		{"ERROR: Log in to access this video Cookie=private", subtitles.ErrLogin},
		{"WARNING: Your cookies are no longer valid", subtitles.ErrLogin},
		{"WARNING: Unable to download subtitles: HTTP Error 503", subtitles.ErrUnavailable},
		{"WARNING: unknown caption failure with private token", subtitles.ErrUnavailable},
	} {
		if got := youtubeCaptionFailure(test.raw); !errors.Is(got, test.want) || strings.Contains(got.Error(), "private") {
			t.Fatalf("unsafe or incorrect failure classification: %v", got)
		}
	}
}

func TestYouTubeCaptionDownloadInfoPinsSourceAndContainsNoOtherResources(t *testing.T) {
	metadata := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Automatic: map[string][]youtubeCaption{"en": {
		{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=ja&tlang=en&v=jNQXAC9IVRw", Impersonate: true},
		{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=fr&tlang=en&v=jNQXAC9IVRw"},
	}}}
	raw, _ := json.Marshal(metadata)
	choice := youtubeCaptionChoice{downloadKey: "en", language: subtitles.Language{Language: "en", Automatic: true, Translated: true, SourceLanguage: "ja"}}
	info, err := youtubeCaptionDownloadInfo(raw, metadata.ID, choice)
	if err != nil || strings.Contains(string(info), "lang=fr") || !strings.Contains(string(info), "lang=ja") || strings.Contains(string(info), "webpage_url") || strings.Contains(string(info), "http_headers") {
		t.Fatal("download source not pinned", string(info), err)
	}
	var selected youtubeCaptionMetadata
	if json.Unmarshal(info, &selected) != nil || len(selected.Automatic["en"]) != 1 || !selected.Automatic["en"][0].Impersonate || len(selected.Subtitles) != 0 {
		t.Fatal("unexpected selected metadata", string(info))
	}
}

func TestYouTubeCaptionsSmoke(t *testing.T) {
	id := os.Getenv("TANGENTRY_YOUTUBE_SUBTITLES_SMOKE")
	if id == "" {
		t.Skip("opt-in real anonymous caption retrieval; never uses production credentials")
	}
	kit := New(config.Config{YTDLPPath: os.Getenv("TANGENTRY_YTDLP_PATH"), FFmpegPath: filepath.Join(t.TempDir(), "no-ffmpeg")})
	kit.SetYouTubeHTTPClient(&http.Client{Timeout: 10 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	doc, err := kit.ReadYouTubeSubtitles(ctx, id, os.Getenv("TANGENTRY_YOUTUBE_SUBTITLE_LANGUAGE"))
	if err != nil || len(doc.Tracks) != 1 || len(doc.Tracks[0].Cues) == 0 {
		t.Fatalf("anonymous caption retrieval failed: status=%q tracks=%d err=%v", doc.Status, len(doc.Tracks), err)
	}
	track := doc.Tracks[0]
	t.Logf("language=%s automatic=%t translated=%t source=%s cues=%d lastEnd=%.3f", track.Language, track.Automatic, track.Translated, track.Source, len(track.Cues), track.Cues[len(track.Cues)-1].End)
}

func TestYouTubeTranslatedChoicesAreDeterministic(t *testing.T) {
	metadata := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Automatic: map[string][]youtubeCaption{
		"ja-translated": {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=ja&tlang=en&v=jNQXAC9IVRw"}},
		"fr-translated": {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=fr&tlang=en&v=jNQXAC9IVRw"}},
	}}
	raw, _ := json.Marshal(metadata)
	for range 100 {
		choices, err := youtubeCaptionChoices(raw, metadata.ID)
		if err != nil || len(choices) != 1 || choices[0].language.SourceLanguage != "fr" || choices[0].downloadKey != "fr-translated" {
			t.Fatal("map iteration changed translated source", choices, err)
		}
	}
}

func TestYouTubeCompoundTranslatedKeyPreservesVerifiedLanguage(t *testing.T) {
	data := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Automatic: map[string][]youtubeCaption{
		"zh-Hans-en": {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en&tlang=zh-Hans&v=jNQXAC9IVRw"}},
	}}
	raw, _ := json.Marshal(data)
	choices, err := youtubeCaptionChoices(raw, data.ID)
	if err != nil || len(choices) != 1 || choices[0].language.Language != "zh-Hans" || choices[0].language.SourceLanguage != "en" || choices[0].downloadKey != "zh-Hans-en" {
		t.Fatal("compound extractor key was confused with its target language", choices, err)
	}
	info, err := youtubeCaptionDownloadInfo(raw, data.ID, choices[0])
	if err != nil || !strings.Contains(string(info), `"zh-Hans-en"`) {
		t.Fatal("compound download identity lost", err)
	}
	data.Automatic["zh-Hans-fr"] = data.Automatic["zh-Hans-en"]
	delete(data.Automatic, "zh-Hans-en")
	raw, _ = json.Marshal(data)
	if _, err := youtubeCaptionChoices(raw, data.ID); !errors.Is(err, subtitles.ErrFormat) {
		t.Fatal("compound key with wrong source accepted", err)
	}
}

func TestYouTubeLanguageOriginalAliasesMatchButTranslationsDoNot(t *testing.T) {
	for _, pair := range [][2]string{{"en-orig", "en"}, {"en", "en-orig"}, {"zh-Hans", "zh-Hans"}} {
		if !youtubeRequestedLanguageMatches(pair[0], pair[1]) {
			t.Fatal("original alias rejected", pair)
		}
	}
	if youtubeRequestedLanguageMatches("zh-Hans-en", "zh-Hans") || youtubeRequestedLanguageMatches("en", "ja") {
		t.Fatal("different language accepted")
	}
	tracks := choosePlayerCaptions([]youtube.CaptionTrack{{Language: "zh-Hans", Kind: "asr"}, {Language: "en"}}, "")
	if len(tracks) != 2 || tracks[0].Language != "en" {
		t.Fatal("Player fallback did not preserve manual-first policy", tracks)
	}
	doc := youtubeCaptionDocumentLanguage(subtitles.Document{Tracks: []subtitles.Track{{Language: "en-orig"}}}, "en")
	if doc.Tracks[0].Language != "en" {
		t.Fatal("explicit language response did not match the UI request", doc)
	}
}

func TestYouTubeCaptionCandidatesRetainSameLanguageFallback(t *testing.T) {
	data := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Subtitles: map[string][]youtubeCaption{
		"en": {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en"}},
	}, Automatic: map[string][]youtubeCaption{
		"en": {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en&kind=asr"}},
	}}
	raw, _ := json.Marshal(data)
	candidates, err := youtubeCaptionCandidates(raw, data.ID)
	if err != nil || len(candidates) != 2 || candidates[0].attemptKey() == candidates[1].attemptKey() {
		t.Fatal("manual metadata hid same-language auto fallback", candidates, err)
	}
	languages := captionChoiceLanguages(candidates)
	if len(languages) != 1 || languages[0].Automatic {
		t.Fatal("public language list was not deduplicated", languages)
	}
}

func TestYouTubeOriginalAutomaticPrecedesUnrequestedTranslation(t *testing.T) {
	native := subtitles.Language{Language: "en-orig", Automatic: true}
	translated := subtitles.Language{Language: "zh-Hans", Automatic: true, Translated: true, SourceLanguage: "en"}
	if !preferYouTubeCaption(native, translated) || preferYouTubeCaption(translated, native) {
		t.Fatal("unrequested translation displaced available original captions")
	}
	manual := subtitles.Language{Language: "ja"}
	if !preferYouTubeCaption(manual, native) || preferYouTubeCaption(native, manual) {
		t.Fatal("manual-first policy changed")
	}
	if !preferYouTubeCaption(subtitles.Language{Language: "zh-Hans", Automatic: true}, native) {
		t.Fatal("native Chinese language preference lost")
	}
}

func TestYouTubeDefaultReadKeepsOriginalAutoAheadOfManualTranslation(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "yt-dlp-fixture.sh")
	logPath := filepath.Join(root, "calls")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
write=metadata
directory=
next=0
for argument in "$@"; do
  if [ "$next" = 1 ]; then directory=$argument; next=0; fi
  case "$argument" in
    --paths) next=1;;
    --write-subs) write=manual;;
    --write-auto-subs) write=auto;;
  esac
done
printf '%s\n' "$write" >> 'CALL_LOG'
case "$write" in
  metadata)
    printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{"zh-Hans":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en&tlang=zh-Hans&v=jNQXAC9IVRw"}]},"automatic_captions":{"en":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en&kind=asr&v=jNQXAC9IVRw"}]}}'
    ;;
  manual) exit 2;;
  auto)
    printf '%s' '{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"original automatic caption"}]}]}' > "$directory/caption.en.json3"
    printf '%s\n' '{"id":"jNQXAC9IVRw","requested_subtitles":{"en":{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en&kind=asr&v=jNQXAC9IVRw"}}}'
    ;;
esac
`
	if err := os.WriteFile(exe, []byte(strings.ReplaceAll(script, "CALL_LOG", logPath)), 0700); err != nil {
		t.Fatal(err)
	}
	kit := New(config.Config{YTDLPPath: exe})
	doc, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
	if err != nil || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || doc.Tracks[0].Translated || doc.Tracks[0].Language != "en" {
		t.Fatal("unrequested translation displaced original automatic caption", doc, err)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil || string(calls) != "metadata\nauto\n" {
		t.Fatalf("translation was requested ahead of original captions: %q %v", calls, err)
	}
}

func TestYouTubePlayerTranslationWaitsForOriginalToolCaptions(t *testing.T) {
	for _, test := range []struct {
		name          string
		language      string
		autoFailure   string
		wantLanguage  string
		wantCalls     string
		wantPlayerGET int
	}{
		{"original readable", "", "", "en", "metadata\nauto\n", 0},
		{"original unavailable", "", "exit 1", "zh-Hans", "metadata\nauto\n", 1},
		{"original restricted", "", "printf 'WARNING: Unable to download subtitles: HTTP Error 429\n' >&2; exit 1", "", "metadata\nauto\n", 0},
		{"explicit translation", "zh-Hans", "", "zh-Hans", "metadata\n", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			exe, logPath := filepath.Join(root, "yt-dlp-fixture.sh"), filepath.Join(root, "calls")
			script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
write=metadata
directory=
next=0
for argument in "$@"; do
  if [ "$next" = 1 ]; then directory=$argument; next=0; fi
  case "$argument" in
    --paths) next=1;;
    --write-auto-subs) write=auto;;
  esac
done
printf '%s\n' "$write" >> 'CALL_LOG'
if [ "$write" = metadata ]; then
  printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{},"automatic_captions":{"en":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en&kind=asr&v=jNQXAC9IVRw"}]}}'
else
  AUTO_FAILURE
  printf '%s' '{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"original tool fixture"}]}]}' > "$directory/caption.en.json3"
  printf '%s\n' '{"id":"jNQXAC9IVRw","requested_subtitles":{"en":{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en&kind=asr&v=jNQXAC9IVRw"}}}'
fi
`
			script = strings.ReplaceAll(strings.ReplaceAll(script, "CALL_LOG", logPath), "AUTO_FAILURE", test.autoFailure)
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			kit := New(config.Config{YTDLPPath: exe})
			kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult {
				return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{{Language: "zh-Hans", Translated: true, SourceLanguage: "en", URL: "https://www.youtube.com/api/timedtext?lang=en&tlang=zh-Hans&v=jNQXAC9IVRw"}}}
			}
			playerGETs := 0
			kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
				playerGETs++
				return youtubeCaptionResponse(http.StatusOK, `{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"translated Player fixture"}]}]}`, req), nil
			})}
			doc, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", test.language)
			if test.wantLanguage == "" {
				if !errors.Is(err, subtitles.ErrRestricted) || len(doc.Tracks) != 0 {
					t.Fatal("caption restriction was hidden by a deferred translation", doc, err)
				}
			} else if err != nil || len(doc.Tracks) != 1 || doc.Tracks[0].Language != test.wantLanguage || doc.Tracks[0].Translated != (test.wantLanguage == "zh-Hans") {
				t.Fatal("cross-reader original-before-translation priority failed", doc, err)
			}
			calls, readErr := os.ReadFile(logPath)
			if readErr != nil || string(calls) != test.wantCalls || playerGETs != test.wantPlayerGET {
				t.Fatalf("unexpected caption attempts: tool=%q Player=%d readErr=%v", calls, playerGETs, readErr)
			}
		})
	}
}

func TestYouTubeDeferredTranslationSharesPlayerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kit := &Toolkit{status: downloads.ToolReport{Tools: []downloads.ToolStatus{{Available: false}}}}
		kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult {
			time.Sleep(2 * time.Second)
			return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{
				{Language: "en", URL: "https://www.youtube.com/api/timedtext?lang=en&v=jNQXAC9IVRw"},
				{Language: "zh-Hans", Translated: true, SourceLanguage: "en", URL: "https://www.youtube.com/api/timedtext?lang=en&tlang=zh-Hans&v=jNQXAC9IVRw"},
			}}
		}
		requests := 0
		kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
			requests++
			if req.URL.Query().Get("tlang") == "" {
				time.Sleep(time.Second)
				return youtubeCaptionResponse(http.StatusServiceUnavailable, "fixture", req), nil
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		started := time.Now()
		_, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
		if !errors.Is(err, subtitles.ErrUnavailable) || requests != 2 || time.Since(started) != 6*time.Second {
			t.Fatal("deferred translation restarted the Player budget", err, requests, time.Since(started))
		}
	})
}

func TestYouTubeDeferredTranslationDoesNotResetToolCandidateLimit(t *testing.T) {
	root := t.TempDir()
	exe, logPath := filepath.Join(root, "yt-dlp-fixture.sh"), filepath.Join(root, "calls")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
for argument in "$@"; do
  if [ "$argument" = "--load-info-json" ]; then printf 'download\n' >> 'CALL_LOG'; exit 1; fi
done
printf 'metadata\n' >> 'CALL_LOG'
printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{},"automatic_captions":{"en":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en"}],"ja":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=ja"}],"zh-Hans":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=zh-Hans"}],"fr":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en&tlang=fr"}]}}'
`
	if err := os.WriteFile(exe, []byte(strings.ReplaceAll(script, "CALL_LOG", logPath)), 0700); err != nil {
		t.Fatal(err)
	}
	kit := New(config.Config{YTDLPPath: exe})
	kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult {
		return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{{Language: "zh-Hans", Translated: true, SourceLanguage: "en", URL: "https://www.youtube.com/api/timedtext?lang=en&tlang=zh-Hans&v=jNQXAC9IVRw"}}}
	}
	playerGETs := 0
	kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
		playerGETs++
		return youtubeCaptionResponse(http.StatusServiceUnavailable, "fixture", req), nil
	})}
	_, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
	calls, readErr := os.ReadFile(logPath)
	if !errors.Is(err, subtitles.ErrUnavailable) || readErr != nil || string(calls) != "metadata\ndownload\ndownload\ndownload\n" || playerGETs != 1 {
		t.Fatalf("splitting translation reset the candidate limit: err=%v tool=%q Player=%d readErr=%v", err, calls, playerGETs, readErr)
	}
}

func TestYouTubeDeferredTranslationDoesNotResetPlayerCandidateLimit(t *testing.T) {
	kit := &Toolkit{status: downloads.ToolReport{Tools: []downloads.ToolStatus{{Available: false}}}}
	kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult {
		return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{
			{Language: "en", URL: "https://www.youtube.com/api/timedtext?lang=en&v=jNQXAC9IVRw"},
			{Language: "fr", URL: "https://www.youtube.com/api/timedtext?lang=fr&v=jNQXAC9IVRw"},
			{Language: "ja", URL: "https://www.youtube.com/api/timedtext?lang=ja&v=jNQXAC9IVRw"},
			{Language: "zh-Hans", Translated: true, SourceLanguage: "en", URL: "https://www.youtube.com/api/timedtext?lang=en&tlang=zh-Hans&v=jNQXAC9IVRw"},
		}}
	}
	requests := 0
	kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Query().Get("tlang") != "" {
			t.Fatal("deferred translation exceeded the Player candidate limit")
		}
		return youtubeCaptionResponse(http.StatusServiceUnavailable, "fixture", req), nil
	})}
	_, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
	if !errors.Is(err, subtitles.ErrUnavailable) || requests != 3 {
		t.Fatal("unexpected Player caption attempts", err, requests)
	}
}

func TestYouTubeSlowPlayerLeavesFallbackBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kit := &Toolkit{status: downloads.ToolReport{Tools: []downloads.ToolStatus{{Available: false}}}}
		kit.youtubePlayer = func(ctx context.Context, _, _ string) youtube.PlayerResult {
			<-ctx.Done()
			return youtube.PlayerResult{Error: "network"}
		}
		started := time.Now()
		_, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
		if !errors.Is(err, subtitles.ErrUnavailable) || time.Since(started) != 6*time.Second {
			t.Fatal("player consumed entire request budget", err, time.Since(started))
		}
	})
}

func TestYouTubeManyNativeLanguagesRemainReadable(t *testing.T) {
	data := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Subtitles: map[string][]youtubeCaption{}, Automatic: map[string][]youtubeCaption{}}
	for index := 0; index < 49; index++ {
		lang := "lang-" + strconv.Itoa(index)
		data.Subtitles[lang] = []youtubeCaption{{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=" + lang}}
	}
	data.Subtitles["zh-Hans"] = []youtubeCaption{{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=zh-Hans"}}
	raw, _ := json.Marshal(data)
	choices, err := youtubeLanguages(raw, data.ID)
	if err != nil || len(choices) != 50 || preferredYouTubeLanguage(choices) != "zh-Hans" {
		t.Fatal("a multilingual video should still expose its real tracks", len(choices), err)
	}
	for index := 49; index < 201; index++ {
		lang := "lang-" + strconv.Itoa(index)
		data.Subtitles[lang] = []youtubeCaption{{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=" + lang}}
	}
	raw, _ = json.Marshal(data)
	if _, err := youtubeLanguages(raw, data.ID); !errors.Is(err, subtitles.ErrFormat) {
		t.Fatal("unbounded language metadata accepted", err)
	}
}

func TestYouTubeLanguagePreferenceAndTranslatedTracks(t *testing.T) {
	native := func(lang string) []youtubeCaption {
		return []youtubeCaption{{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=" + lang}}
	}
	data := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Subtitles: map[string][]youtubeCaption{"en": native("en"), "zh-Hant": native("zh-Hant")}, Automatic: map[string][]youtubeCaption{"zh-Hans": native("zh-Hans"), "en": native("en"), "en-orig": native("en"), "en-translated": {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en&tlang=ja"}}}}
	raw, _ := json.Marshal(data)
	choices, err := youtubeLanguages(raw, data.ID)
	if err != nil || len(choices) != 4 || preferredYouTubeLanguage(choices) != "zh-Hans" {
		t.Fatalf("simplified Chinese priority failed: %+v %v", choices, err)
	}
	translatedJapanese := false
	for _, choice := range choices {
		if choice.Language == "en-orig" || choice.Language == "en" && choice.Automatic {
			t.Fatal("duplicate native track exposed")
		}
		if choice.Language == "ja" && choice.Translated && choice.SourceLanguage == "en" {
			translatedJapanese = true
		}
	}
	if !translatedJapanese {
		t.Fatal("YouTube translated captions were not exposed")
	}
	if preferredYouTubeLanguage([]subtitles.Language{{Language: "ja"}, {Language: "en", Automatic: true}}) != "en" {
		t.Fatal("English fallback failed")
	}
	if preferredYouTubeLanguage([]subtitles.Language{{Language: "en", Automatic: true}, {Language: "zh-Hant"}}) != "zh-Hant" {
		t.Fatal("available Chinese should precede English when simplified Chinese is absent")
	}
	if preferredYouTubeLanguage([]subtitles.Language{{Language: "en"}, {Language: "zh", Automatic: true}}) != "zh" {
		t.Fatal("Chinese ASR should precede English")
	}
	data.Subtitles["zh-Hant"] = []youtubeCaption{{Ext: "json3", URL: "http://127.0.0.1/private"}}
	raw, _ = json.Marshal(data)
	if _, err := youtubeLanguages(raw, data.ID); !errors.Is(err, subtitles.ErrFormat) {
		t.Fatal("invalid caption metadata reported as empty")
	}
	if _, err := youtubeLanguages([]byte(`{"id":"other","subtitles":{}}`), data.ID); !errors.Is(err, subtitles.ErrFormat) {
		t.Fatal("caption identity mismatch")
	}
}

func TestYouTubeTranslatedCaptionRequiresVerifiedTargetAndSource(t *testing.T) {
	translated := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Subtitles: map[string][]youtubeCaption{
		"ja": {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en&tlang=ja&v=jNQXAC9IVRw"}},
	}}
	raw, _ := json.Marshal(translated)
	choices, err := youtubeLanguages(raw, translated.ID)
	if err != nil || len(choices) != 1 || choices[0].Language != "ja" || !choices[0].Translated || choices[0].SourceLanguage != "en" {
		t.Fatalf("valid platform translation was not exposed: %+v %v", choices, err)
	}
	translated.Subtitles["ja"][0].URL = "https://www.youtube.com/api/timedtext?lang=en&tlang=fr&v=jNQXAC9IVRw"
	raw, _ = json.Marshal(translated)
	if _, err := youtubeLanguages(raw, translated.ID); !errors.Is(err, subtitles.ErrFormat) {
		t.Fatal("translated track with inconsistent source language was exposed", err)
	}
}

func TestYouTubeNativeCaptionsSurviveHLSAndManyTranslatedVariants(t *testing.T) {
	data := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Subtitles: map[string][]youtubeCaption{"en": {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en"}}}, Automatic: map[string][]youtubeCaption{
		"en": {{Ext: "vtt", URL: "https://manifest.googlevideo.com/api/manifest/hls_timedtext_playlist/fixture/index.m3u8"}},
	}}
	for i := 0; i < 250; i++ {
		data.Automatic["en"] = append(data.Automatic["en"], youtubeCaption{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=other&tlang=en"})
	}
	raw, _ := json.Marshal(data)
	choices, err := youtubeLanguages(raw, data.ID)
	if err != nil || len(choices) != 1 || choices[0].Language != "en" || choices[0].Automatic {
		t.Fatal("unsupported variants hid native manual captions", choices, err)
	}
	data.Automatic["en"][0].URL = "https://evil.example/api/manifest/hls_timedtext_playlist/fixture"
	raw, _ = json.Marshal(data)
	if _, err := youtubeLanguages(raw, data.ID); !errors.Is(err, subtitles.ErrFormat) {
		t.Fatal("foreign manifest accepted", err)
	}
}

func TestYouTubeManualHLSOnlyLanguageDoesNotHideReadableCaptions(t *testing.T) {
	data := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Subtitles: map[string][]youtubeCaption{
		"en":      {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en"}},
		"zh-Hans": {{Ext: "vtt", URL: "https://manifest.googlevideo.com/api/manifest/hls_timedtext_playlist/fixture/index.m3u8"}},
	}, Automatic: map[string][]youtubeCaption{}}
	raw, _ := json.Marshal(data)
	choices, err := youtubeLanguages(raw, data.ID)
	if err != nil || len(choices) != 1 || preferredYouTubeLanguage(choices) != "en" {
		t.Fatalf("unsupported manual HLS track hid readable captions: %+v %v", choices, err)
	}
	delete(data.Subtitles, "en")
	raw, _ = json.Marshal(data)
	if choices, err := youtubeLanguages(raw, data.ID); err != nil || len(choices) != 0 {
		t.Fatalf("HLS-only metadata should expose no supported tracks: %+v %v", choices, err)
	}
	data.Subtitles["zh-Hans"][0].URL = "https://evil.example/api/manifest/hls_timedtext_playlist/fixture"
	raw, _ = json.Marshal(data)
	if _, err := youtubeLanguages(raw, data.ID); !errors.Is(err, subtitles.ErrFormat) {
		t.Fatal("foreign HLS URL accepted", err)
	}
}

func TestYouTubePreferenceMatchesBilibiliLanguagePriority(t *testing.T) {
	for _, test := range []struct {
		choices []subtitles.Language
		want    string
	}{
		{nil, ""},
		{[]subtitles.Language{{Language: "en"}, {Language: "zh-Hant", Automatic: true}}, "zh-Hant"},
		{[]subtitles.Language{{Language: "zh-Hant"}, {Language: "zh-Hans", Automatic: true}}, "zh-Hans"},
		{[]subtitles.Language{{Language: "zh-Hans", Automatic: true}, {Language: "zh-Hans"}}, "zh-Hans"},
		{[]subtitles.Language{{Language: "ja"}, {Language: "en-orig", Automatic: true}}, "en-orig"},
		{[]subtitles.Language{{Language: "en"}, {Language: "zh_CN", Automatic: true}}, "zh_CN"},
	} {
		if got := preferredYouTubeLanguage(test.choices); got != test.want {
			t.Fatalf("choices %+v selected %q, want %q", test.choices, got, test.want)
		}
	}
}

func TestYouTubeAutomaticOverlapMergeKeepsTimeAndNormalRepeats(t *testing.T) {
	for _, test := range []struct {
		name  string
		cues  []subtitles.Cue
		want  []string
		start []float64
	}{
		{
			name: "natural repeated phrase outside rolling window",
			cues: []subtitles.Cue{{Start: 0, End: 1, Text: "I want to thank you"}, {Start: 2, End: 3, Text: "thank you for coming"}},
			want: []string{"I want to thank you", "thank you for coming"}, start: []float64{0, 2},
		},
		{
			name: "short word overlap inside rolling window",
			cues: []subtitles.Cue{{Start: 0, End: 1, Text: "we are going home"}, {Start: 0.8, End: 1.8, Text: "going home now"}},
			want: []string{"we are going home", "going home now"}, start: []float64{0, 0.8},
		},
		{
			name: "english rolling captions",
			cues: []subtitles.Cue{{Start: 0.8, End: 1.8, Text: "the best day of my life"}, {Start: 0, End: 1, Text: "this is the best day"}},
			want: []string{"this is the best day", "of my life"}, start: []float64{0, 0.8},
		},
		{
			name: "natural chinese repeated phrase outside rolling window",
			cues: []subtitles.Cue{{Start: 0, End: 1, Text: "今天我们一起去公园玩吧"}, {Start: 2, End: 3, Text: "一起去公园玩吧真开心"}},
			want: []string{"今天我们一起去公园玩吧", "一起去公园玩吧真开心"}, start: []float64{0, 2},
		},
		{
			name: "chinese rolling captions",
			cues: []subtitles.Cue{{Start: 0, End: 1, Text: "今天我们一起去公园玩吧"}, {Start: 0.8, End: 1.8, Text: "一起去公园玩吧真开心"}},
			want: []string{"今天我们一起去公园玩吧", "真开心"}, start: []float64{0, 0.8},
		},
		{
			name: "duplicate cue is skipped",
			cues: []subtitles.Cue{{Start: 0, End: 1, Text: "this is a repeated phrase"}, {Start: 0.8, End: 1.8, Text: "a repeated phrase"}},
			want: []string{"this is a repeated phrase"}, start: []float64{0},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := mergeYouTubeAutoCues(test.cues)
			if len(got) != len(test.want) {
				t.Fatalf("got %d cues, want %d: %+v", len(got), len(test.want), got)
			}
			for index := range got {
				if got[index].Text != test.want[index] || got[index].Start != test.start[index] {
					t.Fatalf("cue %d = %+v, want text %q at %.1f", index, got[index], test.want[index], test.start[index])
				}
			}
		})
	}
}

func TestYouTubeInnerTubeCaptionsFallbackAndNoCaptionClassification(t *testing.T) {
	var calls []string
	client := &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.Path)
		if req.URL.Path == "/sw.js_data" {
			return youtubeCaptionResponse(500, "bootstrap fixture", req), nil
		}
		if req.URL.Path == "/youtubei/v1/player" {
			return youtubeCaptionResponse(200, `{"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"jNQXAC9IVRw"},"captions":{"playerCaptionsTracklistRenderer":{"captionTracks":[{"baseUrl":"https://www.youtube.com/api/timedtext?lang=en&v=jNQXAC9IVRw","languageCode":"en","kind":"asr"},{"baseUrl":"https://www.youtube.com/api/timedtext?lang=zh-Hans&v=jNQXAC9IVRw","languageCode":"zh-Hans","kind":"asr"}]}}}`, req), nil
		}
		if req.URL.Path == "/api/timedtext" {
			if req.URL.Query().Get("fmt") != "json3" {
				t.Fatal("timedtext format was not constrained")
			}
			return youtubeCaptionResponse(200, `{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"we are going home now"}]},{"tStartMs":1000,"dDurationMs":1000,"segs":[{"utf8":"going home now today"}]}]}`, req), nil
		}
		return nil, errors.New("unexpected local URL")
	})}
	kit := New(config.Config{})
	kit.SetYouTubeHTTPClient(client)
	// Keep this fixture independent of whatever yt-dlp happens to be installed
	// on the host running the suite; it specifically exercises the InnerTube path.
	kit.status.Tools[0].Available = false
	doc, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
	if err != nil || doc.Status != "available" || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || doc.Tracks[0].Language != "zh-Hans" || len(doc.Tracks[0].Cues) != 2 || doc.Tracks[0].Cues[1].Text != "today" {
		t.Fatalf("InnerTube auto captions: %+v %v", doc, err)
	}
	if len(calls) != 3 || calls[0] != "/sw.js_data" || calls[1] != "/youtubei/v1/player" || calls[2] != "/api/timedtext" {
		t.Fatal("unexpected fallback order", calls)
	}

	kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult {
		return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{{Language: "en", URL: "https://www.youtube.com/api/timedtext?lang=en&v=jNQXAC9IVRw"}}}
	}
	kit.status.Tools[0].Available = false
	kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
		return youtubeCaptionResponse(http.StatusOK, `{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"manual fallback"}]}]}`, req), nil
	})}
	doc, err = kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
	if err != nil || doc.Status != "available" || len(doc.Tracks) != 1 || doc.Tracks[0].Automatic || doc.Tracks[0].Cues[0].Text != "manual fallback" {
		t.Fatal("InnerTube manual captions were not usable without yt-dlp", doc, err)
	}
	kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult {
		return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{}}
	}
	doc, err = kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
	if err != nil || doc.Status != "none" || len(doc.Tracks) != 0 {
		t.Fatal("confirmed no captions was not returned as none", doc, err)
	}
	kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult { return youtube.PlayerResult{Error: "auth"} }
	if _, err = kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", ""); !errors.Is(err, subtitles.ErrLogin) {
		t.Fatal("login failure was confused with no captions", err)
	}
}

func TestYouTubeInnerTubeReadsPlatformTranslatedCaption(t *testing.T) {
	const translatedURL = "https://www.youtube.com/api/timedtext?lang=ja&tlang=en&v=jNQXAC9IVRw"
	track := youtube.CaptionTrack{Language: "en", Label: "en", URL: translatedURL, Translated: true, SourceLanguage: "ja"}
	kit := New(config.Config{})
	kit.status.Tools[0].Available = false
	kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult {
		return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{track}}
	}
	kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("lang") != "ja" || req.URL.Query().Get("tlang") != "en" || req.URL.Query().Get("fmt") != "json3" {
			t.Fatalf("translated track identity was not preserved: %s", req.URL.String())
		}
		return youtubeCaptionResponse(http.StatusOK, `{"events":[{"tStartMs":20000,"dDurationMs":1000,"segs":[{"utf8":"native translated fixture"}]}]}`, req), nil
	})}
	doc, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "en")
	if err != nil || len(doc.Tracks) != 1 || doc.Tracks[0].Language != "en" || doc.Tracks[0].Source != "youtube" || !doc.Tracks[0].Translated || doc.Tracks[0].SourceLanguage != "ja" || doc.Tracks[0].Cues[0].Start != 20 {
		t.Fatalf("YouTube platform translated caption was not read as its target language: %+v %v", doc, err)
	}
}

func TestYouTubeInnerTubeManualPriorityAndExplicitLanguage(t *testing.T) {
	kit := New(config.Config{})
	kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult {
		return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{
			{Language: "zh-Hans", URL: "https://www.youtube.com/api/timedtext?lang=zh-Hans&v=jNQXAC9IVRw", Kind: "asr"},
			{Language: "en", URL: "https://www.youtube.com/api/timedtext?lang=en&v=jNQXAC9IVRw"},
			{Language: "zh-Hant", URL: "https://www.youtube.com/api/timedtext?lang=zh-Hant&v=jNQXAC9IVRw"},
		}}
	}
	if track, ok := choosePlayerCaption([]youtube.CaptionTrack{{Language: "zh-Hans", Kind: "asr"}, {Language: "en"}}, "", true); !ok || track.Language != "zh-Hans" {
		t.Fatal("ASR track language priority failed", track)
	}
	if track, ok := choosePlayerCaption([]youtube.CaptionTrack{{Language: "zh-Hans"}, {Language: "en"}}, "en", false); !ok || track.Language != "en" {
		t.Fatal("explicit language was not exact", track)
	}
}

func TestYouTubeTimedTextUsesScopedCookieAndRejectsUnsafeResponses(t *testing.T) {
	root := t.TempDir()
	jar, err := credentials.Open(filepath.Join(root, "credentials"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	const cookie = "SID=synthetic-timedtext-cookie"
	if err := jar.Save("youtube", "header", cookie); err != nil {
		t.Fatal(err)
	}
	track := youtube.CaptionTrack{Language: "en", URL: "https://www.youtube.com/api/timedtext?lang=en&v=jNQXAC9IVRw", Kind: "asr"}
	kit := New(config.Config{})
	kit.SetCredentials(jar)
	kit.youtubeUserAgent = func() string { return "Fixture Browser" }
	cookieHeader := jar.Header("youtube", track.URL)
	kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Cookie") != cookie || req.Header.Get("Authorization") != "" || req.Header.Get("User-Agent") != "Fixture Browser" || req.URL.Query().Get("fmt") != "json3" {
			t.Fatal("timedtext request escaped its scoped headers or format")
		}
		return youtubeCaptionResponse(http.StatusOK, `{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"safe fixture"}]}]}`, req), nil
	})}
	doc, err := kit.readInnerTubeCaption(context.Background(), "jNQXAC9IVRw", track, cookieHeader, []youtube.CaptionTrack{track})
	if err != nil || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || doc.Tracks[0].Cues[0].Text != "safe fixture" || strings.Contains(doc.Tracks[0].Cues[0].Text, cookie) {
		t.Fatalf("timedtext cookie handling: %+v %v", doc, err)
	}
	if err := jar.Clear("youtube"); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"login", http.StatusForbidden, "Sign in to confirm your age", subtitles.ErrLogin},
		{"restriction", http.StatusForbidden, "Confirm you're not a bot", subtitles.ErrRestricted},
		{"forbidden", http.StatusForbidden, "private fixture", subtitles.ErrRestricted},
		{"rate-limit", http.StatusTooManyRequests, "private fixture", subtitles.ErrRestricted},
		{"redirect", http.StatusFound, "redirect fixture", subtitles.ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
				response := youtubeCaptionResponse(test.status, test.body, req)
				if test.status == http.StatusFound {
					response.Header.Set("Location", "https://outside.example/caption")
				}
				return response, nil
			})}
			_, err := kit.readInnerTubeCaption(context.Background(), "jNQXAC9IVRw", track, cookieHeader, []youtube.CaptionTrack{track})
			if !errors.Is(err, test.want) || strings.Contains(err.Error(), cookie) || strings.Contains(err.Error(), test.body) {
				t.Fatalf("unsafe or misclassified timedtext error: %v", err)
			}
		})
	}

	kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
		return youtubeCaptionResponse(http.StatusOK, strings.Repeat("x", (2<<20)+1), req), nil
	})}
	if _, err := kit.readInnerTubeCaption(context.Background(), "jNQXAC9IVRw", track, cookieHeader, nil); !errors.Is(err, subtitles.ErrFormat) {
		t.Fatal("oversized timedtext response was accepted", err)
	}

	started := make(chan struct{})
	kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
		close(started)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := kit.readInnerTubeCaption(ctx, "jNQXAC9IVRw", track, cookieHeader, nil)
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("timedtext request ignored cancellation", err)
	}
}

func TestYouTubeFallbackReadsManualThenInnerTubeThenYTDLPAuto(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "yt-dlp-fixture.sh")
	logPath := filepath.Join(root, "calls")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
write=0
directory=
next_paths=0
for argument in "$@"; do
  if [ "$argument" = "--write-subs" ] || [ "$argument" = "--write-auto-subs" ]; then write=1; fi
  if [ "$next_paths" = 1 ]; then directory=$argument; next_paths=0; fi
  if [ "$argument" = "--paths" ]; then next_paths=1; fi
done
if [ "$write" = 1 ]; then
  printf '%s\n' 'yt-write' >> 'CALL_LOG'
  printf '%s' '{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"automatic fallback"}]}]}' > "$directory/caption.zh-Hans.json3"
  printf '%s\n' '{"id":"jNQXAC9IVRw","requested_subtitles":{"zh-Hans":{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=zh-Hans&v=jNQXAC9IVRw"}}}'
else
  printf '%s\n' 'yt-metadata' >> 'CALL_LOG'
  printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{},"automatic_captions":{"zh-Hans":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=zh-Hans&v=jNQXAC9IVRw"}]}}'
fi
`
	script = strings.ReplaceAll(script, "CALL_LOG", logPath)
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	kit := New(config.Config{YTDLPPath: exe})
	var stages []string
	kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult {
		stages = append(stages, "player")
		return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{}}
	}
	doc, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
	if err != nil || doc.Status != "available" || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || doc.Tracks[0].Language != "zh-Hans" || doc.Tracks[0].Cues[0].Text != "automatic fallback" {
		t.Fatalf("yt-dlp automatic fallback: %+v %v", doc, err)
	}
	if len(stages) != 1 || stages[0] != "player" {
		t.Fatalf("InnerTube did not run between yt-dlp stages: %v", stages)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil || strings.TrimSpace(string(raw)) != "yt-metadata\nyt-write" {
		t.Fatalf("unexpected yt-dlp fallback invocations: %q %v", raw, err)
	}
}

func TestYouTubePartialWarningsAndFailedManualDoNotHideSameLanguageAuto(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "yt-dlp-fixture.sh")
	logPath := filepath.Join(root, "calls")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
write=metadata
directory=
info=
next=
for argument in "$@"; do
  case "$next" in paths) directory=$argument;; info) info=$argument;; esac
  next=
  case "$argument" in
    --paths) next=paths;;
    --load-info-json) next=info;;
    --write-subs) write=manual;;
    --write-auto-subs) write=auto;;
  esac
done
printf '%s\n' "$write" >> 'CALL_LOG'
case "$write" in
  metadata)
    printf '%s\n' 'WARNING: Some clients have missing subtitles because a PO token was not provided.' >&2
    printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{"en":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en"}]},"automatic_captions":{"en":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en&kind=asr"}]}}'
    ;;
  manual)
    test -f "$info" || exit 2
    printf '%s\n' 'WARNING: Unable to download subtitles: HTTP Error 503' >&2
    exit 1
    ;;
  auto)
    test -f "$info" || exit 2
    grep -q '"automatic_captions":{"en":' "$info" || exit 2
    grep -q '"subtitles":{}' "$info" || exit 2
    if grep -q 'webpage_url\|http_headers' "$info"; then exit 2; fi
    printf '%s\n' 'WARNING: Some subtitle client variants were skipped; selected track is available.' >&2
    printf '%s' '{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"same-language automatic fallback"}]}]}' > "$directory/caption.en.json3"
    printf '%s\n' '{"id":"jNQXAC9IVRw","requested_subtitles":{"en":{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en&kind=asr"}}}'
    ;;
esac
`
	if err := os.WriteFile(exe, []byte(strings.ReplaceAll(script, "CALL_LOG", logPath)), 0700); err != nil {
		t.Fatal(err)
	}
	kit := New(config.Config{YTDLPPath: exe})
	kit.youtubePlayer = func(context.Context, string, string) youtube.PlayerResult {
		return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{}}
	}
	doc, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "en")
	if err != nil || len(doc.Tracks) != 1 || !doc.Tracks[0].Automatic || doc.Tracks[0].Cues[0].Text != "same-language automatic fallback" {
		t.Fatal("available captions hidden by partial warning or failed manual track", doc, err)
	}
	calls, _ := os.ReadFile(logPath)
	if string(calls) != "metadata\nmanual\nauto\n" {
		t.Fatalf("metadata re-extracted or failed key retried: %q", calls)
	}
}

func TestYouTubeEmptyMetadataWithWarningDoesNotConfirmNoCaptions(t *testing.T) {
	for _, test := range []struct {
		warning string
		want    error
	}{
		{"WARNING: Automatic captions are unavailable: HTTP Error 429", subtitles.ErrRestricted},
		{"WARNING: Your cookies are no longer valid", subtitles.ErrLogin},
	} {
		t.Run(test.want.Error(), func(t *testing.T) {
			root := t.TempDir()
			exe := filepath.Join(root, "yt-dlp-fixture.sh")
			script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
printf '%s\n' 'WARNING_FIXTURE' >&2
printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{},"automatic_captions":{}}'
`
			script = strings.ReplaceAll(script, "WARNING_FIXTURE", test.warning)
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			kit := New(config.Config{YTDLPPath: exe})
			_, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
			if !errors.Is(err, test.want) {
				t.Fatal("unreadable empty metadata reported as none", err)
			}
		})
	}
}

func TestYouTubePartialRestrictedMetadataStillReadsAvailableAutoTrack(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "yt-dlp-fixture.sh")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
write=0
directory=
next=0
for argument in "$@"; do
  if [ "$next" = 1 ]; then directory=$argument; next=0; fi
  if [ "$argument" = "--paths" ]; then next=1; fi
  if [ "$argument" = "--load-info-json" ]; then write=1; fi
done
if [ "$write" = 0 ]; then
  printf '%s\n' 'WARNING: Some clients skipped captions: HTTP Error 429' >&2
  printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{},"automatic_captions":{"en":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en"}]}}'
else
  printf '%s' '{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"available from another client"}]}]}' > "$directory/caption.en.json3"
  printf '%s\n' '{"id":"jNQXAC9IVRw","requested_subtitles":{"en":{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en"}}}'
fi
`
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	kit := New(config.Config{YTDLPPath: exe})
	doc, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "en")
	if err != nil || len(doc.Tracks) != 1 || doc.Tracks[0].Cues[0].Text != "available from another client" {
		t.Fatal("partial client restriction hid an available auto caption", doc, err)
	}
}

func TestYouTubeLoadedCaptionAccessFailureStopsCandidateRetries(t *testing.T) {
	for _, test := range []struct {
		name    string
		warning string
		want    error
	}{
		{"rate limit", "HTTP Error 429: Too Many Requests", subtitles.ErrRestricted},
		{"expired login", "HTTP Error 401: Unauthorized", subtitles.ErrLogin},
		{"forbidden", "HTTP Error 403: Forbidden", subtitles.ErrRestricted},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			exe := filepath.Join(root, "yt-dlp-fixture.sh")
			logPath := filepath.Join(root, "calls")
			script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
write=0
ignore=0
for argument in "$@"; do
  if [ "$argument" = "--load-info-json" ]; then write=1; fi
  if [ "$argument" = "--ignore-errors" ]; then ignore=1; fi
done
if [ "$write" = 0 ]; then
  printf '%s\n' 'metadata' >> 'CALL_LOG'
  printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{},"automatic_captions":{"en":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en"}],"zh-Hans":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=zh-Hans"}]}}'
else
  test "$ignore" = 1 || exit 2
  printf '%s\n' 'write' >> 'CALL_LOG'
  printf '%s\n' 'WARNING: Unable to download video subtitles: FAILURE_DIAGNOSTIC' >&2
  printf '%s\n' '{"id":"jNQXAC9IVRw","requested_subtitles":{"zh-Hans":{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=zh-Hans"}}}'
fi
`
			script = strings.ReplaceAll(script, "FAILURE_DIAGNOSTIC", test.warning)
			if err := os.WriteFile(exe, []byte(strings.ReplaceAll(script, "CALL_LOG", logPath)), 0700); err != nil {
				t.Fatal(err)
			}
			kit := New(config.Config{YTDLPPath: exe})
			_, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
			if !errors.Is(err, test.want) {
				t.Fatal("missing body lost access failure classification", err)
			}
			calls, _ := os.ReadFile(logPath)
			if string(calls) != "metadata\nwrite\n" {
				t.Fatalf("retried downloads after an access failure: %q", calls)
			}
		})
	}
}

func TestYouTubePlayerCaptionRestrictionDoesNotStartAnotherToolDownload(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			root := t.TempDir()
			exe := filepath.Join(root, "yt-dlp-fixture.sh")
			logPath := filepath.Join(root, "calls")
			script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
for argument in "$@"; do
  if [ "$argument" = "--load-info-json" ]; then printf 'download\n' >> 'CALL_LOG'; exit 1; fi
done
printf 'metadata\n' >> 'CALL_LOG'
printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{},"automatic_captions":{"en":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en"}]}}'
`
			if err := os.WriteFile(exe, []byte(strings.ReplaceAll(script, "CALL_LOG", logPath)), 0700); err != nil {
				t.Fatal(err)
			}
			kit := New(config.Config{YTDLPPath: exe})
			kit.youtubePlayer = func(_ context.Context, id, _ string) youtube.PlayerResult {
				return youtube.PlayerResult{Tracks: []youtube.CaptionTrack{{Language: "en", Kind: "asr", URL: "https://www.youtube.com/api/timedtext?lang=en&v=" + id}}}
			}
			kit.youtubeHTTP = &http.Client{Transport: youtubeCaptionRoundTrip(func(req *http.Request) (*http.Response, error) {
				return youtubeCaptionResponse(status, "fixture", req), nil
			})}
			_, err := kit.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "en")
			want := subtitles.ErrRestricted
			if status == http.StatusUnauthorized {
				want = subtitles.ErrLogin
			}
			calls, _ := os.ReadFile(logPath)
			if !errors.Is(err, want) || string(calls) != "metadata\n" {
				t.Fatalf("caption access failure retried through tool: err=%v calls=%q", err, calls)
			}
		})
	}
}

func TestYouTubeJSON3PlainTextAndStrictTimes(t *testing.T) {
	raw := []byte(`{"events":[{"tStartMs":5000,"dDurationMs":1000,"segs":[{"utf8":"second"}]},{"tStartMs":1250,"dDurationMs":2750,"segs":[{"utf8":"Hello &amp; "},{"utf8":"<script>plain text</script>"}]},{"tStartMs":0,"segs":[{"utf8":"\n"}]}]}`)
	cues, err := parseJSON3(raw)
	if err != nil || len(cues) != 2 || cues[0].Start != 1.25 || cues[0].End != 4 || cues[0].Text != "Hello & <script>plain text</script>" {
		t.Fatalf("JSON3 mapping: %+v %v", cues, err)
	}
	for _, raw := range []string{`{}`, `{"events":[]}`, `{"events":[{"tStartMs":-1,"dDurationMs":100,"segs":[{"utf8":"bad"}]}]}`, `{"events":[{"tStartMs":0,"segs":[{"utf8":"bad"}]}]}`, `{"events":[{"tStartMs":0,"dDurationMs":0,"segs":[{"utf8":"bad"}]}]}`, `{"events":[{"tStartMs":604800000,"dDurationMs":1,"segs":[{"utf8":"bad"}]}]}`} {
		if _, err := parseJSON3([]byte(raw)); !errors.Is(err, subtitles.ErrFormat) {
			t.Fatal("malformed JSON3 accepted", raw)
		}
	}
}

func TestYouTubeOriginalAliasSurvivesTranslatedBase(t *testing.T) {
	data := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Subtitles: map[string][]youtubeCaption{}, Automatic: map[string][]youtubeCaption{
		"en":      {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=ja&tlang=en"}},
		"en-orig": {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en"}},
	}}
	raw, _ := json.Marshal(data)
	choices, err := youtubeLanguages(raw, data.ID)
	if err != nil || len(choices) != 1 || choices[0].Language != "en-orig" {
		t.Fatalf("lost native original alias: %+v %v", choices, err)
	}
	data.Automatic["en-orig"][0].URL = "https://127.0.0.1/private"
	raw, _ = json.Marshal(data)
	if _, err := youtubeLanguages(raw, data.ID); !errors.Is(err, subtitles.ErrFormat) {
		t.Fatal("invalid automatic caption reported as no captions")
	}
}

func TestSelectedYouTubeCaptionMustBeNative(t *testing.T) {
	for _, raw := range []string{"", "https://www.youtube.com/api/timedtext?lang=en&tlang=zh", "https://evil.example/api/timedtext?lang=en", "https://www.youtube.com:443/api/timedtext", "https://www.youtube.com/api/timedtext?lang=en&tlang=%zz", "http://www.youtube.com/api/timedtext"} {
		if nativeYouTubeCaptionURL(raw) {
			t.Fatal("unverified selected subtitle accepted", raw)
		}
	}
	for _, raw := range []string{"https://www.youtube.com/api/timedtext?lang=en", "https://youtube.com/api/timedtext?lang=zh-Hans&fmt=json3"} {
		if !nativeYouTubeCaptionURL(raw) {
			t.Fatal("native subtitle rejected", raw)
		}
	}
}

func TestYouTubeTranslatedCaptionURLIsNotNative(t *testing.T) {
	const raw = "https://www.youtube.com/api/timedtext?lang=en&tlang=zh"
	if nativeYouTubeCaptionURL(raw) || !validYouTubeCaptionURL(raw) || !youtubeCaptionURLMatchesTranslated(raw, "en", "zh", "jNQXAC9IVRw") {
		t.Fatal("tlang URL must pass the translated-track validator, but never the native-track validator")
	}
}

func TestYouTubeMixedBasePrefersOriginalDownloadKey(t *testing.T) {
	data := youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Subtitles: map[string][]youtubeCaption{}, Automatic: map[string][]youtubeCaption{
		"en": {
			{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en"},
			{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=ja&tlang=en"},
		},
		"en-orig": {{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en"}},
	}}
	for i := 0; i < 20; i++ {
		raw, _ := json.Marshal(data)
		choices, err := youtubeLanguages(raw, data.ID)
		if err != nil || len(choices) != 1 || choices[0].Language != "en-orig" || preferredYouTubeLanguage(choices) != "en-orig" {
			t.Fatalf("mixed base hid unambiguous original: %+v %v", choices, err)
		}
	}
	data.Subtitles["en"] = []youtubeCaption{{Ext: "json3", URL: "https://www.youtube.com/api/timedtext?lang=en"}}
	raw, _ := json.Marshal(data)
	choices, err := youtubeLanguages(raw, data.ID)
	if err != nil || len(choices) != 1 || choices[0].Automatic || choices[0].Language != "en" {
		t.Fatal("manual captions should still win", choices, err)
	}
}

func TestCaptionMetadataBufferKeepsLargeDocumentsBounded(t *testing.T) {
	ordinary := &metadataBuffer{}
	captions := &metadataBuffer{limit: 16 << 20}
	chunk := make([]byte, 1<<20)
	for i := 0; i < 11; i++ {
		ordinary.Write(chunk)
		captions.Write(chunk)
	}
	if !ordinary.exceeded || ordinary.Len() != 4<<20 || captions.exceeded || captions.Len() != 11<<20 {
		t.Fatal("caption limit leaked into ordinary metadata or truncated valid metadata")
	}
	for i := 0; i < 7; i++ {
		if n, err := captions.Write(chunk); err != nil || n != len(chunk) {
			t.Fatal("bounded writer must drain process output", n, err)
		}
	}
	if !captions.exceeded || captions.Len() != 16<<20 {
		t.Fatal("caption metadata became unbounded", captions.Len())
	}
}

func TestYouTubeToolFetchesOneLanguageAndRemovesPrivateFiles(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("POSIX process fixture")
	}
	root := t.TempDir()
	captionDirsBefore, _ := filepath.Glob(filepath.Join(os.TempDir(), "tangentry-youtube-captions-*"))
	captionDirsExisting := make(map[string]bool, len(captionDirsBefore))
	for _, directory := range captionDirsBefore {
		captionDirsExisting[directory] = true
	}
	exe := filepath.Join(root, "fixture.sh")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
printf '%s\n' "$*" >> 'ARG_LOG'
write=0
directory=
next_paths=0
for argument in "$@"; do
  if [ "$argument" = "--write-subs" ]; then write=1; fi
  if [ "$next_paths" = 1 ]; then directory=$argument; next_paths=0; fi
  if [ "$argument" = "--paths" ]; then next_paths=1; fi
done
if [ "$write" = 1 ]; then
  printf '%s' '{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"English fixture"}]}]}' > "$directory/caption.en.json3"
  printf '%s\n' '{"id":"jNQXAC9IVRw","requested_subtitles":{"en":{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en&v=jNQXAC9IVRw"}}}'
else
  printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{"en":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=en&v=jNQXAC9IVRw"}]},"automatic_captions":{"zh-Hans":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=zh-Hans&v=jNQXAC9IVRw"}]}}'
fi
`
	script = strings.ReplaceAll(script, "ARG_LOG", filepath.Join(root, "arguments"))
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	jar, err := credentials.Open(filepath.Join(root, "credentials"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := jar.Save("youtube", "header", "SID=synthetic-caption-secret"); err != nil {
		t.Fatal(err)
	}
	tk := New(config.Config{YTDLPPath: exe})
	tk.SetCredentials(jar)
	tk.SetYouTubeUserAgent(func() string { return "FixtureCaptionBrowser/1.0" })
	doc, err := tk.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
	if err != nil || len(doc.Tracks) != 1 || doc.Tracks[0].Language != "en" || doc.Tracks[0].Automatic || doc.Status != "available" {
		t.Fatalf("tool caption retrieval: %+v %v", doc, err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "arguments"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatal("fixture arguments")
	}
	for _, line := range lines {
		args := strings.Fields(line)
		agentMatched := false
		for i, arg := range args {
			if arg == "--user-agent" && i+1 < len(args) && args[i+1] == "FixtureCaptionBrowser/1.0" {
				agentMatched = true
			}
			if (arg == "--cookies" || arg == "--paths") && i+1 < len(args) {
				if _, err := os.Stat(args[i+1]); !os.IsNotExist(err) {
					t.Fatal("private temporary artifact retained")
				}
			}
		}
		if !agentMatched {
			t.Fatal("caption extraction and download must both use the saved browser user agent")
		}
	}
	captionDirsAfter, _ := filepath.Glob(filepath.Join(os.TempDir(), "tangentry-youtube-captions-*"))
	for _, directory := range captionDirsAfter {
		if !captionDirsExisting[directory] {
			t.Fatal("private caption directory retained", directory)
		}
	}
	for _, value := range []string{"--skip-download", "--simulate", "--no-simulate", "--sub-format", "json3/srt/vtt", "^en$"} {
		if !strings.Contains(string(raw), value) {
			t.Fatal("missing controlled option", value)
		}
	}
	if strings.Contains(string(raw), "synthetic-caption-secret") || strings.Contains(string(raw), "--cookies-from-browser") {
		t.Fatal("secret exposed or browser read")
	}
	if _, err := tk.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "../../arbitrary"); !errors.Is(err, subtitles.ErrInvalid) {
		t.Fatal("invalid language reached CLI")
	}
}

func TestYouTubeToolReadsSelectedTranslatedCaptionByTargetLanguage(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("POSIX process fixture")
	}
	root := t.TempDir()
	exe := filepath.Join(root, "fixture.sh")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
directory=
next_paths=0
write=0
for argument in "$@"; do
  if [ "$argument" = "--write-auto-subs" ]; then write=1; fi
  if [ "$next_paths" = 1 ]; then directory=$argument; next_paths=0; fi
  if [ "$argument" = "--paths" ]; then next_paths=1; fi
done
if [ "$write" = 1 ]; then
  printf '%s' '{"events":[{"tStartMs":20000,"dDurationMs":1000,"segs":[{"utf8":"Japanese platform translation"}]}]}' > "$directory/caption.en-translated.json3"
  printf '%s\n' '{"id":"jNQXAC9IVRw","requested_subtitles":{"en-translated":{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=ja&tlang=en&v=jNQXAC9IVRw"}}}'
else
  printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{},"automatic_captions":{"en-translated":[{"ext":"json3","url":"https://www.youtube.com/api/timedtext?lang=ja&tlang=en&v=jNQXAC9IVRw"}]}}'
fi
`
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	tk := New(config.Config{YTDLPPath: exe})
	doc, err := tk.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "en")
	if err != nil || doc.Status != "available" || len(doc.Tracks) != 1 {
		t.Fatalf("translated yt-dlp caption retrieval: %+v %v", doc, err)
	}
	track := doc.Tracks[0]
	if track.Language != "en" || track.Source != "youtube" || !track.Translated || track.SourceLanguage != "ja" || len(track.Cues) != 1 || track.Cues[0].Start != 20 {
		t.Fatalf("translated target identity or timeline lost: %+v", track)
	}
	if len(doc.Languages) != 1 || doc.Languages[0].Language != "en" || !doc.Languages[0].Translated {
		t.Fatalf("target language metadata lost: %+v", doc.Languages)
	}
}

func TestYouTubeCaptionFormatFallbacks(t *testing.T) {
	for _, tc := range []struct {
		ext  string
		body string
	}{
		{"srt", "1\n00:00:01,250 --> 00:00:04,000\nHello &amp; world\n"},
		{"vtt", "WEBVTT\nKind: captions\nLanguage: en\n\nNOTE an ignored comment\n\ncue-id\n00:01.250 --> 00:04.000 align:start position:0%\n<v Speaker><c> Hello &amp; <00:02.000>world</c></v>\n"},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			root := t.TempDir()
			exe := filepath.Join(root, "fixture.sh")
			script := `#!/bin/sh
if [ "$1" = "--version" ]; then printf 'fixture\n'; exit 0; fi
write=0
directory=
next_paths=0
for argument in "$@"; do
  if [ "$argument" = "--write-subs" ]; then write=1; fi
  if [ "$next_paths" = 1 ]; then directory=$argument; next_paths=0; fi
  if [ "$argument" = "--paths" ]; then next_paths=1; fi
done
if [ "$write" = 1 ]; then
			printf '%s' CAPTION > "$directory/caption.en.EXTENSION"
  printf '%s\n' '{"id":"jNQXAC9IVRw","requested_subtitles":{"en":{"ext":"EXTENSION","url":"https://www.youtube.com/api/timedtext?lang=en&v=jNQXAC9IVRw"}}}'
else
  printf '%s\n' '{"id":"jNQXAC9IVRw","subtitles":{"en":[{"ext":"EXTENSION","url":"https://www.youtube.com/api/timedtext?lang=en&v=jNQXAC9IVRw"}]},"automatic_captions":{}}'
fi
`
			script = strings.ReplaceAll(script, "CAPTION", shellSingleQuote(tc.body))
			script = strings.ReplaceAll(script, "EXTENSION", tc.ext)
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			tk := New(config.Config{YTDLPPath: exe})
			doc, err := tk.ReadYouTubeSubtitles(context.Background(), "jNQXAC9IVRw", "")
			if err != nil || len(doc.Tracks) != 1 || len(doc.Tracks[0].Cues) != 1 {
				t.Fatalf("format fallback: %+v %v", doc, err)
			}
			cue := doc.Tracks[0].Cues[0]
			if cue.Start != 1.25 || cue.End != 4 || cue.Text != "Hello & world" {
				t.Fatalf("caption mapping: %+v", cue)
			}
		})
	}
	for _, ext := range []string{"json3", "srt", "vtt"} {
		raw, _ := json.Marshal(youtubeCaptionMetadata{ID: "jNQXAC9IVRw", Subtitles: map[string][]youtubeCaption{"en": {{Ext: ext, URL: "https://127.0.0.1/private"}}}})
		if _, err := youtubeLanguages(raw, "jNQXAC9IVRw"); !errors.Is(err, subtitles.ErrFormat) {
			t.Fatal("untrusted caption URL accepted", ext, err)
		}
	}
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func TestWebVTTRejectsMalformedAndUnboundedCaptions(t *testing.T) {
	for _, body := range []string{
		"", "not WEBVTT", "WEBVTT\n\nNOTE empty captions\n",
		"WEBVTT\n\n00:61.000 --> 01:02.000\nbad",
		"WEBVTT\n\n-00:01.000 --> 00:02.000\nbad",
		"WEBVTT\n\n00:01.000 --> 00:01.000\nbad",
		"WEBVTT\n\n168:00:00.000 --> 168:00:01.000\nbad",
		"WEBVTT\n\n00:01.000 --> 00:02.000\n" + strings.Repeat("x", 8001),
		"WEBVTT\n\n00:01.000 --> 00:02.000\n" + strings.Repeat("x", 2<<20),
		"WEBVTT\n\n" + strings.Repeat("00:01.000 --> 00:02.000\ntext\n\n", 10001),
	} {
		if _, err := parseWebVTT(body); !errors.Is(err, subtitles.ErrFormat) {
			t.Fatal("malformed VTT accepted", err)
		}
	}
	body := "WEBVTT\n\nSTYLE\n::cue { color: lime; }\n\nREGION\nid:foo\n\n00:05.000 --> 00:06.000\nsecond\n\n00:01:01.250 --> 00:01:02.500\n<b>last</b>\n\n00:00.000 --> 00:01.000\nfirst"
	cues, err := parseWebVTT(body)
	if err != nil || len(cues) != 3 || cues[0].Text != "first" || cues[2].Start != 61.25 || cues[2].Text != "last" {
		t.Fatalf("VTT sorting and hours: %+v %v", cues, err)
	}
}
