<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { FocusScope } from 'reka-ui'
import { api } from '@/api'
import type { ChromiumBrowserEntry, VaultAccountEntry } from '@/types'
import UiIcon from '../UiIcon.vue'
import { dismissOverlay, pressOverlay } from './modalHelpers'

const props = defineProps<{
  open: boolean
  accountEnvironment: { proxy: string; locale: string; timezone: string }
  pendingAction: string
  runAction: (key: string, action: () => Promise<void>) => Promise<void>
  clearPendingAction: () => void
  onActionError: (error: unknown) => void
  restoreModalFocus: (event: Event) => void
}>()

const emit = defineEmits<{
  close: []
}>()

const baseUrl = ref('')
const pin = ref('')
const accounts = ref<VaultAccountEntry[]>([])
const browsers = ref<ChromiumBrowserEntry[]>([])
const selected = ref<string[]>([])
const loading = ref(false)
const loaded = ref(false)
const errorText = ref('')
const filterText = ref('')

const filteredAccounts = computed(() => {
  const q = filterText.value.trim().toLowerCase()
  if (!q) return accounts.value
  return accounts.value.filter(
    (a) => a.email.toLowerCase().includes(q) || (a.note || '').toLowerCase().includes(q),
  )
})

const selectableEmails = computed(() =>
  filteredAccounts.value.filter((a) => a.canDecrypt).map((a) => a.email),
)

const allSelected = computed(
  () =>
    selectableEmails.value.length > 0 &&
    selectableEmails.value.every((em) => selected.value.includes(em)),
)

async function loadBrowsers(): Promise<void> {
  try {
    browsers.value = await api.chromiumBrowsers()
  } catch {
    browsers.value = []
  }
}

async function discover(): Promise<void> {
  if (!baseUrl.value.trim()) {
    errorText.value = 'Vui lòng nhập địa chỉ Kho 2FA (https://...).'
    return
  }
  if (!pin.value.trim()) {
    errorText.value = 'Vui lòng nhập PIN Kho 2FA.'
    return
  }
  loading.value = true
  errorText.value = ''
  try {
    const res = await api.discoverVaultAccounts({
      baseUrl: baseUrl.value.trim(),
      pin: pin.value,
    })
    accounts.value = res.accounts
    browsers.value = res.browsers
    selected.value = res.accounts
      .filter((a) => a.canDecrypt && !a.imported)
      .map((a) => a.email)
    loaded.value = true
  } catch (err) {
    errorText.value = err instanceof Error ? err.message : 'Không kết nối được Kho 2FA.'
  } finally {
    loading.value = false
  }
}

function toggleEmail(email: string): void {
  const idx = selected.value.indexOf(email)
  if (idx >= 0) selected.value.splice(idx, 1)
  else selected.value.push(email)
}

function toggleAll(): void {
  if (allSelected.value) {
    selected.value = selected.value.filter((em) => !selectableEmails.value.includes(em))
  } else {
    const set = new Set([...selected.value, ...selectableEmails.value])
    selected.value = [...set]
  }
}

async function importSelected(): Promise<void> {
  if (selected.value.length === 0) return
  await props.runAction('vault-import', async () => {
    await api.importVaultAccounts({
      baseUrl: baseUrl.value.trim(),
      pin: pin.value,
      emails: [...selected.value],
      proxy: props.accountEnvironment.proxy,
      locale: props.accountEnvironment.locale,
      timezone: props.accountEnvironment.timezone,
    })
    props.clearPendingAction()
    resetState()
    emit('close')
  })
}

function resetState(): void {
  pin.value = ''
  accounts.value = []
  selected.value = []
  loaded.value = false
  errorText.value = ''
  filterText.value = ''
}

function handleClose(): void {
  if (props.pendingAction === 'vault-import') return
  resetState()
  emit('close')
}

watch(
  () => props.open,
  (open) => {
    if (open) {
      void loadBrowsers()
    } else {
      resetState()
    }
  },
)
</script>

