import { useRoute } from 'vue-router'

export function isActiveServerId(id) {
  // Match the decimal ID accepted by the server, not JS number coercions.
  return (typeof id === 'string' || typeof id === 'number') && /^0*1$/.test(String(id))
}

export function useActiveServerRoute() {
  const route = useRoute()
  const serverId = route.params.id
  const routeName = route.name

  // Keep asynchronous work bound to the page that initiated it.
  function isCurrentServer() {
    return isActiveServerId(serverId) && route.params.id === serverId && route.name === routeName
  }

  return { serverId, isCurrentServer }
}
