<script setup lang="ts">
import { reactive, watch, nextTick } from 'vue'
import { serviceURL } from '@/base'
import { capabilities } from '@/access/capabilities'
import {
  bodyFields,
  endpointAuth,
  endpointExample,
  endpointGroups,
  pathParams,
  type Auth,
  type Endpoint,
  type EndpointGroup,
} from '@/access/endpoints'
import { useI18n, type TranslationKey } from '@/i18n'
import type { Model } from '@/types'
import AccessCode from '../AccessCode.vue'
import DisclosureChevron from '../DisclosureChevron.vue'
import UiCollapse from '../UiCollapse.vue'
import UiIcon from '../UiIcon.vue'

const props = defineProps<{
  models: Model[]
  chatModels: Model[]
  modelPlaceholder: string
  keepModel: (current: string, list: Model[]) => string
  openTarget?: { method: string; path: string; seq: number } | null
}>()

const { t } = useI18n()

function endpointKey(method: string, path: string): string {
  return `${method} ${path}`
}
const expanded = reactive(new Set<string>())

function toggleEndpoint(key: string): void {
  if (expanded.has(key)) expanded.delete(key)
  else expanded.add(key)
}

function endpointID(key: string): string {
  return `endpoint-${key.replace(/[^a-z0-9]+/gi, '-')}`
}

watch(
  () => props.openTarget,
  async (target) => {
    if (!target) return
    const key = endpointKey(target.method, target.path)
    expanded.add(key)
    await nextTick()
    document.getElementById(endpointID(key))?.scrollIntoView({ block: 'start' })
  },
)

function endpointModel(path: string): string {
  const owner = capabilities.find((item) => item.endpoints.some(([, value]) => value === path))
  const list = owner ? props.models.filter(owner.matches) : props.chatModels
  return (
    props.keepModel('', list) || props.keepModel('', props.chatModels) || props.modelPlaceholder
  )
}

const authLabels: Record<Exclude<Auth, 'none'>, string> = {
  openai: 'Authorization: Bearer <API key>',
  anthropic: 'x-api-key: <API key>',
  gemini: 'x-goog-api-key: <API key>',
}

function authText(group: EndpointGroup, endpoint: Endpoint): string {
  const auth = endpointAuth(group, endpoint)
  if (auth === 'none') return t('access.detail.noAuth')
  return endpoint.socket ? '?key=<API key>' : authLabels[auth]
}

const paramHelp: Record<string, TranslationKey> = {
  model: 'access.param.model',
  id: 'access.param.id',
  file: 'access.param.file',
}

function methodClass(method: string): string {
  if (method === 'GET') return 'text-cyan-300'
  if (method === 'DELETE') return 'text-red-400'
  if (method === 'PATCH') return 'text-yellow-400'
  return 'text-blue-400'
}
</script>

