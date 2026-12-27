<script setup lang="ts">
import { useI18n } from '@/i18n'
import { maskedProxy } from '@/proxy'
import SettingRow from '../SettingRow.vue'
import { useSettingsContext } from './context'

const { t } = useI18n()
const { form, config, changedFields, environmentKey, inputClass } = useSettingsContext()
</script>

<template>
  <SettingRow
    :label="t('settings.proxy')"
    control-id="setting-proxy"
    :description="t('settings.proxyHelp')"
    effect="immediate"
    :changed="changedFields.has('proxy')"
    :env="environmentKey('proxy')"
  >
    <input
      id="setting-proxy"
      v-model.trim="form.proxy"
      :class="inputClass"
      placeholder="socks5://user:pass@127.0.0.1:1080"
      autocomplete="off"
      spellcheck="false"
    />
    <p class="mt-1 text-xs break-all text-gray-500">
      {{ t('settings.activeProxy') }}:
      {{ config.active_proxy || t('settings.proxyDirect') }}
    </p>
    <div v-if="config.proxy_pool.length > 1" class="mt-2 text-xs">
      <p class="text-gray-500">{{ t('settings.proxyPool') }}</p>
      <ul class="mt-1 max-h-40 space-y-1 overflow-y-auto pr-1 [scrollbar-width:thin]">
        <li
          v-for="entry in config.proxy_pool"
          :key="entry.proxy"
          class="flex flex-wrap items-center gap-x-2 gap-y-0.5"
          data-proxy-pool-entry
        >
          <span class="break-all text-gray-300">{{ maskedProxy(entry.proxy) }}</span>
          <span v-tooltip="entry.error" :class="entry.available ? 'text-cyan-300' : 'text-red-400'">
            {{ entry.available ? t('settings.proxyAvailable') : t('settings.proxyUnavailable') }}
          </span>
          <span class="text-gray-500">
            {{ t('settings.proxyAccounts').replace('{count}', String(entry.accounts)) }}
          </span>
        </li>
      </ul>
    </div>
  </SettingRow>
</template>
