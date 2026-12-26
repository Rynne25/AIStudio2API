<script setup lang="ts">
import { computed, onUnmounted, reactive, ref, watch } from 'vue'
import { FocusScope } from 'reka-ui'
import { api } from '@/api'
import { useI18n } from '@/i18n'
import type { RemoteSyncRole, RemoteSyncStatus } from '@/types'
import UiIcon from './UiIcon.vue'

defineOptions({ name: 'RemoteSyncModal' })

const props = defineProps<{
  open: boolean
}>()

const emit = defineEmits<{
  close: []
  notice: [message: string, tone: 'success' | 'error']
  imported: []
}>()

const { errorText } = useI18n()

const status = ref<RemoteSyncStatus | null>(null)
const loading = ref(false)
const saving = ref(false)
const acting = ref<'pull' | 'push' | ''>('')
const showPassphrase = ref(false)
const copiedKey = ref<'topic' | 'pass' | ''>('')

const form = reactive<{
  role: RemoteSyncRole
  passphrase: string
  ntfyUrl: string
}>({
  role: 'off',
  passphrase: '',
  ntfyUrl: 'https://ntfy.sh',
})

const roleOptions: Array<{
  id: RemoteSyncRole
  title: string
  subtitle: string
  badge: string
}> = [
  {
    id: 'off',
    title: 'Tắt đồng bộ',
    subtitle: 'Không gửi và không nhận tài khoản qua mạng',
    badge: 'Mặc định',
  },
  {
    id: 'receiver',
    title: 'Máy Nhận (1 chiều)',
    subtitle: 'Chỉ kéo tài khoản mới chưa có cục bộ (giữ nguyên khóa DBSC)',
    badge: 'SSE + 45s',
  },
  {
    id: 'sender',
    title: 'Máy Gửi (1 chiều)',
    subtitle: 'Tự mã hóa AES-256-GCM và đẩy tài khoản mới lên relay ntfy',
    badge: 'E2EE Push',
  },
]

let pollTimer: number | null = null
let overlayTarget: EventTarget | null = null

const passphraseValid = computed(() => {
  if (form.role === 'off') return true
  const typed = form.passphrase.trim()
  if (typed.length >= 12) return true
  return typed.length === 0 && Boolean(status.value?.passphraseSet)
})

const activeBadge = computed(() => {
  if (!status.value || status.value.role === 'off') return { label: 'Đang tắt', tone: 'neutral' }
  if (status.value.role === 'receiver') {
    return status.value.connectedSse
      ? { label: 'SSE Trực tuyến', tone: 'cyan' }
      : { label: 'Máy Nhận · Đang chờ', tone: 'indigo' }
  }
  return { label: 'Máy Gửi · Sẵn sàng', tone: 'cyan' }
})

async function loadStatus(silent = false): Promise<void> {
  if (!silent) loading.value = true
  try {
    const next = await api.remoteSyncStatus()
    const firstLoad = status.value === null
    status.value = next
    if (!saving.value && (firstLoad || !silent)) {
      form.role = next.role
      form.ntfyUrl = next.ntfyUrl || 'https://ntfy.sh'
    }
  } catch (err) {
    if (!silent) emit('notice', errorText(err), 'error')
  } finally {
    if (!silent) loading.value = false
  }
}

function generatePassphrase(): void {
  const alphabet = 'abcdefghjkmnpqrstuvwxyzABCDEFGHJKMNPQRSTUVWXYZ23456789'
  const buf = new Uint8Array(24)
  crypto.getRandomValues(buf)
  let out = ''
  for (let i = 0; i < buf.length; i++) {
    out += alphabet[buf[i]! % alphabet.length]
  }
  form.passphrase = `${out.slice(0, 6)}-${out.slice(6, 12)}-${out.slice(12, 18)}-${out.slice(18, 24)}`
  showPassphrase.value = true
}

async function copyText(text: string, kind: 'topic' | 'pass'): Promise<void> {
  if (!text) return
  try {
    await navigator.clipboard.writeText(text)
    copiedKey.value = kind
    window.setTimeout(() => {
      if (copiedKey.value === kind) copiedKey.value = ''
    }, 1500)
  } catch {
    emit('notice', 'Không thể sao chép vào khay nhớ tạm', 'error')
  }
}

