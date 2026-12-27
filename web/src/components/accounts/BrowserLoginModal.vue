<script setup lang="ts">
import { FocusScope } from 'reka-ui'
import { useI18n } from '@/i18n'
import AccountEnvironmentFields from '../AccountEnvironmentFields.vue'
import UiIcon from '../UiIcon.vue'
import { dismissOverlay, pressOverlay } from './modalHelpers'

defineProps<{
  open: boolean
  accountEnvironment: { proxy: string; locale: string; timezone: string }
  pendingAction: string
  restoreModalFocus: (event: Event) => void
}>()

const emit = defineEmits<{
  close: []
  submit: []
}>()

const { t } = useI18n()
</script>

<template>
  <div
    v-if="open"
    class="glass-overlay modal-overlay"
    @pointerdown="pressOverlay"
    @click="dismissOverlay($event, () => emit('close'))"
  >
    <FocusScope trapped loop as-child @unmount-auto-focus="restoreModalFocus">
      <form
        class="glass-modal mx-4 w-full max-w-md rounded-xl p-6 focus:outline-none"
        role="dialog"
        aria-modal="true"
        aria-labelledby="browser-login-title"
        tabindex="-1"
        @submit.prevent="emit('submit')"
      >
        <div class="mb-4 flex items-center justify-between">
          <h3 id="browser-login-title" class="text-lg font-bold text-white">
            {{ t('accounts.browserLogin') }}
          </h3>
          <button
            v-tooltip="t('common.close')"
            class="rounded p-1 text-gray-500 hover:bg-line hover:text-white disabled:opacity-50"
            type="button"
            :disabled="pendingAction === 'browser-login'"
            :aria-label="t('common.close')"
            @click="emit('close')"
          >
            <UiIcon name="close" :size="15" />
          </button>
        </div>
        <div class="space-y-4">
          <AccountEnvironmentFields :model-value="accountEnvironment" />
        </div>
        <div class="mt-6 flex gap-2">
          <button
            class="glass-btn flex-1 rounded-lg py-2 text-sm text-gray-200 transition hover:text-white disabled:opacity-50"
            type="button"
            :disabled="pendingAction === 'browser-login'"
            @click="emit('close')"
          >
            {{ t('common.cancel') }}
          </button>
          <button
            class="glass-btn-primary flex-1 rounded-lg py-2 text-sm font-medium text-white transition disabled:opacity-50"
            type="submit"
            :disabled="pendingAction !== ''"
            :aria-busy="pendingAction === 'browser-login'"
          >
            {{ t('accounts.browserLogin') }}
          </button>
        </div>
      </form>
    </FocusScope>
  </div>
</template>
