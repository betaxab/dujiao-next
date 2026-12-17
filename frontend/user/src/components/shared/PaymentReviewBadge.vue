<script setup lang="ts">
import { Clock3 } from 'lucide-vue-next'
import { useI18n } from 'vue-i18n'
import { Badge } from '@/components/ui/badge'

const { t } = useI18n()
</script>

<template>
  <Badge variant="warning" size="sm" class="rounded-full">
    <Clock3 class="size-3.5" aria-hidden="true" />
    {{ t('payment.reviewRequired') }}
  </Badge>
</template>