async function saveConfig(): Promise<void> {
  if (!passphraseValid.value) {
    emit('notice', 'Cụm mật khẩu E2EE cần ít nhất 12 ký tự', 'error')
    return
  }
  saving.value = true
  try {
    const trimmedPass = form.passphrase.trim()
    const updated = await api.updateRemoteSyncConfig({
      role: form.role,
      ntfyUrl: form.ntfyUrl.trim() || 'https://ntfy.sh',
      ...(trimmedPass ? { passphrase: trimmedPass } : {}),
    })
    status.value = updated
    form.passphrase = ''
    form.role = updated.role
    form.ntfyUrl = updated.ntfyUrl
    emit('notice', 'Đã lưu cấu hình đồng bộ E2EE', 'success')
  } catch (err) {
    emit('notice', errorText(err), 'error')
  } finally {
    saving.value = false
  }
}

async function runPullNow(): Promise<void> {
  acting.value = 'pull'
  try {
    const res = await api.pullRemoteSync()
    await loadStatus(true)
    if (res.imported > 0) emit('imported')
    emit(
      'notice',
      `Đã kiểm tra relay: nhập ${res.imported} mới, bỏ qua ${res.skipped} trùng, lỗi ${res.errors}`,
      res.errors > 0 && res.imported === 0 ? 'error' : 'success',
    )
  } catch (err) {
    emit('notice', errorText(err), 'error')
  } finally {
    acting.value = ''
  }
}

async function runPushAll(): Promise<void> {
  acting.value = 'push'
  try {
    const res = await api.pushRemoteSync()
    await loadStatus(true)
    emit(
      'notice',
      `Đã đẩy ${res.pushed} tài khoản lên relay E2EE (${res.skipped} bỏ qua, ${res.errors} lỗi)`,
      res.errors > 0 && res.pushed === 0 ? 'error' : 'success',
    )
  } catch (err) {
    emit('notice', errorText(err), 'error')
  } finally {
    acting.value = ''
  }
}

function formatTime(ts?: number): string {
  if (!ts) return '—'
  return new Date(ts).toLocaleTimeString(undefined, { hour12: false })
}

function startPolling(): void {
  stopPolling()
  pollTimer = window.setInterval(() => {
    void loadStatus(true)
  }, 5000)
}

function stopPolling(): void {
  if (pollTimer !== null) {
    window.clearInterval(pollTimer)
    pollTimer = null
  }
}

function onPointerDownOverlay(e: PointerEvent): void {
  overlayTarget = e.target === e.currentTarget ? e.currentTarget : null
}

function onClickOverlay(e: MouseEvent): void {
  if (overlayTarget === e.currentTarget && e.target === e.currentTarget) {
    emit('close')
  }
  overlayTarget = null
}

watch(
  () => props.open,
  (isOpen) => {
    if (isOpen) {
      status.value = null
      form.passphrase = ''
      showPassphrase.value = false
      void loadStatus(false)
      startPolling()
    } else {
      stopPolling()
    }
  },
  { immediate: true },
)

onUnmounted(stopPolling)
</script>

