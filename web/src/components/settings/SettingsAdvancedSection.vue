<script setup lang="ts">
import { computed } from 'vue'
import { useI18n, type TranslationKey } from '@/i18n'
import type { ServiceConfig } from '@/types'
import CamoufoxSource from '../CamoufoxSource.vue'
import SettingRow from '../SettingRow.vue'
import UiIcon from '../UiIcon.vue'
import UiSelect from '../UiSelect.vue'
import UiSwitch from '../UiSwitch.vue'
import { useSettingsContext } from './context'

const { t } = useI18n()
const { form, config, changedFields, environmentKey, inputClass } = useSettingsContext()

const camoufoxBrowserModeOptions: {
  value: ServiceConfig['camoufox_browser_mode']
  label: TranslationKey
}[] = [
  { value: 'isolated', label: 'settings.camoufoxBrowserModeIsolated' },
  { value: 'shared', label: 'settings.camoufoxBrowserModeShared' },
]

// camoufoxSaved 表示 Camoufox 来源与已保存的配置相同，此时后端给的提醒对应页面上显示的选择
const camoufoxSaved = computed(
  () =>
    form.camoufox_path === config.value.camoufox_path &&
    form.camoufox_version === config.value.camoufox_version,
)

// camoufoxWarning 与 camoufoxFeatures 是所选 Camoufox 与内置版本不一致的提醒与不可用的功能，与内置相同时为空
const camoufoxWarning = computed(() =>
  camoufoxSaved.value ? (config.value.camoufox_version_warning ?? '') : '',
)
const camoufoxFeatures = computed(() =>
  camoufoxSaved.value ? (config.value.camoufox_unavailable_features ?? []) : [],
)

// sharedUnavailable 表示所选 Camoufox 不支持共用浏览器方式而该行选了共用
const sharedUnavailable = computed(
  () =>
    form.camoufox_browser_mode === 'shared' &&
    camoufoxFeatures.value.some((item) => item.startsWith('共用浏览器方式')),
)
</script>

<template>
  <p v-if="form.waa_backend !== 'camoufox'" class="mb-2 text-xs leading-5 text-gray-400">
    {{ t('settings.camoufoxOnlyHint') }}
  </p>
  <SettingRow
    :label="t('settings.camoufoxHeaded')"
    control-id="setting-camoufox-headed"
    :description="t('settings.camoufoxHeadedHelp')"
    effect="immediate"
    :changed="changedFields.has('camoufox_headed')"
    :env="environmentKey('camoufox_headed')"
    :disabled="form.waa_backend !== 'camoufox'"
  >
    <template
      v-if="
        form.waa_backend === 'camoufox' &&
        form.camoufox_headed &&
        !config.camoufox_display_available
      "
      #note
    >
      <p class="mt-1 flex items-start gap-1.5 text-xs leading-5 text-gray-400">
        <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
        {{ t('settings.camoufoxHeadedNoDisplay') }}
      </p>
    </template>
    <UiSwitch id="setting-camoufox-headed" v-model="form.camoufox_headed" />
  </SettingRow>
  <SettingRow
    :label="t('settings.camoufoxBrowserMode')"
    control-id="setting-camoufox-browser-mode"
    :description="t('settings.camoufoxBrowserModeHelp')"
    effect="immediate"
    :changed="changedFields.has('camoufox_browser_mode')"
    :env="environmentKey('camoufox_browser_mode')"
    :disabled="form.waa_backend !== 'camoufox'"
  >
    <UiSelect
      id="setting-camoufox-browser-mode"
      v-model="form.camoufox_browser_mode"
      :disabled="form.waa_backend !== 'camoufox'"
      :class="inputClass"
    >
      <option
        v-for="option in camoufoxBrowserModeOptions"
        :key="option.value"
        :value="option.value"
      >
        {{ t(option.label) }}
      </option>
    </UiSelect>
    <template v-if="sharedUnavailable" #note>
      <p class="mt-1 flex items-start gap-1.5 text-xs leading-5 text-gray-400">
        <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
        {{ t('settings.camoufoxSharedUnavailable') }}
      </p>
    </template>
  </SettingRow>
  <SettingRow
    :label="t('settings.camoufoxSource')"
    group-id="setting-camoufox-source"
    :description="t('settings.camoufoxSourceHelp')"
    effect="service"
    :changed="changedFields.has('camoufox_path') || changedFields.has('camoufox_version')"
    :env="environmentKey(form.camoufox_path ? 'camoufox_path' : 'camoufox_version')"
    :disabled="form.waa_backend !== 'camoufox'"
  >
    <CamoufoxSource
      role="group"
      aria-labelledby="setting-camoufox-source-label"
      :path="form.camoufox_path"
      :version="form.camoufox_version"
      :builtin-version="config.camoufox_builtin_version"
      :warning="camoufoxWarning"
      :features="camoufoxFeatures"
      :builtin-major="config.camoufox_firefox_major"
      :disabled="form.waa_backend !== 'camoufox'"
      @change="
        (path, version) => {
          form.camoufox_path = path
          form.camoufox_version = version
        }
      "
    />
  </SettingRow>
</template>
