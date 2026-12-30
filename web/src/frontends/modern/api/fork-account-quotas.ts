import type { ApiClient } from '@shared/http/client'
import { InvalidResponseError } from '@shared/http/errors'
import { credentialStates, type CredentialRow } from './group-detail'
import { readObservation, type ResetCreditKind } from './credential-observation'
import { boolean, integer, list, oneOf, record, text } from './response'
import { maskedAccountLabel } from '../features/account-quotas/data'
import { readUpstreamEvidence, type UpstreamEvidence } from './access-keys'

export const accountQuotasKey = ['modern', 'fork-account-quotas'] as const
export const accountQuotasPageSize = 100
export type AccountQuotaCredential = Pick<
  CredentialRow,
  | 'id'
  | 'name'
  | 'label'
  | 'mask'
  | 'account'
  | 'state'
  | 'enabled'
  | 'authState'
  | 'expiresAt'
  | 'observation'
>

// The aggregate endpoint does not enrich proxy, recovery or activity details.
// Read only the fields this overview uses; never invent routing defaults.
export function readAccountQuotaCredential(value: unknown): AccountQuotaCredential {
  const raw = record(value)
  const account = raw.account == null ? null : record(raw.account)
  const id = integer(raw.credential_id, 1)
  const name = text(raw.name ?? '')
  const mask = text(raw.mask)
  const emailMask = account?.email_mask == null ? '' : text(account.email_mask)
  return {
    id,
    name,
    mask,
    label: maskedAccountLabel(id, name, mask, emailMask),
    account: emailMask,
    state: oneOf(raw.effective_status, credentialStates),
    enabled: oneOf(raw.configured_status, ['active', 'disabled']) === 'active',
    authState: oneOf(raw.auth_state, [
      'ready',
      'refreshing',
      'reauthorization_required',
      'outcome_unknown',
    ]),
    expiresAt: account?.expires_at_ms == null ? undefined : integer(account.expires_at_ms),
    observation: readObservation(raw.observation),
  }
}

