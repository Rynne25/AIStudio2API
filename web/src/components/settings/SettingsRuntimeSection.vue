<script setup lang="ts">
import { computed } from 'vue'
import { channelLabelKey, useI18n, type TranslationKey } from '@/i18n'
import type { FirstEventLatency, ServiceConfig, UpstreamChannel } from '@/types'
import AccountFilterMenu from '../AccountFilterMenu.vue'
import DurationInput from '../DurationInput.vue'
import FilterMenu from '../FilterMenu.vue'
import SettingRow from '../SettingRow.vue'
import UiIcon from '../UiIcon.vue'
import UiSelect from '../UiSelect.vue'
import UiSwitch from '../UiSwitch.vue'
import { useSettingsContext } from './context'

const props = defineProps<{
  latencies: FirstEventLatency[]
}>()

const { t, locale } = useI18n()
const { form, config, accounts, models, changedFields, environmentKey, inputClass } =
  useSettingsContext()

const upstreamChannelOptions: UpstreamChannel[] = ['playground', 'build']
const waaBackendOptions: { value: ServiceConfig['waa_backend']; label: TranslationKey }[] = [
  { value: 'camoufox', label: 'settings.waaBackendCamoufox' },
  { value: 'spidermonkey', label: 'settings.waaBackendSpiderMonkey' },
]

// toggleUpstreamChannel 切换通道并保持配置顺序
function toggleUpstreamChannel(channel: UpstreamChannel, enabled: boolean): void {
  const selected = new Set(form.upstream_channels)
  if (enabled) selected.add(channel)
  else selected.delete(channel)
  form.upstream_channels = upstreamChannelOptions.filter((option) => selected.has(option))
}

const busiest = computed(() =>
  props.latencies.reduce<FirstEventLatency | undefined>(
    (best, item) => (best === undefined || item.samples > best.samples ? item : best),
    undefined,
  ),
)
const suggestedSeconds = computed(() =>
  busiest.value === undefined ? 60 : Math.max(1, Math.ceil(busiest.value.p95_ms / 1000)),
)
const hedgeMode = computed({
  get: () =>
    form.first_event_hedge === 'off' || form.first_event_hedge === 'auto'
      ? form.first_event_hedge
      : 'custom',
  set: (mode: string) => {
    form.first_event_hedge = mode === 'custom' ? String(suggestedSeconds.value) : mode
  },
})

const firstEventTimeoutMode = computed({
  get: () => (form.first_event_timeout === 'off' ? 'off' : 'custom'),
  set: (mode: string) => {
    form.first_event_timeout = mode === 'custom' ? '120' : 'off'
  },
})

const firstEventTimeoutHedgeWarning = computed(() => {
  if (firstEventTimeoutMode.value !== 'custom' || hedgeMode.value !== 'custom') return false
  const timeout = Number(form.first_event_timeout)
  const hedge = Number(form.first_event_hedge)
  return (
    Number.isFinite(timeout) &&
    timeout > 0 &&
    Number.isFinite(hedge) &&
    hedge > 0 &&
    timeout <= hedge
  )
})

const hedgeDescription = computed(() =>
  hedgeMode.value === 'auto'
    ? `${t('settings.firstEventHedgeHelp')}。${t('settings.firstEventHedgeAutoHint')}`
    : t('settings.firstEventHedgeHelp'),
)

const hedgeHint = computed(() => {
  const item = busiest.value
  if (hedgeMode.value !== 'custom' || item === undefined) return ''
  return t('settings.firstEventHedgeCustomHint')
    .replace('{model}', item.model)
    .replace(
      '{seconds}',
      new Intl.NumberFormat(locale.value, { maximumFractionDigits: 1 }).format(item.p95_ms / 1000),
    )
})

// migratedAccounts 是模型目录中有模型被 Google 迁移到任务接口的账户
const migratedAccounts = computed(() =>
  accounts.value.filter((account) => (account.migrated_models?.length ?? 0) > 0),
)

const buildChatAccounts = computed(() =>
  (form.build_chat_accounts ?? '')
    .split(',')
    .map((id) => id.trim())
    .filter((id) => accounts.value.some((account) => account.id === id)),
)

