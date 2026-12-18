<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { statusMessageKey } from '@/utils/error'
import { appURL } from '@/basePath'

const { t } = useI18n()

const props = defineProps<{
  code: number | null
  message: string
  reason?: string | null
}>()

const text = computed(() => {
  const key = props.code === null ? undefined : statusMessageKey(props.code, props.reason)
  return key ? t(key) : props.message
})
</script>

<template>
  <v-empty-state
    :headline="code === null ? undefined : String(code)"
    :title="t('Something went wrong')"
    :text="text"
    :image="appURL('/dasha-appology.png')"
  />
</template>
