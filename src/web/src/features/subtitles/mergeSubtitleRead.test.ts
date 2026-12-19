import { describe, expect, it } from 'vitest'
import type { SubtitleDocument, SubtitleTrack } from '../../shared/api/types'
import { mergeSubtitleRead } from './mergeSubtitleRead'

const ai: SubtitleTrack = { language: 'ai-zh', label: 'AI', automatic: true, source: 'ai', cues: [{ start: 0, end: 1, text: 'Readable AI' }] }
const cc: SubtitleTrack = { ...ai, language: 'zh-Hans', automatic: false, source: 'cc', cues: [{ start: 0, end: 1, text: 'Recovered CC' }] }
const previous: SubtitleDocument = {
  videoId: 'BV17x411w7KC', part: 1, status: 'ai', tracks: [ai],
  languages: [ai, cc].map(track => ({ ...track, hasUrl: true })),
  parts: [
    { cid: 11, page: 1, status: 'ai', tracks: [ai], languages: [{ ...ai, hasUrl: true }] },
    { cid: 22, page: 2, status: 'cc', tracks: [], languages: [{ ...cc, hasUrl: true }] },
  ],
}

describe('language subtitle response merging', () => {
  it('does not replace a readable manual caption with an automatic body of the same language', () => {
    const sameLanguageAI = { ...ai, language: cc.language }
    const original: SubtitleDocument = { ...previous, status: 'cc', tracks: [cc], parts: [{ cid: 11, page: 1, status: 'cc', tracks: [cc], languages: [] }] }
    const incoming: SubtitleDocument = { ...original, status: 'ai', tracks: [sameLanguageAI], parts: [{ cid: 11, page: 1, status: 'ai', tracks: [sameLanguageAI], languages: [] }] }
    const result = mergeSubtitleRead(original, incoming, cc.language)
    expect(result.tracks).toEqual([cc, sameLanguageAI])
    expect(result.parts?.[0].tracks).toEqual([cc, sameLanguageAI])
    const recovered = { ...cc, source: 'yt-dlp' as const, cues: [{ start: 0, end: 1, text: 'Fresh manual caption' }] }
    expect(mergeSubtitleRead(result, { ...incoming, tracks: [recovered] }, cc.language).tracks).toEqual([sameLanguageAI, recovered])
  })

  it('updates failed part status without losing a readable fallback or other parts', () => {
    const error = { status: 'rate_limited' as const, errorCode: 429, errorMessage: 'CC request restricted', tracks: [], languages: [] }
    const incoming: SubtitleDocument = { videoId: previous.videoId, part: 1, ...error, parts: [{ cid: 11, page: 1, ...error }] }
    const result = mergeSubtitleRead(previous, incoming, 'zh-Hans')
    expect(result).toMatchObject({ status: 'rate_limited', errorCode: 429, tracks: [ai], languages: previous.languages })
    expect(result.parts?.[0]).toMatchObject({ status: 'rate_limited', errorCode: 429, errorMessage: error.errorMessage, tracks: [ai] })
    expect(result.parts?.[1]).toBe(previous.parts?.[1])
    expect(previous.status).toBe('ai')
    expect(previous.parts?.[0].status).toBe('ai')
  })

  it('replaces all returned languages once and clears stale part errors after recovery', () => {
    const failed: SubtitleDocument = { ...previous, status: 'error', errorCode: 502, errorMessage: 'Old error', parts: previous.parts?.map(part => ({ ...part, status: 'error', errorCode: 502, errorMessage: 'Old error' })) }
    const incoming: SubtitleDocument = { videoId: previous.videoId, part: 1, status: 'cc', tracks: [cc, ai], parts: [{ cid: 11, page: 1, status: 'cc', tracks: [cc, ai], languages: [] }] }
    const result = mergeSubtitleRead(failed, incoming, 'zh-Hans')
    expect(result.tracks).toEqual([cc, ai])
    expect(result.parts?.[0].tracks).toEqual([cc, ai])
    expect(result.parts?.[0].status).toBe('cc')
    expect(result.parts?.[1]).toBe(failed.parts?.[1])
    expect(result.errorMessage).toBeUndefined()
    expect(result.parts?.[0].errorMessage).toBeUndefined()
  })

  it('never combines captions across video, page or CID identity, or a full refresh', () => {
    for (const incoming of [
      { ...previous, videoId: 'BVother00001', tracks: [cc] },
      { ...previous, part: 2, tracks: [cc] },
      { ...previous, tracks: [cc], parts: [{ cid: 99, page: 1, status: 'cc' as const, tracks: [cc], languages: [] }] },
    ]) expect(mergeSubtitleRead(previous, incoming, 'zh-Hans')).toBe(incoming)
    const incoming = { ...previous, tracks: [cc] }
    expect(mergeSubtitleRead(previous, incoming)).toBe(incoming)
    expect(mergeSubtitleRead(null, incoming, 'zh-Hans')).toBe(incoming)
  })
})
