import { ref } from 'vue'
import { preference } from './preference'

export const defaultSidebarWidth = 256
export const minSidebarWidth = 176
export const maxSidebarWidth = 360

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
  const resizingSidebar = ref(false)
  let sidebarResizeStartX = 0
  let sidebarResizeStartWidth = 0

  function startSidebarResize(event: PointerEvent): void {
    if (event.button !== 0) return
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
    sidebarWidth,
    resizingSidebar,
    startSidebarResize,
    moveSidebarResize,
    resizeSidebarWithKeyboard,
  }
}
