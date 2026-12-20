<template>
  <div class="d-flex align-center ga-3">
    <v-autocomplete
      v-model="selectedCluster"
      :items="clusterNames"
      :loading="loading"
      :label="t('Database Cluster')"
      density="compact"
      hide-details
      class="selector-field"
    />

    <v-autocomplete
      v-model="selectedHost"
      :items="hostOptions"
      :disabled="!selectedCluster"
      :loading="loading"
      :label="t('Database Host')"
      density="compact"
      hide-details
      class="selector-field"
    >
      <template #item="{ props: itemProps, item }">
        <v-list-item v-bind="itemProps">
          <template v-if="item.raw.address" #append>
            <span class="text-medium-emphasis text-caption ms-2">{{ item.raw.address }}</span>
          </template>
        </v-list-item>
      </template>
    </v-autocomplete>

    <v-autocomplete
      v-model="selectedDb"
      :items="dbOptions"
      :disabled="!selectedCluster"
      :loading="loading"
      :label="t('Database')"
      density="compact"
      hide-details
      class="selector-field"
    />
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { useClusterSelector } from '@/composables/useClusterSelector'

const { t } = useI18n()
const { loading, selectedCluster, selectedHost, selectedDb, clusterNames, hostOptions, dbOptions } =
  useClusterSelector()
</script>

<style scoped>
/* Shrink evenly instead of overflowing: v-toolbar__content clips, so an
   overflow would eat the user menu. */
.selector-field {
  flex: 1 1 170px;
  min-width: 96px;
  max-width: 170px;
}
</style>
