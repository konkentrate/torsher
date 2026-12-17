<script setup lang="ts">
defineProps<{
  label: string
}>()
</script>

<template>
  <!-- Одна полоса фильтров панели: на телефоне чипы и элементы управления
       в две строки, на широком экране — в одну, с прокруткой при нехватке места -->
  <div
    role="toolbar"
    :aria-label="label"
    class="no-scrollbar flex shrink-0 flex-col gap-1.5 border-b py-2 pr-2.5 pl-3 sm:min-h-11 sm:flex-row sm:items-center sm:gap-1 sm:overflow-x-auto sm:py-1.5"
  >
    <div
      class="no-scrollbar flex min-w-0 items-center gap-1 overflow-x-auto sm:shrink-0 sm:overflow-visible"
    >
      <slot name="filters" />
    </div>
    <div
      class="flex min-w-0 flex-wrap items-center gap-1.5 sm:ml-auto sm:shrink-0 sm:flex-nowrap sm:gap-1"
    >
      <slot />
    </div>
  </div>
</template>
