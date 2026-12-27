<script setup lang="ts">
import { stateKeys, type DisplayAccountState } from '@/accountState'
import { clearSearchOnEscape } from '@/keyboard'
import { useI18n } from '@/i18n'
import { maskedProxy } from '@/proxy'
import UiSelect from '../UiSelect.vue'

defineProps<{
  search: string
  selectedState: string
  selectedTier: string
  selectedEgress: string
  states: DisplayAccountState[]
  tiers: string[]
  egresses: string[]
}>()

const emit = defineEmits<{
  'update:search': [value: string]
  'update:selectedState': [value: string]
  'update:selectedTier': [value: string]
  'update:selectedEgress': [value: string]
}>()

const { t } = useI18n()
</script>

<template>
  <div class="mb-3 flex flex-wrap items-center gap-2">
    <input
      :value="search"
      type="search"
      :aria-label="t('accounts.searchPlaceholder')"
      :placeholder="t('accounts.searchPlaceholder')"
      class="min-w-0 flex-[1_1_12rem] rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-3 py-1.5 text-sm text-white transition focus:border-cyan-400/60 focus:outline-none"
      @input="emit('update:search', ($event.target as HTMLInputElement).value)"
      @keydown.esc="
        clearSearchOnEscape($event, () => {
          emit('update:search', '')
        })
      "
    />
    <UiSelect
      :model-value="selectedState"
      :aria-label="t('accounts.filterState')"
      class="rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-2.5 py-1.5 text-xs text-gray-200 transition focus:border-cyan-400/60"
      @update:model-value="emit('update:selectedState', String($event ?? ''))"
    >
      <option value="">{{ t('accounts.allStates') }}</option>
      <option v-for="state in states" :key="state" :value="state">
        {{ t(stateKeys[state]) }}
      </option>
    </UiSelect>
    <UiSelect
      :model-value="selectedTier"
      :aria-label="t('accounts.filterTier')"
      class="rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-2.5 py-1.5 text-xs text-gray-200 transition focus:border-cyan-400/60"
      @update:model-value="emit('update:selectedTier', String($event ?? ''))"
    >
      <option value="">{{ t('accounts.allTiers') }}</option>
      <option v-for="tier in tiers" :key="tier" :value="tier">
        {{ tier === 'Unknown' ? t('accounts.tierUnknown') : tier }}
      </option>
    </UiSelect>
    <UiSelect
      :model-value="selectedEgress"
      :aria-label="t('accounts.filterEgress')"
      class="max-w-60 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-2.5 py-1.5 text-xs text-gray-200 transition focus:border-cyan-400/60"
      @update:model-value="emit('update:selectedEgress', String($event ?? ''))"
    >
      <option value="*">{{ t('accounts.allEgresses') }}</option>
      <option v-for="egress in egresses" :key="egress" :value="egress">
        {{ egress ? maskedProxy(egress) : t('accounts.direct') }}
      </option>
    </UiSelect>
  </div>
</template>
