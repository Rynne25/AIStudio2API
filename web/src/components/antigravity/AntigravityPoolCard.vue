<script setup lang="ts">
import { computed, onActivated, onMounted, reactive, ref } from 'vue'
import { ChevronDown, RefreshCw, RotateCcw } from '@lucide/vue'
import { api } from '@/api'
import type { AntigravityPoolAccount, AntigravityPoolConfig, AntigravityPoolStatus } from '@/types'
import UiIcon from '../UiIcon.vue'
import UiSwitch from '../UiSwitch.vue'

const emit = defineEmits<{
  notice: [message: string, tone: 'success' | 'error' | 'info']
}>()

const pool = ref<AntigravityPoolStatus | null>(null)
const busy = ref('')
const expanded = ref(false)
const showAccounts = ref(false)
const filterText = ref('')
const secretDraft = ref('')

const form = reactive<AntigravityPoolConfig>({
  enabled: false,
  sourceDbPath: '',
  strategy: 'round_robin',
  maxRetries: 3,
  persistTokens: false,
  clientId: '',
})

function syncForm(st: AntigravityPoolStatus) {
  form.enabled = st.config.enabled
  form.sourceDbPath = st.config.sourceDbPath
  form.strategy = st.config.strategy === 'priority' ? 'priority' : 'round_robin'
  form.maxRetries = st.config.maxRetries || 3
  form.persistTokens = !!st.config.persistTokens
  form.clientId = st.config.clientId || ''
}

async function load(silent = true) {
  if (!silent) busy.value = 'load'
  try {
    const st = await api.antigravityPoolStatus()
    pool.value = st
    syncForm(st)
  } catch (err) {
    if (!silent) {
      emit('notice', err instanceof Error ? err.message : 'Không tải được pool Antigravity.', 'error')
    }
  } finally {
    if (!silent) busy.value = ''
  }
}