<template>
  <div
    v-if="open"
    class="glass-overlay modal-overlay p-4"
    @pointerdown="pressOverlay"
    @click="dismissOverlay($event, handleClose)"
  >
    <FocusScope trapped loop as-child @unmount-auto-focus="restoreModalFocus">
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby="vault-import-title"
        tabindex="-1"
        class="glass-modal flex max-h-[85vh] w-full max-w-2xl flex-col rounded-2xl p-6 focus:outline-none"
        @keydown.esc.stop.prevent="handleClose"
      >
        <div class="mb-4 flex items-start justify-between gap-3">
          <div>
            <h3 id="vault-import-title" class="text-base font-semibold text-white">
              Nhập từ Kho 2FA (Camoucat)
            </h3>
            <p class="mt-1 text-xs leading-5 text-gray-300">
              Kết nối Kho 2FA của bạn, dùng mã PIN để giải mã
              <span class="font-mono text-cyan-200">session_state</span> đã đồng bộ và nhập hàng
              loạt vào AIStudio2API.
            </p>
          </div>
          <button
            type="button"
            class="rounded-lg p-1.5 text-gray-400 transition-colors hover:bg-raised hover:text-white"
            aria-label="Đóng"
            @click="handleClose"
          >
            <UiIcon name="close" :size="16" />
          </button>
        </div>

        <!-- Vault connection form -->
        <div class="mb-3 rounded-xl border border-line bg-white/[0.03] p-3.5">
          <div class="mb-2 grid gap-2 sm:grid-cols-[1fr_160px_auto]">
            <label class="flex flex-col gap-1">
              <span class="text-[11px] font-medium text-gray-300">Địa chỉ Kho 2FA</span>
              <input
                v-model="baseUrl"
                type="url"
                placeholder="https://vault.example.com"
                autocomplete="off"
                spellcheck="false"
                class="glass-sub h-9 rounded-lg border border-line px-3 text-xs text-white placeholder:text-gray-500"
              />
            </label>
            <label class="flex flex-col gap-1">
              <span class="text-[11px] font-medium text-gray-300">Mã PIN</span>
              <input
                v-model="pin"
                type="password"
                autocomplete="new-password"
                placeholder="Nhập PIN..."
                class="glass-sub h-9 rounded-lg border border-line px-3 text-xs text-white placeholder:text-gray-500"
                @keydown.enter.prevent="discover"
              />
            </label>
            <div class="flex flex-col justify-end">
              <button
                type="button"
                class="glass-btn-primary flex h-9 items-center justify-center gap-1.5 rounded-lg px-4 text-xs font-semibold text-white disabled:opacity-40"
                :disabled="loading"
                @click="discover"
              >
                <UiIcon v-if="loading" name="spinner" :size="13" />
                {{ loaded ? 'Tải lại' : 'Kết nối & quét' }}
              </button>
            </div>
          </div>
          <p v-if="!loaded && !errorText" class="text-[11px] leading-5 text-gray-400">
            Mã PIN chỉ dùng trong phiên này để giải mã dữ liệu và không được lưu lại.
          </p>
          <p v-if="errorText" class="text-xs text-rose-300">{{ errorText }}</p>
        </div>

        <!-- Account list -->
        <div v-if="loaded" class="mb-3 flex min-h-0 flex-1 flex-col">
          <div class="mb-2 flex flex-wrap items-center justify-between gap-2">
            <input
              v-model="filterText"
              type="text"
              placeholder="Lọc email..."
              class="glass-sub h-8 w-56 max-w-full rounded-lg border border-line px-2.5 text-xs text-white placeholder:text-gray-500"
            />
            <div class="flex items-center gap-3 text-xs">
              <span class="text-gray-400 tabular-nums">
                Sẵn sàng {{ selectableEmails.length }}/{{ filteredAccounts.length }}
              </span>
              <button
                type="button"
                class="text-cyan-300 hover:underline disabled:opacity-40"
                :disabled="selectableEmails.length === 0"
                @click="toggleAll"
              >
                {{ allSelected ? 'Bỏ chọn tất cả' : `Chọn tất cả (${selectableEmails.length})` }}
              </button>
            </div>
          </div>

          <div
            class="min-h-0 flex-1 divide-y divide-line overflow-y-auto rounded-xl border border-line bg-canvas/80"
          >
            <label
              v-for="acc in filteredAccounts"
              :key="acc.id || acc.email"
              class="flex items-center gap-3 px-3 py-2 text-xs transition-colors"
              :class="acc.canDecrypt ? 'cursor-pointer hover:bg-white/[0.04]' : 'opacity-60'"
            >
              <input
                type="checkbox"
                :checked="selected.includes(acc.email)"
                :disabled="!acc.canDecrypt"
                class="accent-cyan-400"
                @change="toggleEmail(acc.email)"
              />
              <div class="min-w-0 flex-1">
                <div class="truncate font-mono text-gray-100">{{ acc.email }}</div>
                <div class="text-[10px] text-gray-400">
                  <template v-if="acc.canDecrypt">
                    {{ acc.cookies }} cookies sẵn sàng
                  </template>
                  <template v-else-if="acc.hasSession">
                    Có session_state nhưng giải mã lỗi (kiểm tra PIN)
                  </template>
                  <template v-else>
                    Chưa có session_state được đồng bộ
                  </template>
                </div>
              </div>
              <span
                v-if="acc.imported"
                class="rounded-full border border-emerald-400/30 bg-emerald-500/12 px-2 py-0.5 text-[10px] text-emerald-200"
              >
                Đã có
              </span>
            </label>
            <div
              v-if="filteredAccounts.length === 0"
              class="px-4 py-8 text-center text-xs text-gray-400"
            >
              Không có tài khoản khớp bộ lọc.
            </div>
          </div>
        </div>

        <!-- Detected Chromium browsers (info only) -->
        <div
          v-if="browsers.some((b) => b.exists)"
          class="rounded-xl border border-line bg-white/[0.025] p-3"
        >
          <div class="mb-1.5 text-[11px] font-medium text-gray-300">
            Trình duyệt phát hiện trên máy
            <span class="font-normal text-gray-400">(chỉ để tham khảo — không tự đọc cookie)</span>
          </div>
          <div class="flex flex-wrap gap-1.5">
            <span
              v-for="b in browsers.filter((x) => x.exists)"
              :key="b.id"
              class="inline-flex items-center gap-1.5 rounded-full border border-cyan-400/25 bg-cyan-500/10 px-2.5 py-0.5 text-[11px] text-cyan-100"
            >
              {{ b.name }}
              <span class="font-mono text-[10px] text-cyan-300/85">{{ b.profiles }} profile</span>
            </span>
          </div>
          <p class="mt-1.5 text-[11px] leading-5 text-gray-400">
            Với Edge / Brave / trình duyệt thường: dùng <strong>Dán Cookie</strong>, hoặc mở kèm
            <span class="font-mono text-gray-200">--remote-debugging-port=9222</span> rồi chọn
            <strong>Nhập từ trình duyệt chống phát hiện</strong>.
          </p>
        </div>

        <div class="mt-4 flex items-center justify-end gap-2">
          <button
            type="button"
            class="glass-btn h-9 rounded-lg px-4 text-xs text-gray-200"
            @click="handleClose"
          >
            Đóng
          </button>
          <button
            type="button"
            class="glass-btn-primary flex h-9 items-center gap-1.5 rounded-lg px-4 text-xs font-semibold text-white disabled:opacity-40"
            :disabled="selected.length === 0 || pendingAction === 'vault-import'"
            @click="importSelected"
          >
            <UiIcon v-if="pendingAction === 'vault-import'" name="spinner" :size="13" />
            Nhập {{ selected.length }} tài khoản
          </button>
        </div>
      </div>
    </FocusScope>
  </div>
</template>
