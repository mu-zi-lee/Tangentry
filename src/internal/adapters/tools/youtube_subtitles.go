package tools

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"tangentry/internal/adapters/platforms/youtube"
	"tangentry/internal/discovery"
	"tangentry/internal/subtitles"
)

type youtubeCaption struct {
	Ext            string `json:"ext"`
	URL            string `json:"url"`
	Name           string `json:"name"`
	Translated     bool   `json:"translated,omitempty"`
	SourceLanguage string `json:"sourceLanguage,omitempty"`
	Impersonate    bool   `json:"impersonate,omitempty"`
}
type youtubeCaptionMetadata struct {
	ID        string                      `json:"id"`
	Subtitles map[string][]youtubeCaption `json:"subtitles"`
	Automatic map[string][]youtubeCaption `json:"automatic_captions"`
}

type youtubeCaptionChoice struct {
	language    subtitles.Language
	downloadKey string
}

// Metadata and attempted download keys live only for this read, never across
// videos, credentials or requests. Signed caption URLs must not be cached.
type youtubeCaptionRead struct {
	metadata         []byte
	metadataWarning  error
	attempted        map[string]bool
	fallbackAttempts int
}

type youtubeCaptionStage int

const (
	youtubeManualCaptions youtubeCaptionStage = iota
	youtubeOriginalCaptions
	youtubeAnyCaptions
)

var youtubeLanguagePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// YouTube captions are remote resources. yt-dlp fetches exactly one selected
// existing track into a private disposable directory; media is never downloaded.
func (t *Toolkit) ReadYouTubeSubtitles(ctx context.Context, id, language string) (subtitles.Document, error) {
	parsed, canonical, err := discovery.ParseYouTube("https://www.youtube.com/watch?v=" + id)
	if err != nil || parsed != id || language != "" && !youtubeLanguagePattern.MatchString(language) {
		return subtitles.Document{}, subtitles.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 28*time.Second)
	defer cancel()
	cookie := ""
	if t.credentials != nil {
		cookie = t.credentials.Header("youtube", "https://www.youtube.com/youtubei/v1/player")
	}
	var priorErrors []error
	read := &youtubeCaptionRead{attempted: map[string]bool{}}
	confirmedNoCaptions := false
	var playerTracks, deferredTranslations []youtube.CaptionTrack
	playerRemaining := 6 * time.Second
	playerAttempts := 0
	readPlayer := func(stageCtx context.Context, tracks []youtube.CaptionTrack) (subtitles.Document, bool, error) {
		for _, track := range tracks {
			if playerAttempts >= 3 || stageCtx.Err() != nil {
				break
			}
			playerAttempts++
			captionCookie := cookie
			if t.credentials != nil {
				captionCookie = t.credentials.Header("youtube", track.URL)
			}
			doc, err := t.readInnerTubeCaption(stageCtx, id, track, captionCookie, playerTracks)
			if err == nil {
				return doc, true, nil
			}
			priorErrors = append(priorErrors, err)
			if errors.Is(err, subtitles.ErrRestricted) || errors.Is(err, subtitles.ErrLogin) {
				return subtitles.Document{}, false, err
			}
		}
		return subtitles.Document{}, false, nil
	}
	if t.ytdlpReady() {
		stageCtx, stageCancel := context.WithTimeout(ctx, 12*time.Second)
		doc, found, err := t.readYTDLPWithCredentials(stageCtx, id, canonical, language, youtubeManualCaptions, read)
		stageCancel()
		if err == nil && found {
			return youtubeCaptionDocumentLanguage(doc, language), nil
		}
		if err != nil {
			if errors.Is(err, subtitles.ErrRestricted) || errors.Is(err, subtitles.ErrLogin) {
				return subtitles.Document{}, err
			}
			priorErrors = append(priorErrors, err)
		}
		if ctx.Err() != nil {
			return subtitles.Document{}, ctx.Err()
		}
	}
	if t.youtubePlayer != nil {
		started := time.Now()
		stageCtx, stageCancel := context.WithTimeout(ctx, playerRemaining)
		player := t.youtubePlayer(stageCtx, id, cookie)
		var doc subtitles.Document
		var found bool
		var err error
		if player.Error != "" {
			priorErrors = append(priorErrors, playerError(player.Error))
		} else {
			playerTracks = player.Tracks
			confirmedNoCaptions = len(player.Tracks) == 0
			var originals []youtube.CaptionTrack
			for _, track := range choosePlayerCaptions(player.Tracks, language) {
				if language == "" && track.Translated {
					deferredTranslations = append(deferredTranslations, track)
				} else {
					originals = append(originals, track)
				}
			}
			doc, found, err = readPlayer(stageCtx, originals)
		}
		stageCancel()
		playerRemaining -= time.Since(started)
		if found {
			return youtubeCaptionDocumentLanguage(doc, language), nil
		}
		if err != nil {
			return subtitles.Document{}, err
		}
		if ctx.Err() != nil {
			return subtitles.Document{}, ctx.Err()
		}
	}
	stages := []youtubeCaptionStage{youtubeAnyCaptions}
	if len(deferredTranslations) > 0 {
		// Finish original captions across both readers before requesting a
		// translation. The deferred Player read shares its initial 6s budget.
		stages = []youtubeCaptionStage{youtubeOriginalCaptions, youtubeAnyCaptions}
	}
	for _, stage := range stages {
		if t.ytdlpReady() {
			doc, found, err := t.readYTDLPWithCredentials(ctx, id, canonical, language, stage, read)
			if err == nil && found {
				return youtubeCaptionDocumentLanguage(doc, language), nil
			}
			if err != nil {
				if errors.Is(err, subtitles.ErrRestricted) || errors.Is(err, subtitles.ErrLogin) {
					return subtitles.Document{}, err
				}
				priorErrors = append(priorErrors, err)
			} else if stage == youtubeAnyCaptions {
				confirmedNoCaptions = true
			}
		}
		if ctx.Err() != nil {
			return subtitles.Document{}, ctx.Err()
		}
		if stage == youtubeOriginalCaptions && playerRemaining > 0 && playerAttempts < 3 {
			stageCtx, stageCancel := context.WithTimeout(ctx, playerRemaining)
			doc, found, err := readPlayer(stageCtx, deferredTranslations)
			stageCancel()
			if found {
				return youtubeCaptionDocumentLanguage(doc, language), nil
			}
			if err != nil {
				return subtitles.Document{}, err
			}
		}
	}
	if ctx.Err() != nil {
		return subtitles.Document{}, ctx.Err()
	}
	if classified := strongestYouTubeCaptionError(priorErrors); classified != nil {
		return subtitles.Document{}, classified
	}
	if language != "" {
		return subtitles.Document{VideoID: id, Part: 1, Status: "none", Tracks: []subtitles.Track{}, Languages: []subtitles.Language{}}, nil
	}
	if !t.ytdlpReady() && t.youtubePlayer == nil {
		return subtitles.Document{}, subtitles.ErrTools
	}
	if confirmedNoCaptions {
		return subtitles.Document{VideoID: id, Part: 1, Status: "none", Tracks: []subtitles.Track{}, Languages: []subtitles.Language{}}, nil
	}
	return subtitles.Document{}, subtitles.ErrUnavailable
}

