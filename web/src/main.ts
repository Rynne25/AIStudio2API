import '@fontsource-variable/inter'
import { createApp } from 'vue'
import ConsoleRoot from './ConsoleRoot.vue'
import { loadInitialLocale } from './i18n'
import { guardScrollSwipes } from './navScroll'
import { router } from './router'
import { vTooltip } from './tooltip'
import './style.css'

// warmCjkFont 在首帧绘制后的两帧各排版一个隐藏汉字，提前载入常规与粗体中文字体
// 随动画帧排版，避免在任务中强制同步布局
function warmCjkFont(): void {
  const probe = document.createElement('span')
  probe.textContent = '中'
  probe.setAttribute('aria-hidden', 'true')
  probe.style.cssText = 'position: fixed; visibility: hidden; pointer-events: none'
  const next = (step: () => void) => requestAnimationFrame(() => setTimeout(step))
  next(() => {
    document.body.prepend(probe)
    next(() => {
      probe.style.fontWeight = '700'
      next(() => probe.remove())
    })
  })
}

// 界面字体在入口求值时开始载入，与路由和界面语言的准备并行，不等首次排版用到字体时才发起
void document.fonts.load('1em "Inter Variable"').catch(() => [])

const app = createApp(ConsoleRoot).use(router).directive('tooltip', vTooltip)
// Auto-recover once when a Blue-Green deploy rotates hashed chunk filenames under an open tab.
const chunkReloadKey = 'aistudio2api.chunk-reload-at'
window.addEventListener('vite:preloadError', (event) => {
  event.preventDefault()
  const now = Date.now()
  const last = Number(sessionStorage.getItem(chunkReloadKey) || '0')
  if (now - last > 10_000) {
    sessionStorage.setItem(chunkReloadKey, String(now))
    window.location.reload()
  }
})
guardScrollSwipes()
void Promise.all([router.isReady(), loadInitialLocale()]).then(() => {
  app.mount('#app')
  warmCjkFont()
})
