import { computed, ref, watch } from 'vue'
import { api } from '@/api'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import type { SystemInstructionPreset } from '@/types'
import { newTurnID } from './session-helpers'

// useInstructionPresets 管理保存在对话库中的系统指令预设
export function useInstructionPresets(
  open: () => boolean,
  getText: () => string,
  setText: (value: string) => void,
) {
  const presets = ref<SystemInstructionPreset[]>([])
  const selected = ref('')
  const title = ref('')
  const saved = ref(true)
  const saveError = ref(false)
  const { errorText } = useI18n()
  const { showNotice } = useConsole()
  let saveTimer = 0

  const currentPreset = computed(() => presets.value.find((preset) => preset.id === selected.value))

  function syncSelection(): void {
    const match = presets.value.find((preset) => preset.text === getText())
    selected.value = match?.id ?? ''
    title.value = match?.title ?? ''
  }

  async function persist(write: Promise<void>): Promise<void> {
    saved.value = false
    saveError.value = false
    try {
      await write
      saved.value = saveTimer === 0
    } catch (cause) {
      saveError.value = true
      showNotice(errorText(cause), 'error')
    }
  }

  function commit(): void {
    const text = getText()
    if (text.trim() === '' && title.value.trim() === '') {
      saved.value = true
      return
    }
    let preset = currentPreset.value
    if (preset === undefined) {
      preset = { id: newTurnID(), title: '', text: '' }
      presets.value.push(preset)
      selected.value = preset.id
    }
    preset.title = title.value
    preset.text = text
    void persist(api.saveSystemInstruction(preset))
  }

  function flush(): void {
    if (saveTimer === 0) return
    window.clearTimeout(saveTimer)
    saveTimer = 0
    commit()
  }

  function remember(): void {
    saved.value = false
    saveError.value = false
    window.clearTimeout(saveTimer)
    saveTimer = window.setTimeout(() => {
      saveTimer = 0
      commit()
    }, 500)
  }

  function choose(id: string | number | undefined): void {
    flush()
    selected.value = String(id ?? '')
    const preset = currentPreset.value
    title.value = preset?.title ?? ''
    setText(preset?.text ?? '')
  }

  function remove(): void {
    window.clearTimeout(saveTimer)
    saveTimer = 0
    const id = selected.value
    presets.value = presets.value.filter((preset) => preset.id !== id)
    void persist(api.deleteSystemInstruction(id))
    choose('')
  }

  async function refresh(): Promise<void> {
    try {
      presets.value = await api.systemInstructions()
      syncSelection()
    } catch (cause) {
      showNotice(errorText(cause), 'error')
    }
  }

  watch(open, (value) => {
    if (value) void refresh()
    else flush()
  })

  return { presets, selected, title, saved, saveError, currentPreset, remember, choose, remove }
}
