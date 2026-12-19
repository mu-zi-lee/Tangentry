import { expect, test } from './e2e'
import { openSubtitleSettings } from './subtitle-settings'
import type { ContentItem, SubtitleTrack } from '../src/shared/api/types'

function video(id: string): ContentItem {
  return { id: `youtube:${id}`, platform: 'youtube', platformId: id, kind: 'video', title: 'Subtitle refresh fixture', author: 'Fixture', authorId: '', url: `https://www.youtube.com/watch?v=${id}`, thumbnailUrl: '', description: '', durationSeconds: 60, publishedAt: 1720000000 }
}

function caption(text: string, language = 'en'): SubtitleTrack {
  return { language, label: language, automatic: false, source: 'youtube', cues: [{ start: 0, end: 5, text }] }
}

for (const source of ['bilibili', 'youtube'] as const) {
for (const savedCapture of [false, true]) {
test(`${source} same-language AI does not displace readable CC or duplicate the language option${savedCapture ? ' with an unselected saved AI copy' : ''}`, async ({ page, request }) => {
  await page.addInitScript(() => localStorage.setItem('tangentry-translation-language', 'en'))
  const id = source === 'bilibili' ? savedCapture ? 'BVsamelan002' : 'BVsamelan001' : savedCapture ? 'Samelang002' : 'Samelang001'
  const language = source === 'bilibili' ? 'zh-Hans' : 'en'
  const item: ContentItem = { ...video(id), id: `${source}:${id}`, platform: source, platformId: id, url: source === 'bilibili' ? `https://www.bilibili.com/video/${id}/` : `https://www.youtube.com/watch?v=${id}` }
  const cc = { ...caption('Readable same-language manual CC', language), source: source === 'bilibili' ? 'cc' as const : 'youtube' as const }
  const ai = { ...caption('Same-language automatic fallback', language), automatic: true, source: source === 'bilibili' ? 'ai' as const : 'youtube' as const }
  const languages = [cc, ai].map(track => ({ ...track, hasUrl: true }))
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  if (savedCapture) expect((await request.put(`/api/saved-subtitles/${encodeURIComponent(item.id)}/${language}`, { data: { track: ai, revision: 0 } })).ok()).toBe(true)
  let reads = 0
  await page.route(`**/api/subtitles/${source}?**`, route => {
    reads++
    const partial = reads === 2
    const tracks = partial ? [ai] : [{ ...cc, cues: [{ start: 0, end: 5, text: reads > 2 ? 'Fresh same-language CC' : cc.cues[0].text }] }, ai].reverse()
    const status = partial ? 'error' : source === 'bilibili' ? 'cc' : 'available'
    const error = partial ? { errorMessage: 'Same-language preferred CC remains unavailable' } : {}
    const parts = source === 'bilibili' ? [{ cid: 111, page: 1, status, ...error, tracks, languages }] : undefined
    return route.fulfill({ json: { videoId: id, part: 1, status, ...error, tracks, languages, parts } })
  })
  await page.goto(source === 'bilibili' ? '/reader?video=' + id : '/reader?contentId=' + encodeURIComponent(item.id))
  const cues = page.getByRole('list', { name: '字幕段落' })
  const select = page.getByLabel('字幕语言', { exact: true })
  await expect(cues).toContainText(cc.cues[0].text)
  await expect(cues).not.toContainText(ai.cues[0].text)
  await expect(select.locator('option')).toHaveCount(1)
  await expect(select.locator('option:checked')).not.toContainText('自动')
  expect(reads).toBe(1)
  if (source !== 'bilibili') return
  await select.selectOption(language)
  await openSubtitleSettings(page, 'source')
  await page.getByRole('button', { name: '重新获取字幕', exact: true }).click()
  await expect.poll(() => reads).toBe(2)
  await expect(cues).toContainText(cc.cues[0].text)
  await expect(page.getByRole('status').filter({ hasText: 'Same-language preferred CC remains unavailable' })).toBeVisible()
  await page.getByRole('button', { name: '重新获取字幕', exact: true }).click()
  await expect(cues).toContainText('Fresh same-language CC')
  await expect(cues).not.toContainText(cc.cues[0].text)
  await expect(page.getByRole('status').filter({ hasText: 'Same-language preferred CC remains unavailable' })).toHaveCount(0)
  expect(reads).toBe(3)
})
}
}

