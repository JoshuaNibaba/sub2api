<template>
  <div v-if="attempts.length" class="space-y-3" data-testid="upstream-attempt-timeline">
    <h3 class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('admin.failover.title') }}</h3>
    <div v-for="(attempt, index) in attempts" :key="index" class="rounded-lg border border-gray-200 p-3 text-sm dark:border-dark-700">
      <p v-if="attempt.dropped_earlier_attempts" class="mb-2 text-amber-600">{{ t('admin.failover.truncated', { count: attempt.dropped_earlier_attempts }) }}</p>
      <div class="flex flex-wrap justify-between gap-2">
        <span class="font-medium text-gray-900 dark:text-white">#{{ index + 1 }} · {{ attempt.account_name || t('admin.failover.account') }} #{{ attempt.account_id || '—' }} · {{ t('admin.failover.upstreamStatus') }} {{ attempt.upstream_status_code || '—' }}</span>
        <span class="text-xs text-gray-500">{{ attempt.at_unix_ms ? formatDateTime(new Date(attempt.at_unix_ms).toISOString()) : '—' }}</span>
      </div>
      <p v-if="attempt.proxy_name" class="mt-1 text-xs text-gray-500">{{ t('admin.failover.proxy') }}: {{ attempt.proxy_name }}</p>
      <p v-if="attempt.rate_limit_class" class="mt-2 text-gray-700 dark:text-gray-300">
        {{ t('admin.failover.classification') }}: {{ classLabel(attempt.rate_limit_class) }}
        <span v-if="attempt.rate_limit_evidence" class="ml-2 break-all font-mono text-xs">{{ attempt.rate_limit_evidence }}</span>
      </p>
      <p v-if="attempt.failover_decision" class="mt-1 text-gray-700 dark:text-gray-300">{{ decisionLabel(attempt.failover_decision) }}</p>
      <p v-if="attempt.next_account_id" class="mt-1 text-gray-700 dark:text-gray-300">{{ t('admin.failover.selectedAccount', { id: attempt.next_account_id }) }}</p>
      <p v-else-if="attempt.failover_decision === 'switch_account'" class="mt-1 text-xs text-gray-500">{{ t('admin.failover.noSelection') }}</p>
      <p v-if="attempt.message" class="mt-2 break-words text-xs text-gray-500">{{ attempt.message }}</p>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { formatDateTime } from '@/utils/format'
import { parseUpstreamAttempts } from '@/utils/usageFailover'

const props = defineProps<{ raw?: string }>()
const { t } = useI18n()
const attempts = computed(() => parseUpstreamAttempts(props.raw))
function classLabel(value: string): string {
  return ['quota', 'transient', 'unknown'].includes(value) ? t(`admin.failover.classes.${value}`) : value
}
function decisionLabel(value: string): string {
  return ['switch_account', 'retry_same_account', 'exhausted', 'canceled'].includes(value) ? t(`admin.failover.decisions.${value}`) : value
}
</script>