func (t *Toolkit) ReadSubtitlesLanguage(ctx context.Context, id, language string) (subtitles.Document, error) {
	return t.ReadYouTubeSubtitles(ctx, id, language)
}

func (t *Toolkit) readYTDLPWithCredentials(ctx context.Context, id, canonical, language string, stage youtubeCaptionStage, read *youtubeCaptionRead) (subtitles.Document, bool, error) {
	if stage != youtubeManualCaptions && read.fallbackAttempts >= 3 {
		return subtitles.Document{}, false, subtitles.ErrUnavailable
	}
	cookieArgs, clean, err := t.cookieArguments(canonical)
	if err != nil {
		return subtitles.Document{}, false, subtitles.ErrUnavailable
	}
	defer clean()
	var lastErr error
	for attempt := 0; attempt < 3 && (stage == youtubeManualCaptions || read.fallbackAttempts < 3); attempt++ {
		previousAttempts := len(read.attempted)
		doc, found, err := t.readYTDLPYouTubeCaptions(ctx, id, canonical, language, stage, cookieArgs, read)
		if stage != youtubeManualCaptions && len(read.attempted) > previousAttempts {
			read.fallbackAttempts++
		}
		if found || err == nil {
			if !found && lastErr != nil {
				return doc, false, lastErr
			}
			return doc, found, err
		}
		if ctx.Err() != nil || errors.Is(err, subtitles.ErrRestricted) || errors.Is(err, subtitles.ErrLogin) || len(read.metadata) == 0 {
			return doc, false, err
		}
		lastErr = err
	}
	return subtitles.Document{}, false, lastErr
}