test('fresh platform captions supersede an unselected saved copy and local refresh remains explicit', async ({ page, request }) => {
  const item = video('Refresh0001')
  const old = caption('Old saved platform captions')
  const fresh = caption('Fresh platform captions')
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  expect((await request.put(`/api/saved-subtitles/${encodeURIComponent(item.id)}/en`, { data: { track: old, revision: 0 } })).ok()).toBe(true)
  let reads = 0
  await page.route('**/api/subtitles/youtube?**', route => {
    reads++
    return route.fulfill({ json: { videoId: item.platformId, part: 1, status: 'available', tracks: [fresh], languages: [fresh] } })
  })
  await page.goto('/reader?contentId=' + encodeURIComponent(item.id))
  const cues = page.getByRole('list', { name: '字幕段落' })
  await expect(cues).toContainText(fresh.cues[0].text)
  await expect(cues).not.toContainText(old.cues[0].text)
  await openSubtitleSettings(page, 'source')
  await page.getByLabel('读取字幕来源').selectOption('saved')
  await expect(cues).toContainText(old.cues[0].text)
  await page.getByRole('button', { name: '重新获取字幕', exact: true }).click()
  await expect(cues).toContainText(fresh.cues[0].text)
  expect(reads).toBe(2)
  const { tracks } = await (await request.get('/api/saved-subtitles?contentId=' + encodeURIComponent(item.id))).json()
  expect(tracks[0].track).toEqual(old)
})

test('a saved-list refresh failure does not turn a successful platform read into a platform error', async ({ page, request }) => {
  await page.addInitScript(() => localStorage.setItem('tangentry-translation-language', 'en'))
  const item = video('Refresh0005')
  const fresh = caption('Fresh platform captions remain available after local failure')
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  let localReads = 0
  await page.route('**/api/saved-subtitles?**', route => {
    localReads++
    return localReads === 1
      ? route.fulfill({ json: { tracks: [] } })
      : route.fulfill({ status: 503, json: { message: 'Local subtitle index unavailable fixture' } })
  })
  let platformReads = 0
  await page.route('**/api/subtitles/youtube?**', route => {
    platformReads++
    return route.fulfill({ json: { videoId: item.platformId, part: 1, status: 'available', tracks: [fresh], languages: [fresh] } })
  })
  await page.goto('/reader?contentId=' + encodeURIComponent(item.id))
  await expect(page.getByRole('list', { name: '字幕段落' })).toContainText(fresh.cues[0].text)
  await expect(page.getByRole('alert')).toContainText('本机保存暂不可用，平台字幕仍可读取。')
  await expect(page.getByRole('alert')).not.toContainText('下方保留上一次获取的结果。')
  await openSubtitleSettings(page, 'source')
  await expect(page.getByRole('button', { name: '保存此语言到本机', exact: true })).toBeDisabled()
  await expect(page.getByRole('button', { name: '重新获取字幕', exact: true })).toBeEnabled()
  expect(platformReads).toBe(1)
  expect(localReads).toBe(2)
})

test('refresh after manual language selection replaces the displayed body and preserves that language', async ({ page, request }) => {
  const item = video('Refresh0002')
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  let refreshed = false
  let requestedLanguage: string | null = null
  await page.route('**/api/subtitles/youtube?**', route => {
    requestedLanguage = new URL(route.request().url()).searchParams.get('language')
    const english = caption(refreshed ? 'Updated manually selected English' : 'Original selected English')
    const chinese = caption('Default Chinese', 'zh-Hans')
    return route.fulfill({ json: { videoId: item.platformId, part: 1, status: 'available', tracks: refreshed ? [english] : [chinese, english], languages: [chinese, english] } })
  })
  await page.goto('/reader?contentId=' + encodeURIComponent(item.id))
  await expect(page.getByRole('list', { name: '字幕段落' })).toContainText('Default Chinese')
  await page.getByLabel('字幕语言', { exact: true }).selectOption('en')
  await expect(page.getByRole('list', { name: '字幕段落' })).toContainText('Original selected English')
  await expect.poll(async () => {
    const { tracks } = await (await request.get('/api/saved-subtitles?contentId=' + encodeURIComponent(item.id))).json()
    return tracks.find((value: { selected?: boolean }) => value.selected)?.track.language
  }).toBe('en')
  refreshed = true
  await openSubtitleSettings(page, 'source')
  await page.getByRole('button', { name: '重新获取字幕', exact: true }).click()
  await expect(page.getByRole('list', { name: '字幕段落' })).toContainText('Updated manually selected English')
  await expect(page.getByRole('list', { name: '字幕段落' })).not.toContainText('Original selected English')
  expect(requestedLanguage).toBe('en')
  await expect(page.getByLabel('字幕语言', { exact: true })).toHaveValue('en')
})

