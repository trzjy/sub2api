<template>
  <div>
    <!-- Window stats row (above progress bar) -->
    <div
      v-if="windowStats && (windowStats.requests > 0 || windowStats.tokens > 0)"
      class="mb-0.5 flex items-center"
    >
      <div class="flex items-center gap-1.5 text-[9px] text-gray-500 dark:text-gray-400">
        <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
          {{ formatRequests }} req
        </span>
        <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
          {{ formatTokens }}
        </span>
        <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800" :title="t('usage.accountBilled')">
          A ${{ formatAccountCost }}
        </span>
        <span
          v-if="windowStats?.user_cost != null"
          class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800"
          :title="t('usage.userBilled')"
        >
          U ${{ formatUserCost }}
        </span>
        <span
          v-if="estimatedTotalCost != null"
          data-test="estimated-total-cost"
          class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800"
          :title="t('admin.accounts.usageWindow.estimatedTotalCostTooltip')"
        >
          {{ t('admin.accounts.usageWindow.estimatedTotalCost', { cost: estimatedTotalCost.toFixed(2) }) }}
        </span>
      </div>
    </div>

    <!-- Progress bar row -->
    <div class="flex items-center gap-1">
      <!-- Label badge (label-width: fixed = 定宽居中, auto = 限宽截断左对齐) -->
      <span :class="[labelSizeClass, labelClass]">
        {{ label }}
      </span>

      <template v-if="!resetOnly">
      <!-- Progress bar container -->
      <div class="h-1.5 w-8 shrink-0 overflow-hidden rounded-full bg-gray-200 dark:bg-gray-700">
        <div
          :class="['h-full transition-all duration-300', barClass]"
          :style="{ width: barWidth }"
        ></div>
      </div>

      <!-- Percentage -->
      <span :class="['w-[32px] shrink-0 text-right text-[10px] font-medium', textClass]">
        {{ displayPercent }}
      </span>

      <!-- Remaining percentage & exhausted badge（订阅型窗口：已用/剩余并列，耗尽单独标注）。
           放在百分比列之后，确保既有的 `.h-1\\.5 + span` 断言仍指向已用百分比列。 -->
      <span
        v-if="hasRemainingPercent"
        data-test="usage-progress-remaining"
        class="shrink-0 text-[10px] font-medium text-gray-500 dark:text-gray-400"
      >
        {{ t('admin.accounts.usageWindow.remaining', { percent: displayRemainingPercent }) }}
      </span>
      <span
        v-if="exhausted && !stale"
        data-test="usage-progress-exhausted"
        class="shrink-0 rounded bg-red-100 px-1 py-0.5 text-[10px] font-medium text-red-700 dark:bg-red-900/40 dark:text-red-300"
      >
        {{ t('admin.accounts.usageWindow.exhausted') }}
      </span>

      <!-- Stale annotation (方案 §3.4 v24)：unknown 但数值存在时，灰度进度条旁附
           observed_at 相对时间陈旧标注；与 unknownUsage 的「—」路径互斥。 -->
      <span
        v-if="staleNote"
        data-test="cn-quota-stale-note"
        class="shrink-0 text-[10px] font-normal text-gray-400 dark:text-gray-500"
      >
        {{ staleNote }}
      </span>
      </template>

      <!-- Reset time -->
      <span v-if="shouldShowResetTime" class="shrink-0 text-[10px] text-gray-400">
        {{ resetsAtPrefix ? `${resetsAtPrefix} ` : '' }}{{ formatResetTime }}
      </span>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useIntervalFn } from '@vueuse/core'
import { useI18n } from 'vue-i18n'
import type { WindowStats } from '@/types'
import { formatCompactNumber } from '@/utils/format'

