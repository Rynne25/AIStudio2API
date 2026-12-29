<script setup lang="ts">
import { computed, onActivated, onBeforeUnmount, onDeactivated, onMounted, reactive, ref, watch } from 'vue'
import { ChevronDown, LogIn, Plus, RotateCcw, Trash2, Upload } from '@lucide/vue'
import { api } from '@/api'
import type { AntigravityPoolAccount, AntigravityPoolConfig, AntigravityPoolStatus } from '@/types'
import UiIcon from '../UiIcon.vue'
import UiSwitch from '../UiSwitch.vue'

const emit = defineEmits<{
  notice: [message: string, tone: 'success' | 'error' | 'info']
}>()

const pool = ref<AntigravityPoolStatus | null>(null)
const loading = ref(false)
const busy = ref('')
const expanded = ref(false)
const filterText = ref('')
const secretInput = ref('')
const jsonInput = ref('')
const sqlitePathInput = ref('')
const addEmail = ref('')
const addRefreshToken = ref('')
const addProjectId = ref('')
const addPriority = ref(0)

const form = reactive<AntigravityPoolConfig>({
  enabled: false,
  strategy: 'round_robin',
  maxRetries: 3,
  persistTokens: false,
  clientId: '',
})

let oauthPollTimer: ReturnType<typeof setInterval> | null = null

function stopOAuthPoll() {
  if (oauthPollTimer) {
    clearInterval(oauthPollTimer)
    oauthPollTimer = null
  }
}

function startOAuthPoll() {
  stopOAuthPoll()
  oauthPollTimer = setInterval(() => {
    if (!pool.value?.oauthLoginPending) {
      stopOAuthPoll()
      return
    }
    void load()
  }, 2500)
}

function isAllowedOAuthURL(raw: string): boolean {
  try {
    const u = new URL(raw)
    return u.protocol === 'https:'
  } catch {
    return false
  }
}

function syncForm(st: AntigravityPoolStatus) {
  form.enabled = st.config.enabled
  form.strategy = st.config.strategy
  form.maxRetries = st.config.maxRetries
  form.persistTokens = st.config.persistTokens
  form.clientId = st.config.clientId || ''
}

async function load() {
  loading.value = true
  try {
    const st = await api.antigravityPoolStatus()
    pool.value = st
    syncForm(st)
  } catch (err) {
    emit(
      'notice',
      err instanceof Error ? err.message : 'Không tải được trạng thái pool Antigravity.',
      'error',
    )
  } finally {
    loading.value = false
  }
}

