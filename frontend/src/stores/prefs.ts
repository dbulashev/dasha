import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { DEFAULT_PAGE_SIZE, LARGE_PAGE_FACTOR } from '@/constants/pagination'

// 'local' is the viewer's own zone; any other value is an IANA zone id passed
// straight to Intl. A fixed zone helps to correlate with server logs and
// pg_stat_activity, which are in the server's zone.
export type TimeZoneSetting = 'local' | string

export const usePrefsStore = defineStore(
  'prefs',
  () => {
    const timezone = ref<TimeZoneSetting>('local')
    const pageSize = ref<number>(DEFAULT_PAGE_SIZE)

    const largePageSize = computed(() => pageSize.value * LARGE_PAGE_FACTOR)

    return { timezone, pageSize, largePageSize }
  },
  {
    persist: {
      storage: localStorage,
    },
  },
)