test('reopening a previously captionless video rechecks the platform instead of reusing negative cache', async ({ page, request }) => {
  const item = video('Refresh0003')
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  let reads = 0
  await page.route('**/api/subtitles/youtube?**', route => {
    reads++
    return route.fulfill({ json: { videoId: item.platformId, part: 1, status: reads === 1 ? 'none' : 'available', tracks: reads === 1 ? [] : [caption('Published after first lookup')] } })
  })
  await page.goto('/reader?contentId=' + encodeURIComponent(item.id))
  await expect(page.locator('.subtitle-reader')).toContainText('暂无可用')
  await page.reload()
  await expect(page.getByRole('list', { name: '字幕段落' })).toContainText('Published after first lookup')
  expect(reads).toBe(2)
})

test('platform metadata does not override the backend-selected readable YouTube track', async ({ page, request }) => {
  await page.addInitScript(() => localStorage.setItem('tangentry-translation-language', 'en'))
  const item = video('Refresh0004')
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  let reads = 0
  await page.route('**/api/subtitles/youtube?**', route => {
    reads++
    const english = caption('Readable manual English')
    const chinese = { language: 'zh-Hans', label: 'Chinese auto', automatic: true, source: 'youtube', hasUrl: true }
    return route.fulfill({ json: { videoId: item.platformId, part: 1, status: 'available', tracks: [english], languages: [chinese, english] } })
  })
  await page.goto('/reader?contentId=' + encodeURIComponent(item.id))
  await expect(page.getByRole('list', { name: '字幕段落' })).toContainText('Readable manual English')
  await expect(page.getByLabel('字幕语言', { exact: true })).toHaveValue('en')
  expect(reads).toBe(1)
})

test('Bilibili refresh replaces saved AI with recovered CC on the first refresh', async ({ page, request }) => {
  const id = 'BVrefresh001'
  const item: ContentItem = { ...video(id), id: `bilibili:${id}`, platform: 'bilibili', platformId: id, title: 'Bilibili caption priority fixture', url: `https://www.bilibili.com/video/${id}/` }
  const old = { ...caption('Previous AI platform copy', 'ai-zh'), automatic: true, source: 'ai' }
  const fresh = { ...caption('Recovered preferred Chinese CC', 'zh-Hans'), source: 'cc' }
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  expect((await request.put(`/api/saved-subtitles/${encodeURIComponent(item.id)}/ai-zh`, { data: { track: old, revision: 0 } })).ok()).toBe(true)
  let reads = 0
  await page.route('**/api/subtitles/bilibili?**', route => {
    reads++
    const tracks = reads === 1 ? [old] : [fresh, old]
    const languages = tracks.map(track => ({ ...track, hasUrl: true }))
    return route.fulfill({ json: { videoId: id, part: 1, status: reads === 1 ? 'ai' : 'cc', tracks, languages, parts: [{ cid: 111, page: 1, status: reads === 1 ? 'ai' : 'cc', tracks, languages }] } })
  })
  await page.goto('/reader?video=' + id)
  const cues = page.getByRole('list', { name: '字幕段落' })
  await expect(cues).toContainText(old.cues[0].text)
  await openSubtitleSettings(page, 'source')
  await page.getByRole('button', { name: '重新获取字幕', exact: true }).click()
  await expect(cues).toContainText(fresh.cues[0].text)
  await expect(cues).not.toContainText(old.cues[0].text)
  await expect(page.getByLabel('字幕语言', { exact: true })).toHaveValue('zh-Hans')
  expect(reads).toBe(2)
  const { tracks } = await (await request.get('/api/saved-subtitles?contentId=' + encodeURIComponent(item.id))).json()
  expect(tracks.find((value: { track: SubtitleTrack }) => value.track.language === old.language)?.track).toEqual(old)
})

