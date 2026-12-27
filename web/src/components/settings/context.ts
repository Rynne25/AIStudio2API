import { inject, provide, type ComputedRef, type InjectionKey, type Ref } from 'vue'
import type { Account, Model, ServiceConfig } from '@/types'

export interface SettingsContext {
  form: ServiceConfig
  config: ComputedRef<ServiceConfig>
  accounts: ComputedRef<Account[]>
  models: ComputedRef<Model[]>
  changedFields: ComputedRef<Set<keyof ServiceConfig>>
  environmentKey: (field: keyof ServiceConfig) => string | undefined
  inputClass: string
  revealKey: Ref<boolean>
  apiKeyList: ComputedRef<string[]>
  focusKeyInput: () => Promise<void>
  adminPassword: Ref<string>
  adminPasswordError: Ref<string>
  adminPasswordInput: Ref<HTMLInputElement | null>
}

const settingsKey: InjectionKey<SettingsContext> = Symbol('settings-context')

export function provideSettingsContext(ctx: SettingsContext): void {
  provide(settingsKey, ctx)
}

export function useSettingsContext(): SettingsContext {
  const ctx = inject(settingsKey)
  if (!ctx) throw new Error('SettingsContext not provided')
  return ctx
}
