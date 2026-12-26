const REDUCED_MOTION_QUERY = '(prefers-reduced-motion: reduce)'
const ITEM_SELECTOR = [
  ':scope > div > header',
  ':scope > .page-x > header',
  ':scope > header',
  ':scope > .page-x > .glass-subnav',
  ':scope > .page-x > .aurora-enter',
  ':scope > .page-x > div > article',
  ':scope > .page-x > div > section > article',
  ':scope > .panel-scroll > .page-x > section > article',
  ':scope > .panel-scroll > .page-x > article',
  ':scope > .page-x > .grid > article',
  ':scope > .page-x > div > .grid > article',
  ':scope > .page-x > div > .glass-subnav',
  ':scope > .page-x > .mb-3',
  ':scope > .page-x > .overflow-auto',
  ':scope > .overflow-auto > .page-x > div > div:first-child',
  ':scope > .overflow-auto > .page-x > div > div:last-child',
  ':scope > form > .page-x > div:first-child',
  ':scope > form > .page-x > div:last-child',
  ':scope > .page-x > .min-h-0',
].join(', ')

const MAX_STAGGER_ITEMS = 9
const STEP_DELAY_MS = 38
const DURATION_MS = 320
const EASING = 'cubic-bezier(0.16, 1, 0.3, 1)'

let activeAnimations: Animation[] = []

function cancelPrevious(): void {
  for (const anim of activeAnimations) {
    anim.cancel()
  }
  activeAnimations = []
}

function collectTargets(section: HTMLElement): HTMLElement[] {
  const seen = new Set<HTMLElement>()
  const picked: HTMLElement[] = []

  const pushUnique = (el: HTMLElement | null): void => {
    if (!el || seen.has(el) || picked.length >= MAX_STAGGER_ITEMS) return
    if (el.offsetParent === null && el.getClientRects().length === 0) return
    seen.add(el)
    picked.push(el)
  }

  for (const el of section.querySelectorAll<HTMLElement>(ITEM_SELECTOR)) {
    pushUnique(el)
  }

  // Fallback for panels whose structure differs slightly: animate direct visible children
  if (picked.length < 2) {
    for (const child of Array.from(section.children)) {
      if (child instanceof HTMLElement) pushUnique(child)
    }
  }

  return picked
}

export function triggerTabCascade(container: HTMLElement | null): void {
  cancelPrevious()
  if (!container) return
  if (typeof window === 'undefined' || typeof Element.prototype.animate !== 'function') return
  if (window.matchMedia(REDUCED_MOTION_QUERY).matches) return

  const section = container.querySelector<HTMLElement>('section')
  if (!section) return

  const targets = collectTargets(section)
  targets.forEach((el, index) => {
    const isHeader = el.tagName === 'HEADER'
    const offsetY = isHeader ? 8 : 14
    const anim = el.animate(
      [
        {
          opacity: 0,
          transform: `translate3d(0, ${offsetY}px, 0) scale(0.992)`,
        },
        {
          opacity: 1,
          transform: 'translate3d(0, 0, 0) scale(1)',
        },
      ],
      {
        duration: DURATION_MS,
        delay: Math.min(index, MAX_STAGGER_ITEMS - 1) * STEP_DELAY_MS,
        easing: EASING,
        fill: 'backwards',
      },
    )
    activeAnimations.push(anim)
  })
}