test('Bilibili first load shows recovered CC without a refresh or stale saved AI override', async ({ page, request }) => {
  const id = 'BVfirstcc001'
  const item: ContentItem = { ...video(id), id: `bilibili:${id}`, platform: 'bilibili', platformId: id, title: 'Bilibili first read fixture', url: `https://www.bilibili.com/video/${id}/` }
  const old = { ...caption('Stale saved AI from previous read', 'ai-zh'), automatic: true, source: 'ai' }
  const preferred = { ...caption('Preferred CC recovered on the first read', 'zh-Hans'), source: 'yt-dlp' }
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  expect((await request.put(`/api/saved-subtitles/${encodeURIComponent(item.id)}/ai-zh`, { data: { track: old, revision: 0 } })).ok()).toBe(true)
  let reads = 0
  await page.route('**/api/subtitles/bilibili?**', route => {
    reads++
    const tracks = [preferred, old]
    const languages = tracks.map(track => ({ ...track, hasUrl: true }))
    return route.fulfill({ json: { videoId: id, part: 1, status: 'cc', tracks, languages, parts: [{ cid: 111, page: 1, status: 'cc', tracks, languages }] } })
  })
  await page.goto('/reader?video=' + id)
  const cues = page.getByRole('list', { name: '字幕段落' })
  await expect(cues).toContainText(preferred.cues[0].text)
  await expect(cues).not.toContainText(old.cues[0].text)
  await expect(page.getByLabel('字幕语言', { exact: true })).toHaveValue('zh-Hans')
  expect(reads).toBe(1)
  const { tracks } = await (await request.get('/api/saved-subtitles?contentId=' + encodeURIComponent(item.id))).json()
  expect(tracks.find((value: { track: SubtitleTrack }) => value.track.language === old.language)?.track).toEqual(old)
})

test('Bilibili first load uses current platform AI without overwriting an unselected stale CC capture', async ({ page, request }) => {
  const id = 'BVstalec0001'
  const item: ContentItem = { ...video(id), id: `bilibili:${id}`, platform: 'bilibili', platformId: id, url: `https://www.bilibili.com/video/${id}/` }
  const old: SubtitleTrack = { ...caption('Old CC capture with a different timeline', 'zh-Hans'), source: 'cc', cues: [{ start: 10, end: 1500, text: 'Old CC capture with a different timeline' }] }
  const fresh: SubtitleTrack = { ...caption('Current platform AI captions', 'ai-zh'), source: 'ai', automatic: true }
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  expect((await request.put(`/api/saved-subtitles/${encodeURIComponent(item.id)}/zh-Hans`, { data: { track: old, revision: 0 } })).ok()).toBe(true)
  let reads = 0
  await page.route('**/api/subtitles/bilibili?**', route => {
    reads++
    const tracks = [fresh]
    const languages = tracks.map(track => ({ ...track, hasUrl: true }))
    return route.fulfill({ json: { videoId: id, part: 1, status: 'ai', tracks, languages, parts: [{ cid: 111, page: 1, status: 'ai', tracks, languages }] } })
  })
  await page.goto('/reader?video=' + id)
  const cues = page.getByRole('list', { name: '字幕段落' })
  await expect(cues).toContainText(fresh.cues[0].text)
  await expect(cues).not.toContainText(old.cues[0].text)
  await expect(page.getByLabel('字幕语言', { exact: true })).toHaveValue('ai-zh')
  expect(reads).toBe(1)
  const { tracks } = await (await request.get('/api/saved-subtitles?contentId=' + encodeURIComponent(item.id))).json()
  const captured = tracks.find((value: { track: SubtitleTrack }) => value.track.language === old.language)
  expect(captured.track).toEqual(old)
  expect(captured.revision).toBe(1)
  expect(Boolean(captured.selected)).toBe(false)
  await openSubtitleSettings(page, 'source')
  await page.getByLabel('读取字幕来源').selectOption('saved')
  await page.getByLabel('字幕语言', { exact: true }).selectOption('zh-Hans')
  await expect(cues).toContainText(old.cues[0].text)
  expect(reads).toBe(1)
})

