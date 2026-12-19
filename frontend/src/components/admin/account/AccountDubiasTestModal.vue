<template>
  <BaseDialog
    :show="show"
    :title="t('admin.accounts.dubiasTest.title')"
    width="normal"
    @close="handleClose"
  >
    <div class="space-y-4">
      <div
        v-if="account"
        class="flex items-center justify-between rounded-xl border border-gray-200 bg-gradient-to-r from-gray-50 to-gray-100 p-3 dark:border-dark-500 dark:from-dark-700 dark:to-dark-600"
      >
        <div class="flex items-center gap-3">
          <div class="flex h-10 w-10 items-center justify-center rounded-lg bg-gradient-to-br from-fuchsia-500 to-indigo-600">
            <Icon name="sparkles" size="md" class="text-white" :stroke-width="2" />
          </div>
          <div>
            <div class="font-semibold text-gray-900 dark:text-gray-100">{{ account.name }}</div>
            <div class="flex items-center gap-1.5 text-xs text-gray-500 dark:text-gray-400">
              <span class="rounded bg-gray-200 px-1.5 py-0.5 text-[10px] font-medium uppercase dark:bg-dark-500">
                {{ account.type }}
              </span>
              <span>{{ account.platform }}</span>
            </div>
          </div>
        </div>
        <span
          :class="[
            'rounded-full px-2.5 py-1 text-xs font-semibold',
            account.status === 'active'
              ? 'bg-green-100 text-green-700 dark:bg-green-500/20 dark:text-green-400'
              : 'bg-gray-100 text-gray-600 dark:bg-gray-700 dark:text-gray-400'
          ]"
        >
          {{ account.status }}
        </span>
      </div>

      <p class="text-xs text-gray-500 dark:text-gray-400">
        {{ t('admin.accounts.dubiasTest.description') }}
      </p>

      <div class="space-y-1.5">
        <label class="text-sm font-medium text-gray-700 dark:text-gray-300">
          {{ t('admin.accounts.selectTestModel') }}
        </label>
        <Select
          v-model="selectedModelId"
          :options="availableModels"
          :disabled="loadingModels || status === 'running'"
          value-key="id"
          label-key="display_name"
          :placeholder="loadingModels ? t('common.loading') + '...' : t('admin.accounts.selectTestModel')"
        />
      </div>

      <div
        v-if="status === 'running'"
        class="flex items-center gap-2 rounded-lg border border-blue-200 bg-blue-50 px-3 py-2 text-sm text-blue-700 dark:border-blue-800/40 dark:bg-blue-900/20 dark:text-blue-300"
      >
        <Icon name="refresh" size="sm" class="animate-spin" :stroke-width="2" />
        <span>{{ t('admin.accounts.dubiasTest.running') }}</span>
      </div>

      <div
        v-if="status === 'error'"
        class="rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700 dark:border-red-800/40 dark:bg-red-900/20 dark:text-red-300"
      >
        {{ errorMessage }}
      </div>

      <div
        v-if="result"
        class="space-y-3 rounded-xl border border-gray-200 bg-white p-4 dark:border-dark-500 dark:bg-dark-700"
      >
        <div class="text-xs font-semibold uppercase tracking-wide text-gray-400 dark:text-gray-500">
          {{ t('admin.accounts.dubiasTest.verdict') }}
        </div>
        <div class="text-2xl font-semibold text-gray-900 dark:text-white">
          {{ result.prediction_name || result.prediction || '-' }}
        </div>
        <div v-if="result.prediction && result.prediction !== result.prediction_name" class="font-mono text-xs text-gray-500 dark:text-gray-400">
          {{ result.prediction }}
        </div>
        <div class="text-sm text-gray-600 dark:text-gray-300">
          {{ result.evidence?.label }}<span v-if="result.evidence?.reason"> — {{ result.evidence.reason }}</span>
        </div>
        <div class="text-xs text-gray-500 dark:text-gray-400">
          {{
            t('admin.accounts.dubiasTest.meta', {
              requested: result.requested_model,
              used: result.used_outputs,
              decision: result.decision
            })
          }}
        </div>
        <div v-if="result.results?.length" class="space-y-1 border-t border-gray-100 pt-3 dark:border-dark-500">
          <div class="text-xs font-medium text-gray-500 dark:text-gray-400">
            {{ t('admin.accounts.dubiasTest.candidates') }}
          </div>
          <div
            v-for="(candidate, index) in result.results.slice(0, 5)"
            :key="candidate.model"
            class="flex items-center justify-between gap-3 text-sm"
          >
            <span class="min-w-0 truncate text-gray-700 dark:text-gray-200">
              {{ index + 1 }}. {{ candidate.display_name || candidate.model }}
              <span v-if="candidate.display_name && candidate.display_name !== candidate.model" class="text-gray-400">
                ({{ candidate.model }})
              </span>
            </span>
            <span class="shrink-0 font-mono text-xs text-gray-500 dark:text-gray-400">
              {{ formatScore(candidate) }}
            </span>
          </div>
        </div>
      </div>
    </div>

    <template #footer>
      <div class="flex justify-end gap-3">
        <button
          class="rounded-lg bg-gray-100 px-4 py-2 text-sm font-medium text-gray-700 transition-colors hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-300 dark:hover:bg-dark-500"
          @click="handleClose"
        >
          {{ t('common.close') }}
        </button>
        <button
          class="flex items-center gap-2 rounded-lg bg-primary-500 px-4 py-2 text-sm font-medium text-white transition-colors hover:bg-primary-600 disabled:cursor-not-allowed disabled:bg-primary-400"
          :disabled="!canStart"
          @click="runTest"
        >
          <Icon v-if="status === 'running'" name="refresh" size="sm" class="animate-spin" :stroke-width="2" />
          <Icon v-else name="play" size="sm" :stroke-width="2" />
          <span>{{ status === 'running' ? t('admin.accounts.dubiasTest.runningBtn') : t('admin.accounts.dubiasTest.start') }}</span>
        </button>
      </div>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Select from '@/components/common/Select.vue'
