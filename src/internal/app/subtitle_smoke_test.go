package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"tangentry/internal/adapters/platforms/bilibili"
	"tangentry/internal/adapters/tools"
	"tangentry/internal/config"
	"tangentry/internal/credentials"
	"tangentry/internal/subtitles"
)

// This opt-in probe uses the real composed reader with a disposable credential
// store. Desktop credentials require an explicitly supplied data directory;
// only Bilibili's encrypted entry is copied, and the source is never opened by
// the credential store (which can migrate or rewrite files during Open).
func TestBilibiliCaptionsSmoke(t *testing.T) {
	id := os.Getenv("TANGENTRY_BILIBILI_SUBTITLES_SMOKE")
	if id == "" {
		t.Skip("opt-in real Bilibili subtitle read; no production credentials are loaded")
	}
	store, cookieConfigured, desktopSnapshot := bilibiliSmokeCredentials(t)
	client := bilibili.NewClient(&http.Client{Timeout: 12 * time.Second}, "")
	client.SetCookieProvider(func(rawURL string) string { return store.Header("bilibili", rawURL) })
	client.SetUserAgentProvider(func(string) string { return store.UserAgent("bilibili") })
	toolkit := tools.New(config.Config{YTDLPPath: os.Getenv("TANGENTRY_YTDLP_PATH"), FFmpegPath: filepath.Join(t.TempDir(), "missing-ffmpeg")})
	toolkit.SetCredentials(store)
	var nativeResult, toolResult, directToolResult subtitleSmokeResult
	var toolDocument subtitles.Document
	service := subtitles.NewService(subtitleProvider{
		bilibili: subtitleSmokeProvider{provider: client, result: &nativeResult},
		ytdlp:    subtitleSmokeProvider{provider: toolkit, result: &toolResult, document: &toolDocument},
	})
	defer service.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	started := time.Now()
	var doc subtitles.Document
	var err error
	if language := os.Getenv("TANGENTRY_BILIBILI_SUBTITLE_LANGUAGE"); language != "" {
		doc, err = service.ReadLanguage(ctx, id, language)
	} else {
		doc, err = service.Read(ctx, id)
	}
	composedResult := summarizeSubtitleSmoke(doc, err, time.Since(started))
	// Compare once with the same snapshot even when native captions succeeded.
	// Never retry a tool read already performed by the composition or a 429.
	if os.Getenv("TANGENTRY_BILIBILI_SMOKE_COMPARE_TOOL") == "1" && !toolResult.Called && !(doc.Status == "rate_limited" && doc.ErrorCode == http.StatusTooManyRequests) && err == nil {
		toolCtx, toolCancel := context.WithTimeout(context.Background(), 28*time.Second)
		toolStarted := time.Now()
		toolDoc, toolErr := toolkit.ReadSubtitles(toolCtx, id)
		toolDocument = toolDoc
		directToolResult = summarizeSubtitleSmoke(toolDoc, toolErr, time.Since(toolStarted))
		toolCancel()
	}
	report := struct {
		CookieConfigured bool                      `json:"cookieConfigured"`
		DesktopSnapshot  bool                      `json:"desktopSnapshot"`
		BrowserAgent     bool                      `json:"browserAgentConfigured"`
		Native           subtitleSmokeResult       `json:"native"`
		Tool             subtitleSmokeResult       `json:"tool"`
		DirectTool       subtitleSmokeResult       `json:"directTool"`
		Composed         subtitleSmokeResult       `json:"composed"`
		ToolComparison   []subtitleSmokeComparison `json:"toolComparison,omitempty"`
		Saved            []subtitleSmokeSaved      `json:"saved,omitempty"`
	}{
		CookieConfigured: cookieConfigured, DesktopSnapshot: desktopSnapshot, BrowserAgent: store.UserAgent("bilibili") != "",
		Native: nativeResult, Tool: toolResult, DirectTool: directToolResult, Composed: composedResult,
		ToolComparison: compareSubtitleSmokeDocuments(doc, toolDocument),
	}
	if desktopSnapshot && os.Getenv("TANGENTRY_BILIBILI_SMOKE_COMPARE_SAVED") == "1" {
		report.Saved = readBilibiliSmokeSaved(t, os.Getenv("TANGENTRY_BILIBILI_SMOKE_DESKTOP_DATA_DIR"), id, doc)
	}
	raw, marshalErr := json.Marshal(report)
	if marshalErr != nil {
		t.Fatal("could not encode sanitized subtitle probe")
	}
	t.Log(string(raw))
	if err != nil || len(doc.Tracks) == 0 {
		t.Fatal("subtitle probe did not return a readable track; see sanitized stage report")
	}
}

