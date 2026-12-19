import { useCallback, useEffect, useRef, useState } from 'react'
import { request } from '../../shared/api/client'
import type { SavedSubtitle, SubtitleDocument, SubtitleTrack } from '../../shared/api/types'
import { cacheSubtitles, clearSubtitleCache } from './platformCache'
import { preferSavedSubtitles } from './subtitleOrigin'
import { mergeSubtitleRead } from './mergeSubtitleRead'

export function subtitlePriority(track: { language: string; automatic?: boolean; source?: string }) {
  const rawLanguage = track.language.toLowerCase().replaceAll('_', '-')
  const language = rawLanguage.replace(/^ai-/, '').replace(/-orig$/, '')
  const simplifiedChinese = ['zh-hans', 'zh-cn', 'zh-sg'].some(code => language === code || language.startsWith(`${code}-`))
  const genericChinese = ['zh', 'cmn', 'zho', 'chi'].includes(language)
  const traditionalChinese = ['zh-hant', 'zh-tw', 'zh-hk', 'zh-mo'].some(code => language === code || language.startsWith(`${code}-`))
  const automatic = track.source === 'ai' || track.automatic || rawLanguage.startsWith('ai-')
  if (simplifiedChinese && !automatic) return 0
  if (genericChinese && !automatic && !rawLanguage.startsWith('ai-')) return 1
  if (automatic && (simplifiedChinese || genericChinese)) return 2
  if (traditionalChinese) return 3
  if (language === 'en' || language.startsWith('en-')) return automatic ? 5 : 4
  return 6
}

