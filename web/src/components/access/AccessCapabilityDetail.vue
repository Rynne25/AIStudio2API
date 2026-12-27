<script setup lang="ts">
import { useI18n } from '@/i18n'
import type { Capability } from '@/access/capabilities'
import type { Model } from '@/types'
import AccessCode from '../AccessCode.vue'
import UiIcon from '../UiIcon.vue'
import UiSelect from '../UiSelect.vue'

defineProps<{
  capability: Capability
  capabilityModels: Model[]
  capabilityModel: string
  capabilityCode: { code: string; highlight: string; file: string }
  protocol: string
  language: string
  languages: { value: string; label: string }[]
  methodClass: (method: string) => string
}>()

const emit = defineEmits<{
  openEndpoint: [method: string, path: string]
  'update:capabilityModel': [value: string]
  'update:protocol': [value: string]
  'update:language': [value: string]
}>()

const { t } = useI18n()
</script>

<template>
  <article class="aurora-enter mt-5 rounded-xl border border-line bg-panel backdrop-blur-xl">
    <div class="border-b border-line p-4">
      <h4 class="text-base font-semibold text-white">{{ t(capability.label) }}</h4>
      <p class="mt-1 text-sm text-gray-400">{{ t(capability.description) }}</p>
      <p v-if="capability.notice" class="mt-2 flex items-start gap-2 text-sm text-amber-200">
        <UiIcon name="warning" :size="15" class="mt-0.5 shrink-0" />{{ t(capability.notice) }}
      </p>
      <ul class="mt-3 flex flex-wrap gap-1.5">
        <li v-for="[method, path] in capability.endpoints" :key="method + path">
          <button
            type="button"
            class="flex items-center gap-1.5 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-2 py-0.5 font-mono text-xs transition hover:border-cyan-400/50 hover:bg-raised"
            :aria-label="t('access.openEndpoint').replace('{name}', `${method} ${path}`)"
            @click="emit('openEndpoint', method, path)"
          >
            <span :class="methodClass(method)">{{ method }}</span>
            <span class="break-all text-gray-300">{{ path }}</span>
            <UiIcon name="chevronRight" :size="12" class="text-gray-500" />
          </button>
        </li>
      </ul>
    </div>
    <div class="flex flex-wrap items-end gap-3 border-b border-line p-4">
      <label class="flex min-w-0 flex-col gap-1">
        <span class="text-xs text-gray-500">{{ t('access.model') }}</span>
        <UiSelect
          v-if="capabilityModels.length > 0"
          :model-value="capabilityModel"
          class="w-64 max-w-full rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-3 py-2 text-sm text-gray-300 transition focus:border-cyan-400/60"
          :aria-label="t('access.model')"
          @update:model-value="emit('update:capabilityModel', $event)"
        >
          <option v-for="model in capabilityModels" :key="model.id" :value="model.id">
            {{ model.id }}
          </option>
        </UiSelect>
        <span v-else class="py-2 text-sm text-gray-500">{{ t('access.noModels') }}</span>
      </label>
      <div v-if="capability.protocols.length > 1" class="flex min-w-0 flex-col gap-1">
        <span class="text-xs text-gray-500">{{ t('access.protocol') }}</span>
        <div
          class="flex flex-wrap rounded-md border border-line p-0.5"
          role="group"
          :aria-label="t('access.protocol')"
        >
          <button
            v-for="item in capability.protocols"
            :key="item.value"
            type="button"
            class="rounded px-2.5 py-1.5 text-xs transition"
            :class="
              protocol === item.value ? 'bg-raised text-white' : 'text-gray-400 hover:text-gray-200'
            "
            :aria-pressed="protocol === item.value"
            @click="emit('update:protocol', item.value)"
          >
            {{ item.label }}
          </button>
        </div>
      </div>
    </div>
    <div class="p-4">
      <div
        class="mb-3 flex w-fit max-w-full flex-wrap rounded-md border border-line p-0.5"
        role="group"
        :aria-label="t('access.language')"
      >
        <button
          v-for="item in languages"
          :key="item.value"
          type="button"
          class="rounded px-2.5 py-1 text-xs transition"
          :class="
            language === item.value ? 'bg-raised text-white' : 'text-gray-400 hover:text-gray-200'
          "
          :aria-pressed="language === item.value"
          @click="emit('update:language', item.value)"
        >
          {{ item.label }}
        </button>
      </div>
      <AccessCode
        :code="capabilityCode.code"
        :language="capabilityCode.highlight"
        :label="capabilityCode.file"
      />
    </div>
  </article>
</template>