const generateContentAccounts = computed(() =>
  (form.generate_content_accounts ?? '')
    .split(',')
    .map((id) => id.trim())
    .filter(Boolean),
)

const accountsMigratedFirst = computed(() => [
  ...migratedAccounts.value,
  ...accounts.value.filter((account) => !migratedAccounts.value.includes(account)),
])

function migratedMark(id: string): { text: string; tip: string } | undefined {
  const list = accounts.value.find((account) => account.id === id)?.migrated_models ?? []
  if (list.length === 0) return undefined
  return {
    text: t('settings.migratedTag'),
    tip: t('settings.migratedTagHelp').replace('{models}', list.join(', ')),
  }
}

const unselectedMigrated = computed(() =>
  migratedAccounts.value.filter((account) => !generateContentAccounts.value.includes(account.id)),
)

function selectMigrated(): void {
  form.generate_content_accounts = [
    ...generateContentAccounts.value,
    ...unselectedMigrated.value.map((account) => account.id),
  ].join(',')
}

const modelIDs = computed(() => models.value.map((model) => model.id))

const hedgeModels = computed(() =>
  (form.first_event_hedge_models ?? '')
    .split(',')
    .map((id) => id.trim())
    .filter(Boolean),
)

const hedgeModelsLabel = computed(() => {
  if (hedgeModels.value.length === 0) return t('settings.hedgeModelsNone')
  return hedgeModels.value.length === 1 ? hedgeModels.value[0]! : t('settings.hedgeModelsSome')
})
</script>