const props = withDefaults(
  defineProps<{
    label: string
    utilization: number // Percentage (0-100+)
    /** 订阅型窗口的剩余百分比（0-100）；提供时与已用百分比并列展示。缺省不渲染。 */
    remainingPercent?: number | null
    /** 该窗口已耗尽：条与百分比强制红色，并附「已耗尽」徽标。 */
    exhausted?: boolean
    /** 用量上游不可得（如火山周/月窗口）：条置灰、百分比显示 “—” 而非假 0。 */
    unknownUsage?: boolean
    /** 已探测但维度 status=unknown（探针间隔内、数值存在）：条降灰 + 仍显示真实百分比
        （区别于 unknownUsage 的「—」路径）；陈旧标注由 staleNote 传入。 */
    stale?: boolean
    /** 陈旧标注文案（observed_at 相对时间），stale 场景下随行内渲染。 */
    staleNote?: string | null
    resetsAt?: string | null
    /** 恢复倒计时前缀文案（如 “限流至”）；缺省不显示前缀，既有消费方不受影响。 */
    resetsAtPrefix?: string
    /** 只显示标签+恢复倒计时，不画进度条与百分比（上游不给剩余百分比但给了重置时间时用）。 */
    resetOnly?: boolean
    color: 'indigo' | 'emerald' | 'purple' | 'amber'
    windowStats?: WindowStats | null
    estimatedTotalCost?: number | null
    showNowWhenIdle?: boolean
    remainingCapacity?: boolean
    /** fixed: 定宽居中徽章（账号页纵向对齐）；auto: 限宽截断左对齐（监控页组合标签） */
    labelWidth?: 'fixed' | 'auto'
  }>(),
  { labelWidth: 'fixed' }
)

const { t } = useI18n()

// Reactive clock for countdown — only runs when a reset time is shown,
// to avoid creating many idle timers across large account lists.
const now = ref(new Date())
const { pause: pauseClock, resume: resumeClock } = useIntervalFn(
  () => {
    now.value = new Date()
  },
  60_000,
  { immediate: false },
)
if (props.resetsAt) resumeClock()
const refreshClockWhenVisible = () => {
  if (!document.hidden && props.resetsAt) now.value = new Date()
}
onMounted(() => document.addEventListener('visibilitychange', refreshClockWhenVisible))
onUnmounted(() => document.removeEventListener('visibilitychange', refreshClockWhenVisible))
watch(
  () => props.resetsAt,
  (val) => {
    if (val) {
      now.value = new Date()
      resumeClock()
    } else {
      pauseClock()
    }
  },
)

// Label background colors
const labelClass = computed(() => {
  const colors = {
    indigo: 'bg-indigo-100 text-indigo-700 dark:bg-indigo-900/40 dark:text-indigo-300',
    emerald: 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/40 dark:text-emerald-300',
    purple: 'bg-purple-100 text-purple-700 dark:bg-purple-900/40 dark:text-purple-300',
    amber: 'bg-amber-100 text-amber-700 dark:bg-amber-900/40 dark:text-amber-300'
  }
  return colors[props.color]
})

// Label badge width mode: fixed 定宽保证账号页纵向对齐；auto 限宽截断适配
// 监控页「Pro/7 天」类组合标签。百分比列在两种模式下保持不变。
const labelSizeClass = computed(() =>
  props.labelWidth === 'auto'
    ? 'max-w-[72px] shrink-0 truncate rounded px-1 text-left text-[10px] font-medium'
    : 'w-[32px] shrink-0 rounded px-1 text-center text-[10px] font-medium'
)

// Progress bar color based on utilization
const barClass = computed(() => {
  // stale（过期/查询失败）时数据不可信：先置灰，与文字状态保持一致。
  if (props.stale) return 'bg-gray-400/70 dark:bg-gray-500/70'
  if (props.exhausted) return 'bg-red-500'
  if (props.unknownUsage) return 'bg-gray-300 dark:bg-gray-600'
  if (props.remainingCapacity) {
    if (props.utilization <= 20) {
      return 'bg-red-500'
    } else if (props.utilization <= 50) {
      return 'bg-amber-500'
    }
    return 'bg-green-500'
  }
  if (props.utilization >= 90) {
    return 'bg-red-500'
  } else if (props.utilization >= 75) {
    return 'bg-amber-500'
  } else {
    return 'bg-green-500'
  }
})

