import { defineStore } from 'pinia'
import { ref } from 'vue'

export type AppLocale = 'ru_RU' | 'de_DE' | 'en_US'
export type LocaleSetting = AppLocale | 'auto'

// `vuetify` is the locale for Vuetify's own strings (pagination, data tables).
export const LOCALES: { value: AppLocale; label: string; vuetify: string }[] = [
  { value: 'ru_RU', label: 'Русский', vuetify: 'ru' },
  { value: 'en_US', label: 'English', vuetify: 'en' },
  { value: 'de_DE', label: 'Deutsch', vuetify: 'de' },
]

export const FALLBACK_LOCALE: AppLocale = 'en_US'

// Matches on the language subtag, so ru-RU, ru-BY and ru all resolve to ru_RU.
export function detectLocale(): AppLocale {
  const preferred =
    typeof navigator === 'undefined' ? [] : (navigator.languages ?? [navigator.language])

  for (const lang of preferred) {
    const subtag = lang?.split('-')[0]?.toLowerCase()
    const hit = LOCALES.find((l) => l.value.split('_')[0].toLowerCase() === subtag)
    if (hit) return hit.value
  }

  return FALLBACK_LOCALE
}

export const useLocaleStore = defineStore(
  'locale',
  () => {
    // 'auto' is resolved from the browser on every read, so it follows later changes.
    const locale = ref<LocaleSetting>('auto')

    function currentLocale(): AppLocale {
      return locale.value === 'auto' ? detectLocale() : locale.value
    }

    function setLocale(value: LocaleSetting) {
      locale.value = value
    }

    function vuetifyLocale(): string {
      const current = currentLocale()
      return LOCALES.find((l) => l.value === current)?.vuetify ?? 'en'
    }

    return { locale, currentLocale, setLocale, vuetifyLocale }
  },
  {
    persist: {
      storage: localStorage,
    },
  },
)