func (t *Toolkit) readYTDLPYouTubeCaptions(ctx context.Context, id, canonical, language string, stage youtubeCaptionStage, cookieArgs []string, read *youtubeCaptionRead) (subtitles.Document, bool, error) {
	if ctx.Err() != nil {
		return subtitles.Document{}, false, ctx.Err()
	}
	base := []string{"--ignore-config", "--no-playlist", "--no-cache-dir", "--skip-download", "--dump-single-json", "--socket-timeout", "10", "--retries", "0", "--extractor-retries", "0"}
	if t.youtubeUserAgent != nil {
		if agent := t.youtubeUserAgent(); agent != "" {
			base = append(base, "--user-agent", agent)
		}
	}
	run := func(extra []string, extract bool) ([]byte, error) {
		args := append(append(append([]string{}, base...), cookieArgs...), extra...)
		if extract {
			args = append(args, "--", canonical)
		}
		cmd, err := t.ytdlpCommand(ctx, args...)
		if err != nil {
			return nil, subtitles.ErrTools
		}
		stdout, stderr := &metadataBuffer{limit: 16 << 20}, &boundedBuffer{}
		cmd.Stdout, cmd.Stderr = stdout, stderr
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, youtubeCaptionFailure(stderr.String())
		}
		if stdout.exceeded {
			return nil, subtitles.ErrFormat
		}
		warnings := stderr.String()
		if len(warnings) >= 16384 {
			return nil, subtitles.ErrUnavailable
		}
		var warningErrors []error
		for _, line := range strings.Split(warnings, "\n") {
			lower := strings.ToLower(line)
			if !strings.Contains(line, "WARNING:") {
				continue
			}
			failure := youtubeCaptionFailure(line)
			if strings.Contains(lower, "subtitle") || strings.Contains(lower, "caption") || errors.Is(failure, subtitles.ErrLogin) || errors.Is(failure, subtitles.ErrRestricted) {
				// A client can lack subtitles while another client returns a usable
				// track. Keep the warning for an empty result, not as a veto on it.
				warningErrors = append(warningErrors, failure)
			}
		}
		return stdout.Bytes(), strongestYouTubeCaptionError(warningErrors)
	}
	raw := read.metadata
	if len(raw) == 0 {
		var err error
		raw, err = run([]string{"--simulate"}, true)
		if err != nil && len(raw) == 0 {
			return subtitles.Document{}, false, err
		}
		read.metadataWarning = err
	}
	choices, err := youtubeCaptionCandidates(raw, id)
	if err != nil {
		return subtitles.Document{}, false, err
	}
	read.metadata = raw
	chosenIndex := -1
	for i := range choices {
		candidate := choices[i].language
		if !youtubeRequestedLanguageMatches(candidate.Language, language) || stage == youtubeManualCaptions && (candidate.Automatic || language == "" && candidate.Translated) || stage == youtubeOriginalCaptions && candidate.Translated || read.attempted[choices[i].attemptKey()] {
			continue
		}
		if chosenIndex == -1 || preferYouTubeCaption(candidate, choices[chosenIndex].language) {
			chosenIndex = i
		}
	}
	if chosenIndex == -1 {
		doc := subtitles.Document{VideoID: id, Part: 1, Status: "none", Tracks: []subtitles.Track{}, Languages: captionChoiceLanguages(choices)}
		if stage == youtubeOriginalCaptions {
			// This is an intermediate stage, not proof that all captions are
			// absent. Preserve metadata warnings for the final unrestricted stage.
			return doc, false, nil
		}
		if stage == youtubeManualCaptions {
			for _, candidate := range choices {
				if candidate.language.Automatic && youtubeRequestedLanguageMatches(candidate.language.Language, language) && !read.attempted[candidate.attemptKey()] {
					return doc, false, nil
				}
			}
		}
		return doc, false, read.metadataWarning
	}
	choice := choices[chosenIndex]
	chosen := choice.language
	downloadLanguage := choice.downloadKey
	read.attempted[choice.attemptKey()] = true
	directory, err := os.MkdirTemp("", "tangentry-youtube-captions-*")
	if err != nil {
		return subtitles.Document{}, false, subtitles.ErrUnavailable
	}
	defer os.RemoveAll(directory)
	downloadInfo, err := youtubeCaptionDownloadInfo(raw, id, choice)
	if err != nil {
		return subtitles.Document{}, false, err
	}
	infoPath := filepath.Join(directory, "caption.info.json")
	if err := os.WriteFile(infoPath, downloadInfo, 0600); err != nil {
		return subtitles.Document{}, false, subtitles.ErrUnavailable
	}
	// dump-single-json implies simulation by default. Explicitly allow the subtitle
	// file write while skip-download continues to forbid media downloads.
	writeFlag := "--write-subs"
	if chosen.Automatic {
		writeFlag = "--write-auto-subs"
	}
	// Reuse only the validated selected track. Loading this private, minimal
	// info file avoids extracting the video again or selecting another source
	// language from yt-dlp's mixed translated variants.
	// yt-dlp suppresses the subtitle DownloadError when loading an info file
	// without webpage_url. Convert it to a warning so access/rate failures are
	// classifiable, then independently require a validated, nonempty body below.
	raw, err = run([]string{"--no-simulate", "--ignore-no-formats-error", "--ignore-errors", writeFlag, "--sub-langs", "^" + regexp.QuoteMeta(downloadLanguage) + "$", "--sub-format", "json3/srt/vtt", "--paths", directory, "--output", "caption.%(ext)s", "--load-info-json", infoPath}, false)
	if err != nil && len(raw) == 0 {
		return subtitles.Document{}, false, err
	}
	downloadWarning := err
	var received struct {
		ID        string `json:"id"`
		Requested map[string]struct {
			Ext        string `json:"ext"`
			URL        string `json:"url"`
			Translated bool   `json:"translated,omitempty"`
		} `json:"requested_subtitles"`
	}
	if json.Unmarshal(raw, &received) != nil || received.ID != id || len(received.Requested) != 1 || !supportedYouTubeCaptionFormat(received.Requested[downloadLanguage].Ext) {
		return subtitles.Document{}, false, subtitles.ErrFormat
	}
	request := received.Requested[downloadLanguage]
	validURL := youtubeCaptionURLMatches(request.URL, strings.TrimSuffix(downloadLanguage, "-orig"), id)
	if chosen.Translated {
		validURL = youtubeCaptionURLMatchesTranslated(request.URL, chosen.SourceLanguage, chosen.Language, id)
	}
	if !validURL {
		return subtitles.Document{}, false, subtitles.ErrFormat
	}
	extension := request.Ext
	path := filepath.Join(directory, "caption."+downloadLanguage+"."+extension)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 2<<20 || info.Size() == 0 {
		if downloadWarning != nil {
			return subtitles.Document{}, false, downloadWarning
		}
		return subtitles.Document{}, false, subtitles.ErrFormat
	}
	file, err := os.Open(path)
	if err != nil {
		return subtitles.Document{}, false, subtitles.ErrUnavailable
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, (2<<20)+1))
	if err != nil || len(data) > 2<<20 {
		return subtitles.Document{}, false, subtitles.ErrFormat
	}
	var cues []subtitles.Cue
	switch extension {
	case "json3":
		cues, err = parseJSON3(data)
	case "srt":
		cues, err = parseSRT(string(data))
	case "vtt":
		cues, err = parseWebVTT(string(data))
	}
	if err != nil {
		return subtitles.Document{}, false, err
	}
	if chosen.Automatic {
		cues = mergeYouTubeAutoCues(cues)
	}
	sourceLanguage := chosen.SourceLanguage
	if chosen.Translated {
		u, _ := url.Parse(request.URL)
		query, _ := url.ParseQuery(u.RawQuery)
		sourceLanguage = query.Get("lang")
	} else if sourceLanguage == "" {
		sourceLanguage = strings.TrimSuffix(chosen.Language, "-orig")
	}
	doc := subtitles.Document{VideoID: id, Part: 1, Status: "available", Languages: captionChoiceLanguages(choices), Tracks: []subtitles.Track{{Language: chosen.Language, Label: chosen.Label, Automatic: chosen.Automatic, Source: "youtube", Translated: chosen.Translated || request.Translated, SourceLanguage: sourceLanguage, Cues: cues}}}
	return doc, true, nil
}

