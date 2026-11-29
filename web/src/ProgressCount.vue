<script setup lang="ts">
import { computed } from 'vue'

const props = defineProps<{ label: string; current: number; total: number | null }>()
const percent = computed(() => {
  if (props.total === null) return null
  return props.total === 0 ? 100 : Math.min(100, Math.floor(props.current / props.total * 100))
})
</script>

<template>
  <div class="progress-count">
    <div class="progress-label">
      <strong>{{ label }}</strong>
      <span v-if="total === null">{{ current.toLocaleString() }} 件 · 総数未確定</span>
      <span v-else>{{ current.toLocaleString() }} / {{ total.toLocaleString() }} 件</span>
    </div>
    <div v-if="percent !== null" class="progress-track">
      <progress :aria-label="label" :value="percent" max="100" />
      <span>{{ percent }}%</span>
    </div>
  </div>
</template>