async function save(resync = false) {
  busy.value = 'save'
  try {
    const payload: AntigravityPoolConfig = {
      ...form,
      maxRetries: Math.min(10, Math.max(1, Number(form.maxRetries) || 3)),
      ...(secretDraft.value.trim() ? { clientSecret: secretDraft.value.trim() } : {}),
    }
    const st = await api.updateAntigravityPool(payload, resync)
    pool.value = st
    syncForm(st)
    secretDraft.value = ''
    emit('notice', 'Đã lưu cấu hình xoay tài khoản Antigravity gốc (9router).', 'success')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Lưu cấu hình pool thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function toggleEnabled(enabled: boolean) {
  const prev = pool.value?.config
  if (!prev) {
    form.enabled = enabled
    await save(false)
    return
  }
  busy.value = 'save'
  try {
    const st = await api.updateAntigravityPool({ ...prev, enabled }, false)
    pool.value = st
    form.enabled = st.config.enabled
    emit(
      'notice',
      enabled
        ? 'Đã bật xoay tài khoản Antigravity gốc (9router).'
        : 'Đã tắt xoay tài khoản Antigravity gốc.',
      'success',
    )
  } catch (err) {
    form.enabled = prev.enabled
    emit('notice', err instanceof Error ? err.message : 'Cập nhật trạng thái pool thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function syncPool() {
  busy.value = 'sync'
  try {
    const st = await api.syncAntigravityPool()
    pool.value = st
    syncForm(st)
    emit('notice', `Đã đồng bộ ${st.totalAccounts} tài khoản Antigravity từ 9router.`, 'success')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Đồng bộ 9router thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function resetAccount(id = '') {
  busy.value = id ? `reset:${id}` : 'resetAll'
  try {
    const st = await api.resetAntigravityPool(id)
    pool.value = st
    emit(
      'notice',
      id ? 'Đã xóa cooldown / lỗi cho tài khoản.' : 'Đã reset lỗi cho toàn bộ pool.',
      'success',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Reset lỗi thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function toggleDisabled(acc: AntigravityPoolAccount) {
  busy.value = `toggle:${acc.id}`
  try {
    const st = await api.setAntigravityPoolAccountDisabled(acc.id, !acc.disabled)
    pool.value = st
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Cập nhật tài khoản thất bại.', 'error')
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
      label: acc.disableReason || 'Tạm tắt',
      cls: 'border-rose-500/35 bg-rose-500/10 text-rose-200',
    }
  }
  if (acc.validationBlock) {
    return {
      label: 'Cần xác minh',
      cls: 'border-orange-400/35 bg-orange-500/10 text-orange-200',
    }
  }
  const modelCd = acc.modelCooldowns ? Object.keys(acc.modelCooldowns).length : 0
  if (acc.globalCooldown || modelCd > 0) {
    return {
      label: modelCd > 0 ? `Cooldown (${modelCd})` : 'Cooldown',
      cls: 'border-amber-400/35 bg-amber-500/10 text-amber-200',
    }
  }
  return {
    label: 'Sẵn sàng',
    cls: 'border-emerald-400/35 bg-emerald-500/10 text-emerald-200',
  }
}

onMounted(() => {
  void load(true)
})

onActivated(() => {
  void load(true)
})
</script>

<template>
  <article class="glass-card aurora-enter overflow-hidden rounded-2xl border border-line">
    <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3.5 sm:px-5">
      <div class="min-w-0">
        <div class="flex flex-wrap items-center gap-2">
          <h3 class="text-sm font-semibold text-white">
            Xoay tài khoản Antigravity gốc (9router)
          </h3>
          <span
            v-if="pool"
            class="rounded-full border px-2 py-0.5 text-[10px] font-medium"
            :class="
              pool.config.enabled
                ? 'border-emerald-400/35 bg-emerald-500/10 text-emerald-200'
                : 'border-white/15 bg-white/5 text-gray-300'
            "
          >
            {{ pool.healthyAccounts }}/{{ pool.totalAccounts }} khỏe
          </span>
          <span
            v-if="pool && pool.coolingAccounts > 0"
            class="rounded-full border border-amber-400/30 bg-amber-500/10 px-2 py-0.5 text-[10px] text-amber-200"
          >
            {{ pool.coolingAccounts }} cooldown
          </span>
          <span
            v-if="pool && pool.disabledCount > 0"
            class="rounded-full border border-rose-400/30 bg-rose-500/10 px-2 py-0.5 text-[10px] text-rose-200"
          >
            {{ pool.disabledCount }} tắt/lỗi
          </span>
          <span
            v-if="pool && !pool.hasOAuthSecret"
            class="rounded-full border border-amber-400/40 bg-amber-500/10 px-2 py-0.5 text-[10px] text-amber-200"
          >
            Thiếu OAuth secret
          </span>
        </div>
        <p class="mt-0.5 text-[11px] text-gray-400">
          Đọc chỉ-đọc từ SQLite của 9router, tự refresh OAuth và xoay Round-robin / Priority cho
          model gốc (cả khi dùng Token giả lập lẫn đăng nhập thật).
        </p>
      </div>

      <div class="flex flex-wrap items-center gap-2">
        <button
          type="button"
          class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs text-gray-200 transition disabled:opacity-50"
          :disabled="busy !== ''"
          @click="syncPool"
        >
          <UiIcon v-if="busy === 'sync'" name="spinner" :size="12" />
          <RefreshCw v-else :size="12" />
          Đồng bộ 9router
        </button>
        <button
          type="button"
          class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs text-gray-200 transition disabled:opacity-50"
          :disabled="busy !== '' || !pool || pool.totalAccounts === 0"
          @click="resetAccount('')"
        >
          <RotateCcw :size="12" />
          Reset lỗi
        </button>
        <UiSwitch
          id="ag-pool-enabled"
          :model-value="form.enabled"
          :disabled="busy === 'save'"
          @update:model-value="toggleEnabled"
        />
      </div>
    </div>

    <div
      v-if="pool?.lastSyncError"
      class="mx-4 mb-3 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-[11px] text-rose-200 sm:mx-5"
    >
      {{ pool.lastSyncError }}
    </div>

    <div class="border-t border-line px-4 py-3 sm:px-5">
      <div class="flex flex-wrap items-center justify-between gap-2 text-[11px] text-gray-400">
        <div class="flex flex-wrap items-center gap-3">
          <span>Lượt xoay: <strong class="font-mono text-gray-200">{{ pool?.rotationsTotal ?? 0 }}</strong></span>
          <span>Thử lại: <strong class="font-mono text-gray-200">{{ pool?.retriesTotal ?? 0 }}</strong></span>
          <span>Chiến lược: <strong class="text-gray-200">{{ form.strategy === 'priority' ? 'Priority' : 'Round-robin' }}</strong></span>
          <span>Max retry: <strong class="font-mono text-gray-200">{{ form.maxRetries }}</strong></span>
        </div>

        <div class="flex items-center gap-2">
          <button
            type="button"
            class="glass-btn flex h-7 items-center gap-1 rounded-md px-2 text-[11px] text-gray-300"
            @click="showAccounts = !showAccounts"
          >
            {{ showAccounts ? 'Ẩn danh sách' : `Danh sách (${pool?.totalAccounts ?? 0})` }}
          </button>
          <button
            type="button"
            class="glass-btn flex h-7 items-center gap-1 rounded-md px-2 text-[11px] text-gray-300"
            @click="expanded = !expanded"
          >
            Cấu hình
            <ChevronDown
              :size="13"
              class="transition-transform"
              :class="expanded ? 'rotate-180' : ''"
            />
          </button>
        </div>
      </div>

      <div v-if="expanded" class="mt-3 grid gap-3 border-t border-line pt-3 sm:grid-cols-2 lg:grid-cols-4">
        <label class="block sm:col-span-2">
          <span class="mb-1 block text-[11px] text-gray-400">Đường dẫn SQLite 9router (chỉ đọc)</span>
          <input
            v-model="form.sourceDbPath"
            type="text"
            class="glass-input h-8 w-full rounded-lg px-2.5 font-mono text-xs text-gray-100"
            placeholder="C:\Users\...\AppData\Roaming\9router\db\data.sqlite"
          />
        </label>

        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">Chiến lược xoay</span>
          <select
            v-model="form.strategy"
            class="glass-input h-8 w-full rounded-lg px-2.5 text-xs text-gray-100"
          >
            <option value="round_robin">Round-robin (đều vòng)</option>
            <option value="priority">Priority (ưu tiên 9router)</option>
          </select>
        </label>

        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">Số lần thử lại tối đa</span>
          <input
            v-model.number="form.maxRetries"
            type="number"
            min="1"
            max="10"
            class="glass-input h-8 w-full rounded-lg px-2.5 font-mono text-xs text-gray-100"
          />
        </label>

        <label class="block sm:col-span-2">
          <span class="mb-1 block text-[11px] text-gray-400">
            OAuth Client Secret (tùy chọn — để trống sẽ tự lấy từ env/9router)
          </span>
          <input
            v-model="secretDraft"
            type="password"
            class="glass-input h-8 w-full rounded-lg px-2.5 font-mono text-xs text-gray-100"
            :placeholder="pool?.hasOAuthSecret ? 'Đã có sẵn (nhập mới để ghi đè)' : 'GOCSPX-...'"
          />
        </label>

        <div class="glass-sub flex items-center justify-between gap-2 rounded-lg border border-line px-3 py-1.5">
          <label for="ag-pool-persist" class="text-[11px] text-gray-300">
            Lưu token mã hóa (DPAPI)
          </label>
          <UiSwitch id="ag-pool-persist" v-model="form.persistTokens" />
        </div>

        <div class="flex items-center justify-end gap-2">
          <button
            type="button"
            class="glass-btn-primary flex h-8 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white transition disabled:opacity-50"
            :disabled="busy === 'save'"
            @click="save(true)"
          >
            <UiIcon v-if="busy === 'save'" name="spinner" :size="12" />
            Lưu &amp; Đồng bộ
          </button>
        </div>
      </div>

      <div v-if="showAccounts" class="mt-3 border-t border-line pt-3">
        <div class="mb-2 flex items-center justify-between gap-2">
          <input
            v-model="filterText"
            type="text"
            class="glass-input h-7 w-full max-w-xs rounded-lg px-2.5 text-xs text-gray-100"
            placeholder="Lọc email, tier hoặc lý do lỗi..."
          />
          <span class="text-[11px] text-gray-400">
            Hiển thị {{ filteredAccounts.length }}/{{ pool?.totalAccounts ?? 0 }}
          </span>
        </div>

        <div class="max-h-64 overflow-auto rounded-xl border border-line">
          <table class="w-full text-left text-[11px]">
            <thead class="sticky top-0 bg-surface-900/95 text-gray-400">
              <tr>
                <th class="px-3 py-2 font-medium">Email</th>
                <th class="px-2 py-2 font-medium">Tier</th>
                <th class="px-2 py-2 font-medium">Trạng thái</th>
                <th class="px-2 py-2 font-medium text-right">OK / Lỗi</th>
                <th class="px-3 py-2 font-medium">Lỗi gần nhất</th>
                <th class="px-3 py-2 font-medium text-right">Thao tác</th>
              </tr>
            </thead>
            <tbody class="divide-y divide-line">
              <tr
                v-for="acc in filteredAccounts"
                :key="acc.id"
                class="hover:bg-white/[0.03]"
              >
                <td class="px-3 py-1.5 font-mono text-gray-200">{{ acc.email || acc.name || acc.id }}</td>
                <td class="px-2 py-1.5 uppercase text-gray-400">{{ acc.tier || '-' }}</td>
                <td class="px-2 py-1.5">
                  <span
                    class="inline-flex rounded-full border px-2 py-0.5 text-[10px]"
                    :class="accountBadge(acc).cls"
                  >
                    {{ accountBadge(acc).label }}
                  </span>
                </td>
                <td class="px-2 py-1.5 text-right font-mono text-gray-300">
                  {{ acc.successCount }} / {{ acc.failureCount }}
                </td>
                <td class="max-w-[220px] truncate px-3 py-1.5 text-gray-400" :title="acc.lastError">
                  {{ acc.lastError || '-' }}
                </td>
                <td class="px-3 py-1.5 text-right">
                  <div class="inline-flex items-center gap-1">
                    <button
                      type="button"
                      class="glass-btn rounded px-2 py-0.5 text-[10px] text-gray-200"
                      :disabled="busy !== ''"
                      @click="resetAccount(acc.id)"
                    >
                      Reset
                    </button>
                    <button
                      type="button"
                      class="glass-btn rounded px-2 py-0.5 text-[10px]"
                      :class="acc.disabled ? 'text-emerald-200' : 'text-rose-200'"
                      :disabled="busy !== ''"
                      @click="toggleDisabled(acc)"
                    >
                      {{ acc.disabled ? 'Bật' : 'Tắt' }}
                    </button>
                  </div>
                </td>
              </tr>
              <tr v-if="filteredAccounts.length === 0">
                <td colspan="6" class="px-3 py-4 text-center text-gray-400">
                  Chưa có tài khoản Antigravity nào được nạp từ 9router.
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </article>
</template>
