<script setup lang="ts">
import { computed, nextTick, ref, useTemplateRef } from 'vue'
import { channelLabelKey, useI18n } from '@/i18n'
import type { UpstreamChannel } from '@/types'
import ModelAccountRows from '../ModelAccountRows.vue'
import ModelGroupRows from '../ModelGroupRows.vue'
import PairRows from '../PairRows.vue'
import SettingRow from '../SettingRow.vue'
import UiIcon from '../UiIcon.vue'
import UiSelect from '../UiSelect.vue'
import UiSwitch from '../UiSwitch.vue'
import { useSettingsContext } from './context'

const { t } = useI18n()
const { form, accounts, models, changedFields, environmentKey, inputClass } = useSettingsContext()

const upstreamChannelOptions: UpstreamChannel[] = ['playground', 'build']
const modelIDs = computed(() => models.value.map((model) => model.id))
const modelOptions = computed(() => modelIDs.value.map((id) => ({ value: id, label: id })))
const channelOptions = computed(() =>
  upstreamChannelOptions.map((channel) => ({ value: channel, label: t(channelLabelKey(channel)) })),
)

// continuationStepPresets 是长输出每轮上限的预设值，32768 与官网相同
const continuationStepPresets = [32768, 65536, 128000, 1048576]
// continuationStepEditing 为真时这一行显示数字输入框，否则显示预设下拉
const continuationStepEditing = ref(false)
const continuationStepInput = useTemplateRef<HTMLInputElement>('continuationStepInput')
// continuationStepOptions 是下拉中的取值：预设，当前值不是预设时另列当前值
const continuationStepOptions = computed(() =>
  continuationStepPresets.includes(form.output_continuation_step)
    ? continuationStepPresets
    : [...continuationStepPresets, form.output_continuation_step],
)
const continuationStepMode = computed({
  get: () => String(form.output_continuation_step),
  set: (mode: string) => {
    if (mode !== 'custom') {
      form.output_continuation_step = Number(mode)
      return
    }
    continuationStepEditing.value = true
    void nextTick(() => continuationStepInput.value?.select())
  },
})
</script>