<template>
  <Teleport to="body">
    <div
      v-if="open"
      class="glass-overlay modal-overlay"
      @pointerdown="onPointerDownOverlay"
      @click="onClickOverlay"
    >
      <FocusScope trapped loop as-child>
        <div
          class="glass-modal mx-4 flex max-h-[calc(100dvh-2rem)] w-full max-w-2xl flex-col rounded-xl p-6 focus:outline-none"
          role="dialog"
          aria-modal="true"
          aria-labelledby="remote-sync-title"
          tabindex="-1"
        >
          <div class="mb-4 flex items-start justify-between gap-3">
            <div class="min-w-0">
              <div class="flex flex-wrap items-center gap-2">
                <span
                  class="flex size-8 items-center justify-center rounded-lg border border-cyan-400/25 bg-cyan-500/10 text-cyan-300"
                >
                  <UiIcon name="network" :size="16" />
                </span>
                <h3 id="remote-sync-title" class="text-lg font-bold text-white">
                  Đồng bộ tài khoản từ xa (E2EE v2)
                </h3>
                <span
                  class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium"
                  :class="
                    activeBadge.tone === 'cyan'
                      ? 'border-cyan-400/30 bg-cyan-500/15 text-cyan-200'
                      : activeBadge.tone === 'indigo'
                        ? 'border-indigo-400/30 bg-indigo-500/15 text-indigo-200'
                        : 'border-white/15 bg-white/5 text-gray-300'
                  "
                >
                  <span
                    class="size-1.5 rounded-full"
                    :class="
                      activeBadge.tone === 'cyan'
                        ? 'animate-pulse bg-cyan-300'
                        : activeBadge.tone === 'indigo'
                          ? 'bg-indigo-300'
                          : 'bg-gray-400'
                    "
                  />
                  {{ activeBadge.label }}
                </span>
              </div>
              <p class="mt-1 text-xs text-gray-400">
                Mã hóa đầu cuối AES-256-GCM qua relay ntfy, tương thích trực tiếp với 9Router.
              </p>
            </div>
            <button
              class="rounded p-1 text-gray-400 transition hover:bg-raised hover:text-white"
              type="button"
              aria-label="Đóng"
              @click="emit('close')"
            >
              <UiIcon name="close" :size="18" />
            </button>
          </div>

          <div class="min-h-0 flex-1 space-y-4 overflow-y-auto pr-1">
            <!-- Strict 1-way role selector -->
            <div>
              <span class="mb-2 block text-xs font-medium text-gray-300">
                Vai trò đồng bộ của máy này (1 chiều nghiêm ngặt)
              </span>
              <div class="grid gap-2 sm:grid-cols-3" role="radiogroup" aria-label="Vai trò đồng bộ">
                <button
                  v-for="opt in roleOptions"
                  :key="opt.id"
                  type="button"
                  role="radio"
                  :aria-checked="form.role === opt.id"
                  class="flex flex-col rounded-lg border p-3 text-left transition"
                  :class="
                    form.role === opt.id
                      ? 'border-cyan-400/50 bg-cyan-500/12 text-white shadow-[0_0_20px_-10px_rgba(34,211,238,0.45)]'
                      : 'border-line bg-surface/60 text-gray-300 hover:border-white/20 hover:bg-raised/60'
                  "
                  @click="form.role = opt.id"
                >
                  <div class="flex items-center justify-between gap-1.5">
                    <span class="text-xs font-semibold">{{ opt.title }}</span>
                    <span
                      class="rounded px-1.5 py-0.5 text-[10px] font-medium"
                      :class="
                        form.role === opt.id
                          ? 'bg-cyan-400/20 text-cyan-200'
                          : 'bg-white/5 text-gray-400'
                      "
                    >
                      {{ opt.badge }}
                    </span>
                  </div>
                  <p class="mt-1.5 text-[11px] leading-relaxed text-gray-400">
                    {{ opt.subtitle }}
                  </p>
                </button>
              </div>
            </div>

            <!-- Passphrase + ntfy server -->
            <div class="grid gap-3 sm:grid-cols-2">
              <div class="sm:col-span-2">
                <div class="mb-1 flex flex-wrap items-center justify-between gap-2">
                  <label for="sync-passphrase" class="text-xs font-medium text-gray-300">
                    Cụm mật khẩu E2EE (tối thiểu 12 ký tự)
                  </label>
                  <div class="flex items-center gap-2">
                    <span
                      v-if="status?.passphraseSet"
                      class="rounded border border-cyan-400/25 bg-cyan-500/10 px-1.5 py-0.5 text-[10px] font-medium text-cyan-200"
                    >
                      Đã thiết lập ({{ status.passphraseLength }} ký tự)
                    </span>
                    <button
                      type="button"
                      class="text-[11px] text-cyan-300 transition hover:text-cyan-200"
                      @click="generatePassphrase"
                    >
                      Tạo mã ngẫu nhiên
                    </button>
                    <button
                      v-if="form.passphrase"
                      type="button"
                      class="text-[11px] text-gray-400 transition hover:text-white"
                      @click="copyText(form.passphrase, 'pass')"
                    >
                      {{ copiedKey === 'pass' ? 'Đã chép' : 'Chép mã' }}
                    </button>
                  </div>
                </div>
                <div class="relative flex items-center">
                  <input
                    id="sync-passphrase"
                    v-model="form.passphrase"
                    :type="showPassphrase ? 'text' : 'password'"
                    autocomplete="off"
                    spellcheck="false"
                    class="w-full rounded-lg border border-line bg-canvas px-3 py-2 pr-16 font-mono text-xs text-white placeholder-gray-500 transition focus:border-cyan-400/60 focus:outline-none"
                    :placeholder="
                      status?.passphraseSet
                        ? 'Để trống để giữ nguyên cụm mật khẩu hiện tại...'
                        : 'Nhập mật khẩu chung giữa các máy (≥ 12 ký tự)...'
                    "
                  />
                  <button
                    type="button"
                    class="absolute right-2 rounded px-2 py-1 text-[11px] text-gray-400 transition hover:text-white"
                    @click="showPassphrase = !showPassphrase"
                  >
                    {{ showPassphrase ? 'Ẩn' : 'Hiện' }}
                  </button>
                </div>
              </div>

              <div>
                <label for="sync-ntfy-url" class="mb-1 block text-xs font-medium text-gray-300">
                  Máy chủ ntfy relay
                </label>
                <input
                  id="sync-ntfy-url"
                  v-model="form.ntfyUrl"
                  type="url"
                  spellcheck="false"
                  class="w-full rounded-lg border border-line bg-canvas px-3 py-2 font-mono text-xs text-white placeholder-gray-500 transition focus:border-cyan-400/60 focus:outline-none"
                  placeholder="https://ntfy.sh"
                />
              </div>

              <div>
                <span class="mb-1 block text-xs font-medium text-gray-300">Kênh Topic dẫn xuất</span>
                <div
                  class="flex h-[34px] items-center justify-between gap-2 rounded-lg border border-line bg-canvas/70 px-3 font-mono text-xs text-gray-300"
                >
                  <span class="truncate">{{ status?.topic || 'Chưa có topic' }}</span>
                  <button
                    v-if="status?.topic"
                    type="button"
                    class="shrink-0 text-[11px] text-cyan-300 hover:text-cyan-200"
                    @click="copyText(status.topic, 'topic')"
                  >
                    {{ copiedKey === 'topic' ? 'Đã chép' : 'Chép' }}
                  </button>
                </div>
              </div>
            </div>

            <!-- Action Bar -->
            <div
              class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-line bg-surface/50 px-3.5 py-2.5"
            >
              <div class="text-[11px] text-gray-400">
                <span>ID máy: </span>
                <code class="font-mono text-gray-200">{{ status?.machineId?.slice(0, 12) || '—' }}</code>
                <span v-if="status?.lastSyncAt" class="ml-2">
                  · Đồng bộ cuối: {{ formatTime(status.lastSyncAt) }}
                </span>
              </div>
              <div class="flex flex-wrap items-center gap-2">
                <button
                  v-if="status?.role === 'receiver' && status.active"
                  type="button"
                  class="glass-btn flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium text-cyan-200 transition hover:text-white disabled:opacity-50"
                  :disabled="acting !== '' || saving"
                  @click="runPullNow"
                >
                  <UiIcon
                    :name="acting === 'pull' ? 'spinner' : 'download'"
                    :size="14"
                  />
                  Kiểm tra ngay
                </button>
                <button
                  v-if="status?.role === 'sender' && status.active"
                  type="button"
                  class="glass-btn flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium text-cyan-200 transition hover:text-white disabled:opacity-50"
                  :disabled="acting !== '' || saving"
                  @click="runPushAll"
                >
                  <UiIcon
                    :name="acting === 'push' ? 'spinner' : 'arrowUp'"
                    :size="14"
                  />
                  Đẩy tất cả ngay
                </button>
                <button
                  type="button"
                  class="glass-btn-primary flex items-center gap-1.5 rounded-lg px-3.5 py-1.5 text-xs font-medium text-white transition disabled:opacity-50"
                  :disabled="saving || !passphraseValid"
                  @click="saveConfig"
                >
                  <UiIcon v-if="saving" name="spinner" :size="14" />
                  Lưu cấu hình
                </button>
              </div>
            </div>

            <div
              v-if="status?.lastError"
              class="rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-2 text-xs text-rose-200"
            >
              Lỗi kết nối gần nhất: {{ status.lastError }}
            </div>

            <!-- Tracked Sender Devices -->
            <div v-if="status?.devices && status.devices.length > 0" class="space-y-2">
              <div class="flex items-center justify-between">
                <h4 class="text-xs font-semibold text-gray-300">
                  Thiết bị nguồn đã nhận ({{ status.devices.length }})
                </h4>
              </div>
              <div class="grid gap-2 sm:grid-cols-2">
                <div
                  v-for="dev in status.devices"
                  :key="dev.machineId"
                  class="rounded-lg border border-line bg-surface/60 px-3 py-2"
                >
                  <div class="flex items-center justify-between gap-2">
                    <span class="truncate text-xs font-semibold text-white">{{ dev.hostname }}</span>
                    <span class="shrink-0 font-mono text-[10px] text-cyan-300">
                      {{ dev.packetCount }} gói
                    </span>
                  </div>
                  <div class="mt-1 flex items-center justify-between text-[11px] text-gray-400">
                    <span class="truncate font-mono">{{ dev.machineId.slice(0, 12) }}</span>
                    <span>{{ formatTime(dev.lastSeen) }}</span>
                  </div>
                </div>
              </div>
            </div>

            <!-- Sync Event Feed -->
            <div class="space-y-2">
              <div class="flex items-center justify-between">
                <h4 class="text-xs font-semibold text-gray-300">Nhật ký đồng bộ gần đây</h4>
                <button
                  type="button"
                  class="flex items-center gap-1 text-[11px] text-gray-400 transition hover:text-white"
                  :disabled="loading"
                  @click="loadStatus(false)"
                >
                  <UiIcon :name="loading ? 'spinner' : 'refresh'" :size="12" />
                  Làm mới
                </button>
              </div>
              <div
                v-if="!status?.events || status.events.length === 0"
                class="rounded-lg border border-line/70 bg-canvas/40 px-3 py-4 text-center text-xs text-gray-500"
              >
                Chưa có sự kiện đồng bộ nào trong phiên này.
              </div>
              <ul v-else class="max-h-44 space-y-1.5 overflow-y-auto pr-1">
                <li
                  v-for="(ev, idx) in status.events"
                  :key="`${ev.timestamp}-${idx}`"
                  class="flex items-start justify-between gap-2 rounded-lg border border-line/60 bg-canvas/60 px-3 py-2 text-xs"
                >
                  <div class="min-w-0">
                    <div class="flex flex-wrap items-center gap-1.5">
                      <span
                        class="rounded px-1.5 py-0.5 text-[10px] font-medium"
                        :class="
                          ev.kind === 'error'
                            ? 'bg-rose-500/15 text-rose-300'
                            : ev.kind === 'skipped'
                              ? 'bg-amber-500/15 text-amber-300'
                              : ev.kind === 'imported' || ev.kind === 'pushed' || ev.kind === 'batch'
                                ? 'bg-cyan-500/15 text-cyan-200'
                                : 'bg-indigo-500/15 text-indigo-200'
                        "
                      >
                        {{
                          ev.kind === 'imported'
                            ? 'Đã nhập'
                            : ev.kind === 'pushed' || ev.kind === 'batch'
                              ? 'Đã đẩy'
                              : ev.kind === 'skipped'
                                ? 'Giữ DBSC'
                                : ev.kind === 'error'
                                  ? 'Lỗi'
                                  : 'Cấu hình'
                        }}
                      </span>
                      <span v-if="ev.email" class="truncate font-mono text-white">
                        {{ ev.email }}
                      </span>
                      <span v-if="ev.device" class="text-[11px] text-gray-500">
                        ({{ ev.device }})
                      </span>
                    </div>
                    <p class="mt-0.5 text-[11px] text-gray-400">{{ ev.message }}</p>
                  </div>
                  <span class="shrink-0 font-mono text-[11px] text-gray-500">
                    {{ formatTime(ev.timestamp) }}
                  </span>
                </li>
              </ul>
            </div>
          </div>
        </div>
      </FocusScope>
    </div>
  </Teleport>
</template>
