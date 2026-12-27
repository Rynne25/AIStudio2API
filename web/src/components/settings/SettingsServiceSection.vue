<script setup lang="ts">
import { computed } from 'vue'
import { parseAccountBindings } from '@/accountBindings'
import { maskKey } from '@/apikey'
import { desktopPlatform } from '@/desktop'
import { useI18n, type TranslationKey } from '@/i18n'
import AccountFilterMenu from '../AccountFilterMenu.vue'
import ApiKeyInput from '../ApiKeyInput.vue'
import PathList from '../PathList.vue'
import SettingRow from '../SettingRow.vue'
import UiIcon from '../UiIcon.vue'
import UiSelect from '../UiSelect.vue'
import UiSwitch from '../UiSwitch.vue'
import { useSettingsContext } from './context'

const { t } = useI18n()
const {
  form,
  config,
  accounts,
  changedFields,
  environmentKey,
  inputClass,
  revealKey,
  apiKeyList,
  focusKeyInput,
} = useSettingsContext()

// fileSharingKinds 是文件分享链接打开后出现的各类文件：上传的文件与生成的视频，各自决定没有指定 share 的请求是否分享，example 是结果里多出的字段
const fileSharingKinds: {
  field: 'file_sharing_uploads' | 'file_sharing_videos'
  label: TranslationKey
  example: string
}[] = [
  {
    field: 'file_sharing_uploads',
    label: 'settings.fileSharingUploads',
    example: '"drive_link": "https://drive.google.com/file/d/1AbC…/preview"',
  },
  {
    field: 'file_sharing_videos',
    label: 'settings.fileSharingVideos',
    example:
      '"status": "completed",\n"drive_link": "https://drive.google.com/file/d/1XyZ…/preview"',
  },
]

// previewFallback 表示保存的预览地址已在本次启动生效，但端口不可用、预览服务改用了空闲端口
const previewFallback = computed(
  () =>
    !config.value.management_restart_required &&
    form.preview_listen_addr === config.value.preview_listen_addr &&
    config.value.preview_listen_addr !== config.value.active_preview_listen_addr,
)

// writeKeyAccounts 按 API key 的顺序写回 api_key_accounts，去掉已不在 key 列表中的绑定
function writeKeyAccounts(bindings: Map<string, string[]>): void {
  form.api_key_accounts = apiKeyList.value
    .filter((key) => bindings.has(key))
    .map((key) => `${key}:${bindings.get(key)!.join('|')}`)
    .join(',')
}

const keyBindings = computed(() => parseAccountBindings(form.api_key_accounts ?? ''))

function keyAccountsText(key: string): string {
  return (keyBindings.value.get(key) ?? [])
    .map((id) => accounts.value.find((account) => account.id === id)?.label ?? id)
    .join(', ')
}

function setKeyAccounts(key: string, ids: string[]): void {
  const bindings = new Map(keyBindings.value)
  if (ids.length > 0) bindings.set(key, ids)
  else bindings.delete(key)
  writeKeyAccounts(bindings)
}
</script>