export interface AccountCycleEstimate {
  windowID: string
  sourceID?: string
  windowSeconds: number
  resetsAt: number
  unit: 'usd' | 'glm_coding_credits'
  total: string
  used: string
  remaining: string
  method: 'provider' | 'fixed_plan' | 'observed_ratio' | 'historical_reference'
  estimated: boolean
  evidence?: UpstreamEvidence
}
function readCycleEstimate(value: unknown): AccountCycleEstimate {
  const raw = record(value)
  const decimal = (value: unknown): string => {
    const result = text(value)
    if (!/^(0|[1-9]\d*)(\.\d{1,9})?$/u.test(result)) throw new InvalidResponseError()
    return result
  }
  const windowID = text(raw.window_id)
  const sourceID = raw.source_id === undefined ? undefined : text(raw.source_id)
  if (!windowID.trim() || (sourceID !== undefined && !sourceID.trim()))
    throw new InvalidResponseError()
  return {
    windowID,
    ...(sourceID === undefined ? {} : { sourceID }),
    windowSeconds: integer(raw.window_seconds, 1),
    resetsAt: integer(raw.reset_at_ms, 1),
    unit: oneOf(raw.unit, ['usd', 'glm_coding_credits']),
    total: decimal(raw.total),
    used: decimal(raw.used),
    remaining: decimal(raw.remaining),
    method: oneOf(raw.method, ['provider', 'fixed_plan', 'observed_ratio', 'historical_reference']),
    estimated: boolean(raw.estimated),
    ...(raw.evidence === undefined ? {} : { evidence: readUpstreamEvidence(raw.evidence) }),
  }
}
export const autoResetCreditStates = [
  'waiting',
  'ready',
  'pending',
  'succeeded',
  'failed',
  'unknown',
] as const
export interface AutoResetCreditStatus {
  enabled: boolean
  state: (typeof autoResetCreditStates)[number]
  expiresAt?: number
  lastAttemptAt?: number
}
export function readAutoResetCreditStatus(value: unknown): AutoResetCreditStatus {
  const raw = record(value)
  return {
    enabled: boolean(raw.enabled),
    state: oneOf(raw.state, autoResetCreditStates),
    ...(raw.expires_at_ms === undefined ? {} : { expiresAt: integer(raw.expires_at_ms) }),
    ...(raw.last_attempt_at_ms === undefined
      ? {}
      : { lastAttemptAt: integer(raw.last_attempt_at_ms) }),
  }
}
export async function setAccountAutoResetCredit(
  client: ApiClient,
  groupID: number,
  credentialID: number,
  enabled: boolean,
  signal: AbortSignal,
): Promise<AutoResetCreditStatus> {
  return readAutoResetCreditStatus(
    await client.request(`/api/groups/${groupID}/credentials/${credentialID}/auto-reset-credit`, {
      method: 'PUT',
      json: { enabled },
      signal,
    }),
  )
}
export interface AccountQuotaItem {
  groupID: number
  groupName: string
  channelID: string
  channelName: string
  quotaSupported: boolean
  resetSupported?: boolean
  resetTypes?: ResetCreditKind[]
  credential: AccountQuotaCredential
  cycleEstimates?: AccountCycleEstimate[]
  upstreamQuotaPools?: UpstreamQuotaPool[]
  autoResetCredit?: AutoResetCreditStatus
}
interface UpstreamQuotaPool {
  windowID: string
  sourceID?: string
  windowSeconds: number
  unit: AccountCycleEstimate['unit']
  assignedPPM: number
  bufferPPM: number
}
export interface AccountQuotaPage {
  observedAt: number
  items: AccountQuotaItem[]
  total: number
  page: number
  pageSize: number
}
export async function getAccountQuotas(
  client: ApiClient,
  page: number,
  signal: AbortSignal,
  groupID?: number,
): Promise<AccountQuotaPage> {
  const params = new URLSearchParams({
    page: String(page),
    page_size: String(accountQuotasPageSize),
  })
  if (groupID !== undefined) params.set('group_id', String(groupID))
  const data = record(await client.request(`/api/fork/account-quotas?${params}`, { signal }))
  const result: AccountQuotaPage = {
    observedAt: integer(data.observed_at_ms),
    total: integer(data.total),
    page: integer(data.page, 1),
    pageSize: integer(data.page_size, 1),
    items: list(data.items).map((value) => {
      const item = record(value)
      const credential = readAccountQuotaCredential(item.credential)
      const cycleEstimates = list(item.cycle_estimates ?? []).map(readCycleEstimate)
      const identities = cycleEstimates.map((estimate) =>
        JSON.stringify([
          estimate.windowID,
          estimate.sourceID,
          estimate.windowSeconds,
          estimate.resetsAt,
        ]),
      )
      if (new Set(identities).size !== identities.length) throw new InvalidResponseError()
      return {
        groupID: integer(item.group_id, 1),
        groupName: text(item.group_name),
        channelID: text(item.channel_id),
        channelName: text(item.channel_name),
        quotaSupported: boolean(item.quota_supported),
        ...(item.reset_supported === undefined
          ? {}
          : { resetSupported: boolean(item.reset_supported) }),
        ...(item.reset_types === undefined
          ? {}
          : {
              resetTypes: list(item.reset_types).map((kind) =>
                oneOf(kind, ['five_hour', 'week'] as const),
              ),
            }),
        credential,
        cycleEstimates,
        upstreamQuotaPools: list(item.upstream_quota_pools ?? []).map((value) => {
          const pool = record(value)
          return {
            windowID: text(pool.window_id),
            sourceID: pool.source_id === undefined ? undefined : text(pool.source_id),
            windowSeconds: integer(pool.window_seconds, 1),
            unit: oneOf(pool.unit, ['usd', 'glm_coding_credits']),
            assignedPPM: integer(pool.assigned_ppm),
            bufferPPM: integer(pool.buffer_ppm),
          }
        }),
        ...(item.auto_reset_credit === undefined
          ? {}
          : { autoResetCredit: readAutoResetCreditStatus(item.auto_reset_credit) }),
      }
    }),
  }
  const identities = new Set(result.items.map((item) => `${item.groupID}:${item.credential.id}`))
  if (
    result.page !== page ||
    result.pageSize !== accountQuotasPageSize ||
    result.items.length > result.pageSize ||
    result.items.length > result.total ||
    identities.size !== result.items.length
  )
    throw new InvalidResponseError()
  return result
}
