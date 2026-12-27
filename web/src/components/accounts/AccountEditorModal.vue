<script setup lang="ts">
import { computed } from 'vue'
import { FocusScope } from 'reka-ui'
import { useTransitionText } from '@/accountState'
import { useI18n } from '@/i18n'
import type { Account, AccountDraft } from '@/types'
import AccountEnvironmentFields from '../AccountEnvironmentFields.vue'
import UiIcon from '../UiIcon.vue'
import { dismissOverlay, pressOverlay } from './modalHelpers'

const props = defineProps<{
  open: boolean
  draft: AccountDraft
  accounts: Account[]
  editingAccountID: string
  pendingAction: string
  now: number
  restoreModalFocus: (event: Event) => void
}>()

const emit = defineEmits<{
  close: []
  save: []
  'update:enabled': [value: boolean]
  'update:note': [value: string]
}>()

const { t } = useI18n()
const { transitionStep, transitionElapsed } = useTransitionText()

// savingText 是编辑保存进行中时该账户后台操作的当前步骤与已用时间，保存在等账户的在途请求结束时显示在对话框中
const savingText = computed(() => {
  const account = props.accounts.find((item) => item.id === props.editingAccountID)
  return account?.transition === 'saving' && props.pendingAction.startsWith('edit:')
    ? [transitionStep(account), transitionElapsed(account, props.now)].filter(Boolean).join(' · ')
    : ''
})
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
        aria-labelledby="account-editor-title"
        tabindex="-1"
        @submit.prevent="emit('save')"
      >
        <div class="mb-4 flex items-center justify-between">
          <h3 id="account-editor-title" class="text-lg font-bold text-white">
            {{ t('accounts.editTitle') }}
          </h3>
          <button
            v-tooltip="t('common.close')"
            class="rounded p-1 text-gray-500 hover:bg-line hover:text-white"
            type="button"
            :aria-label="t('common.close')"
            @click="emit('close')"
          >
            <UiIcon name="close" :size="15" />
          </button>
        </div>
        <p v-tooltip.overflow="draft.label" class="mb-4 truncate text-sm text-gray-300">
          {{ draft.label }}
        </p>
        <div class="space-y-4">
          <label class="flex items-center justify-between">
            <span class="text-sm font-medium text-gray-400">{{ t('common.enable') }}</span>
            <input
              :checked="draft.enabled"
              class="h-4 w-4 accent-blue-600"
              type="checkbox"
              @change="emit('update:enabled', ($event.target as HTMLInputElement).checked)"
            />
          </label>
          <label class="block">
            <span
              class="mb-1 flex items-center justify-between gap-2 text-sm font-medium text-gray-400"
            >
              <span>{{ t('accounts.note') }}</span>
              <span class="text-xs font-normal text-gray-500 tabular-nums"
                >{{ [...draft.note].length }}/120</span
              >
            </span>
            <input
              :value="draft.note"
              maxlength="120"
              class="w-full rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-3 py-2 text-sm text-white transition focus:border-cyan-400/60 focus:outline-none"
              :placeholder="t('accounts.notePlaceholder')"
              @input="emit('update:note', ($event.target as HTMLInputElement).value)"
            />
            <span class="mt-1 block text-xs text-gray-500">{{ t('accounts.noteHelp') }}</span>
          </label>
          <AccountEnvironmentFields :model-value="draft" />
        </div>
        <p v-if="savingText" class="mt-4 text-xs text-gray-400" aria-live="polite">
          {{ savingText }}
        </p>
        <div class="mt-6 flex gap-2">
          <button
            class="glass-btn flex-1 rounded-lg py-2 text-sm text-gray-200 transition hover:text-white"
            type="button"
            @click="emit('close')"
          >
            {{ t('common.cancel') }}
          </button>
          <button
            class="glass-btn-primary flex flex-1 items-center justify-center gap-2 rounded-lg py-2 text-sm font-medium text-white transition disabled:opacity-50"
            type="submit"
            :disabled="pendingAction !== ''"
            :aria-busy="pendingAction.startsWith('edit:')"
          >
            <UiIcon v-if="pendingAction.startsWith('edit:')" name="spinner" :size="14" />
            {{ t('common.save') }}
          </button>
        </div>
      </form>
    </FocusScope>
  </div>
</template>
