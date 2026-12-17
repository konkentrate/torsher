<script setup lang="ts">
import { MenuIcon } from '@lucide/vue'
import { useI18n } from 'vue-i18n'
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbLink,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from '@/components/ui/breadcrumb'
import { Button } from '@/components/ui/button'
import { useSidebar } from '@/components/ui/sidebar'
import NotificationsBell from '~/components/notifications/NotificationsBell.vue'

defineProps<{
  title: string
  /** Раздел-родитель: на телефоне путь сокращается до названия */
  parent?: string
  parentTo?: string
}>()

const { t } = useI18n()
const { toggleSidebar, isMobile } = useSidebar()
</script>

<template>
  <header
    class="flex h-12 min-w-0 shrink-0 items-center gap-1.5 border-b bg-background px-2 desk:px-3"
  >
    <Button
      v-if="isMobile"
      variant="ghost"
      size="icon-sm"
      :aria-label="t('panel.nav.open')"
      @click="toggleSidebar"
    >
      <MenuIcon />
    </Button>
    <Breadcrumb class="min-w-0 flex-1 px-1">
      <BreadcrumbList class="flex-nowrap gap-1.5 text-[13.5px] sm:gap-1.5">
        <template v-if="parent && !isMobile">
          <BreadcrumbItem>
            <BreadcrumbLink v-if="parentTo" as-child>
              <NuxtLink :to="parentTo">
                {{ parent }}
              </NuxtLink>
            </BreadcrumbLink>
            <template v-else>
              {{ parent }}
            </template>
          </BreadcrumbItem>
          <BreadcrumbSeparator />
        </template>
        <BreadcrumbItem class="min-w-0">
          <BreadcrumbPage class="truncate font-medium">
            {{ title }}
          </BreadcrumbPage>
        </BreadcrumbItem>
      </BreadcrumbList>
    </Breadcrumb>
    <div class="flex min-w-0 shrink-0 items-center gap-1 sm:gap-1.5">
      <slot name="actions" />
      <!-- Колокол — на каждой странице панели, последним справа -->
      <NotificationsBell />
    </div>
  </header>
</template>
