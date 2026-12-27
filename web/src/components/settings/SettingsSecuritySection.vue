<script setup lang="ts">
import { useI18n } from '@/i18n'
import SettingRow from '../SettingRow.vue'
import UiSwitch from '../UiSwitch.vue'
import { useSettingsContext } from './context'

const { t } = useI18n()
const {
  form,
  changedFields,
  environmentKey,
  inputClass,
  adminPassword,
  adminPasswordError,
  adminPasswordInput,
} = useSettingsContext()
</script>

<template>
  <SettingRow
    :label="t('settings.adminAuth')"
    control-id="setting-admin-auth"
    :description="t('settings.adminAuthHelp')"
    effect="immediate"
    :changed="changedFields.has('admin_auth_enabled')"
    :env="environmentKey('admin_auth_enabled')"
  >
    <UiSwitch id="setting-admin-auth" v-model="form.admin_auth_enabled" />
  </SettingRow>
  <template v-if="form.admin_auth_enabled">
    <SettingRow
      :label="t('auth.username')"
      control-id="setting-admin-username"
      effect="immediate"
      :changed="changedFields.has('admin_username')"
      :env="environmentKey('admin_username')"
    >
      <input
        id="setting-admin-username"
        v-model.trim="form.admin_username"
        name="admin_username"
        autocomplete="username"
        :class="inputClass"
      />
    </SettingRow>
    <SettingRow
      :label="t('settings.adminPassword')"
      control-id="setting-admin-password"
      effect="immediate"
      :changed="adminPassword !== ''"
      :env="environmentKey('admin_password')"
    >
      <input
        id="setting-admin-password"
        :ref="(el) => (adminPasswordInput = el as HTMLInputElement | null)"
        v-model="adminPassword"
        name="admin_password"
        type="password"
        autocomplete="new-password"
        :required="form.admin_auth_enabled && !form.admin_password_set"
        :aria-invalid="adminPasswordError !== '' || undefined"
        :placeholder="
          form.admin_password_set ? t('settings.keepPassword') : t('settings.adminPasswordRequired')
        "
        :class="inputClass"
      />
      <p v-if="adminPasswordError" role="alert" class="mt-1 text-xs text-red-300">
        {{ adminPasswordError }}
      </p>
    </SettingRow>
  </template>
  <SettingRow
    :label="t('settings.requestBodyLog')"
    control-id="setting-body-log"
    :description="t('settings.requestBodyLogHelp')"
    effect="immediate"
    :changed="changedFields.has('request_body_log')"
    :env="environmentKey('request_body_log')"
  >
    <UiSwitch id="setting-body-log" v-model="form.request_body_log" />
  </SettingRow>
  <SettingRow
    :label="t('settings.logFile')"
    control-id="setting-log-file"
    :description="t('settings.logFileHelp')"
    effect="immediate"
    :changed="changedFields.has('log_file')"
    :env="environmentKey('log_file')"
  >
    <UiSwitch id="setting-log-file" v-model="form.log_file" />
  </SettingRow>
  <SettingRow
    :label="t('settings.logMaxTotal')"
    control-id="setting-log-max-total"
    :description="t('settings.logMaxTotalHelp')"
    effect="immediate"
    :changed="changedFields.has('log_max_total_mb')"
    :env="environmentKey('log_max_total_mb')"
  >
    <input
      id="setting-log-max-total"
      v-model.number="form.log_max_total_mb"
      :class="inputClass"
      type="number"
      min="20"
    />
  </SettingRow>
</template>
