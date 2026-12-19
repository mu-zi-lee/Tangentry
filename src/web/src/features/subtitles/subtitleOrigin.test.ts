import { describe, expect, it } from 'vitest'
import type { SavedSubtitle, SubtitleDocument, SubtitleTrack } from '../../shared/api/types'
import { preferSavedSubtitles } from './subtitleOrigin'

const old: SubtitleTrack = { language: 'en', label: 'English', source: 'youtube', automatic: false, cues: [{ start: 0, end: 1, text: 'Old captions' }] }
const saved: SavedSubtitle = { contentId: 'youtube:Refresh0001', revision: 1, savedAt: 1, track: old }
const platform: SubtitleDocument = { videoId: 'Refresh0001', part: 1, status: 'available', tracks: [{ ...old, cues: [{ start: 0, end: 1, text: 'Fresh captions' }] }] }

describe('subtitle origin selection', () => {
  it('replaces an unselected stale platform capture without modifying it', () => {
    expect(preferSavedSubtitles([saved], platform)).toBe(false)
    expect(saved.track).toEqual(old)
  })
  it('preserves explicit selection, edits, imported and generated local captions', () => {
    for (const value of [{ ...saved, selected: true }, { ...saved, revision: 2 }, { ...saved, track: { ...old, source: undefined } }, { ...saved, track: { ...old, source: 'automatic' as const } }]) {
      expect(preferSavedSubtitles([value], platform)).toBe(true)
    }
  })
  it('uses saved copies offline and avoids changing origin when bodies are identical', () => {
    expect(preferSavedSubtitles([saved], { ...platform, tracks: [] })).toBe(true)
    expect(preferSavedSubtitles([saved], { ...platform, tracks: [old] })).toBe(true)
    expect(preferSavedSubtitles([], platform)).toBe(false)
  })
  it('does not let an identical saved automatic copy hide fresh same-language manual captions', () => {
    const automatic = { ...old, automatic: true }
    const captured = { ...saved, track: automatic }
    const manual = platform.tracks[0]
    for (const tracks of [[automatic, manual], [manual, automatic]]) {
      expect(preferSavedSubtitles([captured], { ...platform, tracks })).toBe(false)
    }
    expect(captured.track).toEqual(automatic)
  })
  it('does not treat a stale saved CC label as proof it should override current platform AI', () => {
    const captured: SavedSubtitle = {
      ...saved,
      contentId: 'bilibili:BVstalec0001',
      track: { language: 'zh-Hans', label: 'Chinese CC', automatic: false, source: 'cc', cues: [{ start: 10, end: 1500, text: 'Old platform capture' }] },
    }
    const fresh: SubtitleDocument = {
      videoId: 'BVstalec0001', part: 1, status: 'ai',
      tracks: [{ language: 'ai-zh', label: 'Chinese AI', automatic: true, source: 'ai', cues: [{ start: 0, end: 60, text: 'Current platform captions' }] }],
    }
    const snapshot = structuredClone(captured)
    expect(preferSavedSubtitles([captured], fresh)).toBe(false)
    expect(preferSavedSubtitles([{ ...captured, selected: true }], fresh)).toBe(true)
    expect(preferSavedSubtitles([{ ...captured, revision: 2 }], fresh)).toBe(true)
    expect(captured).toEqual(snapshot)
  })
})