<template>
  <div class="space-y-4">
    <article
      v-for="group in endpointGroups"
      :key="group.name"
      class="aurora-enter aurora-glow-hover rounded-xl border border-line bg-panel backdrop-blur-xl"
    >
      <div class="border-b border-line px-4 py-3">
        <h4 class="text-sm font-semibold text-gray-200">{{ group.name }}</h4>
        <p class="mt-0.5 text-xs text-gray-500">{{ t(group.description) }}</p>
      </div>
      <ul class="divide-y divide-line/60">
        <li
          v-for="endpoint in group.endpoints"
          :id="endpointID(endpointKey(endpoint.method, endpoint.path))"
          :key="endpoint.method + endpoint.path"
          class="scroll-mt-16"
        >
          <div
            class="flex cursor-pointer items-center gap-1 py-1 pr-1.5 pl-2"
            @click="toggleEndpoint(endpointKey(endpoint.method, endpoint.path))"
          >
            <button
              type="button"
              class="flex min-h-8 min-w-0 flex-1 items-center gap-3 rounded-md px-2 py-1 text-left transition hover:bg-raised"
              :aria-expanded="expanded.has(endpointKey(endpoint.method, endpoint.path))"
              :aria-controls="`${endpointID(endpointKey(endpoint.method, endpoint.path))}-detail`"
            >
              <span
                class="w-14 shrink-0 font-mono text-xs font-semibold"
                :class="methodClass(endpoint.method)"
                >{{ endpoint.method }}</span
              >
              <span class="flex min-w-0 flex-1 flex-col gap-x-3 @2xl:flex-row @2xl:items-baseline">
                <code class="min-w-0 font-mono text-sm break-all text-gray-200">{{
                  endpoint.path
                }}</code>
                <span class="min-w-0 text-xs text-gray-500 @2xl:ml-auto @2xl:text-right">{{
                  t(endpoint.summary)
                }}</span>
              </span>
              <DisclosureChevron
                :open="expanded.has(endpointKey(endpoint.method, endpoint.path))"
                :turn="180"
                class="text-gray-500"
                ><UiIcon name="chevronDown" :size="14"
              /></DisclosureChevron>
            </button>
            <CopyButton
              :text="serviceURL + endpoint.path"
              :label="
                t('access.copyValue').replace('{name}', `${endpoint.method} ${endpoint.path}`)
              "
              @click.stop
            />
          </div>
          <UiCollapse :open="expanded.has(endpointKey(endpoint.method, endpoint.path))">
            <div
              :id="`${endpointID(endpointKey(endpoint.method, endpoint.path))}-detail`"
              class="space-y-4 border-t border-line/60 px-4 py-4"
            >
              <dl
                class="grid grid-cols-[minmax(0,1fr)] gap-x-4 gap-y-1 text-sm @lg:grid-cols-[8rem_minmax(0,1fr)] @lg:gap-y-2"
              >
                <dt class="text-xs leading-5 text-gray-500">
                  {{ t('access.detail.protocol') }}
                </dt>
                <dd class="mb-1.5 text-sm leading-5 text-gray-200 @lg:mb-0">
                  {{ group.name }}
                </dd>
                <dt class="text-xs leading-5 text-gray-500">
                  {{ t('access.detail.url') }}
                </dt>
                <dd class="mb-1.5 font-mono text-xs leading-5 break-all text-gray-200 @lg:mb-0">
                  <span :class="methodClass(endpoint.method)">{{ endpoint.method }}</span>
                  {{
                    (endpoint.socket ? serviceURL.replace(/^http/, 'ws') : serviceURL) +
                    endpoint.path
                  }}
                </dd>
                <dt class="text-xs leading-5 text-gray-500">
                  {{ t('access.detail.auth') }}
                </dt>
                <dd class="font-mono text-xs leading-5 break-all text-gray-200">
                  {{ authText(group, endpoint) }}
                </dd>
              </dl>
              <section
                v-if="pathParams(endpoint.path).length > 0 || bodyFields(endpoint).length > 0"
              >
                <h5 class="mb-2 text-xs font-semibold text-gray-400">
                  {{ t('access.detail.params') }}
                </h5>
                <ul class="divide-y divide-line/60 rounded-md border border-line">
                  <li
                    v-for="name in pathParams(endpoint.path)"
                    :key="`path-${name}`"
                    class="flex flex-wrap items-baseline gap-x-3 gap-y-0.5 px-3 py-2"
                  >
                    <code class="font-mono text-xs text-white">{{ name }}</code>
                    <span class="text-xs text-gray-500">{{ t('access.detail.inPath') }}</span>
                    <span class="min-w-0 basis-full text-xs text-gray-400 @lg:basis-0 @lg:flex-1">{{
                      t(paramHelp[name] ?? 'access.param.id')
                    }}</span>
                  </li>
                  <li
                    v-for="[name, type] in bodyFields(endpoint)"
                    :key="`body-${name}`"
                    class="flex flex-wrap items-baseline gap-x-3 gap-y-0.5 px-3 py-2"
                  >
                    <code class="font-mono text-xs text-white">{{ name }}</code>
                    <span class="text-xs text-gray-500"
                      >{{ t(endpoint.form ? 'access.detail.inForm' : 'access.detail.inBody') }} ·
                      {{ type }}</span
                    >
                  </li>
                </ul>
              </section>
              <AccessCode
                :code="endpointExample(serviceURL, group, endpoint, endpointModel(endpoint.path))"
                language="bash"
                :label="endpoint.socket ? 'websocat' : 'curl'"
              />
              <a
                :href="endpoint.docs"
                target="_blank"
                rel="noopener noreferrer"
                class="inline-flex items-center gap-1 text-sm text-blue-400 hover:text-blue-300"
              >
                {{ t('access.detail.docs') }}
                <UiIcon name="up" :size="14" />
              </a>
            </div>
          </UiCollapse>
        </li>
      </ul>
    </article>
  </div>
</template>
