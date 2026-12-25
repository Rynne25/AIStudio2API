<script setup lang="ts">
defineProps<{ items: { name: string; color: string }[]; hidden: string[] }>()
const emit = defineEmits<{ toggle: [name: string]; focus: [name: string | null] }>()
</script>

<template>
  <ul class="mb-2.5 flex flex-wrap gap-x-2 gap-y-1.5 text-xs">
    <li v-for="item in items" :key="item.name" class="max-w-full min-w-0">
      <button
        type="button"
        class="flex max-w-full items-center gap-1.5 rounded-full border px-2 py-0.5 transition-all duration-200"
        :class="
          hidden.includes(item.name)
            ? 'border-white/5 bg-white/[0.02] text-slate-600 line-through'
            : 'border-white/10 bg-white/[0.04] text-slate-300 hover:border-indigo-300/30 hover:bg-white/[0.08] hover:text-white'
        "
        :aria-pressed="!hidden.includes(item.name)"
        @click="emit('toggle', item.name)"
        @pointerenter="emit('focus', item.name)"
        @pointerleave="emit('focus', null)"
      >
        <span
          class="h-2 w-2 shrink-0 rounded-full transition-shadow duration-200"
          :style="{
            backgroundColor: hidden.includes(item.name) ? '#475569' : item.color,
            boxShadow: hidden.includes(item.name) ? 'none' : `0 0 8px ${item.color}99`,
          }"
        ></span>
        <span v-tooltip.overflow="item.name" class="truncate">{{ item.name }}</span>
      </button>
    </li>
  </ul>
</template>
