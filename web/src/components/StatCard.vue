<script setup lang="ts">
defineProps<{ label: string; value: string | number; hint?: string; tone?: 'brand' | 'green' | 'amber' | 'red' }>()
</script>

<template>
  <div class="card card-pad">
    <div class="text-xs font-medium text-slate-500 dark:text-slate-400">{{ label }}</div>
    <div
      class="mt-1 text-2xl font-semibold tabular-nums"
      :class="{
        'text-brand-600 dark:text-brand-400': tone === 'brand',
        'text-emerald-600 dark:text-emerald-400': tone === 'green',
        'text-amber-600 dark:text-amber-400': tone === 'amber',
        'text-red-600 dark:text-red-400': tone === 'red',
      }"
    >
      {{ value }}
    </div>
    <div v-if="hint" class="mt-0.5 text-xs text-slate-400">{{ hint }}</div>
  </div>
</template>