for (const [failureStatus, id] of [['rate_limited', 'BVpartial001'], ['error', 'BVpartial002']] as const) {
test(`Bilibili keeps a readable AI body visible with a ${failureStatus} preferred CC warning and refresh recovers CC`, async ({ page, request }) => {
  await page.addInitScript(() => localStorage.setItem('tangentry-translation-language', 'en'))
  const item: ContentItem = { ...video(id), id: `bilibili:${id}`, platform: 'bilibili', platformId: id, url: `https://www.bilibili.com/video/${id}/` }
  const ai = { ...caption('Readable AI while CC recovery is restricted', 'ai-zh'), automatic: true, source: 'ai' }
  const cc = { ...caption('Preferred CC after the restriction clears', 'zh-Hans'), source: 'cc' }
  const languages = [cc, ai].map(track => ({ ...track, hasUrl: true }))
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  let reads = 0
  await page.route('**/api/subtitles/bilibili?**', route => {
    reads++
    const tracks = reads === 1 ? [ai] : [cc, ai]
    const status = reads === 1 ? failureStatus : 'cc'
    const error = reads === 1 ? { ...(failureStatus === 'rate_limited' ? { errorCode: 429 } : {}), errorMessage: 'Preferred CC recovery failed fixture' } : {}
    return route.fulfill({ json: { videoId: id, part: 1, status, ...error, tracks, languages, parts: [{ cid: 111, page: 1, status, ...error, tracks, languages }] } })
  })
  await page.goto('/reader?video=' + id)
  const cues = page.getByRole('list', { name: '字幕段落' })
  await expect(cues).toContainText(ai.cues[0].text)
  await expect(page.getByLabel('字幕语言', { exact: true })).toHaveValue('ai-zh')
  await expect(page.getByRole('status').filter({ hasText: 'Preferred CC recovery failed fixture' })).toBeVisible()
  await openSubtitleSettings(page, 'source')
  await page.getByRole('button', { name: '字幕来源详情', exact: true }).click()
  await expect(page.getByLabel('各分 P 字幕状态')).toContainText('Preferred CC recovery failed fixture')
  expect(reads).toBe(1)
  await page.getByRole('button', { name: failureStatus === 'rate_limited' ? '稍后重试' : '重试', exact: true }).click()
  await expect(cues).toContainText(cc.cues[0].text)
  await expect(cues).not.toContainText(ai.cues[0].text)
  await expect(page.getByLabel('字幕语言', { exact: true })).toHaveValue('zh-Hans')
  await page.getByRole('button', { name: '字幕来源详情', exact: true }).click()
  await expect(page.getByLabel('各分 P 字幕状态')).not.toContainText('Preferred CC recovery failed fixture')
  await expect(page.getByRole('status').filter({ hasText: 'Preferred CC recovery failed fixture' })).toHaveCount(0)
  expect(reads).toBe(2)
})
}

