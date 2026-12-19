package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"tangentry/internal/config"
	"tangentry/internal/credentials"
	"tangentry/internal/subtitles"
)

const testBVID = "BV17x411w7KC"
const sampleSRT = "\ufeff1\r\n00:00:01,250 --> 00:00:04,500\r\n<i>字幕 &amp; 文本</i>\r\n第二行\r\n\r\n2\r\n00:00:05,000 --> 00:00:07,000\r\n<script>literal text</script>\r\n"

func captionJSON(tracks map[string][]captionPayload) []byte {
	data, _ := json.Marshal(map[string]any{"id": testBVID + "_p1", "subtitles": tracks})
	return data
}

func TestSubtitleMappingExcludesDanmakuAndKeepsOnlyPlainContract(t *testing.T) {
	data := captionJSON(map[string][]captionPayload{"danmaku": {{Ext: "xml"}}, "ai-zh": {{Ext: "srt", Data: sampleSRT}}, "en": {{Ext: "srt", Data: sampleSRT}}})
	doc, err := parseSubtitles(data, "", testBVID)
	if err != nil || doc.Status != "available" || doc.Part != 1 || len(doc.Tracks) != 2 {
		t.Fatalf("unexpected captions: %+v %v", doc, err)
	}
	track := doc.Tracks[0]
	if track.Language != "ai-zh" || track.Label != "简体中文" || !track.Automatic || doc.Tracks[1].Automatic {
		t.Fatalf("bad track identity: %+v", doc.Tracks)
	}
	if !reflect.DeepEqual(track.Cues[0], subtitles.Cue{Start: 1.25, End: 4.5, Text: "字幕 & 文本\n第二行"}) || track.Cues[1].Text != "<script>literal text</script>" {
		t.Fatalf("bad text normalization: %+v", track.Cues)
	}
	encoded, _ := json.Marshal(doc)
	if strings.Contains(string(encoded), "danmaku") || strings.Contains(string(encoded), "http") {
		t.Fatal("extractor payload leaked")
	}
}

func TestMissingCaptionsDistinguishLoginAndFailures(t *testing.T) {
	data := captionJSON(map[string][]captionPayload{"danmaku": {{Ext: "xml"}}})
	for _, test := range []struct {
		warnings, status string
		err              error
	}{
		{"", "none", nil},
		{"WARNING: [BiliBili] Subtitles are only available when logged in. Cookie=secret", "login_required", nil},
		{"WARNING: Unable to download subtitle metadata secret-value", "", subtitles.ErrUnavailable},
		{"WARNING: Subtitles are only available when logged in\nWARNING: another failure", "", subtitles.ErrUnavailable},
	} {
		doc, err := parseSubtitles(data, test.warnings, testBVID)
		if !errors.Is(err, test.err) || (err == nil && (doc.Status != test.status || doc.Tracks == nil)) {
			t.Fatalf("%q: %+v %v", test.warnings, doc, err)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Fatal("warning text exposed")
		}
	}
}

func TestReadableBilibiliCaptionsSurviveVideoFormatWarningOnly(t *testing.T) {
	raw := captionJSON(map[string][]captionPayload{"zh-Hans": {{Ext: "srt", Data: sampleSRT}}})
	for _, warning := range []string{
		"WARNING: No video formats found!",
		"WARNING: Requested format is not available",
		"WARNING: No video formats found!\nWARNING: Requested format is not available",
		"WARNING: Unable to download subtitle metadata",
		"WARNING: No video formats found!\nWARNING: Unable to download subtitle metadata",
		"WARNING: Unable to download subtitle metadata: no video formats found",
		"WARNING: HTTP Error 429: Too Many Requests",
		"WARNING: HTTP Error 412: Precondition Failed",
		"WARNING: another failure",
	} {
		doc, err := parseSubtitles(raw, warning, testBVID)
		if warning == "WARNING: No video formats found!" || warning == "WARNING: Requested format is not available" || warning == "WARNING: No video formats found!\nWARNING: Requested format is not available" {
			if err != nil || len(doc.Tracks) != 1 {
				t.Fatal("unrelated video format warning hid valid inline captions", doc, err)
			}
		} else if warning == "WARNING: HTTP Error 429: Too Many Requests" || warning == "WARNING: HTTP Error 412: Precondition Failed" {
			if !errors.Is(err, subtitles.ErrRestricted) {
				t.Fatal("caption restriction lost its failure category", err)
			}
		} else if !errors.Is(err, subtitles.ErrUnavailable) {
			t.Fatal("incomplete subtitle retrieval was accepted", doc, err)
		}
	}
	for _, warning := range []string{"WARNING: No video formats found!", "WARNING: Requested format is not available", "WARNING: No video formats found!\nWARNING: Unable to download subtitle metadata"} {
		if _, err := parseSubtitles(captionJSON(map[string][]captionPayload{}), warning, testBVID); !errors.Is(err, subtitles.ErrUnavailable) {
			t.Fatal("format warning plus empty captions falsely confirmed absence", err)
		}
	}
}