func bilibiliSmokeCredentials(t *testing.T) (*credentials.Store, bool, bool) {
	t.Helper()
	desktop := os.Getenv("TANGENTRY_BILIBILI_SMOKE_DESKTOP_DATA_DIR")
	file := os.Getenv("TANGENTRY_BILIBILI_SMOKE_COOKIE_FILE")
	if desktop != "" && file != "" {
		t.Fatal("choose a desktop snapshot or an explicit cookie file, not both")
	}
	if desktop != "" {
		store, err := copyBilibiliSmokeCredentials(desktop, filepath.Join(t.TempDir(), "credentials"))
		if err != nil {
			t.Fatal("could not read explicitly authorized desktop Bilibili snapshot")
		}
		return store, true, true
	}
	store, err := credentials.Open(filepath.Join(t.TempDir(), "credentials"), "", "")
	if err != nil {
		t.Fatal("could not create isolated credential store")
	}
	if file != "" {
		path := file
		file, err := os.Open(path)
		if err != nil {
			t.Fatal("could not open explicitly supplied cookie file")
		}
		raw, readErr := io.ReadAll(io.LimitReader(file, (256<<10)+1))
		closeErr := file.Close()
		if readErr != nil || closeErr != nil || len(raw) > 256<<10 || store.Save("bilibili", "netscape", string(raw)) != nil {
			t.Fatal("invalid or unreadable explicitly supplied cookie file")
		}
		return store, true, false
	}
	return store, false, false
}

