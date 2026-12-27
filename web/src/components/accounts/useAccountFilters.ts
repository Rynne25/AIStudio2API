import { computed, ref, watch, type ComputedRef } from 'vue'
import { displayState, type DisplayAccountState } from '@/accountState'
import { type TranslationKey } from '@/i18n'
import { usePaged } from '@/paging'
import { preference } from '@/preference'
import type { Account } from '@/types'
import { keepSelected } from '../selectFilter'

export type SortKey = 'name' | 'added' | 'state' | 'tier'
export const sortKeys: SortKey[] = ['name', 'added', 'state', 'tier']

export function useAccountFilters(accounts: ComputedRef<Account[]>) {
  const search = ref('')
  const selectedState = ref('')
  const selectedTier = ref('')
  const selectedEgress = ref('*')
  const states = computed(() =>
    keepSelected(
      [...new Set(accounts.value.map((account) => displayState(account)))],
      selectedState.value,
      '',
    ),
  )
  const tiers = computed(() =>
    keepSelected(
      [...new Set(accounts.value.map((account) => account.benefit_tier))],
      selectedTier.value,
      '',
    ),
  )
  const egresses = computed(() =>
    keepSelected(
      [...new Set(accounts.value.map((account) => account.egress))],
      selectedEgress.value,
      '*',
    ),
  )

  type SortKey = 'name' | 'added' | 'state' | 'tier'

  const sortKeys: SortKey[] = ['name', 'added', 'state', 'tier']

  const sortLabels: Record<SortKey, TranslationKey> = {
    name: 'accounts.sortName',
    added: 'accounts.sortAdded',
    state: 'accounts.sortState',
    tier: 'accounts.sortTier',
  }

  const sortDirections: Record<SortKey, { asc: TranslationKey; desc: TranslationKey }> = {
    name: { asc: 'accounts.sortNameAsc', desc: 'accounts.sortNameDesc' },
    added: { asc: 'accounts.sortAddedAsc', desc: 'accounts.sortAddedDesc' },
    state: { asc: 'accounts.sortStateAsc', desc: 'accounts.sortStateDesc' },
    tier: { asc: 'accounts.sortTierAsc', desc: 'accounts.sortTierDesc' },
  }

  // tierRank 是按等级排序时各等级的先后，高等级在前（与后端 benefitTierPriority 顺序一致）
  const tierRank: Record<string, number> = { Ultra: 0, Pro: 1, Plus: 2, Free: 3 }

  // stateRank 是按状态排序时各状态的先后，需要用户处理的在前
  const stateRank: Record<DisplayAccountState, number> = {
    auth_required: 0,
    verification_required: 1,
    restricted: 2,
    unavailable: 3,
    cooldown: 4,
    disabled: 5,
    busy: 6,
    ready: 7,
  }

  const sort = preference<{ key: SortKey; descending: boolean }>(
    'accounts.sort',
    { key: 'name', descending: false },
    (value) =>
      typeof value === 'object' &&
      value !== null &&
      sortKeys.includes((value as { key?: SortKey }).key as SortKey) &&
      typeof (value as { descending?: unknown }).descending === 'boolean',
  )

  function accountAddedTime(account: Account): number {
    if (!account.added_at) return 0
    const parsed = Date.parse(account.added_at)
    return Number.isNaN(parsed) ? 0 : parsed
  }

  function toggleSort(key: SortKey): void {
    sort.value =
      sort.value.key === key
        ? { key, descending: !sort.value.descending }
        : { key, descending: key === 'added' }
  }

  function sortDirectionKey(key: SortKey, descending: boolean): TranslationKey {
    return descending ? sortDirections[key].desc : sortDirections[key].asc
  }

  const visibleAccounts = computed(() => {
    const needle = search.value.trim().toLowerCase()
    return accounts.value.filter(
      (account) =>
        (account.label.toLowerCase().includes(needle) ||
          account.id.toLowerCase().includes(needle) ||
          (account.note ?? '').toLowerCase().includes(needle)) &&
        (selectedState.value === '' || displayState(account) === selectedState.value) &&
        (selectedTier.value === '' || account.benefit_tier === selectedTier.value) &&
        (selectedEgress.value === '*' || account.egress === selectedEgress.value),
    )
  })
  const sortedAccounts = computed(() => {
    const { key, descending } = sort.value
    const dir = descending ? -1 : 1
    return [...visibleAccounts.value].sort((left, right) => {
      if (key === 'added') {
        const diff = accountAddedTime(left) - accountAddedTime(right)
        return diff !== 0 ? diff * dir : left.label.localeCompare(right.label)
      }
      if (key === 'tier') {
        const leftRank = tierRank[left.benefit_tier]
        const rightRank = tierRank[right.benefit_tier]
        if (leftRank === undefined && rightRank === undefined)
          return left.label.localeCompare(right.label)
        if (leftRank === undefined) return 1
        if (rightRank === undefined) return -1
        const diff = leftRank - rightRank
        return diff !== 0 ? diff * dir : left.label.localeCompare(right.label)
      }
      if (key === 'state') {
        const diff = stateRank[displayState(left)] - stateRank[displayState(right)]
        return diff !== 0 ? diff * dir : left.label.localeCompare(right.label)
      }
      return left.label.localeCompare(right.label) * dir
    })
  })
  const {
    page: accountPage,
    pages: accountPages,
    paged: pagedAccounts,
  } = usePaged(sortedAccounts, 50)
  const accountList = ref<HTMLElement>()
  watch(
    [search, selectedState, selectedTier, selectedEgress, sort],
    () => {
      accountPage.value = 1
      accountList.value?.scrollTo({ top: 0 })
    },
    { deep: true },
  )
  watch(accountPage, () => accountList.value?.scrollTo({ top: 0 }))

  function clearFilters(): void {
    search.value = ''
    selectedState.value = ''
    selectedTier.value = ''
    selectedEgress.value = '*'
  }

  return {
    search,
    selectedState,
    selectedTier,
    selectedEgress,
    states,
    tiers,
    egresses,
    sortKeys,
    sort,
    sortLabels,
    toggleSort,
    sortDirectionKey,
    visibleAccounts,
    sortedAccounts,
    accountPage,
    accountPages,
    pagedAccounts,
    accountList,
    clearFilters,
  }
}