func TestSubtitleDefaultPrefersSimplifiedChinese(t *testing.T) {
	tracks := map[string][]captionPayload{}
	for _, lang := range []string{"ai-ar", "en", "zh-Hant", "ai-zh-Hans", "zh-CN"} {
		tracks[lang] = []captionPayload{{Ext: "srt", Data: sampleSRT}}
	}
	doc, err := parseSubtitles(captionJSON(tracks), "", testBVID)
	if err != nil || len(doc.Tracks) != 5 {
		t.Fatalf("%+v %v", doc, err)
	}
	for index, lang := range []string{"zh-CN", "ai-zh-Hans", "zh-Hant", "en", "ai-ar"} {
		if doc.Tracks[index].Language != lang {
			t.Fatalf("wrong preference: %+v", doc.Tracks)
		}
	}
}

func TestSubtitleDefaultPrefersGenericManualChineseOverAI(t *testing.T) {
	doc, err := parseSubtitles(captionJSON(map[string][]captionPayload{
		"ai-zh": {{Ext: "srt", Data: sampleSRT}},
		"zh":    {{Ext: "srt", Data: sampleSRT}},
	}), "", testBVID)
	if err != nil || len(doc.Tracks) != 2 || doc.Tracks[0].Language != "zh" || doc.Tracks[0].Automatic || doc.Tracks[1].Language != "ai-zh" || !doc.Tracks[1].Automatic {
		t.Fatalf("generic manual Chinese did not precede AI: %+v %v", doc.Tracks, err)
	}
}

func TestBilibiliInlineCaptionSelectionMatchesYTDLP(t *testing.T) {
	first := "1\n00:00:00,000 --> 00:00:01,000\nfirst candidate\n"
	last := "1\n00:00:00,000 --> 00:00:01,000\nlast selected candidate\n"
	for _, versions := range [][]captionPayload{
		{{Ext: "srt", Data: first}, {Ext: "srt", Data: last}},
		{{Ext: "srt", Data: last}, {Ext: "vtt", Data: "non-SRT variant"}},
	} {
		raw, _ := json.Marshal(map[string]any{
			"id": testBVID + "_p1", "subtitles": map[string][]captionPayload{"zh-Hans": versions},
			"automatic_captions": map[string][]captionPayload{"zh-Hans": {{Ext: "srt", Data: first}}},
		})
		doc, err := parseSubtitles(raw, "", testBVID)
		if err != nil || len(doc.Tracks) != 1 || doc.Tracks[0].Automatic || doc.Tracks[0].Cues[0].Text != "last selected candidate" {
			t.Fatal("inline caption choice differs from yt-dlp's last matching format / manual-language precedence", doc, err)
		}
	}
}

