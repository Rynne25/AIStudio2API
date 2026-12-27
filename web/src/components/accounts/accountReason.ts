// AccountReason describes the account or task detail modal payload.
export interface AccountReason {
  title: string
  kind: string
  text: string
  restricted?: boolean
  verificationRequired?: boolean
  syncError?: string | undefined
}

export const reasonClass =
  'shrink-0 text-xs text-gray-400 underline underline-offset-2 transition hover:text-gray-200'