func youtubeCaptionDownloadInfo(raw []byte, id string, choice youtubeCaptionChoice) ([]byte, error) {
	var metadata youtubeCaptionMetadata
	if json.Unmarshal(raw, &metadata) != nil || metadata.ID != id {
		return nil, subtitles.ErrFormat
	}
	tracks := metadata.Subtitles
	if choice.language.Automatic {
		tracks = metadata.Automatic
	}
	versions := make([]youtubeCaption, 0, 3)
	for _, version := range tracks[choice.downloadKey] {
		if !supportedYouTubeCaptionFormat(version.Ext) {
			continue
		}
		matches := youtubeCaptionURLMatches(version.URL, strings.TrimSuffix(choice.language.Language, "-orig"), id)
		if choice.language.Translated {
			matches = youtubeCaptionURLMatchesTranslated(version.URL, choice.language.SourceLanguage, choice.language.Language, id)
		}
		if matches {
			versions = append(versions, youtubeCaption{Ext: version.Ext, URL: version.URL, Impersonate: version.Impersonate})
		}
	}
	if len(versions) == 0 {
		return nil, subtitles.ErrFormat
	}
	info := map[string]any{"id": id, "title": id, "subtitles": map[string][]youtubeCaption{}, "automatic_captions": map[string][]youtubeCaption{}}
	key := "subtitles"
	if choice.language.Automatic {
		key = "automatic_captions"
	}
	info[key] = map[string][]youtubeCaption{choice.downloadKey: versions}
	return json.Marshal(info)
}

func (t *Toolkit) readInnerTubeCaption(ctx context.Context, id string, track youtube.CaptionTrack, cookie string, available []youtube.CaptionTrack) (subtitles.Document, error) {
	if ctx.Err() != nil {
		return subtitles.Document{}, ctx.Err()
	}
	u, err := url.Parse(track.URL)
	if err != nil {
		return subtitles.Document{}, subtitles.ErrFormat
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query["v"]) != 1 || query.Get("v") != id || track.Translated && !youtubeCaptionURLMatchesTranslated(track.URL, query.Get("lang"), track.Language, id) || !track.Translated && !youtubeCaptionURLMatches(track.URL, track.Language, id) {
		return subtitles.Document{}, subtitles.ErrFormat
	}
	query.Set("fmt", "json3")
	u.RawQuery = query.Encode()
	client := t.youtubeHTTP
	if client == nil {
		client = http.DefaultClient
	}
	cloned := *client
	cloned.Jar = nil
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return subtitles.Document{}, subtitles.ErrFormat
	}
	req.Header.Set("Accept", "application/json,text/plain,*/*")
	req.Header.Set("User-Agent", t.youtubeUserAgentValue())
	req.Header.Set("Referer", "https://www.youtube.com/watch?v="+id)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	response, err := cloned.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return subtitles.Document{}, ctx.Err()
		}
		return subtitles.Document{}, subtitles.ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return subtitles.Document{}, youtubeCaptionHTTPFailure(response.StatusCode, string(body))
	}
	if response.ContentLength > 2<<20 {
		return subtitles.Document{}, subtitles.ErrFormat
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
	if err != nil {
		return subtitles.Document{}, subtitles.ErrUnavailable
	}
	if len(raw) == 0 || len(raw) > 2<<20 {
		return subtitles.Document{}, subtitles.ErrFormat
	}
	if contentType := response.Header.Get("Content-Type"); contentType != "" {
		mediaType, _, parseErr := mime.ParseMediaType(contentType)
		if parseErr != nil || mediaType != "application/json" && mediaType != "text/plain" {
			if failure := youtubeCaptionBodyFailure(string(raw)); failure != nil {
				return subtitles.Document{}, failure
			}
			return subtitles.Document{}, subtitles.ErrFormat
		}
	}
	cues, err := parseJSON3(raw)
	if err != nil {
		if failure := youtubeCaptionBodyFailure(string(raw)); failure != nil {
			return subtitles.Document{}, failure
		}
		return subtitles.Document{}, err
	}
	if track.Kind == "asr" {
		cues = mergeYouTubeAutoCues(cues)
	}
	if len(cues) == 0 {
		return subtitles.Document{}, subtitles.ErrFormat
	}
	label := languageLabel(track.Language)
	languages := make([]subtitles.Language, 0, len(available))
	for _, candidate := range available {
		if containsSubtitleLanguage(languages, candidate.Language) {
			continue
		}
		languages = append(languages, subtitles.Language{Language: candidate.Language, Label: candidate.Label, Automatic: candidate.Kind == "asr", Source: "youtube", HasURL: true, Translated: candidate.Translated, SourceLanguage: candidate.SourceLanguage})
	}
	return subtitles.Document{VideoID: id, Part: 1, Status: "available", Languages: languages, Tracks: []subtitles.Track{{Language: track.Language, Label: label, Automatic: track.Kind == "asr", Source: "youtube", Translated: track.Translated, SourceLanguage: track.SourceLanguage, Cues: cues}}}, nil
}

