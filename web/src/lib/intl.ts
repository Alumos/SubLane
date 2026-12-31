const maxCachedFormatters = 128

const numberFormatters = new Map<string, Intl.NumberFormat>()
const dateTimeFormatters = new Map<string, Intl.DateTimeFormat>()

function cacheKey(locale: string, options?: object) {
  if (!options) return locale
  const entries = Object.entries(options)
    .filter(([, value]) => value !== undefined)
    .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
  return `${locale}|${JSON.stringify(entries)}`
}

export function getNumberFormat(
  locale: string,
  options?: Intl.NumberFormatOptions,
) {
  const key = cacheKey(locale, options)
  const cached = numberFormatters.get(key)
  if (cached) return cached
  if (numberFormatters.size >= maxCachedFormatters) numberFormatters.clear()
  const formatter = new Intl.NumberFormat(locale, options)
  numberFormatters.set(key, formatter)
  return formatter
}

export function getDateTimeFormat(
  locale: string,
  options?: Intl.DateTimeFormatOptions,
) {
  const key = cacheKey(locale, options)
  const cached = dateTimeFormatters.get(key)
  if (cached) return cached
  if (dateTimeFormatters.size >= maxCachedFormatters) dateTimeFormatters.clear()
  const formatter = new Intl.DateTimeFormat(locale, options)
  dateTimeFormatters.set(key, formatter)
  return formatter
}
