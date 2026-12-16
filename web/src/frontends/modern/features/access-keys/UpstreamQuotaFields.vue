<script setup lang="ts">
import { useQuery } from '@tanstack/vue-query'
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { getAccountQuotas } from '@modern/api/fork-account-quotas'
import { AppSelect, AppTextField } from '@modern/components/ui'
import { useApiClient } from '@shared/http/client-context'
import { periodUnits, sharePPM, type RuleDraft } from './access-key-draft'

const props = defineProps<{
  groupId?: number
  disabled: boolean
  bound: boolean
}>()
const rule = defineModel<RuleDraft>({ required: true })
const client = useApiClient()
const { t, n } = useI18n()
const query = useQuery({
  queryKey: computed(() => ['modern', 'upstream-quota-sources', props.groupId]),
  queryFn: async ({ signal }) => {
    const first = await getAccountQuotas(client, 1, signal, props.groupId)
    const items = [...first.items]
    for (let page = 2; page <= Math.ceil(first.total / first.pageSize); page++) {
      items.push(...(await getAccountQuotas(client, page, signal, props.groupId)).items)
    }
    return items
  },
  enabled: computed(() => props.groupId !== undefined),
})
const sourceKey = (credential: number, window: string, source?: string) =>
  JSON.stringify([credential, window, source ?? ''])
const matchingPeriod = computed(() => {
  const seconds =
    Number(rule.value.period) * periodUnits[rule.value.unit as keyof typeof periodUnits]
  return Math.round(seconds)
})
const choices = computed(() =>
  (query.data.value ?? []).flatMap((account) =>
    (account.cycleEstimates ?? [])
      .filter((estimate) => estimate.windowSeconds === matchingPeriod.value)
      .map((estimate) => ({
        account,
        estimate,
        value: sourceKey(account.credential.id, estimate.windowID, estimate.sourceID),
        label: `${account.credential.name || `#${account.credential.id}`} · ${estimate.sourceID || estimate.windowID} · ${t('accountQuotas.amountUnits.' + estimate.unit)}`,
      })),
  ),
)
const selected = computed({
  get: () => {
    const source = rule.value.upstream
    return source ? sourceKey(source.credential_id, source.window_id, source.source_id) : ''
  },
  set: (value: string) => {
    const choice = choices.value.find((item) => item.value === value)
    if (!choice) return
    rule.value.upstream = {
      group_id: choice.account.groupID,
      credential_id: choice.account.credential.id,
      window_id: choice.estimate.windowID,
      ...(choice.estimate.sourceID === undefined ? {} : { source_id: choice.estimate.sourceID }),
      unit: choice.estimate.unit,
      share_ppm: 0,
    }
  },
})
const options = computed(() => {
  const values = choices.value.map(({ value, label }) => ({ value, label }))
  const source = rule.value.upstream
  if (source && !values.some(({ value }) => value === selected.value))
    values.push({ value: selected.value, label: `#${source.credential_id} · ${source.window_id}` })
  return values
})
const pool = computed(() => {
  const source = rule.value.upstream
  if (!source) return undefined
  const account = query.data.value?.find((item) => item.credential.id === source.credential_id)
  const existing = account?.upstreamQuotaPools?.find(
    (value) =>
      value.windowID === source.window_id &&
      value.sourceID === source.source_id &&
      value.unit === source.unit &&
      value.windowSeconds === matchingPeriod.value,
  )
  if (!account) return undefined
  const configured = existing?.assignedPPM ?? 0
  const next = configured - (props.bound ? source.share_ppm : 0) + sharePPM(rule.value.share)
  return sharePPM(rule.value.share) < 0 ? configured : next
})
const percent = (ppm: number) => n(ppm / 10_000, { maximumFractionDigits: 4 }) + '%'
</script>

<template>
  <AppSelect
    v-model="selected"
    :label="t('accessKeys.upstreamSource')"
    :options="options"
    :disabled="disabled || bound || groupId === undefined || query.isFetching.value"
    size="xs"
  />
  <AppTextField
    v-model="rule.share"
    :label="t('accessKeys.upstreamShare')"
    placeholder="0–100"
    inputmode="decimal"
    size="xs"
    :disabled="disabled"
  />
  <span v-if="pool !== undefined">{{
    t('accessKeys.upstreamPool', {
      total: percent(pool),
      buffer: percent(Math.max(0, 1_000_000 - pool)),
    })
  }}</span>
  <span v-if="pool !== undefined && pool > 1_000_000" role="alert">{{
    t('accessKeys.upstreamOverallocated')
  }}</span>
  <span>{{
    t(groupId === undefined ? 'accessKeys.upstreamDedicatedGroup' : 'accessKeys.upstreamHint')
  }}</span>
</template>