func containsSubtitleLanguage(values []subtitles.Language, language string) bool {
	for _, value := range values {
		if value.Language == language {
			return true
		}
	}
	return false
}

func youtubeCaptionLanguage(value string) bool {
	if len(value) < 2 || len(value) > 35 || value == "live_chat" {
		return false
	}
	base := strings.TrimSuffix(value, "-orig")
	parts := strings.Split(base, "-")
	if len(parts[0]) < 2 || len(parts[0]) > 8 {
		return false
	}
	for _, char := range parts[0] {
		if char < 'A' || char > 'Z' {
			if char < 'a' || char > 'z' {
				return false
			}
		}
	}
	for _, part := range parts[1:] {
		if len(part) == 0 || len(part) > 8 {
			return false
		}
		for _, char := range part {
			if (char < 'A' || char > 'Z') && (char < 'a' || char > 'z') && (char < '0' || char > '9') {
				return false
			}
		}
	}
	return true
}

func (t *Toolkit) youtubeUserAgentValue() string {
	if t.youtubeUserAgent != nil {
		return t.youtubeUserAgent()
	}
	return "Mozilla/5.0 (compatible; Tangentry/0.1)"
}

func youtubeCaptionHTTPFailure(status int, body string) error {
	text := strings.ToLower(body)
	switch {
	case status == http.StatusTooManyRequests || status == http.StatusForbidden && isYouTubeRestrictionSignal(text):
		return subtitles.ErrRestricted
	case status == http.StatusUnauthorized || status == http.StatusForbidden && isYouTubeLoginSignal(text):
		return subtitles.ErrLogin
	case status == http.StatusForbidden:
		return subtitles.ErrRestricted
	default:
		return subtitles.ErrUnavailable
	}
}

func youtubeCaptionBodyFailure(body string) error {
	text := strings.ToLower(body)
	if isYouTubeRestrictionSignal(text) {
		return subtitles.ErrRestricted
	}
	if isYouTubeLoginSignal(text) {
		return subtitles.ErrLogin
	}
	return nil
}

func isYouTubeRestrictionSignal(text string) bool {
	return strings.Contains(text, "not a bot") || strings.Contains(text, "unusual traffic") || strings.Contains(text, "verify you are") || strings.Contains(text, "automated queries")
}

func isYouTubeLoginSignal(text string) bool {
	return strings.Contains(text, "sign in") || strings.Contains(text, "log in") || strings.Contains(text, "login required") || strings.Contains(text, "authentication required") || strings.Contains(text, "age verification required")
}

func playerError(code string) error {
	switch code {
	case "auth":
		return subtitles.ErrLogin
	case "restricted":
		return subtitles.ErrRestricted
	case "format":
		return subtitles.ErrFormat
	case "invalid":
		return subtitles.ErrInvalid
	default:
		return subtitles.ErrUnavailable
	}
}

func choosePlayerCaptions(tracks []youtube.CaptionTrack, language string) []youtube.CaptionTrack {
	var selected []youtube.CaptionTrack
	for _, track := range tracks {
		if !youtubeRequestedLanguageMatches(track.Language, language) {
			continue
		}
		selected = append(selected, track)
	}
	sort.SliceStable(selected, func(i, j int) bool {
		a := subtitles.Language{Language: selected[i].Language, Automatic: selected[i].Kind == "asr", Translated: selected[i].Translated}
		b := subtitles.Language{Language: selected[j].Language, Automatic: selected[j].Kind == "asr", Translated: selected[j].Translated}
		return preferYouTubeCaption(a, b)
	})
	return selected
}

func youtubeRequestedLanguageMatches(actual, requested string) bool {
	return requested == "" || strings.TrimSuffix(actual, "-orig") == strings.TrimSuffix(requested, "-orig")
}

func youtubeCaptionDocumentLanguage(doc subtitles.Document, requested string) subtitles.Document {
	if requested != "" {
		for index := range doc.Tracks {
			if youtubeRequestedLanguageMatches(doc.Tracks[index].Language, requested) {
				doc.Tracks[index].Language = requested
			}
		}
	}
	return doc
}

func choosePlayerCaption(tracks []youtube.CaptionTrack, language string, automatic bool) (youtube.CaptionTrack, bool) {
	for _, track := range choosePlayerCaptions(tracks, language) {
		if (track.Kind == "asr") == automatic {
			return track, true
		}
	}
	return youtube.CaptionTrack{}, false
}

func youtubeLanguageScore(track subtitles.Language) int {
	lang := strings.ReplaceAll(strings.TrimSuffix(strings.ToLower(track.Language), "-orig"), "_", "-")
	if isSimplifiedChineseLanguage(lang) {
		if track.Automatic {
			return 1
		}
		return 0
	}
	if strings.HasPrefix(lang, "zh-") && !strings.HasPrefix(lang, "zh-hans-") && !strings.HasPrefix(lang, "zh-cn-") && !strings.HasPrefix(lang, "zh-sg-") {
		return 2
	}
	if lang == "en" || strings.HasPrefix(lang, "en-") {
		if track.Automatic {
			return 4
		}
		return 3
	}
	if lang == "zh" {
		return 2
	}
	return 5
}

