<script setup lang="ts">
import type { Account, AccountDraft } from '@/types'
import AccountEditorModal from './AccountEditorModal.vue'
import BrowserImportModal from './BrowserImportModal.vue'
import BrowserLoginModal from './BrowserLoginModal.vue'
import ChromeImportModal from './ChromeImportModal.vue'
import CookieImportModal from './CookieImportModal.vue'
import PairingModal from './PairingModal.vue'

defineProps<{
  panelActive: boolean
  showEditor: boolean
  showBrowserLogin: boolean
  showChromeImport: boolean
  showCookieImport: boolean
  showBrowserImport: boolean
  showPairingDialog: boolean
  draft: AccountDraft
  accounts: Account[]
  editingAccountID: string
  pendingAction: string
  now: number
  accountEnvironment: { proxy: string; locale: string; timezone: string }
  runAction: (key: string, action: () => Promise<void>) => Promise<void>
  clearPendingAction: () => void
  onActionError: (error: unknown) => void
  restoreModalFocus: (event: Event) => void
}>()

const emit = defineEmits<{
  closeEditor: []
  saveAccount: []
  closeBrowserLogin: []
  beginBrowserLogin: []
  closeChromeImport: []
  closeCookieImport: []
  closeBrowserImport: []
  switchToCookie: []
  closePairing: []
  'update:enabled': [value: boolean]
  'update:note': [value: string]
  'update:proxy': [value: string]
}>()
</script>

<template>
  <Teleport v-if="panelActive" to="body">
    <AccountEditorModal
      :open="showEditor"
      :draft="draft"
      :accounts="accounts"
      :editing-account-i-d="editingAccountID"
      :pending-action="pendingAction"
      :now="now"
      :restore-modal-focus="restoreModalFocus"
      @close="emit('closeEditor')"
      @save="emit('saveAccount')"
      @update:enabled="emit('update:enabled', $event)"
      @update:note="emit('update:note', $event)"
    />
    <BrowserLoginModal
      :open="showBrowserLogin"
      :account-environment="accountEnvironment"
      :pending-action="pendingAction"
      :restore-modal-focus="restoreModalFocus"
      @close="emit('closeBrowserLogin')"
      @submit="emit('beginBrowserLogin')"
    />
    <ChromeImportModal
      :open="showChromeImport"
      :account-environment="accountEnvironment"
      :pending-action="pendingAction"
      :run-action="runAction"
      :clear-pending-action="clearPendingAction"
      :on-action-error="onActionError"
      :restore-modal-focus="restoreModalFocus"
      @close="emit('closeChromeImport')"
    />
    <CookieImportModal
      :open="showCookieImport"
      :account-environment="accountEnvironment"
      :pending-action="pendingAction"
      :run-action="runAction"
      :clear-pending-action="clearPendingAction"
      :restore-modal-focus="restoreModalFocus"
      @close="emit('closeCookieImport')"
    />
    <BrowserImportModal
      :open="showBrowserImport"
      :account-environment="accountEnvironment"
      :pending-action="pendingAction"
      :run-action="runAction"
      :clear-pending-action="clearPendingAction"
      :on-action-error="onActionError"
      :restore-modal-focus="restoreModalFocus"
      @close="emit('closeBrowserImport')"
      @switch-to-cookie="emit('switchToCookie')"
      @update:proxy="emit('update:proxy', $event)"
    />
    <PairingModal
      :open="showPairingDialog"
      :pending-action="pendingAction"
      :run-action="runAction"
      :restore-modal-focus="restoreModalFocus"
      @close="emit('closePairing')"
    />
  </Teleport>
</template>