for (const { source, retry, id } of [
  { source: 'bilibili', retry: 'main', id: 'BVreaderr001' },
  { source: 'bilibili', retry: 'part-detail', id: 'BVreaderr002' },
  { source: 'youtube', retry: 'document', id: 'Readerr0001' },
] as const) {
test(`${source} selected-language failure stays visible and ${retry} retry reads that same language`, async ({ page, request }) => {
  await page.addInitScript(() => localStorage.setItem('tangentry-translation-language', 'en'))
  const item: ContentItem = { ...video(id), id: `${source}:${id}`, platform: source, platformId: id, url: source === 'bilibili' ? `https://www.bilibili.com/video/${id}/` : `https://www.youtube.com/watch?v=${id}` }
  const ai = { ...caption('Readable fallback AI', source === 'bilibili' ? 'ai-zh' : 'en'), automatic: true, source: source === 'bilibili' ? 'ai' : 'youtube' }
  const cc = { ...caption('CC recovered after an explicit language retry', 'zh-Hans'), source: source === 'bilibili' ? 'cc' : 'youtube' }
  const languages = [cc, ai].map(track => ({ ...track, hasUrl: true }))
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  const reads: (string | null)[] = []
  await page.route(`**/api/subtitles/${source}?**`, route => {
    const language = new URL(route.request().url()).searchParams.get('language')
    reads.push(language)
    const failed = language === 'zh-Hans' && reads.length === 2
    const tracks = failed ? [] : language === 'zh-Hans' ? [cc] : [ai]
    const status = failed ? 'rate_limited' : source === 'youtube' ? 'available' : language === 'zh-Hans' ? 'cc' : 'ai'
    const error = failed ? { errorCode: 429, errorMessage: 'Selected CC body rate limit fixture' } : {}
    const parts = source === 'bilibili' ? [{ cid: 111, page: 1, status, ...error, tracks, languages }] : undefined
    return route.fulfill({ json: { videoId: id, part: 1, status, ...error, tracks, languages, parts } })
  })
  await page.goto(source === 'bilibili' ? '/reader?video=' + id : '/reader?contentId=' + encodeURIComponent(item.id))
  await expect(page.getByRole('list', { name: '字幕段落' })).toContainText(ai.cues[0].text)
  await page.getByLabel('字幕语言', { exact: true }).selectOption('zh-Hans')
  await expect(page.getByRole('alert')).toContainText('Selected CC body rate limit fixture')
  expect(reads).toEqual([null, 'zh-Hans'])
  await openSubtitleSettings(page, 'source')
  if (source === 'bilibili') {
    await page.getByRole('button', { name: '字幕来源详情', exact: true }).click()
    await expect(page.getByLabel('各分 P 字幕状态')).toContainText('Selected CC body rate limit fixture')
  }
  await page.getByRole('button', { name: retry === 'main' ? '重新获取字幕' : '稍后重试', exact: true }).click()
  await expect.poll(() => reads).toEqual([null, 'zh-Hans', 'zh-Hans'])
  await expect(page.getByRole('list', { name: '字幕段落' })).toContainText(cc.cues[0].text)
  await expect(page.getByRole('alert')).toHaveCount(0)
  await expect(page.getByLabel('字幕语言', { exact: true })).toHaveValue('zh-Hans')
  expect(reads).toEqual([null, 'zh-Hans', 'zh-Hans'])
})
}

test('podcast refresh requests platform while keeping an edited local transcript intact', async ({ page, request }) => {
  const id = '686000000000000000000001'
  const item: ContentItem = { ...video(id), id: `xiaoyuzhou:${id}`, platform: 'xiaoyuzhou', platformId: id, kind: 'audio', title: 'Podcast refresh fixture', url: `https://www.xiaoyuzhoufm.com/episode/${id}` }
  const old = { ...caption('Edited local podcast transcript', 'zh-Hans'), source: undefined }
  const fresh = { ...old, cues: [{ start: 0, end: 5, text: 'Fresh official podcast transcript' }] }
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  expect((await request.put(`/api/saved-subtitles/${encodeURIComponent(item.id)}/zh-Hans`, { data: { track: old, revision: 0, selected: true } })).ok()).toBe(true)
  const refreshes: (string | null)[] = []
  await page.route('**/api/subtitles/podcast?**', route => {
    refreshes.push(new URL(route.request().url()).searchParams.get('refresh'))
    return route.fulfill({ json: { videoId: item.id, part: 1, status: 'available', tracks: refreshes.length === 1 ? [old] : [fresh] } })
  })
  await page.goto('/reader?contentId=' + encodeURIComponent(item.id))
  const cues = page.getByRole('list', { name: '字幕段落' })
  await expect(cues).toContainText(old.cues[0].text)
  await openSubtitleSettings(page, 'source')
  await page.getByRole('button', { name: '重新获取字幕', exact: true }).click()
  await expect.poll(() => refreshes.length).toBe(2)
  expect(refreshes).toEqual([null, '1'])
  await expect(cues).toContainText(fresh.cues[0].text)
  await expect(cues).not.toContainText(old.cues[0].text)
  const { tracks } = await (await request.get('/api/saved-subtitles?contentId=' + encodeURIComponent(item.id))).json()
  expect(tracks[0].track.cues[0].text).toBe(old.cues[0].text)
  expect(tracks[0].selected).toBe(true)
})

