<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { FocusScope } from 'reka-ui'
import { api, ApiError } from '@/api'
import { serviceURL } from '@/base'
import { copyText } from '@/clipboard'
import { useConsole } from '@/console'
import { serverTime } from '@/elapsed'
import { useI18n } from '@/i18n'
import type { PairingToken } from '@/types'
import UiIcon from '../UiIcon.vue'
import { dismissOverlay, pressOverlay } from './modalHelpers'

const props = defineProps<{
  open: boolean
  pendingAction: string
  runAction: (key: string, action: () => Promise<void>) => Promise<void>
  restoreModalFocus: (event: Event) => void
}>()

const emit = defineEmits<{
  close: []
}>()

const { t, locale, errorText } = useI18n()
const { commitDelete } = useConsole()

const loadingPairing = ref(false)
const pairingError = ref('')
let pairingLoadSeq = 0
const pairing = ref<PairingToken | null>(null)
// pairingLogin 表示远程添加在新窗口登录，否则导入那台电脑 Chrome 中的账户
const pairingLogin = ref(false)
const copiedPairing = ref(false)
let pairingTimer: number | undefined
let copyPairingTimer: number | undefined

function loopbackHost(host: string): boolean {
  const name = host.replace(/^\[|\]$/g, '')
  return name === 'localhost' || name === '::1' || /^127\.\d+\.\d+\.\d+$/.test(name)
}

// pairingSystem 是运行命令的电脑的系统，在手机上打开本页时默认 Windows
const pairingSystem = ref<'windows' | 'unix'>(
  /Windows|Android|iPhone|iPad/.test(navigator.userAgent) ? 'windows' : 'unix',
)
// pairingLoopback 表示本页经本机地址打开，命令中的地址只在这台设备上有效
const pairingLoopback = loopbackHost(window.location.hostname)
const pairingAddress = ref(serviceURL)
const pairingCommand = computed(
  () =>
    `${pairingSystem.value === 'windows' ? 'cmd /c start /wait aistudio2api.exe' : './aistudio2api'} setup --remote ${pairingAddress.value.trim()} --token ${pairing.value?.token}${pairingLogin.value ? ' --login' : ''}`,
)
// pairingInsecure 表示命令中的地址不是本机地址却未使用 HTTPS，setup 会拒绝这样的地址
const pairingInsecure = computed(() => {
  const host = /^http:\/\/(\[[^\]]+\]|[^/:]+)/i.exec(pairingAddress.value.trim())?.[1]
  return host !== undefined && !loopbackHost(host)
})

function showPairing(token: PairingToken): void {
  pairing.value = token
  window.clearTimeout(pairingTimer)
  pairingTimer = window.setTimeout(
    () => void renewPairing(),
    serverTime(token.expires_at) - Date.now(),
  )
}

async function loadPairing(): Promise<void> {
  const sequence = ++pairingLoadSeq
  window.clearTimeout(pairingTimer)
  pairing.value = null
  pairingError.value = ''
  loadingPairing.value = true
  try {
    await commitDelete()
    const token = await api.activePairing().catch((error: unknown) => {
      if (error instanceof ApiError && error.status === 404) return api.createPairing()
      throw error
    })
    if (sequence !== pairingLoadSeq || !props.open) return
    showPairing(token)
  } catch (error) {
    if (sequence === pairingLoadSeq && props.open) pairingError.value = errorText(error)
  } finally {
    if (sequence === pairingLoadSeq) loadingPairing.value = false
  }
}

// renewPairing 生成新的配对令牌，旧令牌随之失效
function renewPairing(): Promise<void> {
  return props.runAction('pairing-renew', async () => {
    const token = await api.createPairing()
    if (props.open) showPairing(token)
  })
}

function handleClose(): void {
  pairingLoadSeq++
  window.clearTimeout(pairingTimer)
  loadingPairing.value = false
  pairingError.value = ''
  pairing.value = null
  emit('close')
}