<template>
  <SettingRow
    :label="t('settings.autoStart')"
    control-id="setting-auto-start"
    :description="t('settings.autoStartHelp')"
    effect="launch"
    :changed="changedFields.has('auto_start')"
    :env="environmentKey('auto_start')"
  >
    <UiSwitch id="setting-auto-start" v-model="form.auto_start" />
  </SettingRow>
  <SettingRow
    v-if="desktopPlatform === 'darwin'"
    :label="t('settings.hideDockIcon')"
    control-id="setting-hide-dock-icon"
    :description="t('settings.hideDockIconHelp')"
    effect="immediate"
    :changed="changedFields.has('hide_dock_icon')"
    :env="environmentKey('hide_dock_icon')"
  >
    <UiSwitch id="setting-hide-dock-icon" v-model="form.hide_dock_icon" />
  </SettingRow>
  <SettingRow
    :label="t('settings.listen')"
    control-id="setting-listen"
    :description="t('settings.listenHelp')"
    effect="management"
    :changed="changedFields.has('listen_addr')"
    :env="environmentKey('listen_addr')"
  >
    <input
      id="setting-listen"
      v-model.trim="form.listen_addr"
      :class="inputClass"
      autocomplete="off"
      spellcheck="false"
    />
    <p
      v-if="form.listen_addr !== config.active_listen_addr"
      class="mt-1 text-xs break-all text-gray-500"
    >
      {{ t('settings.activeValue') }}: {{ config.active_listen_addr }}
    </p>
  </SettingRow>
  <SettingRow
    :label="t('settings.previewListen')"
    control-id="setting-preview-listen"
    :description="t('settings.previewListenHelp')"
    effect="management"
    :changed="changedFields.has('preview_listen_addr')"
    :env="environmentKey('preview_listen_addr')"
  >
    <input
      id="setting-preview-listen"
      v-model.trim="form.preview_listen_addr"
      :class="inputClass"
      autocomplete="off"
      spellcheck="false"
    />
    <p
      v-if="previewFallback"
      class="mt-1 flex items-start gap-1.5 text-xs [overflow-wrap:anywhere] text-yellow-300"
    >
      <UiIcon name="warning" :size="14" class="mt-px shrink-0" />{{
        t('settings.previewFallback')
          .replace('{configured}', config.preview_listen_addr)
          .replace('{active}', config.active_preview_listen_addr)
      }}
    </p>
    <p
      v-else-if="form.preview_listen_addr !== config.active_preview_listen_addr"
      class="mt-1 text-xs break-all text-gray-500"
    >
      {{ t('settings.activeValue') }}: {{ config.active_preview_listen_addr }}
    </p>
  </SettingRow>
  <SettingRow
    :label="t('settings.apiKey')"
    control-id="setting-api-key"
    :description="t('settings.apiKeyHelp')"
    effect="immediate"
    :changed="changedFields.has('proxy_api_key')"
    :env="environmentKey('proxy_api_key')"
  >
    <ApiKeyInput
      v-model="form.proxy_api_key"
      v-model:revealed="revealKey"
      input-id="setting-api-key"
    />
  </SettingRow>
  <SettingRow
    v-if="accounts.length > 0"
    :label="t('settings.apiKeyAccounts')"
    group-id="setting-api-key-accounts"
    :description="t('settings.apiKeyAccountsHelp')"
    effect="immediate"
    :changed="changedFields.has('api_key_accounts')"
    :env="environmentKey('api_key_accounts')"
  >
    <div
      v-if="apiKeyList.length > 0"
      role="group"
      aria-labelledby="setting-api-key-accounts-label"
      class="grid max-h-60 grid-cols-[auto_minmax(0,1fr)] items-center gap-x-3 gap-y-2 overflow-y-auto pr-1 [scrollbar-width:thin]"
    >
      <template v-for="key in apiKeyList" :key="key">
        <span
          v-tooltip.overflow="revealKey ? key : maskKey(key)"
          data-api-key
          class="max-w-40 truncate rounded border border-line bg-raised px-2 py-0.5 font-mono text-xs text-gray-200"
          >{{ revealKey ? key : maskKey(key) }}</span
        >
        <div v-tooltip="keyAccountsText(key)" class="min-w-0">
          <AccountFilterMenu
            field
            class="w-full min-w-0 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-2.5 py-1.5 text-xs text-gray-200 transition focus:border-cyan-400/60"
            :accounts="accounts"
            :selected="keyBindings.get(key) ?? []"
            :aria-label="`${maskKey(key)} · ${t('settings.apiKeyAccounts')}`"
            @change="setKeyAccounts(key, $event)"
          />
        </div>
      </template>
    </div>
    <div
      v-else
      class="flex flex-wrap items-center gap-x-3 gap-y-1.5 rounded-md border border-dashed border-line px-3 py-2 text-xs leading-5 text-gray-400"
    >
      <span class="min-w-0 flex-1">{{ t('settings.apiKeyAccountsEmpty') }}</span>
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
    :label="t('settings.authPath')"
    control-id="setting-auth-path"
    :description="t('settings.authPathHelp')"
    effect="service"
    :changed="changedFields.has('auth_states')"
    :env="environmentKey('auth_states')"
  >
    <PathList
      input-id="setting-auth-path"
      :input-class="inputClass"
      :value="form.auth_states"
      @change="form.auth_states = $event"
    />
  </SettingRow>
  <SettingRow
    :label="t('settings.mediaOutput')"
    control-id="setting-media-output"
    :description="t('settings.mediaOutputHelp')"
    effect="immediate"
    :changed="changedFields.has('media_output')"
    :env="environmentKey('media_output')"
  >
    <UiSelect id="setting-media-output" v-model="form.media_output" :class="inputClass">
      <option value="inline">{{ t('settings.mediaOutputInline') }}</option>
      <option value="url">{{ t('settings.mediaOutputURL') }}</option>
    </UiSelect>
  </SettingRow>
  <SettingRow
    v-if="form.media_output === 'url'"
    :label="t('settings.mediaBaseURL')"
    control-id="setting-media-base-url"
    :description="t('settings.mediaBaseURLHelp')"
    effect="immediate"
    :changed="changedFields.has('media_base_url')"
    :env="environmentKey('media_base_url')"
  >
    <input
      id="setting-media-base-url"
      v-model.trim="form.media_base_url"
      :class="inputClass"
      placeholder="https://example.com"
      autocomplete="off"
      spellcheck="false"
    />
  </SettingRow>
  <SettingRow
    :label="t('settings.fileSharing')"
    control-id="setting-file-sharing"
    :description="t('settings.fileSharingHelp')"
    effect="immediate"
    :changed="changedFields.has('file_sharing')"
    :env="environmentKey('file_sharing')"
  >
    <UiSwitch id="setting-file-sharing" v-model="form.file_sharing" />
  </SettingRow>
  <div v-if="form.file_sharing" class="ml-1 border-l border-line pl-4">
    <SettingRow
      v-for="kind in fileSharingKinds"
      :key="kind.field"
      :label="t(kind.label)"
      :control-id="`setting-${kind.field.replaceAll('_', '-')}`"
      effect="immediate"
      :changed="changedFields.has(kind.field)"
      :env="environmentKey(kind.field)"
    >
      <template #note>
        <pre
          class="glass-sub mt-2 overflow-x-auto rounded-lg border border-line px-3 py-2 font-mono text-xs text-gray-300"
          >{{ kind.example }}</pre>
      </template>
      <UiSwitch :id="`setting-${kind.field.replaceAll('_', '-')}`" v-model="form[kind.field]" />
    </SettingRow>
  </div>
</template>
