package subtitles

import "strings"

const bilibiliLowestTrackPriority = 7

// BilibiliTrackPriority matches Tangentry's default Bilibili ordering:
// explicit Simplified Chinese CC, unspecified Chinese CC, Simplified Chinese
// AI, Traditional Chinese, then unrelated languages. It is not YouTube policy.
func BilibiliTrackPriority(language string, automatic bool) int {
	language = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(language), "_", "-"))
	aiPrefix := strings.HasPrefix(language, "ai-")
	automatic = automatic || aiPrefix
	language = strings.TrimSuffix(strings.TrimPrefix(language, "ai-"), "-orig")
	simplified := language == "zh-hans" || strings.HasPrefix(language, "zh-hans-") || language == "zh-cn" || strings.HasPrefix(language, "zh-cn-") || language == "zh-sg" || strings.HasPrefix(language, "zh-sg-")
	genericChinese := language == "zh" || language == "cmn" || language == "zho" || language == "chi"
	traditional := language == "zh-hant" || strings.HasPrefix(language, "zh-hant-") || language == "zh-tw" || strings.HasPrefix(language, "zh-tw-") || language == "zh-hk" || strings.HasPrefix(language, "zh-hk-") || language == "zh-mo" || strings.HasPrefix(language, "zh-mo-")
	if simplified && !automatic {
		return 0
	}
	if genericChinese && !automatic && !aiPrefix {
		return 1
	}
	if automatic && (simplified || genericChinese || aiPrefix && (simplified || genericChinese)) {
		return 2
	}
	if traditional {
		return 3
	}
	if language == "en" || strings.HasPrefix(language, "en-") {
		if automatic {
			return 5
		}
		return 4
	}
	return 6
}

// BilibiliPreferredBodyMissing distinguishes partial success from reading the
// highest-priority declared track, including declarations with missing URLs.
func BilibiliPreferredBodyMissing(languages []Language, tracks []Track) bool {
	best := bilibiliLowestTrackPriority
	preferredLanguage := ""
	for _, track := range tracks {
		if len(track.Cues) > 0 {
			priority := BilibiliTrackPriority(track.Language, track.Automatic || track.Source == "ai")
			if priority < best {
				best, preferredLanguage = priority, track.Language
			}
		}
	}
	for _, language := range languages {
		if BilibiliTrackPriority(language.Language, language.Automatic || language.Source == "ai") < best {
			return true
		}
	}
	// Other languages share a broad default rank. Within the chosen language,
	// its readable AI body still cannot confirm a declared manual caption.
	return preferredLanguage != "" && BilibiliLanguageBodyMissing(languages, tracks, preferredLanguage)
}

// BilibiliLanguageBodyMissing applies CC-before-AI within the requested
// language, without requiring a preferred caption in a different language.
func BilibiliLanguageBodyMissing(languages []Language, tracks []Track, selected string) bool {
	best := 2
	priority := func(automatic bool, source string) int {
		if automatic || source == "ai" {
			return 1
		}
		return 0
	}
	for _, track := range tracks {
		if track.Language == selected && len(track.Cues) > 0 {
			best = min(best, priority(track.Automatic, track.Source))
		}
	}
	if best == 2 {
		return true
	}
	for _, language := range languages {
		if language.Language == selected && priority(language.Automatic, language.Source) < best {
			return true
		}
	}
	return false
}
