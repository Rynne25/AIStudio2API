export const INTERCEPTED_DOMAINS = [
  'daily-cloudcode-pa.googleapis.com',
  'cloudcode-pa.googleapis.com',
  'www.googleapis.com',
] as const

export const LAYER_ORDER = [
  'COMPACT',
  'RTK',
  'JSON_PRUNE',
  'TOON',
  'TOOL_SCHEMA',
  'DEDUP',
  'PONYTAIL',
] as const

export const LAYER_LABELS: Record<string, string> = {
  COMPACT: 'Gom ngữ cảnh cũ',
  RTK: 'Nén đầu ra công cụ',
  JSON_PRUNE: 'Cắt gọn JSON dư thừa',
  TOON: 'Nén bảng TOON',
  TOOL_SCHEMA: 'Thu gọn lược đồ công cụ',
  DEDUP: 'Loại trùng lịch sử',
  PONYTAIL: 'Cắt gọn phản hồi mẫu',
}

const nf = new Intl.NumberFormat('vi-VN')

export function formatNum(value: number | undefined): string {
  return nf.format(Math.round(value ?? 0))
}

export function formatCompact(value: number | undefined): string {
  const n = value ?? 0
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}K`
  return nf.format(Math.round(n))
}

export function formatPct(value: number | undefined): string {
  return `${(value ?? 0).toFixed(1)}%`
}

export function formatTime(ts: string): string {
  const d = new Date(ts)
  return Number.isNaN(d.getTime()) ? ts : d.toLocaleTimeString('vi-VN')
}

export function friendlyPermissionError(raw: string, listenAddr = ':443'): string {
  if (!raw) return raw
  const lower = raw.toLowerCase()
  const isPerm =
    lower.includes('access is denied') ||
    lower.includes('permission denied') ||
    lower.includes('eperm') ||
    lower.includes('eacces') ||
    lower.includes('requires elevation') ||
    lower.includes('administrator') ||
    lower.includes('not elevated')
  if (!isPerm) return raw
  if (lower.includes('hosts')) {
    return `Thiếu quyền Administrator để cập nhật file hosts hệ thống. Hãy chạy AIStudio2API với quyền Admin. (${raw})`
  }
  if (lower.includes(':443') || lower.includes('bind') || lower.includes('listen')) {
    return `Thiếu quyền Administrator để mở cổng ${listenAddr || ':443'}. Hãy chạy AIStudio2API với quyền Admin hoặc đổi cổng lắng nghe. (${raw})`
  }
  return `Thiếu quyền Administrator để thực hiện thao tác hệ thống. Hãy chạy AIStudio2API với quyền Admin. (${raw})`
}
