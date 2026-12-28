import { ref } from 'vue'
import { preference } from './preference'

export const defaultSidebarWidth = 256
export const minSidebarWidth = 176
export const maxSidebarWidth = 360
export const collapsedSidebarWidth = 64

function clampSidebarWidth(value: number): number {
  return Math.round(Math.min(maxSidebarWidth, Math.max(minSidebarWidth, value)))
}

export function useSidebarResize() {
  const sidebarWidth = preference(
    'app.sidebarWidth',
    defaultSidebarWidth,
    (value) => typeof value === 'number',
  )
  sidebarWidth.value = clampSidebarWidth(sidebarWidth.value)
  const sidebarCollapsed = preference(
    'app.sidebarCollapsed',
    false,
    (value) => typeof value === 'boolean',
  )
  const resizingSidebar = ref(false)
  let sidebarResizeStartX = 0
  let sidebarResizeStartWidth = 0

  function toggleSidebarCollapsed(): void {
    sidebarCollapsed.value = !sidebarCollapsed.value
  }

  function startSidebarResize(event: PointerEvent): void {
    if (sidebarCollapsed.value || event.button !== 0) return
    const handle = event.currentTarget as HTMLElement
    handle.setPointerCapture(event.pointerId)
    sidebarResizeStartX = event.clientX
    sidebarResizeStartWidth = sidebarWidth.value
    resizingSidebar.value = true
    event.preventDefault()
  }

  function moveSidebarResize(event: PointerEvent): void {
    if (!resizingSidebar.value) return
    sidebarWidth.value = clampSidebarWidth(
      sidebarResizeStartWidth + event.clientX - sidebarResizeStartX,
    )
  }

  function resizeSidebarWithKeyboard(event: KeyboardEvent): void {
    if (sidebarCollapsed.value) return
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return
    event.preventDefault()
    sidebarWidth.value = clampSidebarWidth(
      sidebarWidth.value + (event.key === 'ArrowRight' ? 16 : -16),
    )
  }

  return {
    defaultSidebarWidth,
    minSidebarWidth,
    maxSidebarWidth,
    collapsedSidebarWidth,
    sidebarWidth,
    sidebarCollapsed,
    toggleSidebarCollapsed,
    resizingSidebar,
    startSidebarResize,
    moveSidebarResize,
    resizeSidebarWithKeyboard,
  }
}
