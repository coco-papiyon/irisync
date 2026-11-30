<script setup lang="ts">
defineProps<{ loading: boolean; error: string }>()
defineEmits<{ retry: [] }>()
</script>
<template>
  <p v-if="loading" role="status">読み込み中…</p>
  <div v-else-if="error" class="query-error">
    <p class="warning" role="alert">{{ error }}</p>
    <button type="button" @click="$emit('retry')">再試行</button>
  </div>
</template>
