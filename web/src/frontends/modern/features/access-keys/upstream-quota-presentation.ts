export function upstreamQuotaState(status: string): string {
  if (status.startsWith('last_trusted')) return 'accessKeys.upstreamLastTrusted'
  if (status === 'current') return 'accessKeys.upstreamCurrent'
  if (status === 'zero_share') return 'accessKeys.upstreamZero'
  if (status === 'waiting_for_aligned_window') return 'accessKeys.upstreamAligning'
  if (status === 'settling_previous_window') return 'accessKeys.upstreamSettling'
  return 'accessKeys.upstreamWaiting'
}
