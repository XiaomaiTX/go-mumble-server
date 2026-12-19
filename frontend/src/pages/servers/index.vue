<template>
  <v-container>
    <StandardCard>
      <template #header>
        <span class="text-h5 header-title">Virtual Servers</span>
      </template>
      <v-alert v-if="error" type="error" density="compact" class="mb-4">{{ error }}</v-alert>
      <v-sheet v-if="loading">
        <v-progress-linear indeterminate color="primary" />
      </v-sheet>
      <v-data-table
        v-else-if="servers.length > 0"
        :items="servers"
        :headers="headers"
        density="comfortable"
        :items-per-page="50"
        class="servers-table"
      >
        <template #bottom></template>
        <template #item.name="{ item }">
          <router-link :to="`/servers/${item.id}`" class="text-primary text-decoration-none font-weight-medium">
            {{ item.name || 'Unnamed' }}
          </router-link>
        </template>
        <template #item.channelCount="{ item }">
          {{ getServerStats(item.id).channelCount ?? '-' }}
        </template>
        <template #item.connectedUsers="{ item }">
          {{ getServerStats(item.id).connectedUsers ?? '-' }}
        </template>
      </v-data-table>
      <p v-else class="text-body-2 text-medium-emphasis">No virtual servers.</p>
    </StandardCard>
  </v-container>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import StandardCard from '@/components/common/StandardCard.vue'
import api from '@/utils/api'
import { isActiveServerId } from '@/utils/serverScope'

const servers = ref([])
const serverStats = ref({})
const error = ref('')
const loading = ref(true)

const headers = [
  { title: 'Name', key: 'name', sortable: true },
  { title: 'Channel Count', key: 'channelCount' },
  { title: 'Max Users', key: 'max_users' },
  { title: 'Connected Users', key: 'connectedUsers' },
]

function countChannels(channels) {
  if (!channels?.length) return 0
  return channels.reduce((acc, ch) => 1 + acc + countChannels(ch.children || []), 0)
}

function getServerStats(serverId) {
  return serverStats.value[serverId] ?? {}
}

async function loadServerStats(serverList) {
  const stats = {}
  await Promise.all(
    serverList.map(async (s) => {
      try {
        const [channels, users] = await Promise.all([
          api.get(`/servers/${s.id}/channels`).catch(() => []),
          api.get(`/servers/${s.id}/users`).catch(() => []),
        ])
        stats[s.id] = {
          channelCount: Array.isArray(channels) ? countChannels(channels) : 0,
          connectedUsers: Array.isArray(users) ? users.length : 0,
        }
      } catch {
        stats[s.id] = {}
      }
    })
  )
  serverStats.value = stats
}

onMounted(async () => {
  try {
    const list = await api.get('/servers')
    servers.value = list.filter((server) => isActiveServerId(server.id))
    await loadServerStats(servers.value)
  } catch (e) {
    error.value = e.message || 'Failed to load servers'
  } finally {
    loading.value = false
  }
})
</script>