async function copyPairing(): Promise<void> {
  if (!(await copyText(pairingCommand.value))) return
  copiedPairing.value = true
  window.clearTimeout(copyPairingTimer)
  copyPairingTimer = window.setTimeout(() => (copiedPairing.value = false), 1200)
}

watch(
  () => props.open,
  (open) => {
    if (open) void loadPairing()
    else {
      pairingLoadSeq++
      window.clearTimeout(pairingTimer)
      loadingPairing.value = false
      pairingError.value = ''
      pairing.value = null
    }
  },
)

onUnmounted(() => {
  window.clearTimeout(pairingTimer)
  window.clearTimeout(copyPairingTimer)
})
</script>

<template>
  <div
    v-if="open"
    class="glass-overlay modal-overlay"
    @pointerdown="pressOverlay"
    @click="dismissOverlay($event, handleClose)"
  >
    <FocusScope trapped loop as-child @unmount-auto-focus="restoreModalFocus">
      <div
        class="glass-modal mx-4 w-full max-w-lg rounded-xl p-6 focus:outline-none"
        role="dialog"
        aria-modal="true"
        aria-labelledby="pairing-title"
        tabindex="-1"
      >
        <div class="mb-3 flex items-center justify-between">
          <h3 id="pairing-title" class="text-lg font-bold text-white">
            {{ t('accounts.remoteAdd') }}
          </h3>
          <button
            v-tooltip="t('common.close')"
            class="rounded p-1 text-gray-500 hover:bg-line hover:text-white"
            type="button"
            :aria-label="t('common.close')"
            @click="handleClose"
          >
            <UiIcon name="close" :size="15" />
          </button>
        </div>
        <ol class="mb-4 list-decimal space-y-1 pl-5 text-sm leading-6 text-gray-400">
          <li>
            <template
              v-for="(part, position) in t('accounts.remoteStep1').split('{download}')"
              :key="position"
            >
              <a
                v-if="position > 0"
                class="text-blue-400 hover:underline"
                href="https://github.com/Mag1cFall/AIStudio2API/releases/latest"
                target="_blank"
                rel="noreferrer"
                >{{ t('accounts.remoteDownload') }}</a
              >{{ part }}
            </template>
          </li>
          <li>{{ t('accounts.remoteStep2') }}</li>
        </ol>
        <label v-if="pairingLoopback" class="mb-4 block">
          <span class="mb-1 block text-xs font-medium text-gray-400">{{
            t('accounts.remoteAddress')
          }}</span>
          <input
            v-model="pairingAddress"
            type="url"
            spellcheck="false"
            autocomplete="off"
            class="w-full rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-3 py-1.5 font-mono text-sm text-gray-200 transition focus:border-cyan-400/60 focus:outline-none"
          />
          <span class="mt-1 block text-xs leading-5 text-gray-500">{{
            t('accounts.remoteAddressHelp')
          }}</span>
        </label>
        <p v-if="pairingInsecure" class="mb-4 flex gap-2 text-xs leading-5 text-amber-200">
          <UiIcon name="warning" :size="14" class="mt-0.5 shrink-0" />
          {{ t(pairingLoopback ? 'accounts.remoteHttpsAddress' : 'accounts.remoteHttps') }}
        </p>
        <div
          class="mb-2 grid grid-cols-2 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] p-0.5"
          role="radiogroup"
          :aria-label="t('accounts.remoteSource')"
        >
          <button
            v-for="login in [false, true]"
            :key="String(login)"
            type="button"
            role="radio"
            :aria-checked="pairingLogin === login"
            class="rounded px-2.5 py-1 text-xs leading-4 transition-colors"
            :class="
              pairingLogin === login ? 'bg-raised text-white' : 'text-gray-400 hover:text-gray-200'
            "
            @click="pairingLogin = login"
          >
            {{ t(login ? 'accounts.remoteLogin' : 'accounts.remoteChrome') }}
          </button>
        </div>
        <div
          class="mb-2 grid grid-cols-2 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] p-0.5"
          role="radiogroup"
          :aria-label="t('accounts.remoteSystem')"
        >
          <button
            v-for="system in ['windows', 'unix'] as const"
            :key="system"
            type="button"
            role="radio"
            :aria-checked="pairingSystem === system"
            class="rounded px-2.5 py-1 text-xs leading-4 transition-colors"
            :class="
              pairingSystem === system
                ? 'bg-raised text-white'
                : 'text-gray-400 hover:text-gray-200'
            "
            @click="pairingSystem = system"
          >
            {{ t(system === 'windows' ? 'accounts.remoteWindows' : 'accounts.remoteUnix') }}
          </button>
        </div>
        <div
          v-if="loadingPairing"
          role="status"
          class="flex items-center justify-center gap-2 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] py-6 text-sm text-gray-400"
        >
          <UiIcon name="spinner" :size="15" />
          <span>{{ t('common.loading') }}</span>
        </div>
        <div
          v-else-if="pairingError"
          role="alert"
          class="flex items-center gap-3 rounded border border-red-500/40 bg-red-500/10 px-4 py-3 text-sm text-red-300"
        >
          <UiIcon name="warning" :size="15" class="shrink-0" />
          <span class="min-w-0 flex-1 break-words">{{ pairingError }}</span>
          <button
            type="button"
            class="shrink-0 rounded border border-red-500/40 px-2.5 py-1 text-xs hover:bg-red-500/10"
            @click="loadPairing"
          >
            {{ t('usage.retry') }}
          </button>
        </div>
        <template v-else-if="pairing">
          <div
            class="mb-3 flex items-start gap-2 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] py-1.5 pr-1.5 pl-3"
          >
            <code class="min-w-0 flex-1 py-0.5 font-mono text-sm text-gray-200 select-all"
              ><template v-for="(part, index) in pairingCommand.split(' ')" :key="index"
                >{{ index === 0 ? '' : ' '
                }}<span class="inline-block max-w-full [overflow-wrap:anywhere]">{{
                  part
                }}</span></template
              ></code
            >
            <button
              class="flex shrink-0 items-center gap-1 rounded px-2 py-1 text-xs text-gray-400 transition hover:bg-raised hover:text-white"
              type="button"
              @click="copyPairing"
            >
              <UiIcon :name="copiedPairing ? 'check' : 'copy'" :size="13" />
              <span class="grid text-left whitespace-nowrap">
                <span
                  class="[grid-area:1/1]"
                  :class="{ invisible: copiedPairing }"
                  :aria-hidden="copiedPairing"
                  >{{ t('common.copy') }}</span
                >
                <span
                  class="[grid-area:1/1]"
                  :class="{ invisible: !copiedPairing }"
                  :aria-hidden="!copiedPairing"
                  >{{ t('common.copied') }}</span
                >
              </span>
            </button>
          </div>
          <div class="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
            <p class="text-xs text-gray-500">
              {{
                t('accounts.remoteExpires').replace(
                  '{time}',
                  new Date(pairing.expires_at).toLocaleTimeString(locale, {
                    hour12: false,
                  }),
                )
              }}
            </p>
            <button
              class="flex items-center gap-1 rounded px-2 py-1 text-xs text-gray-400 transition hover:bg-raised hover:text-white disabled:opacity-50"
              type="button"
              :disabled="pendingAction === 'pairing-renew'"
              :aria-busy="pendingAction === 'pairing-renew'"
              @click="renewPairing"
            >
              <UiIcon
                name="refresh"
                :size="13"
                :class="{ 'animate-spin': pendingAction === 'pairing-renew' }"
              />
              {{ t('accounts.remoteRenew') }}
            </button>
          </div>
        </template>
      </div>
    </FocusScope>
  </div>
</template>
