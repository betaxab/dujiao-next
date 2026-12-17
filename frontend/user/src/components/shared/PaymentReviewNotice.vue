<script setup lang="ts">
import { Info } from 'lucide-vue-next'
import { useI18n } from 'vue-i18n'

defineProps<{ recharge?: boolean }>()
const { t } = useI18n()
</script>

<template>
  <div role="status" class="flex items-start gap-2 rounded-2xl border border-warning/30 bg-warning/10 px-4 py-3 text-sm leading-6 text-warning">
    <Info class="mt-1 size-4 shrink-0" aria-hidden="true" />
    {{ recharge ? t('payment.rechargeReviewNotice') : t('payment.reviewNotice') }}
  </div>
</template>
