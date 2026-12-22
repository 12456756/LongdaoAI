<template>
  <BaseDialog
    :show="true"
    title="上游公司"
    width="wide"
    :show-close-button="!busy"
    :close-on-escape="!busy"
    @close="emit('close')"
  >
    <form class="space-y-3" @submit.prevent="save">
      <label class="block">
        <span class="input-label">公司名称</span>
        <input v-model="draft.name" class="input" maxlength="100" required :disabled="busy" />
      </label>
      <label class="block">
        <span class="input-label">备注</span>
        <textarea v-model="draft.notes" class="input" rows="2" :disabled="busy" />
      </label>
      <div class="flex flex-wrap gap-2">
        <button type="submit" class="btn btn-primary" :disabled="busy || !draft.name.trim()">
          {{ draft.id ? '保存修改' : '新增公司' }}
        </button>
        <button v-if="draft.id" type="button" class="btn btn-secondary" :disabled="busy" @click="resetDraft">
          取消编辑
        </button>
      </div>
    </form>

    <p v-if="error" class="mt-3 text-sm text-red-600 dark:text-red-400" role="alert">{{ error }}</p>
    <p v-if="!companies.length" class="mt-4 text-sm text-gray-500 dark:text-gray-400">暂无上游公司</p>
    <ul v-else class="mt-4 divide-y divide-gray-200 border-t border-gray-200 dark:divide-gray-700 dark:border-gray-700">
      <li v-for="company in companies" :key="company.id" class="flex items-start justify-between gap-3 py-3">
        <div class="min-w-0 break-words">
          <p class="font-medium text-gray-900 dark:text-gray-100">{{ company.name }}</p>
          <p v-if="company.notes" class="whitespace-pre-wrap text-sm text-gray-500 dark:text-gray-400">{{ company.notes }}</p>
        </div>
        <div class="flex shrink-0 gap-2">
          <button type="button" class="btn btn-secondary btn-sm" :disabled="busy" :aria-label="'编辑 ' + company.name" @click="edit(company)">
            编辑
          </button>
          <button type="button" class="btn btn-danger btn-sm" :disabled="busy" :aria-label="'删除 ' + company.name" @click="remove(company)">
            删除
          </button>
        </div>
      </li>
    </ul>
  </BaseDialog>
</template>

<script setup lang="ts">
import { ref } from 'vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { modelPricingAPI, type Company } from '@/api/admin/modelPricing'
import { extractApiErrorMessage } from '@/utils/apiError'

defineProps<{ companies: Company[] }>()
const emit = defineEmits<{
  close: []
  changed: [deletedId?: number]
}>()

const draft = ref<Company>({ id: 0, name: '', notes: '' })
const busy = ref(false)
const error = ref('')

function resetDraft() {
  draft.value = { id: 0, name: '', notes: '' }
  error.value = ''
}

function edit(company: Company) {
  draft.value = { ...company }
  error.value = ''
}

async function save() {
  const name = draft.value.name.trim()
  if (busy.value || !name) return
  busy.value = true
  error.value = ''
  try {
    await modelPricingAPI.saveCompany({ ...draft.value, name })
    resetDraft()
    emit('changed')
  } catch (e) {
    error.value = extractApiErrorMessage(e, '保存上游公司失败')
  } finally {
    busy.value = false
  }
}

async function remove(company: Company) {
  if (busy.value || !window.confirm(`删除上游公司“${company.name}”？`)) return
  busy.value = true
  error.value = ''
  try {
    await modelPricingAPI.deleteCompany(company.id)
    if (draft.value.id === company.id) resetDraft()
    emit('changed', company.id)
  } catch (e) {
    error.value = extractApiErrorMessage(e, '删除上游公司失败')
  } finally {
    busy.value = false
  }
}
</script>
