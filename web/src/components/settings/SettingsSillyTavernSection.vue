<script setup lang="ts">
import { computed } from 'vue'
import { maskKey, splitKeys } from '@/apikey'
import { useI18n, type TranslationKey } from '@/i18n'
import type { ServiceConfig } from '@/types'
import FilterMenu from '../FilterMenu.vue'
import SettingRow from '../SettingRow.vue'
import UiSwitch from '../UiSwitch.vue'
import { useSettingsContext } from './context'

const { t } = useI18n()
const { form, changedFields, environmentKey, inputClass, revealKey, apiKeyList, focusKeyInput } =
  useSettingsContext()

const userMessageRewriteOptions: {
  value: ServiceConfig['user_message_rewrite']
  label: TranslationKey
  preview: TranslationKey
}[] = [
  {
    value: 'off',
    label: 'settings.userMessageRewriteOff',
    preview: 'settings.userMessageRewritePreviewOff',
  },
  {
    value: 'traditional',
    label: 'settings.userMessageRewriteTraditional',
    preview: 'settings.userMessageRewritePreviewTraditional',
  },
  {
    value: 'martian',
    label: 'settings.userMessageRewriteMartian',
    preview: 'settings.userMessageRewritePreviewMartian',
  },
]

const userMessageRewritePreview = computed(() => {
  const matched = userMessageRewriteOptions.find(
    (option) => option.value === form.user_message_rewrite,
  )
  return t((matched ?? userMessageRewriteOptions[0]!).preview)
})

// sillyTavernKeys 是 For SillyTavern 各项生效的 API key，只保留仍在密钥列表中的 key，为空时对全部 key 生效
const sillyTavernKeys = computed(() =>
  splitKeys(form.sillytavern_api_keys ?? '').filter((key) => apiKeyList.value.includes(key)),
)

const sillyTavernKeysLabel = computed(() => {
  const first = sillyTavernKeys.value[0]
  if (first === undefined) return t('settings.sillyTavernKeysAll')
  return revealKey.value ? first : maskKey(first)
})
</script>

<template>
  <SettingRow
    :label="t('settings.sillyTavernKeys')"
    group-id="setting-sillytavern-keys"
    :description="t('settings.sillyTavernKeysHelp')"
    effect="immediate"
    :changed="changedFields.has('sillytavern_api_keys')"
    :env="environmentKey('sillytavern_api_keys')"
  >
    <div v-if="apiKeyList.length > 0" role="group" aria-labelledby="setting-sillytavern-keys-label">
      <FilterMenu
        field
        :class="inputClass"
        :label="sillyTavernKeysLabel"
        :badge="sillyTavernKeys.length > 1 ? `+${sillyTavernKeys.length - 1}` : ''"
        :options="apiKeyList"
        :selected="sillyTavernKeys"
        :format="(key: string) => (revealKey ? key : maskKey(key))"
        :search-label="t('settings.keySearch')"
        :empty-label="t('settings.keyNone')"
        :clear-label="t('settings.sillyTavernKeysClear')"
        @change="form.sillytavern_api_keys = $event.join(',')"
      />
    </div>
    <div
      v-else
      class="flex flex-wrap items-center gap-x-3 gap-y-1.5 rounded-md border border-dashed border-line px-3 py-2 text-xs leading-5 text-gray-400"
    >
      <span class="min-w-0 flex-1">{{ t('settings.sillyTavernKeysEmpty') }}</span>
      <button
        type="button"
        class="shrink-0 font-medium text-blue-400 hover:text-blue-300"
        @click="focusKeyInput"
      >
        {{ t('settings.apiKeyAdd') }}
      </button>
    </div>
  </SettingRow>
  <SettingRow
    :label="t('settings.replyTool')"
    control-id="setting-reply-tool"
    :description="t('settings.replyToolHelp')"
    effect="immediate"
    :changed="changedFields.has('reply_tool')"
    :env="environmentKey('reply_tool')"
  >
    <UiSwitch id="setting-reply-tool" v-model="form.reply_tool" />
  </SettingRow>
  <SettingRow
    :label="t('settings.thinkingGuard')"
    control-id="setting-thinking-guard"
    :description="t('settings.thinkingGuardHelp')"
    effect="immediate"
    :changed="changedFields.has('thinking_guard')"
    :env="environmentKey('thinking_guard')"
  >
    <UiSwitch id="setting-thinking-guard" v-model="form.thinking_guard" />
  </SettingRow>
  <SettingRow
    :label="t('settings.userMessageRewrite')"
    group-id="setting-user-message-rewrite"
    wide
    :description="t('settings.userMessageRewriteHelp')"
    effect="immediate"
    :changed="changedFields.has('user_message_rewrite')"
    :env="environmentKey('user_message_rewrite')"
  >
    <div class="space-y-2">
      <div
        class="glass-sub grid grid-cols-3 rounded-lg border border-line p-0.5"
        role="radiogroup"
        aria-labelledby="setting-user-message-rewrite-label"
      >
        <button
          v-for="option in userMessageRewriteOptions"
          :key="option.value"
          type="button"
          role="radio"
          :aria-checked="form.user_message_rewrite === option.value"
          class="rounded px-2.5 py-1.5 text-center text-xs leading-4 transition-colors"
          :class="
            form.user_message_rewrite === option.value
              ? 'bg-raised font-medium text-white ring-1 ring-line-strong/70'
              : 'text-gray-400 hover:text-gray-200'
          "
          @click="form.user_message_rewrite = option.value"
        >
          {{ t(option.label) }}
        </button>
      </div>
      <p
        data-user-message-rewrite-preview
        class="glass-sub flex flex-wrap items-baseline gap-x-2 gap-y-0.5 rounded-lg border border-line px-3 py-2 text-xs leading-5"
      >
        <span class="shrink-0 font-medium text-gray-400">{{
          t('settings.userMessageRewritePreview')
        }}</span>
        <span class="min-w-0 break-words text-gray-200">{{ userMessageRewritePreview }}</span>
      </p>
    </div>
  </SettingRow>
</template>