test('YouTube restriction stays visible and the saved platform copy remains readable', async ({ page, request }) => {
  const item = video('Refresh0005')
  const saved = caption('Available offline after rate limit')
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  expect((await request.put(`/api/saved-subtitles/${encodeURIComponent(item.id)}/en`, { data: { track: saved, revision: 0 } })).ok()).toBe(true)
  await page.route('**/api/subtitles/youtube?**', route => route.fulfill({ status: 429, json: { code: 'subtitles_restricted', message: 'Platform subtitle rate limit fixture' } }))
  await page.goto('/reader?contentId=' + encodeURIComponent(item.id))
  await expect(page.getByRole('list', { name: '字幕段落' })).toContainText(saved.cues[0].text)
  await expect(page.locator('.subtitle-reader')).toContainText('Platform subtitle rate limit fixture')
  const { tracks } = await (await request.get('/api/saved-subtitles?contentId=' + encodeURIComponent(item.id))).json()
  expect(tracks[0].track).toEqual(saved)
})

test('saved subtitles display before a slow platform request finishes', async ({ page, request }) => {
  const item = video('Refresh0006')
  const saved = caption('Local captions available while platform waits')
  expect((await request.post('/api/library', { data: item })).ok()).toBe(true)
  expect((await request.put(`/api/saved-subtitles/${encodeURIComponent(item.id)}/en`, { data: { track: saved, revision: 0 } })).ok()).toBe(true)
  let release!: () => void
  const gate = new Promise<void>(resolve => { release = resolve })
  await page.route('**/api/subtitles/youtube?**', async route => {
    await gate
    await route.fulfill({ json: { videoId: item.platformId, part: 1, status: 'none', tracks: [] } })
  })
  try {
    await page.goto('/reader?contentId=' + encodeURIComponent(item.id))
    await expect(page.getByRole('list', { name: '字幕段落' })).toContainText(saved.cues[0].text)
    await expect(page.locator('.subtitle-reader')).toContainText('正在获取已有字幕')
  } finally { release() }
  await expect(page.locator('.subtitle-reader')).not.toContainText('正在获取已有字幕')
})

test('subtitle retrieval failure does not start automatic transcription during real playback', async ({ page, request }) => {
  const response = await request.post('/api/downloads', { data: { url: 'BVplayer0000', title: 'Subtitle failure fixture', maxHeight: 720 } })
  expect(response.status()).toBe(202)
  const job = await response.json()
  await expect.poll(async () => {
    const { jobs } = await (await request.get('/api/downloads')).json()
    return jobs.find((value: { id: string }) => value.id === job.id)?.state
  }, { timeout: 10000 }).toBe('completed')
  let automaticStarts = 0
  let sessionReads = 0
  await page.route('**/api/subtitles/bilibili?**', route => route.fulfill({ status: 502, json: { code: 'subtitles_unavailable', message: 'Subtitle retrieval failed fixture' } }))
  await page.route('**/api/transcription/automatic?**', route => { sessionReads++; return route.fulfill({ json: { session: null } }) })
  await page.route('**/api/transcription/automatic', route => { automaticStarts++; return route.fulfill({ status: 503, json: { code: 'fixture', message: 'Unexpected automatic start' } }) })
  await page.goto('/reader?video=BVplayer0000')
  await expect(page.locator('.subtitle-reader')).toContainText('Subtitle retrieval failed fixture')
  const player = page.getByLabel('本地视频播放器', { exact: true })
  await expect.poll(() => player.evaluate((node: HTMLVideoElement) => node.readyState)).toBeGreaterThanOrEqual(1)
  await player.evaluate(async (node: HTMLVideoElement) => { node.muted = true; await node.play() })
  await expect.poll(() => player.evaluate((node: HTMLVideoElement) => node.currentTime)).toBeGreaterThan(1.5)
  await player.evaluate((node: HTMLVideoElement) => node.pause())
  expect(automaticStarts).toBe(0)
  expect(sessionReads).toBe(1)
})
