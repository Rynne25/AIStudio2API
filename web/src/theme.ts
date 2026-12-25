import { readonly, ref } from 'vue'

type Theme = 'dark'
export type ThemePreference = 'dark' | 'light' | 'system'

const theme = ref<Theme>('dark')
const preference = ref<ThemePreference>('dark')

function applyDarkTheme(): void {
  document.documentElement.dataset.theme = 'dark'
  document.documentElement.classList.add('dark')
}

export function useTheme() {
  applyDarkTheme()
  return {
    theme: readonly(theme),
    preference: readonly(preference),
    toggleTheme: (_origin?: { x: number; y: number }) => applyDarkTheme(),
    selectTheme: (_next: ThemePreference, _origin?: { x: number; y: number }) => applyDarkTheme(),
  }
}