<template>
  <SettingRow
    :label="t('settings.modelMapping')"
    group-id="setting-model-mapping"
    wide
    :description="t('settings.modelMappingHelp')"
    effect="immediate"
    :changed="changedFields.has('model_mapping')"
    :env="environmentKey('model_mapping')"
  >
    <PairRows
      role="group"
      aria-labelledby="setting-model-mapping-label"
      :value="form.model_mapping"
      :left-placeholder="t('settings.aliasPlaceholder')"
      :right-options="modelOptions"
      :right-placeholder="t('settings.selectModel')"
      :add-label="t('settings.addMapping')"
      @change="form.model_mapping = $event"
    />
  </SettingRow>
  <SettingRow
    :label="t('settings.modelGroups')"
    group-id="setting-model-groups"
    wide
    :description="t('settings.modelGroupsHelp')"
    effect="immediate"
    :changed="changedFields.has('model_groups')"
    :env="environmentKey('model_groups')"
  >
    <ModelGroupRows
      role="group"
      aria-labelledby="setting-model-groups-label"
      :value="form.model_groups"
      :models="modelIDs"
      :name-placeholder="t('settings.groupNamePlaceholder')"
      :model-placeholder="t('settings.addGroupModel')"
      :add-label="t('settings.addModelGroup')"
      @change="form.model_groups = $event"
    />
  </SettingRow>
  <SettingRow
    :label="t('settings.modelChannels')"
    group-id="setting-model-channels"
    wide
    :description="t('settings.modelChannelsHelp')"
    effect="immediate"
    :changed="changedFields.has('model_channels')"
    :env="environmentKey('model_channels')"
  >
    <PairRows
      role="group"
      aria-labelledby="setting-model-channels-label"
      :value="form.model_channels"
      :left-options="modelOptions"
      :left-placeholder="t('settings.selectModel')"
      :right-options="channelOptions"
      :right-placeholder="t('settings.selectChannel')"
      :add-label="t('settings.addModelChannel')"
      @change="form.model_channels = $event"
    />
  </SettingRow>
  <SettingRow
    v-if="accounts.length > 0 || form.model_accounts"
    :label="t('settings.modelAccounts')"
    group-id="setting-model-accounts"
    wide
    :description="t('settings.modelAccountsHelp')"
    effect="immediate"
    :changed="changedFields.has('model_accounts')"
    :env="environmentKey('model_accounts')"
  >
    <ModelAccountRows
      role="group"
      aria-labelledby="setting-model-accounts-label"
      :value="form.model_accounts"
      :models="modelIDs"
      :accounts="accounts"
      :model-placeholder="t('settings.selectModel')"
      :add-label="t('settings.addModelChannel')"
      @change="form.model_accounts = $event"
    />
  </SettingRow>
  <SettingRow
    :label="t('settings.nonstreamKeepalive')"
    control-id="setting-nonstream-keepalive"
    :description="t('settings.nonstreamKeepaliveHelp')"
    effect="immediate"
    :changed="changedFields.has('nonstream_keepalive')"
    :env="environmentKey('nonstream_keepalive')"
  >
    <UiSwitch id="setting-nonstream-keepalive" v-model="form.nonstream_keepalive" />
  </SettingRow>
  <SettingRow
    :label="t('settings.fakeStream')"
    control-id="setting-fake-stream"
    :description="t('settings.fakeStreamHelp')"
    effect="immediate"
    :changed="changedFields.has('fake_stream')"
    :env="environmentKey('fake_stream')"
  >
    <UiSwitch id="setting-fake-stream" v-model="form.fake_stream" />
  </SettingRow>
  <SettingRow
    :label="t('settings.outputContinuationStep')"
    control-id="setting-output-continuation-step"
    :description="t('settings.outputContinuationStepHelp')"
    effect="immediate"
    :changed="changedFields.has('output_continuation_step')"
    :env="environmentKey('output_continuation_step')"
  >
    <div v-if="continuationStepEditing" class="flex items-center gap-2">
      <input
        id="setting-output-continuation-step"
        ref="continuationStepInput"
        v-model.number="form.output_continuation_step"
        :class="inputClass"
        type="number"
        min="1"
        max="1048576"
        inputmode="numeric"
        autocomplete="off"
      />
      <button
        v-tooltip="t('settings.outputContinuationStepPresets')"
        type="button"
        :aria-label="t('settings.outputContinuationStepPresets')"
        class="shrink-0 rounded p-1 text-gray-500 hover:bg-raised hover:text-white"
        @click="continuationStepEditing = false"
      >
        <UiIcon name="chevronDown" :size="14" />
      </button>
    </div>
    <UiSelect
      v-else
      id="setting-output-continuation-step"
      v-model="continuationStepMode"
      :class="inputClass"
    >
      <option v-for="value in continuationStepOptions" :key="value" :value="String(value)">
        {{ value === 32768 ? t('settings.outputContinuationStepOfficial') : value }}
      </option>
      <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
    </UiSelect>
  </SettingRow>
  <SettingRow
    :label="t('settings.youtubeLinks')"
    control-id="setting-youtube-links"
    :description="t('settings.youtubeLinksHelp')"
    effect="immediate"
    :changed="changedFields.has('youtube_links')"
    :env="environmentKey('youtube_links')"
  >
    <UiSwitch id="setting-youtube-links" v-model="form.youtube_links" />
  </SettingRow>
  <div v-if="form.youtube_links" class="ml-1 border-l border-line pl-4">
    <SettingRow
      :label="t('settings.youtubeLinksProcessing')"
      control-id="setting-youtube-links-processing"
      :description="t('settings.youtubeLinksProcessingHelp')"
      effect="immediate"
      :changed="changedFields.has('youtube_links_processing')"
      :env="environmentKey('youtube_links_processing')"
    >
      <UiSelect
        id="setting-youtube-links-processing"
        v-model="form.youtube_links_processing"
        :class="inputClass"
      >
        <option value="default">{{ t('settings.youtubeLinksProcessingDefault') }}</option>
        <option value="agentic">{{ t('settings.youtubeLinksProcessingAgentic') }}</option>
      </UiSelect>
    </SettingRow>
  </div>
  <SettingRow
    :label="t('settings.searchModelAliases')"
    control-id="setting-search-model-aliases"
    :description="t('settings.searchModelAliasesHelp')"
    effect="immediate"
    :changed="changedFields.has('search_model_aliases')"
    :env="environmentKey('search_model_aliases')"
  >
    <UiSwitch id="setting-search-model-aliases" v-model="form.search_model_aliases" />
  </SettingRow>
  <SettingRow
    :label="t('settings.discoverHiddenModels')"
    control-id="setting-discover-hidden-models"
    :description="t('settings.discoverHiddenModelsHelp')"
    effect="immediate"
    :changed="changedFields.has('discover_hidden_models')"
    :env="environmentKey('discover_hidden_models')"
  >
    <UiSwitch id="setting-discover-hidden-models" v-model="form.discover_hidden_models" />
  </SettingRow>
  <SettingRow
    :label="t('settings.googleSearch')"
    control-id="setting-google-search"
    :description="t('settings.googleSearchHelp')"
    effect="immediate"
    :changed="changedFields.has('google_search')"
    :env="environmentKey('google_search')"
  >
    <UiSwitch id="setting-google-search" v-model="form.google_search" />
  </SettingRow>
  <SettingRow
    :label="t('settings.continuationRewrite')"
    control-id="setting-continuation-rewrite"
    :description="t('settings.continuationRewriteHelp')"
    effect="immediate"
    :changed="changedFields.has('continuation_rewrite')"
    :env="environmentKey('continuation_rewrite')"
  >
    <UiSwitch id="setting-continuation-rewrite" v-model="form.continuation_rewrite" />
  </SettingRow>
  <SettingRow
    :label="t('settings.continuationPrompt')"
    control-id="setting-continuation-prompt"
    :description="t('settings.continuationPromptHelp')"
    effect="immediate"
    :changed="changedFields.has('continuation_prompt')"
    :env="environmentKey('continuation_prompt')"
  >
    <textarea
      id="setting-continuation-prompt"
      v-model.trim="form.continuation_prompt"
      :class="[inputClass, 'resize-y disabled:cursor-not-allowed disabled:opacity-50']"
      :disabled="!form.continuation_rewrite"
      rows="4"
      spellcheck="false"
    />
  </SettingRow>
  <SettingRow
    :label="t('settings.stripThoughtSignatures')"
    control-id="setting-strip-thought-signatures"
    :description="t('settings.stripThoughtSignaturesHelp')"
    effect="immediate"
    :changed="changedFields.has('strip_thought_signatures')"
    :env="environmentKey('strip_thought_signatures')"
  >
    <UiSwitch id="setting-strip-thought-signatures" v-model="form.strip_thought_signatures" />
  </SettingRow>
</template>