async function saveConfig() {
  busy.value = 'save'
  try {
    const payload: AntigravityPoolConfig = {
      enabled: form.enabled,
      strategy: form.strategy,
      maxRetries: Math.max(1, Math.min(10, Number(form.maxRetries) || 3)),
      persistTokens: form.persistTokens,
      clientId: form.clientId || '',
    }
    const sec = secretInput.value.trim()
    if (sec) {
      payload.clientSecret = sec
    }
    const st = await api.updateAntigravityPool(payload)
    pool.value = st
    syncForm(st)
    secretInput.value = ''
    emit('notice', 'Đã lưu cấu hình pool tài khoản Antigravity gốc.', 'success')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Lưu cấu hình pool thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function toggleEnabled(val: boolean) {
  const prev = form.enabled
  const base = pool.value?.config
  form.enabled = val
  busy.value = 'toggle'
  try {
    const st = await api.updateAntigravityPool({
      enabled: val,
      strategy: base?.strategy ?? form.strategy,
      maxRetries: Math.max(1, Math.min(10, Number(base?.maxRetries ?? form.maxRetries) || 3)),
      persistTokens: base?.persistTokens ?? form.persistTokens,
      clientId: base?.clientId ?? form.clientId ?? '',
    })
    pool.value = st
    syncForm(st)
    emit(
      'notice',
      val
        ? 'Đã bật xoay tài khoản Antigravity gốc.'
        : 'Đã tắt xoay tài khoản Antigravity gốc.',
      'info',
    )
  } catch (err) {
    form.enabled = prev
    emit('notice', err instanceof Error ? err.message : 'Cập nhật trạng thái pool thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function addSingleAccount() {
  const rt = addRefreshToken.value.trim()
  if (!rt) {
    emit('notice', 'Vui lòng nhập refreshToken.', 'error')
    return
  }
  busy.value = 'addOne'
  try {
    const res = await api.addAntigravityPoolAccounts({
      email: addEmail.value.trim(),
      refreshToken: rt,
      projectId: addProjectId.value.trim() || undefined,
      priority: Number(addPriority.value) || 0,
      sourceActive: true,
    })
    pool.value = res.status
    addEmail.value = ''
    addRefreshToken.value = ''
    addProjectId.value = ''
    addPriority.value = 0
    emit(
      'notice',
      `Đã lưu tài khoản (thêm ${res.result.added}, cập nhật ${res.result.updated}).`,
      'success',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Thêm tài khoản thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function importJSON() {
  const raw = jsonInput.value.trim()
  if (!raw) {
    emit('notice', 'Vui lòng dán JSON tài khoản.', 'error')
    return
  }
  let parsed: unknown
  try {
    parsed = JSON.parse(raw)
  } catch {
    emit('notice', 'JSON không hợp lệ.', 'error')
    return
  }
  busy.value = 'importJson'
  try {
    const res = await api.addAntigravityPoolAccounts(parsed)
    pool.value = res.status
    jsonInput.value = ''
    emit(
      'notice',
      `Nhập JSON xong: thêm ${res.result.added}, cập nhật ${res.result.updated}, bỏ qua ${res.result.skipped}.`,
      'success',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Nhập JSON thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function importSQLiteOneShot() {
  const dbPath = sqlitePathInput.value.trim()
  if (!dbPath) {
    emit('notice', 'Vui lòng nhập đường dẫn tệp SQLite cục bộ.', 'error')
    return
  }
  busy.value = 'importSqlite'
  try {
    const res = await api.importAntigravityPoolSQLite(dbPath)
    pool.value = res.status
    sqlitePathInput.value = ''
    emit(
      'notice',
      `Đã nhập 1 lần vào kho DPAPI riêng: thêm ${res.result.added}, cập nhật ${res.result.updated}, bỏ qua ${res.result.skipped}.`,
      'success',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Nhập từ SQLite thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function startOAuth() {
  busy.value = 'oauth'
  try {
    const res = await api.startAntigravityPoolOAuth()
    if (!isAllowedOAuthURL(res.authUrl)) {
      throw new Error('URL đăng nhập OAuth không hợp lệ (chỉ chấp nhận https).')
    }
    window.open(res.authUrl, '_blank', 'noopener,noreferrer')
    emit('notice', 'Đã mở trang đăng nhập Google OAuth. Hệ thống sẽ tự cập nhật khi hoàn tất.', 'info')
    await load()
    startOAuthPoll()
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Không thể bắt đầu Google OAuth.', 'error')
  } finally {
    busy.value = ''
  }
}

async function cancelOAuth() {
  busy.value = 'oauth'
  stopOAuthPoll()
  try {
    pool.value = await api.cancelAntigravityPoolOAuth()
  } finally {
    busy.value = ''
  }
}

async function resetAll() {
  busy.value = 'reset'
  try {
    const st = await api.resetAntigravityPool('')
    pool.value = st
    emit('notice', 'Đã reset lỗi và cooldown cho toàn bộ tài khoản.', 'success')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Reset lỗi thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function resetOne(acc: AntigravityPoolAccount) {
  busy.value = `reset:${acc.id}`
  try {
    pool.value = await api.resetAntigravityPool(acc.id)
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Reset tài khoản thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function toggleAccountDisabled(acc: AntigravityPoolAccount) {
  busy.value = `dis:${acc.id}`
  try {
    pool.value = await api.setAntigravityPoolAccountDisabled(acc.id, !acc.disabled)
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Cập nhật tài khoản thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function removeAccount(acc: AntigravityPoolAccount) {
  busy.value = `del:${acc.id}`
  try {
    pool.value = await api.removeAntigravityPoolAccount(acc.id)
    emit('notice', `Đã xóa ${acc.email || acc.id} khỏi kho riêng.`, 'info')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Xóa tài khoản thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

const filteredAccounts = computed(() => {
  const list = pool.value?.accounts ?? []
  const q = filterText.value.trim().toLowerCase()
  if (!q) return list
  return list.filter(
    (a) =>
      a.email.toLowerCase().includes(q) ||
      (a.tier || '').toLowerCase().includes(q) ||
      (a.disableReason || '').toLowerCase().includes(q) ||
      (a.lastError || '').toLowerCase().includes(q),
  )
})

function accountBadge(acc: AntigravityPoolAccount): { label: string; cls: string } {
  if (acc.disabled) {
    return {
      label: acc.disableReason ? `Tắt (${acc.disableReason})` : 'Đã tắt',
      cls: 'border-rose-400/35 bg-rose-500/12 text-rose-200',
    }
  }
  if (acc.validationBlock) {
    return {
      label: 'Cần xác minh',
      cls: 'border-amber-400/40 bg-amber-500/15 text-amber-100',
    }
  }
  const hasModelCD = acc.modelCooldowns && Object.keys(acc.modelCooldowns).length > 0
  if (acc.globalCooldown || hasModelCD) {
    const count = acc.modelCooldowns ? Object.keys(acc.modelCooldowns).length : 0
    return {
      label: acc.globalCooldown ? 'Cooldown' : `Cooldown (${count})`,
      cls: 'border-amber-400/35 bg-amber-500/12 text-amber-200',
    }
  }
  return {
    label: 'Sẵn sàng',
    cls: 'border-emerald-400/35 bg-emerald-500/12 text-emerald-200',
  }
}

watch(
  () => pool.value?.oauthLoginPending,
  (pending) => {
    if (pending) {
      startOAuthPoll()
    } else {
      stopOAuthPoll()
    }
  },
)

onMounted(() => void load())
onActivated(() => void load())
onDeactivated(stopOAuthPoll)
onBeforeUnmount(stopOAuthPoll)
</script>

<template>
  <article class="aurora-enter rounded-xl border border-line bg-panel p-5 backdrop-blur-xl">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div class="flex min-w-0 flex-col gap-1">
        <div class="flex flex-wrap items-center gap-2">
          <h3 class="text-sm font-semibold text-white">
            Xoay tài khoản Antigravity gốc (Độc lập)
          </h3>
          <span
            v-if="pool"
            class="rounded-full border px-2 py-0.5 font-mono text-[10px] font-medium"
            :class="
              pool.totalAccounts > 0
                ? 'border-cyan-400/30 bg-cyan-500/10 text-cyan-200'
                : 'border-line bg-white/5 text-gray-400'
            "
          >
            {{ pool.healthyAccounts }}/{{ pool.totalAccounts }} khỏe
          </span>
          <span
            v-if="pool && pool.coolingAccounts > 0"
            class="rounded-full border border-amber-400/30 bg-amber-500/10 px-2 py-0.5 font-mono text-[10px] text-amber-200"
          >
            {{ pool.coolingAccounts }} cooldown
          </span>
          <span
            v-if="pool && pool.disabledCount > 0"
            class="rounded-full border border-rose-400/30 bg-rose-500/10 px-2 py-0.5 font-mono text-[10px] text-rose-200"
          >
            {{ pool.disabledCount }} tắt
          </span>
          <span
            v-if="pool && !pool.hasOAuthSecret"
            class="rounded-full border border-amber-400/35 bg-amber-500/12 px-2 py-0.5 text-[10px] text-amber-200"
          >
            Thiếu OAuth secret
          </span>
        </div>
        <p class="text-[11px] text-gray-400">
          Kho tài khoản riêng mã hóa DPAPI của AIStudio2API — không kết nối hay phụ thuộc ứng dụng
          bên ngoài. Hỗ trợ thêm trực tiếp, Google OAuth, hoặc nhập 1 lần từ tệp JSON/SQLite.
        </p>
      </div>

      <div class="flex flex-wrap items-center gap-2">
        <label class="flex cursor-pointer items-center gap-2 text-xs text-gray-200">
          <UiSwitch
            id="ag-pool-enabled"
            :model-value="form.enabled"
            :disabled="busy === 'toggle'"
            @update:model-value="toggleEnabled"
          />
          <span>{{ form.enabled ? 'Đang bật' : 'Đang tắt' }}</span>
        </label>

        <button
          v-if="!pool?.oauthLoginPending"
          type="button"
          class="glass-btn flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[11px] font-medium text-cyan-100 disabled:opacity-40"
          :disabled="busy !== '' || !pool?.hasOAuthSecret"
          title="Đăng nhập Google OAuth để thêm trực tiếp vào kho riêng"
          @click="startOAuth"
        >
          <LogIn :size="12" />
          Đăng nhập Google
        </button>
        <button
          v-else
          type="button"
          class="glass-btn flex h-7 items-center gap-1.5 rounded-md border-amber-400/35 px-2.5 text-[11px] font-medium text-amber-200"
          :disabled="busy !== ''"
          @click="cancelOAuth"
        >
          Hủy OAuth
        </button>

        <button
          type="button"
          class="glass-btn flex h-7 items-center gap-1.5 rounded-md px-2.5 text-[11px] font-medium text-gray-200 disabled:opacity-40"
          :disabled="busy !== '' || loading || !pool || pool.totalAccounts === 0"
          @click="resetAll"
        >
          <RotateCcw :size="12" />
          Reset lỗi
        </button>

        <button
          type="button"
          class="glass-btn flex h-7 items-center gap-1 rounded-md px-2 text-[11px] text-gray-300"
          @click="expanded = !expanded"
        >
          Quản lý &amp; Cấu hình
          <ChevronDown
            :size="13"
            class="transition-transform"
            :class="expanded ? 'rotate-180' : ''"
          />
        </button>
      </div>
    </div>

    <div
      v-if="pool?.lastImportError"
      class="mt-3 rounded-lg border border-amber-400/35 bg-amber-500/10 px-3 py-2 font-mono text-[11px] text-amber-200"
    >
      {{ pool.lastImportError }}
    </div>

    <div
      v-if="pool && pool.rotationsTotal + pool.retriesTotal > 0"
      class="mt-3 flex flex-wrap gap-4 text-[11px] text-gray-400"
    >
      <span>
        Lượt chọn: <strong class="font-mono text-gray-200">{{ pool.rotationsTotal }}</strong>
      </span>
      <span>
        Thử lại (failover): <strong class="font-mono text-gray-200">{{ pool.retriesTotal }}</strong>
      </span>
      <span v-if="pool.lastImportAt">
        Cập nhật kho:
        <strong class="font-mono text-gray-200">{{
          new Date(pool.lastImportAt).toLocaleString('vi-VN')
        }}</strong>
      </span>
    </div>

    <div v-show="expanded" class="mt-4 flex flex-col gap-4 border-t border-line pt-4">
      <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">Chiến lược xoay</span>
          <select
            v-model="form.strategy"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 text-xs text-white"
          >
            <option value="round_robin">Round-robin (đều)</option>
            <option value="priority">Priority (ưu tiên số nhỏ)</option>
          </select>
        </label>

        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">Số lần thử lại (maxRetries)</span>
          <input
            v-model.number="form.maxRetries"
            type="number"
            min="1"
            max="10"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 font-mono text-xs text-white"
          />
        </label>

        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">OAuth Client Secret (DPAPI)</span>
          <input
            v-model="secretInput"
            type="password"
            autocomplete="new-password"
            spellcheck="false"
            placeholder="Để trống để giữ nguyên"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 font-mono text-xs text-white"
          />
        </label>

        <div class="flex items-end justify-between gap-2">
          <label class="flex cursor-pointer items-center gap-2 pb-1.5 text-[11px] text-gray-300">
            <UiSwitch id="ag-pool-persist" v-model="form.persistTokens" />
            <span>Lưu cache accessToken</span>
          </label>
          <button
            type="button"
            class="flex h-8 shrink-0 items-center gap-1.5 rounded-lg border border-indigo-400/35 bg-indigo-500/18 px-3 text-xs font-medium text-indigo-100 disabled:opacity-40"
            :disabled="busy === 'save'"
            @click="saveConfig"
          >
            <UiIcon v-if="busy === 'save'" name="spinner" :size="12" />
            Lưu
          </button>
        </div>
      </div>

      <div class="grid gap-3 lg:grid-cols-2">
        <div class="flex flex-col gap-2 rounded-lg border border-line bg-white/[0.02] p-3">
          <span class="text-[11px] font-medium text-gray-200">Thêm 1 tài khoản (refreshToken)</span>
          <div class="grid gap-2 sm:grid-cols-2">
            <input
              v-model="addEmail"
              type="text"
              placeholder="email@gmail.com"
              class="glass-sub h-8 rounded-lg border border-line px-2.5 text-xs text-white"
            />
            <input
              v-model="addProjectId"
              type="text"
              placeholder="projectId (tùy chọn)"
              class="glass-sub h-8 rounded-lg border border-line px-2.5 font-mono text-xs text-white"
            />
          </div>
          <div class="flex gap-2">
            <input
              v-model="addRefreshToken"
              type="password"
              autocomplete="new-password"
              spellcheck="false"
              placeholder="refreshToken"
              class="glass-sub h-8 min-w-0 flex-1 rounded-lg border border-line px-2.5 font-mono text-xs text-white"
            />
            <input
              v-model.number="addPriority"
              type="number"
              class="glass-sub h-8 w-20 rounded-lg border border-line px-2 font-mono text-xs text-white"
              title="Độ ưu tiên"
            />
            <button
              type="button"
              class="glass-btn flex h-8 shrink-0 items-center gap-1 rounded-lg px-3 text-xs text-cyan-100 disabled:opacity-40"
              :disabled="busy !== ''"
              @click="addSingleAccount"
            >
              <Plus :size="12" />
              Thêm
            </button>
          </div>
        </div>

        <div class="flex flex-col gap-2 rounded-lg border border-line bg-white/[0.02] p-3">
          <span class="text-[11px] font-medium text-gray-200">
            Nhập 1 lần từ JSON hoặc tệp SQLite (tùy chọn)
          </span>
          <textarea
            v-model="jsonInput"
            rows="2"
            placeholder='[{"email":"...","refreshToken":"...","projectId":"..."}]'
            class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-[11px] text-white"
          />
          <div class="flex flex-wrap gap-2">
            <button
              type="button"
              class="glass-btn flex h-7 shrink-0 items-center gap-1 rounded-md px-2.5 text-[11px] text-gray-200 disabled:opacity-40"
              :disabled="busy !== ''"
              @click="importJSON"
            >
              <Upload :size="11" />
              Nhập JSON
            </button>
            <input
              v-model="sqlitePathInput"
              type="text"
              placeholder="C:\duong-dan\accounts.sqlite (nhập 1 lần)"
              class="glass-sub h-7 min-w-0 flex-1 rounded-md border border-line px-2 font-mono text-[11px] text-white"
            />
            <button
              type="button"
              class="glass-btn flex h-7 shrink-0 items-center gap-1 rounded-md px-2.5 text-[11px] text-gray-200 disabled:opacity-40"
              :disabled="busy !== ''"
              @click="importSQLiteOneShot"
            >
              Nhập SQLite
            </button>
          </div>
        </div>
      </div>

      <div class="flex flex-col gap-2">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <input
            v-model="filterText"
            type="text"
            placeholder="Lọc theo email, tier, lỗi..."
            class="glass-sub h-7 w-full max-w-xs rounded-md border border-line px-2.5 text-[11px] text-white"
          />
          <span class="text-[11px] text-gray-500">
            Hiển thị {{ filteredAccounts.length }}/{{ pool?.totalAccounts ?? 0 }} tài khoản
          </span>
        </div>

        <div class="max-h-72 overflow-auto rounded-lg border border-line">
          <table class="w-full text-left text-[11px]">
            <thead class="sticky top-0 bg-raised text-gray-400">
              <tr>
                <th class="px-3 py-2 font-medium">Email</th>
                <th class="px-2 py-2 font-medium">Tier</th>
                <th class="px-2 py-2 font-medium">Trạng thái</th>
                <th class="px-2 py-2 font-medium text-right">OK/Lỗi</th>
                <th class="px-2 py-2 font-medium">Chi tiết</th>
                <th class="px-3 py-2 font-medium text-right">Thao tác</th>
              </tr>
            </thead>
            <tbody class="divide-y divide-line">
              <tr
                v-for="acc in filteredAccounts"
                :key="acc.id"
                class="hover:bg-white/[0.02]"
              >
                <td class="px-3 py-1.5 font-mono text-gray-200">
                  {{ acc.email || acc.id }}
                  <span v-if="acc.priority" class="ml-1 text-[10px] text-gray-500">
                    p{{ acc.priority }}
                  </span>
                </td>
                <td class="px-2 py-1.5 text-gray-400">{{ acc.tier || '—' }}</td>
                <td class="px-2 py-1.5">
                  <span
                    class="inline-block rounded-full border px-2 py-0.5 text-[10px]"
                    :class="accountBadge(acc).cls"
                  >
                    {{ accountBadge(acc).label }}
                  </span>
                </td>
                <td class="px-2 py-1.5 text-right font-mono text-gray-300">
                  {{ acc.successCount }}/{{ acc.failureCount }}
                </td>
                <td class="max-w-[200px] truncate px-2 py-1.5 font-mono text-gray-500" :title="acc.lastError">
                  {{ acc.lastError || (acc.tokenValid ? 'Token hợp lệ' : '—') }}
                </td>
                <td class="px-3 py-1.5 text-right">
                  <div class="inline-flex items-center gap-1.5">
                    <button
                      type="button"
                      class="rounded border border-line px-1.5 py-0.5 text-[10px] text-gray-300 hover:bg-white/5"
                      :disabled="busy !== ''"
                      @click="resetOne(acc)"
                    >
                      Reset
                    </button>
                    <button
                      type="button"
                      class="rounded border border-line px-1.5 py-0.5 text-[10px] text-gray-300 hover:bg-white/5"
                      :disabled="busy !== ''"
                      @click="toggleAccountDisabled(acc)"
                    >
                      {{ acc.disabled ? 'Bật' : 'Tắt' }}
                    </button>
                    <button
                      type="button"
                      class="rounded border border-rose-400/30 p-0.5 text-rose-300 hover:bg-rose-500/15"
                      :disabled="busy !== ''"
                      title="Xóa tài khoản"
                      @click="removeAccount(acc)"
                    >
                      <Trash2 :size="11" />
                    </button>
                  </div>
                </td>
              </tr>
              <tr v-if="filteredAccounts.length === 0">
                <td colspan="6" class="px-3 py-6 text-center text-gray-500">
                  Chưa có tài khoản Antigravity nào trong kho riêng của AIStudio2API.
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </article>
</template>
