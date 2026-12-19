import type { SubtitleDocument, SubtitleTrack } from '../../shared/api/types'

function mergeTracks(previous: SubtitleTrack[], incoming: SubtitleTrack[]) {
  if (!incoming.length) return previous
  const automatic = (track: SubtitleTrack) => track.automatic || track.source === 'ai'
  return [...previous.filter(track => !incoming.some(value => value.language === track.language && automatic(value) === automatic(track) && Boolean(value.translated) === Boolean(track.translated) && value.sourceLanguage === track.sourceLanguage)), ...incoming]
}

// A language read updates its status as well as its body. Other languages may
// remain available as a fallback, but captions never cross video/part identity.
export function mergeSubtitleRead(previous: SubtitleDocument | null, incoming: SubtitleDocument, language?: string): SubtitleDocument {
  if (!language || !previous || previous.videoId !== incoming.videoId || previous.part !== incoming.part) return incoming
  const oldPart = previous.parts?.find(part => part.page === previous.part)
  const newPart = incoming.parts?.find(part => part.page === incoming.part)
  if (oldPart && newPart && oldPart.cid !== newPart.cid) return incoming
  return {
    ...previous,
    ...incoming,
    errorCode: incoming.errorCode,
    errorMessage: incoming.errorMessage,
    languages: incoming.languages?.length ? incoming.languages : previous.languages,
    tracks: mergeTracks(previous.tracks, incoming.tracks),
    parts: previous.parts?.map(part => {
      const update = incoming.parts?.find(value => value.page === part.page && value.cid === part.cid)
      return update ? {
        ...part,
        ...update,
        errorCode: update.errorCode,
        errorMessage: update.errorMessage,
        aiMismatch: update.aiMismatch,
        languages: update.languages.length ? update.languages : part.languages,
        tracks: mergeTracks(part.tracks, update.tracks),
      } : part
    }) ?? incoming.parts,
  }
}
