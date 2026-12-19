package app

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"tangentry/internal/subtitles"
)

type subtitleProvider struct {
	bilibili subtitles.Provider
	ytdlp    subtitles.Provider
	youtube  subtitles.YouTubeProvider
}

func (p subtitleProvider) ReadSubtitles(ctx context.Context, id string) (subtitles.Document, error) {
	nativeCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
	doc, err := p.bilibili.ReadSubtitles(nativeCtx, id)
	cancel()
	// A language listing or a lower-priority body does not prove the preferred
	// declared caption was readable. Keep healthy native reads on the fast path.
	if p.ytdlp == nil || ctx.Err() != nil || doc.Status == "rate_limited" && doc.ErrorCode == 429 || err == nil && len(doc.Tracks) > 0 && !subtitles.BilibiliPreferredBodyMissing(doc.Languages, doc.Tracks) {
		return doc, err
	}
	fallback, fallbackErr := p.ytdlp.ReadSubtitles(ctx, id)
	if fallbackErr != nil || len(fallback.Tracks) == 0 {
		if err == nil && len(doc.Tracks) > 0 && subtitles.BilibiliPreferredBodyMissing(doc.Languages, doc.Tracks) {
			doc = bilibiliPreferredRecoveryFailure(doc, fallback, fallbackErr)
		}
		// An empty native response is provisional when a second reader was
		// needed. A failed or login-gated fallback cannot confirm absence.
		if err == nil && doc.Status == "none" && len(doc.Tracks) == 0 {
			if fallbackErr != nil {
				return doc, fallbackErr
			}
			if fallback.Status == "login_required" {
				return doc, subtitles.ErrLogin
			}
		}
		return doc, err
	}
	fallback = bilibiliFallbackSources(doc, fallback)
	if len(doc.Tracks) > 0 && bestBilibiliTrackPriority(fallback.Tracks) >= bestBilibiliTrackPriority(doc.Tracks) {
		return bilibiliPreferredRecoveryFailure(doc, fallback, nil), err
	}
	recovered := p.replaceWithYTDLP(doc, fallback, id)
	if subtitles.BilibiliPreferredBodyMissing(recovered.Languages, recovered.Tracks) {
		return bilibiliPreferredRecoveryFailure(recovered, fallback, nil), nil
	}
	return recovered, nil
}

func bilibiliPreferredRecoveryFailure(doc, fallback subtitles.Document, err error) subtitles.Document {
	// Keep a native failure's more precise code and diagnostic. Only a healthy
	// partial result needs the failed preferred-track recovery made explicit.
	if doc.Status != "ai" && doc.Status != "ai_mismatch" && doc.Status != "cc" && doc.Status != "available" {
		return doc
	}
	status, message := "", ""
	switch {
	case errors.Is(err, subtitles.ErrRestricted):
		status, message = "rate_limited", "优先字幕的工具回退请求受到限制，请稍后再试；已获取的备用字幕仍可阅读。"
	case errors.Is(err, subtitles.ErrLogin) || fallback.Status == "login_required":
		status, message = "login_required", "读取优先字幕需要有效的 B站登录态；已获取的备用字幕仍可阅读。"
	case err != nil:
		status, message = "error", "优先字幕暂时未能完整获取；已获取的备用字幕仍可阅读。"
	default:
		status, message = "error", "平台列出的优先字幕仍未取得可读正文；已获取的备用字幕仍可阅读。"
	}
	doc.Status, doc.ErrorCode, doc.ErrorMessage = status, 0, message
	doc.Parts = append([]subtitles.Part(nil), doc.Parts...)
	for i := range doc.Parts {
		if doc.Parts[i].Page == doc.Part {
			doc.Parts[i].Status, doc.Parts[i].ErrorCode, doc.Parts[i].ErrorMessage = status, 0, message
			break
		}
	}
	return doc
}

// yt-dlp's Bilibili inline SRT retains lan but not is_ai_subtitle/type.
// A native AI declaration must not become manual CC solely by taking fallback.
func bilibiliFallbackSources(native, fallback subtitles.Document) subtitles.Document {
	knownAI := make(map[string]bool)
	for _, language := range native.Languages {
		if language.Automatic || language.Source == "ai" {
			knownAI[strings.ToLower(strings.ReplaceAll(language.Language, "_", "-"))] = true
		}
	}
	fallback.Tracks = append([]subtitles.Track(nil), fallback.Tracks...)
	for i := range fallback.Tracks {
		track := &fallback.Tracks[i]
		if knownAI[strings.ToLower(strings.ReplaceAll(track.Language, "_", "-"))] {
			track.Automatic = true
		}
	}
	fallback.Languages = append([]subtitles.Language(nil), fallback.Languages...)
	for i := range fallback.Languages {
		language := &fallback.Languages[i]
		if knownAI[strings.ToLower(strings.ReplaceAll(language.Language, "_", "-"))] {
			language.Automatic = true
		}
	}
	return fallback
}

func bestBilibiliTrackPriority(tracks []subtitles.Track) int {
	best := 7
	for _, track := range tracks {
		if len(track.Cues) > 0 {
			best = min(best, subtitles.BilibiliTrackPriority(track.Language, track.Automatic || track.Source == "ai"))
		}
	}
	return best
}