func copyBilibiliSmokeCredentials(source, destination string) (*credentials.Store, error) {
	read := func(name string, limit int64) ([]byte, error) {
		file, err := os.Open(filepath.Join(source, "credentials", name))
		if err != nil {
			return nil, credentials.ErrStorage
		}
		defer file.Close()
		raw, err := io.ReadAll(io.LimitReader(file, limit+1))
		if err != nil || int64(len(raw)) > limit {
			return nil, credentials.ErrStorage
		}
		return raw, nil
	}
	raw, err := read("cookies.json", 1<<20)
	if err != nil {
		return nil, credentials.ErrStorage
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || len(entries["bilibili"]) == 0 {
		return nil, credentials.ErrStorage
	}
	var entry struct {
		Secret string `json:"secret"`
	}
	if json.Unmarshal(entries["bilibili"], &entry) != nil {
		return nil, credentials.ErrStorage
	}
	var key []byte
	if entry.Secret != "" {
		key, err = read("desktop.key", 32)
		if err != nil || len(key) != 32 {
			return nil, credentials.ErrStorage
		}
	}
	raw, err = json.Marshal(map[string]json.RawMessage{"bilibili": entries["bilibili"]})
	if err != nil || os.Mkdir(destination, 0700) != nil {
		return nil, credentials.ErrStorage
	}
	if os.WriteFile(filepath.Join(destination, "cookies.json"), raw, 0600) != nil {
		return nil, credentials.ErrStorage
	}
	var store *credentials.Store
	if len(key) == 32 {
		store, err = credentials.OpenWithKey(destination, "", "", key)
	} else {
		store, err = credentials.Open(destination, "", "")
	}
	if err != nil || store.Header("bilibili", "https://api.bilibili.com/") == "" {
		return nil, credentials.ErrStorage
	}
	return store, nil
}

// Compare the legacy API with WBI using exactly the same authorized snapshot.
// Only track declarations are reported; no URLs, labels or text leave memory.
func TestBilibiliCaptionEndpointsSmoke(t *testing.T) {
	id := os.Getenv("TANGENTRY_BILIBILI_SUBTITLES_SMOKE")
	if os.Getenv("TANGENTRY_BILIBILI_SMOKE_COMPARE_ENDPOINTS") != "1" || len(id) != 12 || !strings.HasPrefix(id, "BV") {
		t.Skip("opt-in Bilibili endpoint comparison")
	}
	store, _, _ := bilibiliSmokeCredentials(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	read := func(path string, target any) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.bilibili.com"+path, nil)
		if err != nil {
			t.Fatal("could not build endpoint comparison request")
		}
		req.Header.Set("Cookie", store.Header("bilibili", req.URL.String()))
		agent := store.UserAgent("bilibili")
		if agent == "" {
			agent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"
		}
		req.Header.Set("User-Agent", agent)
		req.Header.Set("Referer", "https://www.bilibili.com/")
		req.Header.Set("Accept", "application/json")
		response, err := client.Do(req)
		if err != nil {
			t.Fatal("endpoint comparison request failed")
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("endpoint comparison stopped at HTTP %d", response.StatusCode)
		}
		if json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(target) != nil {
			t.Fatal("could not decode endpoint comparison response")
		}
	}
	var view struct {
		Code int `json:"code"`
		Data struct {
			AID      int64 `json:"aid"`
			CID      int64 `json:"cid"`
			Duration int   `json:"duration"`
		} `json:"data"`
	}
	read("/x/web-interface/view?bvid="+url.QueryEscape(id), &view)
	if view.Code != 0 || view.Data.AID <= 0 || view.Data.CID <= 0 {
		t.Fatal("endpoint comparison could not confirm video identity")
	}
	for _, path := range []string{
		"/x/player/wbi/v2?aid=" + strconv.FormatInt(view.Data.AID, 10) + "&cid=" + strconv.FormatInt(view.Data.CID, 10),
		"/x/player/v2?bvid=" + url.QueryEscape(id) + "&cid=" + strconv.FormatInt(view.Data.CID, 10),
	} {
		var response struct {
			Code int `json:"code"`
			Data struct {
				NeedLogin bool `json:"need_login_subtitle"`
				Subtitle  struct {
					Tracks []struct {
						Language string `json:"lan"`
						URL      string `json:"subtitle_url"`
						Type     int    `json:"type"`
						IsAI     bool   `json:"is_ai_subtitle"`
						AIType   int    `json:"ai_type"`
						AIStatus int    `json:"ai_status"`
					} `json:"subtitles"`
				} `json:"subtitle"`
			} `json:"data"`
		}
		read(path, &response)
		if response.Code != 0 {
			t.Fatalf("endpoint comparison stopped at API code %d", response.Code)
		}
		report := struct {
			Endpoint  string               `json:"endpoint"`
			Duration  int                  `json:"videoDuration"`
			NeedLogin bool                 `json:"needLogin"`
			Tracks    []subtitles.Language `json:"tracks"`
		}{Endpoint: strings.SplitN(path, "?", 2)[0], Duration: view.Data.Duration, NeedLogin: response.Data.NeedLogin}
		for _, track := range response.Data.Subtitle.Tracks {
			if !validSmokeLanguage(track.Language) {
				t.Fatal("endpoint comparison returned invalid language metadata")
			}
			report.Tracks = append(report.Tracks, subtitles.Language{Language: track.Language, Automatic: track.IsAI || track.Type == 1 || track.AIType > 0 || track.AIStatus > 0 || strings.HasPrefix(track.Language, "ai-"), HasURL: track.URL != ""})
		}
		raw, _ := json.Marshal(report)
		t.Log(string(raw))
	}
}

type subtitleSmokeProvider struct {
	provider subtitles.Provider
	result   *subtitleSmokeResult
	document *subtitles.Document
}

func (p subtitleSmokeProvider) ReadSubtitles(ctx context.Context, id string) (subtitles.Document, error) {
	started := time.Now()
	doc, err := p.provider.ReadSubtitles(ctx, id)
	if p.document != nil {
		*p.document = doc
	}
	*p.result = summarizeSubtitleSmoke(doc, err, time.Since(started))
	return doc, err
}

func (p subtitleSmokeProvider) ReadSubtitlesLanguage(ctx context.Context, id, language string) (subtitles.Document, error) {
	started := time.Now()
	doc, err := p.provider.(subtitles.LanguageProvider).ReadSubtitlesLanguage(ctx, id, language)
	*p.result = summarizeSubtitleSmoke(doc, err, time.Since(started))
	return doc, err
}

type subtitleSmokeResult struct {
	Called    bool                 `json:"called"`
	ElapsedMS int64                `json:"elapsedMs,omitempty"`
	Status    string               `json:"status,omitempty"`
	Error     string               `json:"error,omitempty"`
	ErrorCode int                  `json:"errorCode,omitempty"`
	Languages int                  `json:"languages,omitempty"`
	Parts     int                  `json:"parts,omitempty"`
	Tracks    []subtitleSmokeTrack `json:"tracks,omitempty"`
}

type subtitleSmokeTrack struct {
	Language   string  `json:"language"`
	Automatic  bool    `json:"automatic"`
	Source     string  `json:"source,omitempty"`
	Cues       int     `json:"cues"`
	BodyHash   string  `json:"bodyHash"`
	TextHash   string  `json:"textHash"`
	FirstStart float64 `json:"firstStart,omitempty"`
	LastEnd    float64 `json:"lastEnd,omitempty"`
}

type subtitleSmokeComparison struct {
	Language        string `json:"language"`
	CueCountsEqual  bool   `json:"cueCountsEqual"`
	TextDifferences int    `json:"textDifferences"`
	MaxTimeDeltaUS  int64  `json:"maxTimeDeltaUs"`
}

func compareSubtitleSmokeDocuments(left, right subtitles.Document) []subtitleSmokeComparison {
	var comparisons []subtitleSmokeComparison
	for _, first := range left.Tracks {
		if !validSmokeLanguage(first.Language) {
			continue
		}
		for _, second := range right.Tracks {
			if first.Language != second.Language || first.Automatic != second.Automatic {
				continue
			}
			comparison := compareSubtitleSmokeCues(first.Cues, second.Cues)
			comparison.Language = first.Language
			comparisons = append(comparisons, comparison)
			break
		}
	}
	return comparisons
}

func compareSubtitleSmokeCues(first, second []subtitles.Cue) subtitleSmokeComparison {
	comparison := subtitleSmokeComparison{CueCountsEqual: len(first) == len(second)}
	comparison.TextDifferences = max(len(first), len(second)) - min(len(first), len(second))
	for i := 0; i < min(len(first), len(second)); i++ {
		if first[i].Text != second[i].Text {
			comparison.TextDifferences++
		}
		// Report microseconds so SRT millisecond conversion cannot be mistaken
		// for entirely different caption text. Never print cue values or text.
		delta := max(math.Abs(first[i].Start-second[i].Start), math.Abs(first[i].End-second[i].End))
		comparison.MaxTimeDeltaUS = max(comparison.MaxTimeDeltaUS, int64(math.Round(delta*1e6)))
	}
	return comparison
}

type subtitleSmokeSaved struct {
	Summary          subtitleSmokeResult      `json:"summary"`
	Revision         int64                    `json:"revision"`
	Selected         bool                     `json:"selected"`
	ComparedLanguage string                   `json:"comparedLanguage,omitempty"`
	Comparison       *subtitleSmokeComparison `json:"comparison,omitempty"`
}

// A read-only connection reads only this video's subtitle rows. Do not use the
// application's sqlite.Open here: it runs migrations and changes pragmas.
func readBilibiliSmokeSaved(t *testing.T, desktop, id string, current subtitles.Document) []subtitleSmokeSaved {
	t.Helper()
	databaseURL := url.URL{Scheme: "file", Path: filepath.Join(desktop, "tangentry.db"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", databaseURL.String())
	if err != nil {
		t.Fatal("could not open authorized subtitle database read-only")
	}
	defer db.Close()
	rows, err := db.Query(`SELECT payload,revision,selected FROM saved_subtitles WHERE content_id=? AND payload<>'' ORDER BY language LIMIT 32`, "bilibili:"+id)
	if err != nil {
		t.Fatal("could not read authorized saved subtitle rows")
	}
	defer rows.Close()
	var saved []subtitleSmokeSaved
	for rows.Next() {
		var raw string
		var track subtitles.Track
		var entry subtitleSmokeSaved
		if rows.Scan(&raw, &entry.Revision, &entry.Selected) != nil || len(raw) > 2<<20 || json.Unmarshal([]byte(raw), &track) != nil {
			t.Fatal("could not decode authorized saved subtitle row")
		}
		entry.Summary = summarizeSubtitleSmoke(subtitles.Document{Tracks: []subtitles.Track{track}}, nil, 0)
		for _, fresh := range current.Tracks {
			if validSmokeLanguage(fresh.Language) && (fresh.Language == track.Language || track.Language == "zh-Hans" && fresh.Language == "ai-zh") {
				comparison := compareSubtitleSmokeCues(track.Cues, fresh.Cues)
				entry.ComparedLanguage, entry.Comparison = fresh.Language, &comparison
				break
			}
		}
		saved = append(saved, entry)
	}
	if rows.Err() != nil {
		t.Fatal("could not finish authorized saved subtitle read")
	}
	return saved
}

func summarizeSubtitleSmoke(doc subtitles.Document, err error, elapsed time.Duration) subtitleSmokeResult {
	result := subtitleSmokeResult{Called: true, ElapsedMS: elapsed.Milliseconds(), ErrorCode: doc.ErrorCode, Languages: len(doc.Languages), Parts: len(doc.Parts)}
	for _, status := range []string{"available", "none", "login_required", "api_empty", "error", "cc", "ai", "ai_mismatch", "rate_limited"} {
		if doc.Status == status {
			result.Status = status
		}
	}
	if err != nil {
		result.Error = "other"
		for _, category := range []error{context.Canceled, context.DeadlineExceeded, subtitles.ErrInvalid, subtitles.ErrTools, subtitles.ErrBusy, subtitles.ErrUnavailable, subtitles.ErrFormat, subtitles.ErrLogin, subtitles.ErrRestricted} {
			if errors.Is(err, category) {
				result.Error = category.Error()
				break
			}
		}
	}
	for _, track := range doc.Tracks {
		// The probe reports only whitelisted metadata and a body fingerprint,
		// never text, labels, raw errors, source URLs or extractor payloads.
		language := "other"
		if validSmokeLanguage(track.Language) {
			language = track.Language
		}
		source := "other"
		for _, allowed := range []string{"cc", "ai", "yt-dlp", "youtube"} {
			if track.Source == allowed {
				source = allowed
			}
		}
		body, _ := json.Marshal(track.Cues)
		hash := sha256.Sum256(body)
		texts := make([]string, len(track.Cues))
		for i, cue := range track.Cues {
			texts[i] = cue.Text
		}
		text, _ := json.Marshal(texts)
		textHash := sha256.Sum256(text)
		summary := subtitleSmokeTrack{Language: language, Automatic: track.Automatic, Source: source, Cues: len(track.Cues), BodyHash: hex.EncodeToString(hash[:]), TextHash: hex.EncodeToString(textHash[:])}
		if len(track.Cues) > 0 {
			summary.FirstStart, summary.LastEnd = track.Cues[0].Start, track.Cues[len(track.Cues)-1].End
		}
		result.Tracks = append(result.Tracks, summary)
	}
	return result
}

func validSmokeLanguage(language string) bool {
	if language == "" || len(language) > 64 {
		return false
	}
	for _, char := range language {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') && char != '-' && char != '_' && char != '.' {
			return false
		}
	}
	return true
}

func TestBilibiliSmokeDesktopSnapshotIsPrivateAndReadOnly(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "encrypted"}[encrypted], func(t *testing.T) {
			source := t.TempDir()
			directory := filepath.Join(source, "credentials")
			key := bytes.Repeat([]byte{0x42}, 32)
			var original *credentials.Store
			var err error
			if encrypted {
				original, err = credentials.OpenWithKey(directory, "", "", key)
			} else {
				original, err = credentials.Open(directory, "", "")
			}
			if err != nil {
				t.Fatal("could not create fixture credentials")
			}
			const agent = "Mozilla/5.0 (fixture)"
			if original.PrepareBilibiliBrowserLogin()([]*http.Cookie{{Name: "SESSDATA", Value: "fixture-session", Domain: ".bilibili.com", Path: "/", Secure: true}}, agent) != nil || original.Save("youtube", "header", "SAPISID=unrelated-fixture") != nil {
				t.Fatal("could not save fixture credentials")
			}
			if encrypted && os.WriteFile(filepath.Join(directory, "desktop.key"), key, 0600) != nil {
				t.Fatal("could not create fixture key")
			}
			path := filepath.Join(directory, "cookies.json")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal("could not read fixture source")
			}
			beforeInfo, err := os.Stat(path)
			if err != nil {
				t.Fatal("could not inspect fixture source")
			}
			destination := filepath.Join(t.TempDir(), "isolated")
			copy, err := copyBilibiliSmokeCredentials(source, destination)
			if err != nil || copy.UserAgent("bilibili") != agent || copy.Header("bilibili", "https://api.bilibili.com/") != "SESSDATA=fixture-session" || copy.Header("youtube", "https://www.youtube.com/") != "" {
				t.Fatal("snapshot lost Bilibili identity or copied unrelated credentials")
			}
			after, readErr := os.ReadFile(path)
			afterInfo, statErr := os.Stat(path)
			if readErr != nil || statErr != nil || !bytes.Equal(before, after) || beforeInfo.Mode() != afterInfo.Mode() || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
				t.Fatal("snapshot changed source bytes, mode or modification time")
			}
			if err := copy.Save("bilibili", "header", "SESSDATA=temporary-change"); err != nil {
				t.Fatal("isolated fixture save failed")
			}
			after, err = os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("isolated credential mutation wrote back to source")
			}
			info, err := os.Stat(filepath.Join(destination, "cookies.json"))
			dirInfo, dirErr := os.Stat(destination)
			if err != nil || dirErr != nil || info.Mode().Perm() != 0600 || dirInfo.Mode().Perm() != 0700 {
				t.Fatal("snapshot permissions are not private")
			}
			data, err := os.ReadFile(filepath.Join(destination, "cookies.json"))
			var entries map[string]json.RawMessage
			if err != nil || json.Unmarshal(data, &entries) != nil || len(entries) != 1 || len(entries["bilibili"]) == 0 {
				t.Fatal("snapshot persisted unrelated platform data")
			}
			if encrypted && (bytes.Contains(data, []byte("temporary-change")) || bytes.Contains(data, []byte(agent))) {
				t.Fatal("encrypted desktop snapshot persisted private fields as plaintext")
			}
			if _, err := os.Stat(filepath.Join(destination, "desktop.key")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("snapshot copied the desktop key to disk")
			}
		})
	}
}