<template>
  <SettingRow
    :label="t('settings.waaBackend')"
    control-id="setting-waa-backend"
    :description="t('settings.waaBackendHelp')"
    effect="service"
    :changed="changedFields.has('waa_backend')"
    :env="environmentKey('waa_backend')"
  >
    <UiSelect id="setting-waa-backend" v-model="form.waa_backend" :class="inputClass">
      <option v-for="option in waaBackendOptions" :key="option.value" :value="option.value">
        {{ t(option.label) }}
      </option>
    </UiSelect>
  </SettingRow>
  <SettingRow
    v-for="channel in upstreamChannelOptions"
    :key="channel"
    :label="t('settings.channelRow').replace('{channel}', t(channelLabelKey(channel)))"
    :control-id="`setting-channel-${channel}`"
    :description="t('settings.upstreamChannelsHelp')"
    effect="immediate"
    :changed="
      changedFields.has('upstream_channels') &&
      form.upstream_channels.includes(channel) !== config.upstream_channels.includes(channel)
    "
    :env="environmentKey('upstream_channels')"
  >
    <template v-if="channel === 'build'" #tag>
      <span class="text-xs text-gray-500">{{ t('settings.legacy') }}</span>
    </template>
    <template v-if="channel === 'build' && form.upstream_channels.includes('build')" #note>
      <p class="mt-1 flex items-start gap-1.5 text-xs leading-5 text-gray-400">
        <UiIcon name="warning" :size="13" class="mt-1 text-amber-400" />
        {{ t('settings.buildLegacyNotice') }}
      </p>
    </template>
    <UiSwitch
      :id="`setting-channel-${channel}`"
      :model-value="form.upstream_channels.includes(channel)"
      :disabled="form.upstream_channels.length === 1 && form.upstream_channels.includes(channel)"
      @update:model-value="toggleUpstreamChannel(channel, $event)"
    />
  </SettingRow>
  <SettingRow
    v-if="form.upstream_channels.includes('build')"
    :label="t('settings.buildNative')"
    control-id="setting-build-native"
    :description="t('settings.buildNativeHelp')"
    effect="immediate"
    :changed="changedFields.has('build_native_nonstream')"
    :env="environmentKey('build_native_nonstream')"
  >
    <UiSwitch id="setting-build-native" v-model="form.build_native_nonstream" />
  </SettingRow>
  <SettingRow
    :label="t('settings.buildChatModels')"
    control-id="setting-build-chat-models"
    :description="t('settings.buildChatModelsHelp')"
    effect="immediate"
    :changed="changedFields.has('build_chat_models')"
    :env="environmentKey('build_chat_models')"
  >
    <template #tag>
      <code class="text-xs text-gray-500">-build</code>
    </template>
    <template v-if="form.build_chat_models" #note>
      <p class="mt-1 flex items-start gap-1.5 text-xs leading-5 text-gray-400">
        <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
        {{ t('models.accountRisk') }}
      </p>
    </template>
    <UiSwitch id="setting-build-chat-models" v-model="form.build_chat_models" />
  </SettingRow>
  <SettingRow
    v-if="form.build_chat_models"
    :label="t('settings.buildChatProtocol')"
    control-id="setting-build-chat-protocol"
    :description="t('settings.buildChatProtocolHelp')"
    effect="immediate"
    :changed="changedFields.has('build_chat_protocol')"
    :env="environmentKey('build_chat_protocol')"
  >
    <UiSelect
      id="setting-build-chat-protocol"
      v-model="form.build_chat_protocol"
      :class="inputClass"
    >
      <option value="auto">{{ t('settings.buildChatProtocolAuto') }}</option>
      <option value="agency">{{ t('settings.buildChatProtocolAgency') }}</option>
      <option value="legacy">{{ t('settings.buildChatProtocolLegacy') }}</option>
    </UiSelect>
  </SettingRow>
  <SettingRow
    v-if="form.build_chat_models && accounts.length > 0"
    :label="t('settings.buildChatAccounts')"
    group-id="setting-build-chat-accounts"
    :description="t('settings.buildChatAccountsHelp')"
    effect="immediate"
    :changed="changedFields.has('build_chat_accounts')"
    :env="environmentKey('build_chat_accounts')"
  >
    <div role="group" aria-labelledby="setting-build-chat-accounts-label">
      <AccountFilterMenu
        field
        :class="inputClass"
        :accounts="accounts"
        :selected="buildChatAccounts"
        :none-label="t('settings.buildChatAccountsNone')"
        :clear-label="t('settings.selectionClear')"
        :aria-label="t('settings.buildChatAccounts')"
        @change="form.build_chat_accounts = $event.join(',')"
      />
    </div>
  </SettingRow>
  <SettingRow
    v-if="accounts.length > 0 || form.generate_content_accounts"
    :label="t('settings.generateContentAccounts')"
    group-id="setting-generate-content-accounts"
    :description="t('settings.generateContentAccountsHelp')"
    effect="immediate"
    :changed="changedFields.has('generate_content_accounts')"
    :env="environmentKey('generate_content_accounts')"
  >
    <template v-if="generateContentAccounts.length > 0" #note>
      <p class="mt-1 flex items-start gap-1.5 text-xs leading-5 text-gray-400">
        <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
        {{ t('models.accountRisk') }}
      </p>
    </template>
    <div role="group" aria-labelledby="setting-generate-content-accounts-label">
      <AccountFilterMenu
        field
        :class="inputClass"
        :accounts="accountsMigratedFirst"
        :selected="generateContentAccounts"
        :none-label="t('settings.generateContentAccountsNone')"
        :clear-label="t('settings.selectionClear')"
        :mark="migratedMark"
        :aria-label="t('settings.generateContentAccounts')"
        @change="form.generate_content_accounts = $event.join(',')"
      />
      <p
        class="mt-1.5 flex flex-wrap items-center gap-x-2 text-xs leading-5 text-gray-500"
        data-migrated-summary
      >
        <span>{{
          migratedAccounts.length === 0
            ? t('settings.migratedNone')
            : t(
                migratedAccounts.length === 1
                  ? 'settings.migratedCountOne'
                  : 'settings.migratedCount',
              ).replace('{count}', String(migratedAccounts.length))
        }}</span>
        <button
          v-if="unselectedMigrated.length > 0"
          type="button"
          class="font-medium text-blue-400 hover:text-blue-300"
          @click="selectMigrated"
        >
          {{ t('settings.migratedSelect') }}
        </button>
      </p>
    </div>
  </SettingRow>
  <SettingRow
    :label="t('settings.initTimeout')"
    control-id="setting-init-timeout"
    :description="t('settings.initTimeoutHelp')"
    effect="immediate"
    :changed="changedFields.has('init_timeout')"
    :env="environmentKey('init_timeout')"
  >
    <DurationInput
      id="setting-init-timeout"
      v-model="form.init_timeout"
      :input-class="inputClass"
    />
  </SettingRow>
  <SettingRow
    :label="t('settings.requestTimeout')"
    control-id="setting-request-timeout"
    :description="t('settings.requestTimeoutHelp')"
    effect="immediate"
    :changed="changedFields.has('request_timeout')"
    :env="environmentKey('request_timeout')"
  >
    <DurationInput
      id="setting-request-timeout"
      v-model="form.request_timeout"
      :input-class="inputClass"
    />
  </SettingRow>
  <SettingRow
    :label="t('settings.firstEventTimeout')"
    control-id="setting-first-event-timeout"
    :description="t('settings.firstEventTimeoutHelp')"
    effect="immediate"
    :changed="changedFields.has('first_event_timeout')"
    :env="environmentKey('first_event_timeout')"
  >
    <UiSelect id="setting-first-event-timeout" v-model="firstEventTimeoutMode" :class="inputClass">
      <option value="off">{{ t('settings.firstEventHedgeOff') }}</option>
      <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
    </UiSelect>
    <div v-if="firstEventTimeoutMode === 'custom'" class="mt-2 flex items-center gap-2">
      <input
        id="setting-first-event-timeout-seconds"
        v-model.trim="form.first_event_timeout"
        :class="inputClass"
        :aria-label="t('settings.firstEventHedgeSeconds')"
        inputmode="numeric"
        autocomplete="off"
      />
      <span class="shrink-0 text-sm text-gray-400">{{ t('settings.firstEventHedgeUnit') }}</span>
    </div>
    <p
      v-if="firstEventTimeoutHedgeWarning"
      class="mt-2 flex items-start gap-1.5 text-xs leading-5 text-gray-400"
    >
      <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
      {{ t('settings.firstEventTimeoutHedgeHint') }}
    </p>
  </SettingRow>
  <SettingRow
    :label="t('settings.firstEventHedge')"
    control-id="setting-first-event-hedge"
    :description="hedgeDescription"
    effect="immediate"
    :changed="changedFields.has('first_event_hedge')"
    :env="environmentKey('first_event_hedge')"
  >
    <UiSelect id="setting-first-event-hedge" v-model="hedgeMode" :class="inputClass">
      <option value="off">{{ t('settings.firstEventHedgeOff') }}</option>
      <option value="auto">{{ t('settings.firstEventHedgeAuto') }}</option>
      <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
    </UiSelect>
    <div v-if="hedgeMode === 'custom'" class="mt-2 flex items-center gap-2">
      <input
        id="setting-first-event-hedge-seconds"
        v-model.trim="form.first_event_hedge"
        :class="inputClass"
        :aria-label="t('settings.firstEventHedgeSeconds')"
        inputmode="numeric"
        autocomplete="off"
      />
      <span class="shrink-0 text-sm text-gray-400">{{ t('settings.firstEventHedgeUnit') }}</span>
    </div>
    <p v-if="hedgeHint" class="mt-2 text-xs leading-5 text-gray-500">{{ hedgeHint }}</p>
  </SettingRow>
  <SettingRow
    :label="t('settings.firstEventHedgeModels')"
    group-id="setting-first-event-hedge-models"
    :description="t('settings.firstEventHedgeModelsHelp')"
    effect="immediate"
    :changed="changedFields.has('first_event_hedge_models')"
    :env="environmentKey('first_event_hedge_models')"
  >
    <FilterMenu
      field
      :class="inputClass"
      :label="hedgeModelsLabel"
      :options="modelIDs"
      :selected="hedgeModels"
      :format="(id: string) => id"
      :search-label="t('settings.modelSearch')"
      :empty-label="t('settings.modelNone')"
      :clear-label="t('settings.selectionClear')"
      @change="form.first_event_hedge_models = $event.join(',')"
    />
  </SettingRow>
</template>
