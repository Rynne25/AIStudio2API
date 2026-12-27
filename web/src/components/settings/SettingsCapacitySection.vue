<script setup lang="ts">
import { computed } from 'vue'
import { SliderRange, SliderRoot, SliderThumb, SliderTrack } from 'reka-ui'
import { useI18n, type TranslationKey } from '@/i18n'
import AccountOrderList from '../AccountOrderList.vue'
import SettingRow from '../SettingRow.vue'
import UiSelect from '../UiSelect.vue'
import { useSettingsContext } from './context'

const { t } = useI18n()
const { form, config, accounts, changedFields, environmentKey, inputClass } = useSettingsContext()

const capacityItems: {
  field:
    | 'warm_worker_limit'
    | 'max_active_workers'
    | 'warm_startup_concurrency'
    | 'per_account_concurrency'
  label: TranslationKey
}[] = [
  { field: 'warm_worker_limit', label: 'settings.warmWorkerLimit' },
  { field: 'max_active_workers', label: 'settings.maxActiveWorkers' },
  { field: 'warm_startup_concurrency', label: 'settings.warmStartupConcurrency' },
  { field: 'per_account_concurrency', label: 'settings.perAccountConcurrency' },
]

const capacityLocked = computed(() => {
  const keys = capacityItems
    .map((item) => environmentKey(item.field))
    .filter((key) => key !== undefined)
  return keys.length > 0 ? keys.join(', ') : undefined
})

function finiteNumber(value: unknown, fallback: number): number {
  return typeof value === 'number' && Number.isFinite(value) ? value : fallback
}

const effectiveWarmWorkerLimit = computed(() =>
  finiteNumber(form.warm_worker_limit, config.value.warm_worker_limit ?? 0),
)
const effectiveMaxActiveWorkers = computed(() =>
  finiteNumber(form.max_active_workers, config.value.max_active_workers ?? 1),
)
const effectivePerAccountConcurrency = computed(() =>
  finiteNumber(form.per_account_concurrency, config.value.per_account_concurrency ?? 1),
)

// capacityLimit 为 Worker 滑块上限，至少取 20（Camoufox）或 40（SpiderMonkey），即各后端默认峰值的两倍
// 账户数或已填峰值更高时随其放大
const capacityLimit = computed(() =>
  Math.max(
    form.waa_backend === 'camoufox' ? 20 : 40,
    accounts.value.length,
    effectiveMaxActiveWorkers.value,
  ),
)

function setWorkerRange(range: number[] | undefined): void {
  if (range === undefined) return
  const [warm, peak] = range as [number, number]
  form.max_active_workers = Math.max(1, peak)
  form.warm_worker_limit = Math.max(0, Math.min(warm, form.max_active_workers))
}

// capacitySummary 是当前容量下最多同时处理的请求数：运行的 Worker 数不超过账户数
const capacitySummary = computed(() =>
  t(accounts.value.length === 1 ? 'settings.capacitySummaryOne' : 'settings.capacitySummary')
    .replace(
      '{requests}',
      String(
        Math.min(
          effectiveMaxActiveWorkers.value,
          accounts.value.length || effectiveMaxActiveWorkers.value,
        ) * effectivePerAccountConcurrency.value,
      ),
    )
    .replace('{accounts}', String(accounts.value.length)),
)

const quotaSwitchesMode = computed({
  get: () => (form.max_quota_switches === 'off' ? 'off' : 'custom'),
  set: (mode: string) => {
    form.max_quota_switches = mode === 'custom' ? '1' : 'off'
  },
})

const highDemandSwitchesMode = computed({
  get: () => (form.max_high_demand_switches === 'shared' ? 'shared' : 'custom'),
  set: (mode: string) => {
    form.max_high_demand_switches = mode === 'custom' ? '0' : 'shared'
  },
})

const switchIntervalMode = computed({
  get: () => (form.account_switch_interval === 'off' ? 'off' : 'custom'),
  set: (mode: string) => {
    form.account_switch_interval = mode === 'custom' ? '5' : 'off'
  },
})
</script>