func TestBilibiliInlineCaptionSelectionMatchesRealYTDLP(t *testing.T) {
	if os.Getenv("TANGENTRY_YTDLP_CAPTION_CONTRACT") != "1" {
		t.Skip("opt-in offline contract test against an explicitly supplied yt-dlp binary")
	}
	binary := os.Getenv("TANGENTRY_YTDLP_PATH")
	if binary == "" {
		t.Fatal("TANGENTRY_YTDLP_PATH must name the binary under comparison")
	}
	manual := "1\n00:00:00,000 --> 00:00:01,000\nmanual fixture body\n"
	automatic := "1\n00:00:00,000 --> 00:00:01,000\nautomatic fixture body\n"
	for _, test := range []struct {
		name     string
		versions []captionPayload
		want     string
	}{
		{"manual then automatic", []captionPayload{{Ext: "srt", Data: manual}, {Ext: "srt", Data: automatic}}, "automatic fixture body"},
		{"automatic then manual", []captionPayload{{Ext: "srt", Data: automatic}, {Ext: "srt", Data: manual}}, "manual fixture body"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			raw, err := json.Marshal(map[string]any{
				"id": testBVID + "_p1", "title": "offline caption fixture",
				"subtitles":          map[string][]captionPayload{"zh-Hans": test.versions},
				"automatic_captions": map[string][]captionPayload{"zh-Hans": {{Ext: "srt", Data: "1\n00:00:00,000 --> 00:00:01,000\nignored automatic map\n"}}},
				"formats":            []any{},
			})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "caption.info.json")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := command(ctx, binary, "--ignore-config", "--no-plugin-dirs", "--no-cache-dir", "--simulate", "--skip-download", "--ignore-no-formats-error", "--write-subs", "--write-auto-subs", "--sub-format", "srt", "--sub-langs", "all,-danmaku", "--dump-single-json", "--load-info-json", path)
			cmd.Env, cmd.Dir = toolEnvironment(), root
			stdout, stderr := &metadataBuffer{}, &boundedBuffer{}
			cmd.Stdout, cmd.Stderr = stdout, stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("offline yt-dlp contract failed: context=%v category=%v", ctx.Err(), bilibiliCaptionFailure(stderr.String()))
			}
			var selected struct {
				Requested map[string]captionPayload `json:"requested_subtitles"`
			}
			if stdout.exceeded || json.Unmarshal(stdout.Bytes(), &selected) != nil || len(selected.Requested) != 1 || selected.Requested["zh-Hans"].Ext != "srt" {
				t.Fatal("real yt-dlp did not select exactly the expected inline SRT identity")
			}
			cli, cliErr := parseSRT(selected.Requested["zh-Hans"].Data)
			app, appErr := parseSubtitles(raw, "", testBVID)
			if cliErr != nil || appErr != nil || len(cli) != 1 || cli[0].Text != test.want || len(app.Tracks) != 1 || !reflect.DeepEqual(cli, app.Tracks[0].Cues) {
				t.Fatalf("application selection differs from real yt-dlp: cliErr=%v appErr=%v", cliErr, appErr)
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 1 || entries[0].Name() != "caption.info.json" {
				t.Fatal("simulated contract unexpectedly wrote downloaded files")
			}
			t.Log("real CLI and application chose the last same-language SRT; body text and extractor metadata omitted")
		})
	}
}

func TestSubtitleParserRejectsInvalidAndPartialData(t *testing.T) {
	for _, data := range [][]byte{
		[]byte(`{"id":"BV17x411w7KC"}`),
		[]byte(`{"id":"other","subtitles":{}}`),
		[]byte(`{"id":"BV17x411w7KC_p2","subtitles":{}}`),
		[]byte(`{"id":"BV17x411w7KC","subtitles":{"zh":"bad"}}`),
		captionJSON(map[string][]captionPayload{"zh": {{Ext: "srt"}}}),
		captionJSON(map[string][]captionPayload{"zh": {{Ext: "srt", Data: sampleSRT}, {Ext: "srt"}}}),
		captionJSON(map[string][]captionPayload{"zh": {{Ext: "srt", Data: sampleSRT}, {Ext: "srt", Data: "invalid selected body"}}}),
		captionJSON(map[string][]captionPayload{"zh": {{Ext: "vtt", Data: "not supported"}}}),
		captionJSON(map[string][]captionPayload{"../../path": {{Ext: "srt", Data: sampleSRT}}}),
	} {
		if _, err := parseSubtitles(data, "", testBVID); !errors.Is(err, subtitles.ErrFormat) {
			t.Fatalf("accepted malformed caption payload: %s %v", data, err)
		}
	}
	for _, raw := range []string{"", "1\n00:00:99,000 --> 00:01:02,000\ninvalid", "1\n00:00:05,000 --> 00:00:04,000\nreversed", "1\n00:00:01,000 --> 00:00:02,000\n", sampleSRT + "\nmalformed tail", strings.Repeat("x", (2<<20)+1)} {
		if _, err := parseSRT(raw); !errors.Is(err, subtitles.ErrFormat) {
			t.Fatal("malformed SRT accepted")
		}
	}
}