func strongestYouTubeCaptionError(failures []error) error {
	for _, target := range []error{subtitles.ErrRestricted, subtitles.ErrLogin, subtitles.ErrFormat, subtitles.ErrUnavailable, subtitles.ErrTools} {
		for _, err := range failures {
			if err == nil {
				continue
			}
			if target == subtitles.ErrUnavailable && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
				return subtitles.ErrUnavailable
			}
			if target == subtitles.ErrUnavailable && !errors.Is(err, subtitles.ErrUnavailable) && !errors.Is(err, subtitles.ErrTools) {
				continue
			}
			if errors.Is(err, target) {
				return target
			}
		}
	}
	return nil
}

func mergeYouTubeAutoCues(cues []subtitles.Cue) []subtitles.Cue {
	ordered := append([]subtitles.Cue(nil), cues...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Start < ordered[j].Start })
	merged := make([]subtitles.Cue, 0, len(ordered))
	previousOriginalText := ""
	previousEnd := 0.0
	for _, cue := range ordered {
		cue.Text = strings.TrimSpace(cue.Text)
		if cue.Text == "" {
			continue
		}
		currentWords := strings.Fields(cue.Text)
		if previousOriginalText != "" && cue.Start-previousEnd < 0.5 {
			if hasCJKText(previousOriginalText) && hasCJKText(cue.Text) {
				previousRunes := []rune(strings.TrimSpace(previousOriginalText))
				currentRunes := []rune(strings.TrimSpace(cue.Text))
				limit := len(previousRunes)
				if len(currentRunes) < limit {
					limit = len(currentRunes)
				}
				for overlap := limit; overlap >= 4; overlap-- {
					if string(previousRunes[len(previousRunes)-overlap:]) == string(currentRunes[:overlap]) {
						cue.Text = strings.TrimSpace(string(currentRunes[overlap:]))
						break
					}
				}
			} else {
				previousWords := strings.Fields(previousOriginalText)
				limit := len(previousWords)
				if len(currentWords) < limit {
					limit = len(currentWords)
				}
				for overlap := limit; overlap >= 3; overlap-- {
					matches := true
					for index := 0; index < overlap; index++ {
						left := overlapToken(previousWords[len(previousWords)-overlap+index])
						right := overlapToken(currentWords[index])
						if left == "" || left != right {
							matches = false
							break
						}
					}
					if matches {
						cue.Text = strings.TrimSpace(strings.Join(currentWords[overlap:], " "))
						break
					}
				}
			}
		}
		if cue.Text != "" {
			merged = append(merged, cue)
		}
		previousOriginalText = strings.TrimSpace(strings.Join(currentWords, " "))
		previousEnd = cue.End
	}
	return merged
}

func hasCJKText(value string) bool {
	for _, char := range value {
		if char >= 0x3400 && char <= 0x9fff || char >= 0xf900 && char <= 0xfaff || char >= 0x3040 && char <= 0x30ff || char >= 0xac00 && char <= 0xd7af {
			return true
		}
	}
	return false
}

func overlapToken(value string) string {
	return strings.Trim(value, ".,!?;:\"'()[]{}<>，。！？；：、“”‘’")
}

func youtubeCaptionFailure(warning string) error {
	text := strings.ToLower(warning)
	switch {
	case strings.Contains(text, "http error 429"), strings.Contains(text, "too many requests"), strings.Contains(text, "confirm you're not a bot"), strings.Contains(text, "confirm you’re not a bot"), strings.Contains(text, "confirm you are not a bot"), strings.Contains(text, "unusual traffic"), strings.Contains(text, "verify you are"), strings.Contains(text, "automated queries"):
		return subtitles.ErrRestricted
	case strings.Contains(text, "http error 401"), strings.Contains(text, "log in"), strings.Contains(text, "sign in"), strings.Contains(text, "login required"), strings.Contains(text, "cookies are no longer valid"), strings.Contains(text, "cookies have been rotated"), strings.Contains(text, "authentication required"):
		return subtitles.ErrLogin
	case strings.Contains(text, "http error 403"):
		return subtitles.ErrRestricted
	default:
		return subtitles.ErrUnavailable
	}
}

func nativeYouTubeCaptionURL(raw string) bool {
	if !validYouTubeCaptionURL(raw) {
		return false
	}
	u, _ := url.Parse(raw)
	query, _ := url.ParseQuery(u.RawQuery)
	return len(query["tlang"]) == 0
}

func validYouTubeCaptionURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || (u.Hostname() != "www.youtube.com" && u.Hostname() != "youtube.com") || u.Path != "/api/timedtext" {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	return err == nil && len(query["tlang"]) <= 1 && u.Fragment == "" && u.RawFragment == ""
}

func supportedYouTubeCaptionFormat(extension string) bool {
	return extension == "json3" || extension == "srt" || extension == "vtt"
}

func youtubeLanguages(raw []byte, id string) ([]subtitles.Language, error) {
	choices, err := youtubeCaptionChoices(raw, id)
	if err != nil {
		return nil, err
	}
	return captionChoiceLanguages(choices), nil
}

