import type { SubtitleLanguage, SubtitleTrack } from '../../shared/api/types'

export type SubtitleLanguageRead = { language: string; status: 'loading' | 'loaded' | 'error'; error?: string }

function sourcePriority(value: SubtitleLanguage | SubtitleTrack) {
  if (value.translated) return 2
  return value.automatic || value.source === 'ai' ? 1 : 0
}

export function preferredReadableSubtitleTrack(tracks: readonly SubtitleTrack[], language: string) {
  return tracks.filter(track => track.language === language && track.cues.length > 0).sort((left, right) => sourcePriority(left) - sourcePriority(right))[0]
}

// The public selection API is language-based. Offer one option per language,
// labelled with the best readable body's identity rather than unread metadata.
export function readableSubtitleChoices(languages: readonly SubtitleLanguage[], tracks: readonly SubtitleTrack[]): (SubtitleLanguage | SubtitleTrack)[] {
  const choices = new Map<string, SubtitleLanguage | SubtitleTrack>()
  for (const candidate of [...languages, ...tracks]) {
    const existing = choices.get(candidate.language)
    if (!existing || sourcePriority(candidate) < sourcePriority(existing)) choices.set(candidate.language, candidate)
  }
  return [...choices.values()].map(candidate => preferredReadableSubtitleTrack(tracks, candidate.language) ?? candidate)
}

export function resolveNativeSubtitleTarget(
  target: SubtitleLanguage | undefined,
  tracks: readonly SubtitleTrack[],
  read: SubtitleLanguageRead | null,
  fallbackTrack?: SubtitleTrack,
) {
  if (!target) return { track: undefined, displayTrack: fallbackTrack, status: 'none' as const, failed: false }
  const track = preferredReadableSubtitleTrack(tracks, target.language)
  if (track) return { track, displayTrack: track, status: 'loaded' as const, failed: false }
  if (read?.language === target.language && read.status === 'error') {
    return { track: undefined, displayTrack: fallbackTrack, status: 'error' as const, failed: true }
  }
  return { track: undefined, displayTrack: fallbackTrack, status: 'loading' as const, failed: false }
}

export function availableSubtitleLanguages(languages: readonly SubtitleLanguage[], failedLanguage?: string) {
  return failedLanguage ? languages.filter(language => language.language !== failedLanguage) : [...languages]
}