export function useSubtitles(videoId: string, source: 'bilibili' | 'youtube' | 'podcast' | 'local' = 'bilibili') {
  const [platform, setPlatform] = useState<SubtitleDocument | null>(null)
  const [saved, setSaved] = useState<SavedSubtitle[]>([])
  const [origin, setOrigin] = useState<'platform' | 'saved'>('platform')
  const [loading, setLoading] = useState(false)
  const [localLoading, setLocalLoading] = useState(true)
  const [localKnown, setLocalKnown] = useState(false)
  const [pending, setPending] = useState(false)
  const [error, setError] = useState('')
  const [localError, setLocalError] = useState('')
  const [writeError, setWriteError] = useState('')
  const [notice, setNotice] = useState('')
  const [languageRead, setLanguageRead] = useState<{ language: string; status: 'loading' | 'loaded' | 'error'; error?: string } | null>(null)
  const controller = useRef<AbortController | null>(null)
  const localReader = useRef<AbortController | null>(null)
  const mutation = useRef<AbortController | null>(null)
  const contentId = source === 'podcast' || source === 'local' ? videoId : `${source}:${videoId}`

  const read = useCallback(async (language?: string, reuse = false, keepSaved = false, fallbackSaved: SavedSubtitle[] = []) => {
    controller.current?.abort()
    const current = new AbortController()
    controller.current = current
    setLoading(true)
    setError('')
    if (language) setLanguageRead({ language, status: 'loading' })
    else setLanguageRead(null)
    try {
      const query = source === 'youtube' ? 'https://www.youtube.com/watch?v=' + videoId : videoId
      const endpoint = source === 'local' ? `/subtitles/local-media?contentId=${encodeURIComponent(contentId)}` : source === 'podcast' ? `/subtitles/podcast?contentId=${encodeURIComponent(contentId)}` + (!reuse ? '&refresh=1' : '') : `/subtitles/${source}?q=${encodeURIComponent(query)}` + (language ? '&language=' + encodeURIComponent(language) : '')
      if (!reuse) clearSubtitleCache(videoId)
      // Absence can change after publication or login. Metadata, including a
      // previous "none", must never stand in for a fresh platform body read.
      const data = await request<SubtitleDocument>(endpoint, { signal: current.signal })
      if (!current.signal.aborted) {
        cacheSubtitles(endpoint, data)
        setPlatform(previous => mergeSubtitleRead(previous, data, language))
        setOrigin(keepSaved || preferSavedSubtitles(fallbackSaved, data) ? 'saved' : 'platform'); setNotice('')
        if (language) {
          const loaded = data.tracks.some(track => track.language === language)
          setLanguageRead({ language, status: loaded ? 'loaded' : 'error', ...(loaded ? {} : { error: data.errorMessage || '这条字幕正文暂时无法读取。' }) })
        }
        if (data.tracks.length > 0) {
          try {
            const local = await request<{ tracks: SavedSubtitle[] }>(`/saved-subtitles?contentId=${encodeURIComponent(contentId)}`, { signal: current.signal })
            if (!current.signal.aborted) { setSaved(local.tracks); setLocalKnown(true); setLocalError('') }
          } catch (cause) {
            if (!current.signal.aborted) {
              setLocalKnown(false)
              setLocalError(cause instanceof Error ? cause.message : '本机字幕暂时无法读取。')
            }
          }
        }
      }
    } catch (cause) {
      if (!current.signal.aborted) {
        if (fallbackSaved.length) setOrigin('saved')
        const message = cause instanceof Error ? cause.message : '暂时无法获取字幕，请重试。'
        setError(message)
        if (language) setLanguageRead({ language, status: 'error', error: message })
      }
    } finally {
      if (!current.signal.aborted) setLoading(false)
    }
  }, [videoId, source, contentId])

  const readSaved = useCallback(async (): Promise<SavedSubtitle[] | null | undefined> => {
    localReader.current?.abort()
    const current = new AbortController()
    localReader.current = current
    setLocalLoading(true)
    setLocalKnown(false)
    setLocalError('')
    try {
      const result = await request<{ tracks: SavedSubtitle[] }>(`/saved-subtitles?contentId=${encodeURIComponent(contentId)}`, { signal: current.signal })
      if (current.signal.aborted) return undefined
      setSaved(result.tracks)
      setLocalKnown(true)
      setWriteError('')
      return result.tracks
    } catch (cause) {
      if (current.signal.aborted) return undefined
      setLocalError(cause instanceof Error ? cause.message : '本机字幕暂时无法读取。')
      return null
    } finally {
      if (!current.signal.aborted) setLocalLoading(false)
    }
  }, [contentId])

  useEffect(() => {
    let active = true
    void readSaved().then(values => {
      if (!active || values === undefined) return
      if (values?.length) setOrigin('saved')
      void read(undefined, true, false, values ?? [])
    })
    return () => { active = false; controller.current?.abort(); localReader.current?.abort(); mutation.current?.abort() }
  }, [read, readSaved])

  const useSaved = () => { controller.current?.abort(); setLoading(false); setOrigin('saved'); setError(''); setNotice('') }
  const reloadSaved = async () => { if (mutation.current) return; const values = await readSaved(); if (values?.length) useSaved() }
  const cancel = () => { controller.current?.abort(); localReader.current?.abort(); setLoading(false); setLocalLoading(false) }

  async function save(track: SubtitleTrack, selected = false) {
    if (!localKnown || localLoading || mutation.current) return
    const current = new AbortController()
    mutation.current = current
    setPending(true); setWriteError(''); setNotice('')
    const revision = saved.find(value => value.track.language === track.language)?.revision ?? 0
    try {
      const result = await request<SavedSubtitle>(`/saved-subtitles/${encodeURIComponent(contentId)}/${encodeURIComponent(track.language)}`, {
        method: 'PUT', body: JSON.stringify({ track, revision, selected }), signal: current.signal,
      })
      if (!current.signal.aborted) {
        setSaved(previous => [...previous.filter(value => value.track.language !== track.language).map(value => selected ? { ...value, selected: false } : value), result].sort((a, b) => a.track.language.localeCompare(b.track.language)))
        setNotice('这份字幕已保存到本机。')
      }
    } catch (cause) {
      if (!current.signal.aborted) { setWriteError(cause instanceof Error ? cause.message : '字幕未保存。'); setLocalKnown(false) }
    } finally { if (!current.signal.aborted) setPending(false); mutation.current = null }
  }

  async function remove(language: string): Promise<boolean> {
    const value = saved.find(candidate => candidate.track.language === language)
    if (!localKnown || localLoading || !value || mutation.current) return false
    const current = new AbortController()
    mutation.current = current
    setPending(true); setWriteError(''); setNotice('')
    try {
      await request(`/saved-subtitles/${encodeURIComponent(contentId)}/${encodeURIComponent(language)}?revision=${value.revision}`, { method: 'DELETE', signal: current.signal })
      if (current.signal.aborted) return false
      setSaved(previous => previous.filter(candidate => candidate.track.language !== language))
      setNotice('已移除这份本机字幕。')
      return true
    } catch (cause) {
      if (!current.signal.aborted) { setWriteError(cause instanceof Error ? cause.message : '字幕未移除。'); setLocalKnown(false) }
      return false
    } finally { if (!current.signal.aborted) setPending(false); mutation.current = null }
  }

  const document: SubtitleDocument | null = origin === 'platform' ? platform : saved.length ? {
    ...(platform ?? {}), videoId, part: 1, status: platform?.status ?? 'available', tracks: saved.map(value => value.track),
  } : null
  return { document, platformDocument: platform, saved, origin, loading: loading || localLoading, localLoading, localKnown, pending, error, localError, writeError, notice, languageRead, read, cancel, save, remove, useSaved, reloadSaved }
}
