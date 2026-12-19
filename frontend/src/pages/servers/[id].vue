<template>
  <router-view v-if="isActiveServerId(route.params.id)" :key="route.params.id" />
  <v-container v-else>
    <StandardCard title="Server unavailable" title-class="text-h5">
      <v-alert type="warning" density="compact" class="mb-4">
        This server is not available.
      </v-alert>
      <v-btn to="/servers" color="primary" variant="tonal">Back to servers</v-btn>
    </StandardCard>
  </v-container>
</template>

<script setup>
import { useRoute } from 'vue-router'
import StandardCard from '@/components/common/StandardCard.vue'
import { isActiveServerId } from '@/utils/serverScope'

const route = useRoute()
</script>
