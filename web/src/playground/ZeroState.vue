<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from '@/i18n'
import ModelEmptyState from './media/ModelEmptyState.vue'
import { usePlayground } from './session'
import { zeroConfigFor, type ZeroStarter } from './zero-configs'

const emit = defineEmits<{ starter: [item: ZeroStarter] }>()
const { t } = useI18n()
const { currentModel } = usePlayground()

const config = computed(() => zeroConfigFor(currentModel.value))
const configTitle = computed(() =>
  config.value!.title.replace('{model}', currentModel.value!.name || config.value!.family),
)
const configStarters = computed(() =>
  config.value!.starters.map((item) =>
    item.images?.[0] ? { ...item, thumb: item.images[0] } : item,
  ),
)
const starters = computed(() => [t('pg.starter1'), t('pg.starter2'), t('pg.starter3')])
const heading = computed(() =>
  currentModel.value
    ? t('pg.startBuilding').replace('{model}', currentModel.value.name)
    : t('nav.playground'),
)
</script>

<template>
  <div class="zero-state">
    <ModelEmptyState
      v-if="config"
      :key="config.id"
      :kind="config.kind"
      :title="configTitle"
      :description="config.subtitle"
      :starters="configStarters"
      :examples="config.examples"
      :docs="config.docs"
      :caption="config.builtBy?.replace('{model}', currentModel!.name || config.family)"
      @starter="emit('starter', $event as ZeroStarter)"
      @example="emit('starter', $event as ZeroStarter)"
    />
    <section v-else class="empty-state">
      <div class="empty-state__heading">
        <h3>{{ heading }}</h3>
        <p v-if="currentModel?.details?.summary" class="empty-state__description">
          {{ currentModel.details.summary }}
        </p>
        <ul :aria-label="t('pg.startersLabel')" class="starters">
          <li v-for="(starter, index) in starters" :key="index" :style="{ '--i': index }">
            <button
              type="button"
              class="starter"
              @click="emit('starter', { title: starter, prompt: starter })"
            >
              <span>{{ starter }}</span>
            </button>
          </li>
        </ul>
      </div>
    </section>
  </div>
</template>

<style scoped>
.zero-state {
  container-type: inline-size;
  display: flex;
  flex: 1;
  flex-direction: column;
  align-items: center;
  box-sizing: border-box;
  width: 100%;
  min-height: 0;
  overflow: auto;
  padding: 20px 20px 0;
  scrollbar-gutter: stable;
}

.ms-model-empty-state {
  margin-block: auto;
}

.empty-state {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 1.15fr);
  align-items: center;
  gap: 56px;
  width: 100%;
  max-width: 976px;
  margin: auto;
  padding: 40px;
  color: var(--color-v3-text);
}

@container (max-width: 720px) {
  .empty-state {
    grid-template-columns: minmax(0, 1fr);
  }
}

h3 {
  margin: 0;
  background: linear-gradient(120deg, #f8fafc 0%, #c7d2fe 52%, #67e8f9 100%);
  -webkit-background-clip: text;
  background-clip: text;
  -webkit-text-fill-color: transparent;
  font-family: var(--font-heading);
  font-size: 30px;
  font-weight: 600;
  letter-spacing: -0.6px;
  line-height: 1.22;
  text-wrap: balance;
}

.empty-state__description {
  max-width: 40ch;
  margin: 12px 0 0;
  color: var(--color-v3-text-var);
  font-size: 14px;
  line-height: 22px;
}

.starters {
  display: grid;
  justify-items: stretch;
  gap: 8px;
  margin: 22px 0 0;
  padding: 0;
  list-style: none;
}

.starter {
  display: flex;
  align-items: center;
  gap: 12px;
  width: 100%;
  padding: 12px 16px;
  border: 1px solid rgba(199, 210, 254, 0.14);
  border-radius: 14px;
  background: linear-gradient(145deg, rgba(22, 27, 50, 0.6) 0%, rgba(13, 17, 34, 0.5) 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.12),
    0 10px 26px -12px rgba(2, 4, 12, 0.65);
  color: var(--color-v3-text);
  backdrop-filter: blur(20px) saturate(140%);
  -webkit-backdrop-filter: blur(20px) saturate(140%);
  cursor: pointer;
  font-size: 14px;
  line-height: 1.45;
  text-align: left;
  transition:
    background 0.18s cubic-bezier(0.2, 0, 0, 1),
    border-color 0.18s cubic-bezier(0.2, 0, 0, 1),
    box-shadow 0.18s cubic-bezier(0.2, 0, 0, 1),
    transform 0.18s cubic-bezier(0.2, 0, 0, 1);
}

.starter::before {
  flex-shrink: 0;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: linear-gradient(135deg, #22d3ee 0%, #818cf8 100%);
  box-shadow: 0 0 10px rgba(34, 211, 238, 0.65);
  content: '';
  transition: transform 0.18s ease;
}

.starter:hover {
  border-color: rgba(129, 140, 248, 0.45);
  background: linear-gradient(135deg, rgba(99, 102, 241, 0.22) 0%, rgba(34, 211, 238, 0.12) 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.2),
    0 14px 32px -12px rgba(99, 102, 241, 0.36);
  transform: translateY(-1px);
}

.starter:hover::before {
  transform: scale(1.25);
}

.starter:focus-visible {
  outline: 2px solid var(--color-v3-outline-accent);
  outline-offset: 2px;
}

h3,
.empty-state__description,
.starters li {
  animation: empty-arrive 0.6s cubic-bezier(0.22, 1, 0.36, 1) both;
}

.empty-state__description {
  animation-delay: 70ms;
}

.starters li {
  animation-delay: calc(0.14s + var(--i) * 55ms);
}

@keyframes empty-arrive {
  from {
    opacity: 0;
    transform: translateY(12px);
  }
}
</style>
