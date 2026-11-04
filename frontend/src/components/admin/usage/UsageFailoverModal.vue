<template>
  <BaseDialog :show="show" :title="t('admin.failover.title')" width="wide" @close="emit('update:show', false)">
    <div v-if="loading" class="py-8 text-center text-sm text-gray-500">{{ t('common.loading') }}</div>
    <div v-else-if="loadError" class="py-6 text-sm text-red-600">{{ t('admin.failover.loadFailed') }}</div>
    <div v-else-if="!records.length" class="py-6 text-sm text-gray-500">{{ t('admin.failover.noRecords') }}</div>
    <div v-else class="space-y-5">
      <p v-if="total > records.length" class="text-sm text-amber-600">{{ t('admin.failover.moreRecords') }}</p>
      <p v-if="records.length > 1" class="text-sm text-gray-500">{{ t('admin.failover.multipleRequests') }}</p>
      <section v-for="record in records" :key="record.id" class="space-y-3">
        <div class="rounded-lg bg-gray-50 p-3 text-sm dark:bg-dark-900">
          <p class="break-all font-mono text-xs">{{ record.request_id || record.client_request_id }}</p>
          <p class="mt-2">{{ t('admin.failover.result') }}: {{ record.status_code }} · {{ record.status_code >= 200 && record.status_code < 400 ? t('admin.failover.recovered') : t('admin.failover.failed') }}</p>
          <p v-if="record.response_latency_ms != null" class="mt-1">{{ t('admin.failover.duration') }}: {{ record.response_latency_ms }} ms</p>
        </div>
        <UpstreamAttemptTimeline :raw="record.upstream_errors" />
      </section>
    </div>
  </BaseDialog>
</template>

<script setup lang="ts">
import { ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import UpstreamAttemptTimeline from './UpstreamAttemptTimeline.vue'
import { listUpstreamErrors, getUpstreamErrorDetail } from '@/api/admin/ops'
import type { OpsErrorDetail } from '@/api/admin/ops'
import type { AdminUsageLog } from '@/types'
import { usageFailoverQuery } from '@/utils/usageFailover'

const props = defineProps<{ show: boolean; log: AdminUsageLog | null }>()
const emit = defineEmits<{ (e: 'update:show', value: boolean): void }>()
const { t } = useI18n()
const records = ref<OpsErrorDetail[]>([])
const total = ref(0)
const loading = ref(false)
const loadError = ref(false)
let generation = 0

watch(() => [props.show, props.log] as const, async ([show, log], _, onCleanup) => {
  const current = ++generation
  onCleanup(() => { generation++ })
  records.value = []
  total.value = 0
  loadError.value = false
  loading.value = false
  if (!show || !log) return
  const query = usageFailoverQuery(log)
  if (!query) return
  loading.value = true
  try {
    const result = await listUpstreamErrors(query)
    if (generation !== current) return
    const details = await Promise.all(result.items.map(item => getUpstreamErrorDetail(item.id)))
    if (generation !== current) return
    records.value = details
    total.value = result.total
  } catch {
    if (generation === current) loadError.value = true
  } finally {
    if (generation === current) loading.value = false
  }
}, { immediate: true })
</script>