func captionChoiceLanguages(choices []youtubeCaptionChoice) []subtitles.Language {
	choices = preferredYouTubeCaptionChoices(choices)
	languages := make([]subtitles.Language, 0, len(choices))
	for _, choice := range choices {
		languages = append(languages, choice.language)
	}
	return languages
}

func youtubeCaptionChoices(raw []byte, id string) ([]youtubeCaptionChoice, error) {
	choices, err := youtubeCaptionCandidates(raw, id)
	if err != nil {
		return nil, err
	}
	choices = preferredYouTubeCaptionChoices(choices)
	if len(choices) > 200 {
		return nil, subtitles.ErrFormat
	}
	return choices, nil
}

func (choice youtubeCaptionChoice) attemptKey() string {
	source := "manual:"
	if choice.language.Automatic {
		source = "auto:"
	}
	return source + choice.downloadKey + ":" + choice.language.Language + ":" + choice.language.SourceLanguage
}

func youtubeCaptionCandidates(raw []byte, id string) ([]youtubeCaptionChoice, error) {
	var data youtubeCaptionMetadata
	if json.Unmarshal(raw, &data) != nil || data.ID != id || data.Subtitles == nil && data.Automatic == nil {
		return nil, subtitles.ErrFormat
	}
	if len(data.Subtitles) > 200 || len(data.Automatic) > 200 {
		return nil, subtitles.ErrFormat
	}
	choices := make([]youtubeCaptionChoice, 0)
	for index, tracks := range []map[string][]youtubeCaption{data.Subtitles, data.Automatic} {
		seen := map[string]bool{}
		native := map[string]bool{}
		translated := map[string]bool{}
		keys := make([]string, 0, len(tracks))
		for lang := range tracks {
			keys = append(keys, lang)
		}
		sort.Strings(keys)
		for _, lang := range keys {
			versions := tracks[lang]
			if len(versions) > 2000 {
				return nil, subtitles.ErrFormat
			}
			for _, version := range versions {
				if !supportedYouTubeCaptionFormat(version.Ext) {
					continue
				}
				u, err := url.Parse(version.URL)
				// yt-dlp also reports HLS caption manifests alongside timedtext.
				// They are not downloadable by this reader; do not reject usable tracks.
				if err == nil && u.Scheme == "https" && u.User == nil && u.Port() == "" && u.Hostname() == "manifest.googlevideo.com" && strings.HasPrefix(u.Path, "/api/manifest/hls_timedtext_playlist/") {
					continue
				}
				if err != nil || !validYouTubeCaptionURL(version.URL) {
					return nil, subtitles.ErrFormat
				}
				query, err := url.ParseQuery(u.RawQuery)
				if err != nil {
					return nil, subtitles.ErrFormat
				}
				targetLanguage := query.Get("tlang")
				if len(query["tlang"]) == 0 {
					if !youtubeCaptionURLMatches(version.URL, strings.TrimSuffix(lang, "-orig"), id) {
						return nil, subtitles.ErrFormat
					}
					native[lang] = true
				} else {
					metadataLanguage := strings.TrimSuffix(strings.TrimSuffix(lang, "-orig"), "-translated")
					if len(query["tlang"]) != 1 || !youtubeCaptionLanguage(targetLanguage) || !youtubeCaptionLanguage(query.Get("lang")) || metadataLanguage != query.Get("lang") && metadataLanguage != targetLanguage && metadataLanguage != targetLanguage+"-"+query.Get("lang") || !youtubeCaptionURLMatchesTranslated(version.URL, query.Get("lang"), targetLanguage, id) {
						return nil, subtitles.ErrFormat
					}
					translated[targetLanguage] = true
					choices = append(choices, youtubeCaptionChoice{language: subtitles.Language{Language: targetLanguage, Label: languageLabel(targetLanguage), Automatic: index == 1, Source: "youtube", HasURL: true, Translated: true, SourceLanguage: query.Get("lang")}, downloadKey: lang})
				}
			}
		}
		for _, lang := range keys {
			if lang == "live_chat" {
				continue
			}
			if strings.HasSuffix(lang, "-translated") {
				continue
			}
			if !youtubeCaptionLanguage(lang) {
				return nil, subtitles.ErrFormat
			}
			if !native[lang] && !translated[lang] {
				continue
			}
			baseLang := strings.TrimSuffix(lang, "-orig")
			// Mixed base lists can make yt-dlp select a translated variant. Its
			// original alias is the unambiguous download key when available.
			preferOriginal := index == 1 && native[baseLang+"-orig"] && (translated[baseLang] || translated[baseLang+"-orig"])
			if preferOriginal && lang == baseLang {
				continue
			}
			// The extractor may expose a native auto track twice (en / en-orig).
			if index == 1 && strings.HasSuffix(lang, "-orig") {
				if (!preferOriginal && native[baseLang]) || seen[baseLang] {
					continue
				}
			}
			if native[lang] && !seen[lang] {
				choices = append(choices, youtubeCaptionChoice{language: subtitles.Language{Language: lang, Label: languageLabel(baseLang), Automatic: index == 1, Source: "youtube", HasURL: true}, downloadKey: lang})
				seen[lang] = true
			}
		}
	}
	unique := make(map[string]youtubeCaptionChoice, len(choices))
	for _, choice := range choices {
		unique[choice.attemptKey()] = choice
	}
	choices = choices[:0]
	for _, choice := range unique {
		choices = append(choices, choice)
	}
	if len(choices) > 8000 || len(preferredYouTubeCaptionChoices(choices)) > 200 {
		return nil, subtitles.ErrFormat
	}
	sort.Slice(choices, func(i, j int) bool {
		if a, b := youtubeCaptionChoicePriority(choices[i].language), youtubeCaptionChoicePriority(choices[j].language); a != b {
			return a < b
		}
		if choices[i].language.Translated && choices[j].language.Translated {
			a := youtubeLanguageScore(subtitles.Language{Language: choices[i].language.SourceLanguage})
			b := youtubeLanguageScore(subtitles.Language{Language: choices[j].language.SourceLanguage})
			if a != b {
				return a < b
			}
		}
		return choices[i].attemptKey() < choices[j].attemptKey()
	})
	return choices, nil
}