<template>
  <SettingRow
    :label="t('settings.workerCapacity')"
    group-id="setting-capacity"
    :description="t('settings.workerCapacityHelp')"
    effect="immediate"
    :changed="capacityItems.some((item) => changedFields.has(item.field))"
    :env-note="capacityLocked"
  >
    <div role="group" aria-labelledby="setting-capacity-label" class="space-y-3">
      <SliderRoot
        :model-value="[effectiveWarmWorkerLimit, effectiveMaxActiveWorkers]"
        :min="0"
        :max="capacityLimit"
        :step="1"
        thumb-alignment="overflow"
        :disabled="
          environmentKey('warm_worker_limit') !== undefined ||
          environmentKey('max_active_workers') !== undefined
        "
        class="relative flex h-5 w-full touch-none items-center select-none data-[disabled]:opacity-50"
        @update:model-value="setWorkerRange"
      >
        <SliderTrack class="relative h-1 grow rounded-full bg-line">
          <SliderRange class="absolute h-full rounded-full bg-blue-500" />
        </SliderTrack>
        <SliderThumb
          class="block h-3.5 w-3.5 rounded-full bg-gray-100 transition-transform hover:scale-110 focus-visible:ring-2 focus-visible:ring-gray-400 focus-visible:outline-none"
          :aria-label="t('settings.warmWorkerLimit')"
        />
        <SliderThumb
          class="block h-3.5 w-3.5 rounded-full bg-gray-100 transition-transform hover:scale-110 focus-visible:ring-2 focus-visible:ring-gray-400 focus-visible:outline-none"
          :aria-label="t('settings.maxActiveWorkers')"
        />
      </SliderRoot>
      <div class="grid grid-cols-2 gap-x-2 gap-y-2">
        <label
          v-for="item in capacityItems"
          :key="item.field"
          :for="`setting-${item.field}`"
          class="flex flex-col justify-between text-xs text-gray-400"
        >
          {{ t(item.label) }}
          <input
            :id="`setting-${item.field}`"
            v-model.number="form[item.field]"
            :class="[inputClass, 'mt-1.5 disabled:opacity-50']"
            type="number"
            :min="item.field === 'warm_worker_limit' ? 0 : 1"
            :disabled="environmentKey(item.field) !== undefined"
          />
        </label>
      </div>
      <p class="text-xs text-gray-500">{{ capacitySummary }}</p>
    </div>
  </SettingRow>
  <SettingRow
    :label="t('settings.routingStrategy')"
    control-id="setting-routing"
    :description="t('settings.routingHelp')"
    effect="immediate"
    :changed="changedFields.has('routing_strategy')"
    :env="environmentKey('routing_strategy')"
  >
    <UiSelect id="setting-routing" v-model="form.routing_strategy" :class="inputClass">
      <option value="round-robin">{{ t('settings.routingRoundRobin') }}</option>
      <option value="fill-first">{{ t('settings.routingFillFirst') }}</option>
    </UiSelect>
  </SettingRow>
  <SettingRow
    v-if="form.routing_strategy === 'fill-first' && accounts.length > 1"
    :label="t('settings.accountOrder')"
    group-id="setting-account-order"
    :description="t('settings.accountOrderHelp')"
    effect="immediate"
    :changed="changedFields.has('account_order')"
    :env="environmentKey('account_order')"
  >
    <AccountOrderList
      :accounts="accounts"
      :value="form.account_order ?? ''"
      @change="form.account_order = $event"
    />
  </SettingRow>
  <SettingRow
    :label="t('settings.maxAccountSwitches')"
    control-id="setting-max-account-switches"
    :description="t('settings.maxAccountSwitchesHelp')"
    effect="immediate"
    :changed="changedFields.has('max_account_switches')"
    :env="environmentKey('max_account_switches')"
  >
    <input
      id="setting-max-account-switches"
      v-model.number="form.max_account_switches"
      :class="inputClass"
      type="number"
      min="0"
    />
  </SettingRow>
  <SettingRow
    :label="t('settings.maxQuotaSwitches')"
    control-id="setting-max-quota-switches"
    :description="t('settings.maxQuotaSwitchesHelp')"
    effect="immediate"
    :changed="changedFields.has('max_quota_switches')"
    :env="environmentKey('max_quota_switches')"
  >
    <UiSelect id="setting-max-quota-switches" v-model="quotaSwitchesMode" :class="inputClass">
      <option value="off">{{ t('settings.maxQuotaSwitchesOff') }}</option>
      <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
    </UiSelect>
    <div v-if="quotaSwitchesMode === 'custom'" class="mt-2 flex items-center gap-2">
      <input
        id="setting-max-quota-switches-count"
        v-model.trim="form.max_quota_switches"
        :class="inputClass"
        :aria-label="t('settings.maxQuotaSwitchesCount')"
        inputmode="numeric"
        autocomplete="off"
      />
      <span class="shrink-0 text-sm text-gray-400">{{ t('settings.maxQuotaSwitchesUnit') }}</span>
    </div>
  </SettingRow>
  <SettingRow
    :label="t('settings.maxHighDemandSwitches')"
    control-id="setting-max-high-demand-switches"
    :description="t('settings.maxHighDemandSwitchesHelp')"
    effect="immediate"
    :changed="changedFields.has('max_high_demand_switches')"
    :env="environmentKey('max_high_demand_switches')"
  >
    <UiSelect
      id="setting-max-high-demand-switches"
      v-model="highDemandSwitchesMode"
      :class="inputClass"
    >
      <option value="shared">{{ t('settings.maxHighDemandSwitchesShared') }}</option>
      <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
    </UiSelect>
    <div v-if="highDemandSwitchesMode === 'custom'" class="mt-2 flex items-center gap-2">
      <input
        id="setting-max-high-demand-switches-count"
        v-model.trim="form.max_high_demand_switches"
        :class="inputClass"
        :aria-label="t('settings.maxQuotaSwitchesCount')"
        inputmode="numeric"
        autocomplete="off"
      />
      <span class="shrink-0 text-sm text-gray-400">{{ t('settings.maxQuotaSwitchesUnit') }}</span>
    </div>
  </SettingRow>
  <SettingRow
    :label="t('settings.accountSwitchInterval')"
    control-id="setting-account-switch-interval"
    :description="t('settings.accountSwitchIntervalHelp')"
    effect="immediate"
    :changed="changedFields.has('account_switch_interval')"
    :env="environmentKey('account_switch_interval')"
  >
    <UiSelect id="setting-account-switch-interval" v-model="switchIntervalMode" :class="inputClass">
      <option value="off">{{ t('settings.firstEventHedgeOff') }}</option>
      <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
    </UiSelect>
    <div v-if="switchIntervalMode === 'custom'" class="mt-2 flex items-center gap-2">
      <input
        id="setting-account-switch-interval-seconds"
        v-model.trim="form.account_switch_interval"
        :class="inputClass"
        :aria-label="t('settings.firstEventHedgeSeconds')"
        inputmode="numeric"
        autocomplete="off"
      />
      <span class="shrink-0 text-sm text-gray-400">{{ t('settings.firstEventHedgeUnit') }}</span>
    </div>
  </SettingRow>
</template>
