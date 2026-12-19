import type { SavedSubtitle, SubtitleDocument } from '../../shared/api/types'
import { subtitleTrackHash } from '../../shared/media/subtitleSource'
import { preferredReadableSubtitleTrack } from './nativeSubtitleTarget'

// Captured platform copies are a fallback, not an instruction to keep showing
// stale captions. Explicit selections, edits and local transcripts remain local.
export function preferSavedSubtitles(saved: readonly SavedSubtitle[], platform: SubtitleDocument) {
  if (!saved.length) return false
  if (saved.some(value => value.selected || value.revision > 1 || !value.track.source || value.track.source === 'automatic' || value.track.language.startsWith('whisper'))) return true
  const firstReadable = platform.tracks.find(track => track.cues.length)
  const preferred = firstReadable && preferredReadableSubtitleTrack(platform.tracks, firstReadable.language)
  if (!preferred) return true
  const copy = saved.find(value => value.track.language === preferred.language)
  return Boolean(copy && subtitleTrackHash(copy.track) === subtitleTrackHash(preferred))
}