func TestSubtitleProcessIsSimulatedAndUsesOnlyYTDLP(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("POSIX process fixture")
	}
	root := t.TempDir()
	path := filepath.Join(root, "subtitle-fixture")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo fixture; exit 0; fi\n" +
		"printf '%s\\n' \"$@\" > '" + filepath.Join(root, "arguments") + "'\n" +
		"printf '%s\\n' '" + string(captionJSON(map[string][]captionPayload{"zh": {{Ext: "srt", Data: sampleSRT}}})) + "'\n"
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	tk := New(config.Config{YTDLPPath: path, FFmpegPath: filepath.Join(root, "missing-ffmpeg")})
	store, err := credentials.Open(filepath.Join(root, "credentials"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PrepareBilibiliBrowserLogin()([]*http.Cookie{{Name: "SESSDATA", Value: "fixture-session", Domain: ".bilibili.com", Path: "/", Secure: true}}, "Fixture Agent"); err != nil {
		t.Fatal(err)
	}
	tk.SetCredentials(store)
	doc, err := tk.ReadSubtitles(context.Background(), testBVID)
	if err != nil || doc.Status != "available" || tk.Ready() {
		t.Fatalf("subtitle reader incorrectly requires FFmpeg: %+v %v", doc, err)
	}
	args, err := os.ReadFile(filepath.Join(root, "arguments"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"--simulate", "--skip-download", "--ignore-config", "--ignore-no-formats-error", "--extractor-retries\n0", "--sub-format\nsrt", "--user-agent\nFixture Agent", "all,-danmaku", "https://www.bilibili.com/video/" + testBVID + "/"} {
		if !strings.Contains(string(args), expected) {
			t.Fatalf("missing safe option %s", expected)
		}
	}
	if strings.Contains(string(args), "--paths") || strings.Contains(string(args), "--cookies-from-browser") {
		t.Fatal("subtitle reader writes files or reads browser credentials")
	}
	arguments := strings.Split(strings.TrimSpace(string(args)), "\n")
	cookiePath := ""
	for i, arg := range arguments {
		if arg == "--cookies" && i+1 < len(arguments) {
			cookiePath = arguments[i+1]
		}
	}
	if cookiePath == "" {
		t.Fatal("stored browser login was not passed as a private snapshot")
	}
	if _, err := os.Stat(cookiePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("request cookie snapshot was not removed", err)
	}
	if strings.Contains(string(args), "fixture-session") {
		t.Fatal("cookie value exposed in process arguments")
	}
	if _, err := tk.ReadSubtitles(context.Background(), "https://localhost/private"); !errors.Is(err, subtitles.ErrInvalid) {
		t.Fatal("arbitrary URL accepted")
	}
}

func TestBilibiliSubtitleProcessClassifiesFailuresWithoutExposingLogs(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("POSIX process fixture")
	}
	for _, test := range []struct {
		name string
		log  string
		want error
	}{
		{"rate limit", "ERROR: Unable to download JSON metadata: HTTP Error 429: Too Many Requests https://fixture.invalid/private-token", subtitles.ErrRestricted},
		{"precondition", "ERROR: HTTP Error 412: Precondition Failed Cookie=fixture-secret", subtitles.ErrRestricted},
		{"forbidden", "ERROR: HTTP Error 403: Forbidden https://fixture.invalid/private-token", subtitles.ErrRestricted},
		{"api restriction", "ERROR: [BiliBili] Unable to download video info: 352: restricted fixture-secret, please wait and try later", subtitles.ErrRestricted},
		{"api blocked", "ERROR: [BiliBili] Unable to download video info: 401: blocked fixture-secret, please wait and try later", subtitles.ErrRestricted},
		{"api blocked before login", "WARNING: Login required\nERROR: [BiliBili] Unable to download video info: 401: blocked fixture-secret, please wait and try later", subtitles.ErrRestricted},
		{"unrelated api code", "ERROR: [BiliBili] Unable to download video info: 4010: unknown fixture-secret", subtitles.ErrUnavailable},
		{"unrelated diagnostic number", "ERROR: [BiliBili] Unable to read subtitle 401 fixture-secret", subtitles.ErrUnavailable},
		{"login", "ERROR: [BiliBili] Login required. Cookie=fixture-secret", subtitles.ErrLogin},
		{"subtitle login", "WARNING: [BiliBili] Subtitles are only available when logged in. Cookie=fixture-secret", subtitles.ErrLogin},
		{"unauthorized", "ERROR: HTTP Error 401: Unauthorized Cookie=fixture-secret", subtitles.ErrLogin},
		{"forbidden login", "ERROR: HTTP Error 403: Login required Cookie=fixture-secret", subtitles.ErrLogin},
		{"rate limit before login", "WARNING: Login required\nERROR: HTTP Error 429: Too Many Requests Cookie=fixture-secret", subtitles.ErrRestricted},
		{"generic", "ERROR: Unknown subtitle failure fixture-secret", subtitles.ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			exe := filepath.Join(root, "subtitle-failure")
			script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo fixture; exit 0; fi\nprintf '%s\\n' '" + test.log + "' >&2\nexit 1\n"
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			kit := New(config.Config{YTDLPPath: exe, FFmpegPath: filepath.Join(root, "missing-ffmpeg")})
			doc, err := kit.ReadSubtitles(context.Background(), testBVID)
			if !errors.Is(err, test.want) || len(doc.Tracks) != 0 {
				t.Fatalf("wrong caption failure category: status=%q err=%v", doc.Status, err)
			}
			if strings.Contains(err.Error(), "fixture-secret") || strings.Contains(err.Error(), "fixture.invalid") || strings.Contains(err.Error(), "Cookie=") {
				t.Fatal("process failure exposed private diagnostics")
			}
		})
	}
}