func TestSubtitleSmokeSummaryDoesNotExposePrivatePayloads(t *testing.T) {
	const secret = "fixture-private-cookie"
	doc := subtitles.Document{
		Status: secret, ErrorMessage: secret,
		Tracks: []subtitles.Track{{Language: "https://fixture.invalid/" + secret, Label: secret, Source: secret, Cues: []subtitles.Cue{{Start: 0, End: 1, Text: secret}}}},
	}
	raw, err := json.Marshal(summarizeSubtitleSmoke(doc, errors.New(secret), time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var report subtitleSmokeResult
	if json.Unmarshal(raw, &report) != nil || report.Status != "" || report.Error != "other" || len(report.Tracks) != 1 || report.Tracks[0].Language != "other" || report.Tracks[0].Source != "other" || len(report.Tracks[0].BodyHash) != 64 || len(report.Tracks[0].TextHash) != 64 {
		t.Fatal("unexpected sanitized probe fields")
	}
	for _, forbidden := range []string{secret, "fixture.invalid", "https://"} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatal("private subtitle payload leaked through probe")
		}
	}
}

func TestSubtitleSmokeComparisonSeparatesTextAndTiming(t *testing.T) {
	first := []subtitles.Cue{{Start: 0.0014, End: 1.0014, Text: "fixture"}}
	second := []subtitles.Cue{{Start: 0.001, End: 1.001, Text: "fixture"}}
	comparison := compareSubtitleSmokeCues(first, second)
	if !comparison.CueCountsEqual || comparison.TextDifferences != 0 || comparison.MaxTimeDeltaUS != 400 {
		t.Fatal("sub-millisecond rounding reported as changed text")
	}
	left := summarizeSubtitleSmoke(subtitles.Document{Tracks: []subtitles.Track{{Cues: first}}}, nil, 0)
	right := summarizeSubtitleSmoke(subtitles.Document{Tracks: []subtitles.Track{{Cues: second}}}, nil, 0)
	if left.Tracks[0].BodyHash == right.Tracks[0].BodyHash || left.Tracks[0].TextHash != right.Tracks[0].TextHash {
		t.Fatal("summary cannot distinguish timing from text differences")
	}
	second[0].Text = "changed fixture"
	second = append(second, subtitles.Cue{Start: 2, End: 3, Text: "extra fixture"})
	comparison = compareSubtitleSmokeCues(first, second)
	if comparison.CueCountsEqual || comparison.TextDifferences != 2 {
		t.Fatal("comparison missed changed or additional cues")
	}
}