import { Icon } from '@/components/icons'
import { adminAPI } from '@/api/admin'
import type { DubiasTestResult } from '@/api/admin/accounts'
import type { Account, ClaudeModel } from '@/types'
import { extractI18nErrorMessage } from '@/utils/apiError'

const { t } = useI18n()

const props = defineProps<{
  show: boolean
  account: Account | null
}>()

const emit = defineEmits<{
  (e: 'close'): void
}>()

const availableModels = ref<ClaudeModel[]>([])
const selectedModelId = ref('')
const loadingModels = ref(false)
const status = ref<'idle' | 'running' | 'success' | 'error'>('idle')
const errorMessage = ref('')
const result = ref<DubiasTestResult | null>(null)

const canStart = computed(() => status.value !== 'running' && Boolean(selectedModelId.value))

const loadAvailableModels = async () => {
  if (!props.account) return
  loadingModels.value = true
  try {
    const models = await adminAPI.accounts.getAvailableModels(props.account.id)
    availableModels.value = models
    if (models.length > 0) {
      const preferred =
        models.find(m => m.id === 'gpt-5.4') ||
        models.find(m => m.id === 'gpt-5.6') ||
        models[0]
      selectedModelId.value = preferred.id
    } else {
      selectedModelId.value = ''
    }
  } catch {
    availableModels.value = []
    selectedModelId.value = ''
  } finally {
    loadingModels.value = false
  }
}

const resetState = () => {
  status.value = 'idle'
  errorMessage.value = ''
  result.value = null
}

watch(
  () => props.show,
  async (visible) => {
    if (visible && props.account) {
      resetState()
      await loadAvailableModels()
    }
  }
)

const runTest = async () => {
  if (!props.account || !canStart.value) return
  status.value = 'running'
  errorMessage.value = ''
  result.value = null
  try {
    result.value = await adminAPI.accounts.dubiasTest(props.account.id, selectedModelId.value)
    status.value = 'success'
  } catch (error: unknown) {
    status.value = 'error'
    errorMessage.value = extractI18nErrorMessage(
      error,
      t,
      'admin.accounts.dubiasTest.errors',
      t('admin.accounts.dubiasTest.failed')
    )
  }
}

const formatScore = (candidate: { score: number; probability?: number }) => {
  if (typeof candidate.probability === 'number') {
    return `${(candidate.probability * 100).toFixed(1)}%`
  }
  return candidate.score.toFixed(3)
}

const handleClose = () => emit('close')
</script>