func (p subtitleProvider) ReadSubtitlesLanguage(ctx context.Context, id, language string) (subtitles.Document, error) {
	if reader, ok := p.bilibili.(subtitles.LanguageProvider); ok {
		nativeCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
		doc, err := reader.ReadSubtitlesLanguage(nativeCtx, id, language)
		cancel()
		if p.ytdlp == nil || ctx.Err() != nil || doc.Status == "rate_limited" && doc.ErrorCode == 429 || err == nil && len(doc.Tracks) > 0 && !subtitles.BilibiliLanguageBodyMissing(doc.Languages, doc.Tracks, language) {
			return doc, err
		}
		// Toolkit's LanguageProvider is a YouTube alias. Use its Bilibili reader
		// and filter the result so a language retry cannot switch platforms.
		fallback, fallbackErr := p.ytdlp.ReadSubtitles(ctx, id)
		if fallbackErr != nil {
			if err == nil && len(doc.Tracks) > 0 {
				doc = bilibiliPreferredRecoveryFailure(doc, fallback, fallbackErr)
			}
			if err == nil && doc.Status == "none" && len(doc.Tracks) == 0 {
				return doc, fallbackErr
			}
			return doc, err
		}
		if err == nil && doc.Status == "none" && len(doc.Tracks) == 0 && fallback.Status == "login_required" {
			return doc, subtitles.ErrLogin
		}
		tracks := make([]subtitles.Track, 0, 1)
		for _, track := range fallback.Tracks {
			if track.Language == language && len(track.Cues) > 0 {
				tracks = append(tracks, track)
			}
		}
		if len(tracks) == 0 {
			if err == nil && len(doc.Tracks) > 0 {
				doc = bilibiliPreferredRecoveryFailure(doc, fallback, nil)
			}
			return doc, err
		}
		fallback.Tracks = tracks
		recovered := p.replaceWithYTDLP(doc, fallback, id)
		if subtitles.BilibiliLanguageBodyMissing(recovered.Languages, recovered.Tracks, language) {
			return bilibiliPreferredRecoveryFailure(recovered, fallback, nil), nil
		}
		return recovered, nil
	}
	return subtitles.Document{}, subtitles.ErrTools
}

func (p subtitleProvider) replaceWithYTDLP(doc, fallback subtitles.Document, id string) subtitles.Document {
	fallback = bilibiliFallbackSources(doc, fallback)
	for i := range fallback.Tracks {
		fallback.Tracks[i].Source = "yt-dlp"
		fallback.Tracks[i].Mismatch = false
	}
	// Recovery fills missing bodies, not captions already verified during this
	// read. Inline tool SRT may represent a different same-language version.
	for _, native := range doc.Tracks {
		if len(native.Cues) == 0 {
			continue
		}
		found := false
		for i, track := range fallback.Tracks {
			if native.Language == track.Language && native.Automatic == track.Automatic {
				fallback.Tracks[i] = native
				found = true
				break
			}
		}
		if !found {
			fallback.Tracks = append(fallback.Tracks, native)
		}
	}
	sort.SliceStable(fallback.Tracks, func(i, j int) bool {
		a, b := fallback.Tracks[i], fallback.Tracks[j]
		return subtitles.BilibiliTrackPriority(a.Language, a.Automatic || a.Source == "ai") < subtitles.BilibiliTrackPriority(b.Language, b.Automatic || b.Source == "ai")
	})
	if len(fallback.Languages) == 0 {
		fallback.Languages = make([]subtitles.Language, 0, len(fallback.Tracks))
		for _, track := range fallback.Tracks {
			fallback.Languages = append(fallback.Languages, subtitles.Language{Language: track.Language, Label: track.Label, Automatic: track.Automatic, Source: track.Source, HasURL: true})
		}
	} else {
		fallback.Languages = append([]subtitles.Language(nil), fallback.Languages...)
		for i := range fallback.Languages {
			fallback.Languages[i].Source = "yt-dlp"
			fallback.Languages[i].HasURL = true
		}
	}
	for _, language := range doc.Languages {
		found := false
		for i, existing := range fallback.Languages {
			if language.Language == existing.Language && language.Automatic == existing.Automatic {
				for _, track := range doc.Tracks {
					if track.Language == language.Language && track.Automatic == language.Automatic && len(track.Cues) > 0 {
						fallback.Languages[i] = language
						break
					}
				}
				found = true
				break
			}
		}
		if !found {
			fallback.Languages = append(fallback.Languages, language)
		}
	}
	fallback.VideoID, fallback.Part = doc.VideoID, doc.Part
	if doc.VideoID == "" {
		fallback.VideoID = id
	}
	if doc.Part < 1 {
		fallback.Part = 1
	}
	fallback.Status = fallbackPartStatus(fallback.Tracks[0])
	fallback.ErrorCode, fallback.ErrorMessage = 0, ""
	if len(doc.Parts) > 0 {
		first := doc.Parts[0]
		first.Status = fallback.Status
		first.ErrorCode, first.ErrorMessage = 0, ""
		first.Languages, first.Tracks = fallback.Languages, fallback.Tracks
		fallback.Parts = append([]subtitles.Part(nil), doc.Parts...)
		fallback.Parts[0] = first
	} else {
		fallback.Parts = []subtitles.Part{{Page: fallback.Part, Status: fallback.Status, Languages: fallback.Languages, Tracks: fallback.Tracks}}
	}
	fallback.Languages = fallback.Parts[0].Languages
	return fallback
}

func fallbackPartStatus(track subtitles.Track) string {
	if track.Automatic || strings.HasPrefix(strings.ToLower(track.Language), "ai-") {
		return "ai"
	}
	return "cc"
}

func (p subtitleProvider) ReadYouTubeSubtitles(ctx context.Context, id, language string) (subtitles.Document, error) {
	return p.youtube.ReadYouTubeSubtitles(ctx, id, language)
}