func TestBilibiliSmokeSavedReadIsScopedAndReadOnly(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "tangentry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal("could not create fixture database")
	}
	if _, err := db.Exec(`CREATE TABLE saved_subtitles(content_id TEXT,language TEXT,payload TEXT,revision INTEGER,selected INTEGER)`); err != nil {
		t.Fatal("could not create fixture subtitle schema")
	}
	track := subtitles.Track{Language: "zh-Hans", Source: "cc", Cues: []subtitles.Cue{{Start: 0, End: 1, Text: "fixture"}}}
	encoded, _ := json.Marshal(track)
	for _, id := range []string{"bilibili:BV17x411w7KC", "youtube:unrelated"} {
		if _, err := db.Exec(`INSERT INTO saved_subtitles VALUES(?,?,?,?,?)`, id, track.Language, string(encoded), 1, 0); err != nil {
			t.Fatal("could not save fixture subtitle row")
		}
	}
	if db.Close() != nil {
		t.Fatal("could not close fixture database")
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("could not read fixture database fingerprint")
	}
	fresh := track
	fresh.Language, fresh.Source, fresh.Automatic = "ai-zh", "ai", true
	entries := readBilibiliSmokeSaved(t, directory, "BV17x411w7KC", subtitles.Document{Tracks: []subtitles.Track{fresh}})
	if len(entries) != 1 || entries[0].Revision != 1 || entries[0].Selected || entries[0].ComparedLanguage != "ai-zh" || entries[0].Comparison == nil || !entries[0].Comparison.CueCountsEqual || entries[0].Comparison.TextDifferences != 0 || entries[0].Comparison.MaxTimeDeltaUS != 0 {
		t.Fatal("saved comparison read unrelated rows or lost comparison fields")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("saved comparison modified its source database")
	}
}