func preferredYouTubeCaptionChoices(choices []youtubeCaptionChoice) []youtubeCaptionChoice {
	unique := make(map[string]youtubeCaptionChoice, len(choices))
	for _, choice := range choices {
		key := strings.TrimSuffix(choice.language.Language, "-orig")
		previous, exists := unique[key]
		if !exists || youtubeCaptionChoicePriority(previous.language) > youtubeCaptionChoicePriority(choice.language) {
			unique[key] = choice
		}
	}
	choices = make([]youtubeCaptionChoice, 0, len(unique))
	for _, choice := range unique {
		choices = append(choices, choice)
	}
	sort.Slice(choices, func(i, j int) bool { return choices[i].language.Language < choices[j].language.Language })
	return choices
}

func youtubeCaptionChoicePriority(choice subtitles.Language) int {
	if choice.Translated {
		if choice.Automatic {
			return 3
		}
		return 2
	}
	if choice.Automatic {
		return 1
	}
	return 0
}

func preferYouTubeCaption(candidate, current subtitles.Language) bool {
	if candidate.Translated != current.Translated {
		return !candidate.Translated
	}
	if candidate.Automatic != current.Automatic {
		return !candidate.Automatic
	}
	return youtubeLanguageScore(candidate) < youtubeLanguageScore(current)
}

func youtubeCaptionURLMatchesTranslated(raw, sourceLanguage, targetLanguage, videoID string) bool {
	if !validYouTubeCaptionURL(raw) || !youtubeCaptionLanguage(sourceLanguage) || !youtubeCaptionLanguage(targetLanguage) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query["lang"]) != 1 || query.Get("lang") != sourceLanguage || len(query["tlang"]) != 1 || query.Get("tlang") != targetLanguage {
		return false
	}
	videoIDs, hasVideoID := query["v"]
	return !hasVideoID || len(videoIDs) == 1 && videoIDs[0] == videoID
}

func youtubeCaptionURLMatches(raw, language, videoID string) bool {
	if !nativeYouTubeCaptionURL(raw) || !youtubeCaptionLanguage(language) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query["tlang"]) != 0 || len(query["lang"]) != 1 || query.Get("lang") != language {
		return false
	}
	videoIDs, hasVideoID := query["v"]
	return !hasVideoID || len(videoIDs) == 1 && videoIDs[0] == videoID
}

// Prefer Chinese, then English, then other native tracks; manual captions win
// within a language. This does not request translated or generated AI text.
func preferredYouTubeLanguage(choices []subtitles.Language) string {
	if len(choices) == 0 {
		return ""
	}
	selected := choices[0]
	for _, candidate := range choices[1:] {
		if youtubeLanguageScore(candidate) < youtubeLanguageScore(selected) ||
			youtubeLanguageScore(candidate) == youtubeLanguageScore(selected) && selected.Automatic && !candidate.Automatic {
			selected = candidate
		}
	}
	return selected.Language
}

func parseJSON3(raw []byte) ([]subtitles.Cue, error) {
	if len(raw) > 2<<20 {
		return nil, subtitles.ErrFormat
	}
	var data struct {
		Events []struct {
			Start    *int64 `json:"tStartMs"`
			Duration *int64 `json:"dDurationMs"`
			Segments []struct {
				Text string `json:"utf8"`
			} `json:"segs"`
		} `json:"events"`
	}
	if json.Unmarshal(raw, &data) != nil || data.Events == nil || len(data.Events) > 20000 {
		return nil, subtitles.ErrFormat
	}
	cues := make([]subtitles.Cue, 0)
	total := 0
	for _, event := range data.Events {
		var text strings.Builder
		for _, segment := range event.Segments {
			text.WriteString(segment.Text)
		}
		caption := strings.TrimSpace(html.UnescapeString(text.String()))
		if caption == "" {
			continue
		}
		if event.Start == nil || event.Duration == nil || *event.Start < 0 || *event.Start > 7*24*3600000 || *event.Duration <= 0 || *event.Duration > 7*24*3600000-*event.Start || len(caption) > 8000 || len(cues) >= 10000 {
			return nil, subtitles.ErrFormat
		}
		total += len(caption)
		if total > 2<<20 {
			return nil, subtitles.ErrFormat
		}
		cues = append(cues, subtitles.Cue{Start: float64(*event.Start) / 1000, End: float64(*event.Start+*event.Duration) / 1000, Text: caption})
	}
	if len(cues) == 0 {
		return nil, subtitles.ErrFormat
	}
	sort.SliceStable(cues, func(i, j int) bool { return cues[i].Start < cues[j].Start })
	return cues, nil
}
