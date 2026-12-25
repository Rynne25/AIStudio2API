<script setup lang="ts">
import { nextTick, ref, useTemplateRef } from 'vue'
import { api, type AdminSession } from '@/api'
import { useI18n } from '@/i18n'

const emit = defineEmits<{ authenticated: [session: AdminSession] }>()
const { t, errorText } = useI18n()
const username = ref('')
const password = ref('')
const passwordShown = ref(false)
const passwordInput = useTemplateRef<HTMLInputElement>('passwordInput')
const remember = ref(false)
const busy = ref(false)
const error = ref('')

// togglePasswordShown 切换密码明文与密文显示，保留焦点与光标位置
function togglePasswordShown(): void {
  const input = passwordInput.value
  const start = input?.selectionStart ?? null
  const end = input?.selectionEnd ?? null
  passwordShown.value = !passwordShown.value
  if (input) {
    void nextTick(() => {
      input.focus()
      if (start !== null && end !== null) input.setSelectionRange(start, end)
    })
  }
}

async function login(): Promise<void> {
  busy.value = true
  error.value = ''
  try {
    emit('authenticated', await api.login(username.value, password.value, remember.value))
  } catch (cause) {
    error.value = errorText(cause)
  } finally {
    password.value = ''
    busy.value = false
  }
  if (error.value) {
    await nextTick()
    passwordInput.value?.focus()
  }
}
</script>

<template>
  <main class="aurora-main flex h-full items-center justify-center overflow-auto p-6">
    <form
      class="bg-panel aurora-enter aurora-glow-hover w-full max-w-sm space-y-5 rounded-2xl border border-line p-7"
      @submit.prevent="login"
    >
      <div class="flex items-center gap-3">
        <div
          class="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-blue-400/40 bg-blue-500/20 shadow-[0_0_20px_-4px_rgba(99,102,241,0.55)]"
        >
          <svg
            class="h-5 w-5 text-cyan-300"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            stroke-width="2"
            aria-hidden="true"
          >
            <path
              stroke-linecap="round"
              stroke-linejoin="round"
              d="M12 3L20 7.5V16.5L12 21L4 16.5V7.5L12 3Z"
            />
            <path
              stroke-linecap="round"
              stroke-linejoin="round"
              d="M12 12L20 7.5M12 12V21M12 12L4 7.5"
            />
          </svg>
        </div>
        <div>
          <h1 class="kpi-accent-gradient text-lg leading-tight font-bold">AIStudio2API</h1>
          <p class="text-xs text-gray-400">Antigravity 2.0</p>
        </div>
      </div>
      <label class="block">
        <span class="mb-2 block text-sm text-gray-300">{{ t('auth.username') }}</span>
        <input
          v-model.trim="username"
          name="username"
          autocomplete="username"
          autofocus
          required
          class="w-full rounded border border-line bg-canvas px-3 py-2 text-white focus:border-blue-500 focus:outline-none"
        />
      </label>
      <div class="block">
        <label for="login-password" class="mb-2 block text-sm text-gray-300">{{
          t('auth.password')
        }}</label>
        <div
          class="flex items-center gap-1 rounded border border-line bg-canvas pr-1 transition focus-within:border-blue-500"
        >
          <input
            id="login-password"
            ref="passwordInput"
            v-model="password"
            name="password"
            :type="passwordShown ? 'text' : 'password'"
            autocomplete="current-password"
            required
            class="min-w-0 flex-1 bg-transparent px-3 py-2 text-white focus:outline-none"
          />
          <button
            type="button"
            class="shrink-0 rounded px-2 py-1 text-xs text-gray-400 transition hover:bg-raised hover:text-gray-200"
            :aria-pressed="passwordShown"
            @pointerdown.prevent
            @click="togglePasswordShown"
          >
            {{ passwordShown ? t('auth.hidePassword') : t('auth.showPassword') }}
          </button>
        </div>
      </div>
      <label class="flex w-fit cursor-pointer items-center gap-2 text-sm text-gray-300">
        <input v-model="remember" type="checkbox" name="remember" class="size-4 accent-blue-600" />
        {{ t('auth.remember') }}
      </label>
      <div class="space-y-2">
        <p role="alert" class="min-h-[1.375rem] text-sm text-red-300">{{ error }}</p>
        <button
          :disabled="busy"
          type="submit"
          class="glass-btn-primary w-full rounded-lg px-3 py-2 font-medium text-white disabled:opacity-50"
        >
          {{ busy ? t('common.loading') : t('auth.login') }}
        </button>
      </div>
    </form>
  </main>
</template>