// Text color based on utilization
const textClass = computed(() => {
  if (props.stale) return 'text-gray-500 dark:text-gray-400'
  if (props.exhausted) return 'text-red-600 dark:text-red-400'
  if (props.remainingCapacity) {
    if (props.utilization <= 20) {
      return 'text-red-600 dark:text-red-400'
    } else if (props.utilization <= 50) {
      return 'text-amber-600 dark:text-amber-400'
    }
    return 'text-gray-600 dark:text-gray-400'
  }
  if (props.utilization >= 90) {
    return 'text-red-600 dark:text-red-400'
  } else if (props.utilization >= 75) {
    return 'text-amber-600 dark:text-amber-400'
  } else {
    return 'text-gray-600 dark:text-gray-400'
  }
})

// Bar width (capped at 100%)
const barWidth = computed(() => {
  // 过期/查询失败的数据即使记录过耗尽，也不强制画满 100%（与置灰状态一致）。
  if (props.exhausted && !props.stale) return '100%'
  if (props.unknownUsage) return '0%'
  return `${Math.min(Math.max(props.utilization, 0), 100)}%`
})

// 剩余百分比列：只在数值真实存在时渲染，缺失时由调用方显示「数据未获取」文本行，
// 不在这里补 0 冒充正常额度。
const hasRemainingPercent = computed(
  () => typeof props.remainingPercent === 'number' && Number.isFinite(props.remainingPercent)
)
const displayRemainingPercent = computed(() => {
  const value = props.remainingPercent as number
  const rounded = Math.round(Math.min(Math.max(value, 0), 100))
  if (rounded === 0 && value > 0) return '<1'
  return String(rounded)
})

// Display percentage (cap at 999% for readability)
const displayPercent = computed(() => {
  if (props.exhausted && !props.stale) return '100%'
  if (props.unknownUsage) return '—'
  const percent = Math.round(
    props.remainingCapacity
      ? Math.min(Math.max(props.utilization, 0), 100)
      : props.utilization
  )
  // 取整后为 0 但真实用量 > 0（如 49/50000 = 0.098%）：显示 “<1%” 而非误导性的 “0%”。
  // utilization 真正为 0（未使用/耗尽）时仍如实显示 “0%”。
  if (percent === 0 && props.utilization > 0) return '<1%'
  return percent > 999 ? '>999%' : `${percent}%`
})

const shouldShowResetTime = computed(() => {
  if (props.resetsAt) return true
  return Boolean(props.showNowWhenIdle && props.utilization <= 0)
})

// Format reset time
const formatResetTime = computed(() => {
  if (!props.resetsAt) {
    // Idle rolling window without a known reset time: treat as immediately available.
    return props.showNowWhenIdle && props.utilization <= 0 ? t('usage.resetNow') : '-'
  }

  const date = new Date(props.resetsAt)
  const diffMs = date.getTime() - now.value.getTime()

  // resetsAt 已过期：utilization>0 说明后端窗口数据还没刷新（active poll 没回写），
  // 显示「待刷新」以区别于真正可用的「现在」。
  if (diffMs <= 0) {
    return props.utilization > 0 ? t('usage.resetPending') : t('usage.resetNow')
  }

  const diffHours = Math.floor(diffMs / (1000 * 60 * 60))
  const diffMins = Math.floor((diffMs % (1000 * 60 * 60)) / (1000 * 60))

  if (diffHours >= 24) {
    const days = Math.floor(diffHours / 24)
    return `${days}d ${diffHours % 24}h`
  } else if (diffHours > 0) {
    return `${diffHours}h ${diffMins}m`
  } else {
    return `${diffMins}m`
  }
})

// Window stats formatters
const formatRequests = computed(() => {
  if (!props.windowStats) return ''
  return formatCompactNumber(props.windowStats.requests, { allowBillions: false })
})

const formatTokens = computed(() => {
  if (!props.windowStats) return ''
  return formatCompactNumber(props.windowStats.tokens)
})

const formatAccountCost = computed(() => {
  if (!props.windowStats) return '0.00'
  return props.windowStats.cost.toFixed(2)
})

const formatUserCost = computed(() => {
  if (!props.windowStats || props.windowStats.user_cost == null) return '0.00'
  return props.windowStats.user_cost.toFixed(2)
})

</script>
