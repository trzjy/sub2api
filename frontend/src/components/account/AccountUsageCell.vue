<template>
  <div ref="rootRef" v-if="showUsageWindows">
    <!-- Anthropic OAuth and Setup Token accounts: fetch real usage data -->
    <template
      v-if="
        account.platform === 'anthropic' &&
        (account.type === 'oauth' || account.type === 'setup-token')
      "
    >
      <!-- Loading state -->
      <div v-if="loading" class="space-y-1.5">
        <!-- OAuth: 3 rows, Setup Token: 1 row -->
        <div class="flex items-center gap-1">
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-1.5 w-8 animate-pulse rounded-full bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        </div>
        <template v-if="account.type === 'oauth'">
          <div class="flex items-center gap-1">
            <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
            <div class="h-1.5 w-8 animate-pulse rounded-full bg-gray-200 dark:bg-gray-700"></div>
            <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          </div>
          <div class="flex items-center gap-1">
            <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
            <div class="h-1.5 w-8 animate-pulse rounded-full bg-gray-200 dark:bg-gray-700"></div>
            <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          </div>
        </template>
      </div>

      <!-- Error state -->
      <div v-else-if="error" class="text-xs text-red-500">
        {{ error }}
      </div>

      <!-- Usage data -->
      <div v-else-if="usageInfo" class="space-y-1">
        <!-- API error (degraded response) -->
        <div v-if="usageInfo.error" class="text-xs text-amber-600 dark:text-amber-400 truncate max-w-[200px]" :title="usageInfo.error">
          {{ usageInfo.error }}
        </div>
        <!-- 5h Window -->
        <UsageProgressBar
          v-if="usageInfo.five_hour"
          label="5h"
          :utilization="usageInfo.five_hour.utilization"
          :resets-at="usageInfo.five_hour.resets_at"
          :window-stats="usageInfo.five_hour.window_stats"
          color="indigo"
        />

        <!-- 7d Window (OAuth only) -->
        <UsageProgressBar
          v-if="usageInfo.seven_day"
          label="7d"
          :utilization="usageInfo.seven_day.utilization"
          :resets-at="usageInfo.seven_day.resets_at"
          color="emerald"
        />

        <!-- 7d Sonnet Window (OAuth only) -->
        <UsageProgressBar
          v-if="usageInfo.seven_day_sonnet"
          label="7d S"
          :utilization="usageInfo.seven_day_sonnet.utilization"
          :resets-at="usageInfo.seven_day_sonnet.resets_at"
          color="purple"
        />

        <!-- 7d Fable Window (7d_oi) -->
        <UsageProgressBar
          v-if="usageInfo.seven_day_fable"
          label="7d F"
          :utilization="usageInfo.seven_day_fable.utilization"
          :resets-at="usageInfo.seven_day_fable.resets_at"
          color="amber"
        />

        <!-- Passive sampling label + active query button -->
        <div class="flex items-center gap-1.5 mt-0.5">
          <span
            v-if="usageInfo.source === 'passive'"
            class="text-[9px] text-gray-400 dark:text-gray-500 italic"
          >
            {{ t('admin.accounts.usageWindow.passiveSampled') }}
          </span>
          <button
            type="button"
            class="inline-flex items-center gap-0.5 rounded px-1.5 py-0.5 text-[9px] font-medium text-blue-600 hover:bg-blue-50 dark:text-blue-400 dark:hover:bg-blue-900/30 transition-colors"
            :disabled="activeQueryLoading"
            @click="loadActiveUsage"
          >
            <svg
              class="h-2.5 w-2.5"
              :class="{ 'animate-spin': activeQueryLoading }"
              fill="none"
              stroke="currentColor"
              viewBox="0 0 24 24"
            >
              <path
                stroke-linecap="round"
                stroke-linejoin="round"
                stroke-width="2"
                d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15"
              />
            </svg>
            {{ t('admin.accounts.usageWindow.activeQuery') }}
          </button>
        </div>
      </div>

      <!-- No data yet -->
      <div v-else class="space-y-1">
        <div class="text-xs text-gray-400">-</div>
      </div>
    </template>

    <!-- OpenAI OAuth accounts: single source from /usage API -->
    <template v-else-if="account.platform === 'openai' && account.type === 'oauth'">
      <div v-if="hasOpenAIUsageFallback" class="space-y-1">
        <UsageProgressBar
          v-if="usageInfo?.five_hour"
          label="5h"
          :utilization="usageInfo.five_hour.utilization"
          :resets-at="usageInfo.five_hour.resets_at"
          :window-stats="usageInfo.five_hour.window_stats"
          :show-now-when-idle="true"
          color="indigo"
        />
        <UsageProgressBar
          v-if="usageInfo?.seven_day"
          label="7d"
          :utilization="usageInfo.seven_day.utilization"
          :resets-at="usageInfo.seven_day.resets_at"
          :window-stats="usageInfo.seven_day.window_stats"
          :estimated-total-cost="openAISevenDayEstimatedTotalCost"
          :show-now-when-idle="true"
          color="emerald"
        />
        <!--
          Upstream codex /wham/usage quota query + reset. The local active-sampling
          refresh button is rendered via the pre-actions slot so the user sees a
          single row of related buttons instead of two stacked rows.
        -->
        <OpenAIQuotaResetCell :account="account" @account-updated="handleQuotaResetAccountUpdated">
          <template #pre-actions>
            <button
              type="button"
              class="inline-flex items-center gap-0.5 rounded px-1.5 py-0.5 text-[10px] font-medium text-blue-600 hover:bg-blue-50 dark:text-blue-400 dark:hover:bg-blue-900/30 transition-colors disabled:cursor-not-allowed disabled:opacity-50"
              :disabled="activeQueryLoading"
              @click="loadActiveUsage"
            >
              <svg
                class="h-2.5 w-2.5"
                :class="{ 'animate-spin': activeQueryLoading }"
                fill="none"
                stroke="currentColor"
                viewBox="0 0 24 24"
              >
                <path
                  stroke-linecap="round"
                  stroke-linejoin="round"
                  stroke-width="2"
                  d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15"
                />
              </svg>
              {{ t('admin.accounts.usageWindow.activeQuery') }}
            </button>
          </template>
        </OpenAIQuotaResetCell>
      </div>
      <div v-else-if="loading" class="space-y-1.5">
        <div class="flex items-center gap-1">
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-1.5 w-8 animate-pulse rounded-full bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        </div>
        <div class="flex items-center gap-1">
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-1.5 w-8 animate-pulse rounded-full bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        </div>
      </div>
      <div v-else>
        <div class="text-xs text-gray-400">-</div>
        <!-- Always allow on-demand upstream quota query, even before local data exists. -->
        <OpenAIQuotaResetCell
          :account="account"
          class="mt-1"
          @account-updated="handleQuotaResetAccountUpdated"
        />
      </div>
    </template>

    <!-- Antigravity OAuth accounts: fetch usage from API -->
    <template v-else-if="account.platform === 'antigravity' && account.type === 'oauth'">
      <!-- 账户类型徽章 -->
      <div v-if="antigravityTierLabel" class="mb-1 flex items-center gap-1">
        <span
          :class="[
            'inline-block rounded px-1.5 py-0.5 text-[10px] font-medium',
            antigravityTierClass
          ]"
        >
          {{ antigravityTierLabel }}
        </span>
        <!-- 不合格账户警告图标 -->
        <span
          v-if="hasIneligibleTiers"
          class="group relative cursor-help"
        >
          <svg
            class="h-3.5 w-3.5 text-red-500"
            fill="currentColor"
            viewBox="0 0 20 20"
          >
            <path
              fill-rule="evenodd"
              d="M18 10a8 8 0 11-16 0 8 8 0 0116 0zm-7 4a1 1 0 11-2 0 1 1 0 012 0zm-1-9a1 1 0 00-1 1v4a1 1 0 102 0V6a1 1 0 00-1-1z"
              clip-rule="evenodd"
            />
          </svg>
          <span
            class="pointer-events-none absolute left-0 top-full z-50 mt-1 w-80 whitespace-normal break-words rounded bg-gray-900 px-3 py-2 text-xs leading-relaxed text-white opacity-0 shadow-lg transition-opacity group-hover:opacity-100 dark:bg-gray-700"
          >
            {{ t('admin.accounts.ineligibleWarning') }}
          </span>
        </span>
      </div>

      <!-- Forbidden state (403) -->
      <div v-if="isForbidden" class="space-y-1">
        <span
          :class="[
            'inline-block rounded px-1.5 py-0.5 text-[10px] font-medium',
            forbiddenBadgeClass
          ]"
        >
          {{ forbiddenLabel }}
        </span>
        <div v-if="validationURL" class="flex items-center gap-1">
          <a
            :href="validationURL"
            target="_blank"
            rel="noopener noreferrer"
            class="text-[10px] text-blue-600 hover:text-blue-800 hover:underline dark:text-blue-400 dark:hover:text-blue-300"
            :title="t('admin.accounts.openVerification')"
          >
            {{ t('admin.accounts.openVerification') }}
          </a>
          <button
            type="button"
            class="text-[10px] text-gray-500 hover:text-gray-700 dark:text-gray-400 dark:hover:text-gray-200"
            :title="t('admin.accounts.copyLink')"
            @click="copyValidationURL"
          >
            {{ linkCopied ? t('admin.accounts.linkCopied') : t('admin.accounts.copyLink') }}
          </button>
        </div>
      </div>

      <!-- Needs reauth (401) -->
      <div v-else-if="needsReauth" class="space-y-1">
        <span class="inline-block rounded px-1.5 py-0.5 text-[10px] font-medium bg-orange-100 text-orange-700 dark:bg-orange-900/40 dark:text-orange-300">
          {{ t('admin.accounts.needsReauth') }}
        </span>
      </div>

      <!-- Degraded error (non-403, non-401) -->
      <div v-else-if="usageInfo?.error" class="space-y-1">
        <span class="inline-block rounded px-1.5 py-0.5 text-[10px] font-medium bg-amber-100 text-amber-700 dark:bg-amber-900/40 dark:text-amber-300">
          {{ usageErrorLabel }}
        </span>
      </div>

      <!-- Loading state -->
      <div v-else-if="loading" class="space-y-1.5">
        <div class="flex items-center gap-1">
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-1.5 w-8 animate-pulse rounded-full bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        </div>
      </div>

      <!-- Error state -->
      <div v-else-if="error" class="text-xs text-red-500">
        {{ error }}
      </div>

      <!-- Usage data from API -->
      <div v-else-if="hasAntigravityQuotaFromAPI || hasAntigravityCooling" class="space-y-1">
        <!-- Gemini 4 Argon / Gemini 3 Pro -->
        <UsageProgressBar
          v-if="antigravity4ArgonUsageFromAPI !== null"
          :label="t('admin.accounts.usageWindow.gemini4Argon')"
          :utilization="antigravity4ArgonUsageFromAPI.utilization"
          :resets-at="antigravity4ArgonUsageFromAPI.resetTime"
          color="indigo"
        />
        <UsageProgressBar
          v-else-if="antigravity3ProUsageFromAPI !== null"
          :label="t('admin.accounts.usageWindow.gemini3Pro')"
          :utilization="antigravity3ProUsageFromAPI.utilization"
          :resets-at="antigravity3ProUsageFromAPI.resetTime"
          color="indigo"
        />

        <!-- Gemini 3 Flash -->
        <UsageProgressBar
          v-if="antigravity3FlashUsageFromAPI !== null"
          :label="t('admin.accounts.usageWindow.gemini3Flash')"
          :utilization="antigravity3FlashUsageFromAPI.utilization"
          :resets-at="antigravity3FlashUsageFromAPI.resetTime"
          color="emerald"
        />

        <!-- Gemini 3 Image -->
        <UsageProgressBar
          v-if="antigravity3ImageUsageFromAPI !== null"
          :label="t('admin.accounts.usageWindow.gemini3Image')"
          :utilization="antigravity3ImageUsageFromAPI.utilization"
          :resets-at="antigravity3ImageUsageFromAPI.resetTime"
          color="purple"
        />

        <!-- Claude -->
        <UsageProgressBar
          v-if="antigravityClaudeUsageFromAPI !== null"
          :label="t('admin.accounts.usageWindow.claude')"
          :utilization="antigravityClaudeUsageFromAPI.utilization"
          :resets-at="antigravityClaudeUsageFromAPI.resetTime"
          color="amber"
        />

        <div v-if="aiCreditsDisplay" class="mt-1 text-[10px] text-gray-500 dark:text-gray-400">
          💳 {{ t('admin.accounts.aiCreditsBalance') }}: {{ aiCreditsDisplay }}
        </div>
      </div>
      <div v-else-if="aiCreditsDisplay" class="text-[10px] text-gray-500 dark:text-gray-400">
        💳 {{ t('admin.accounts.aiCreditsBalance') }}: {{ aiCreditsDisplay }}
      </div>
      <div v-else class="text-xs text-gray-400">-</div>
    </template>

    <!-- CodeBuddy OAuth accounts: 积分额度（后端写入 account.Extra） -->
    <!-- 仅母账号（platform=codebuddy 的真实账号）展示，影子账号 platform 已改为目标平台
         且无独立配额快照，因此不会走进本分支（方案 N6：不造「影子余额」概念）。 -->
    <template v-else-if="account.platform === 'codebuddy' && account.type === 'oauth'">
      <div class="space-y-1">
        <!-- 额度数据：探测失败时保留上次成功快照（错误行另行追加），与 CNProviderBalanceCell 一致 -->
        <template v-if="codebuddyCredit !== null">
          <UsageProgressBar
            :label="t('admin.accounts.usageWindow.codebuddyCredit')"
            :utilization="codebuddyCredit.usedPercent"
            :resets-at="codebuddyCredit.resetAt"
            color="indigo"
          />
          <!-- 合计=Σ派生（异单位/非在用包不计入，仅在合计行标注） -->
          <div class="space-y-0.5">
            <!-- 合计行（剩余 / 总量，异单位不计入并标注） -->
            <div class="flex flex-wrap items-center gap-x-1.5 text-[10px] text-gray-500 dark:text-gray-400">
              <span class="font-medium">
                {{ t('admin.accounts.usageWindow.codebuddyPackageTotalRow', { remaining: codebuddyCredit.remainingDisplay, total: codebuddyCredit.totalDisplay }) }}
              </span>
              <span v-if="codebuddyCredit.hasExcluded" class="text-amber-600 dark:text-amber-400">
                {{ t('admin.accounts.usageWindow.codebuddyPackageExcludedNote') }}
              </span>
              <span v-if="codebuddyCredit.updatedAt" class="text-gray-400 dark:text-gray-500">
                {{ t('admin.accounts.usageWindow.codebuddyPackageUpdated', { date: formatDateOnly(codebuddyCredit.updatedAt) }) }}
              </span>
            </div>
          </div>
        </template>
        <!-- 探测错误状态 -->
        <span
          v-if="codebuddyCreditError"
          class="inline-block max-w-full truncate rounded bg-amber-100 px-1.5 py-0.5 text-[10px] font-medium text-amber-700 dark:bg-amber-900/40 dark:text-amber-300"
          :title="codebuddyCreditError"
        >
          {{ codebuddyCreditError }}
        </span>
        <!-- 无快照空态：不显示 0% -->
        <div v-else-if="codebuddyCredit === null" class="text-xs text-gray-400">
          {{ t('admin.accounts.usageWindow.codebuddyCreditNotProbed') }}
        </div>
      </div>
    </template>

    <!-- Grok OAuth accounts: passive xAI quota headers + local Sub2API usage -->
    <template v-else-if="account.platform === 'grok' && account.type === 'oauth'">
      <div v-if="loading" class="space-y-1.5">
        <div class="flex items-center gap-1">
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-1.5 w-8 animate-pulse rounded-full bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        </div>
      </div>
      <div v-else-if="error" class="text-xs text-red-500">
        {{ error }}
      </div>
      <div v-else-if="needsReauth" class="space-y-1">
        <span class="inline-block rounded px-1.5 py-0.5 text-[10px] font-medium bg-orange-100 text-orange-700 dark:bg-orange-900/40 dark:text-orange-300">
          {{ t('admin.accounts.needsReauth') }}
        </span>
      </div>
      <div v-else-if="isForbidden" class="space-y-1">
        <span class="inline-block rounded px-1.5 py-0.5 text-[10px] font-medium bg-red-100 text-red-700 dark:bg-red-900/40 dark:text-red-300">
          {{ usageInfo?.grok_entitlement_status || t('admin.accounts.forbidden') }}
        </span>
      </div>
      <div v-else-if="usageInfo" class="space-y-1">
        <!-- Free: only rolling 24h soft-gate bar. Paid: 7d + 30d + prepaid money. -->
        <template v-if="grokIsFree">
          <UsageProgressBar
            v-if="grokFreeTokenBar"
            label="24h"
            :title="t('admin.accounts.usageWindow.grokFreeQuota24hHint', { limit: formatCompactNumber(grokFreeTokenBar.limit) })"
            :utilization="grokFreeTokenBar.utilization"
            :window-stats="grokFreeQuotaUsage"
            :show-now-when-idle="true"
            color="emerald"
          />
          <div v-else-if="grokQuotaUnknown" class="text-[10px] text-gray-500 dark:text-gray-400">
            {{ grokQuotaUnknownLabel }}
          </div>
        </template>
        <template v-else>
          <UsageProgressBar
            v-if="grokWeeklyBillingBar"
            label="7d"
            :utilization="grokWeeklyBillingBar.utilization"
            :resets-at="grokWeeklyBillingBar.resetsAt"
            :window-stats="grokWeeklyBillingBar.windowStats"
            :show-now-when-idle="true"
            color="indigo"
          />
          <UsageProgressBar
            v-if="grokMonthlyBillingBar"
            label="30d"
            :utilization="grokMonthlyBillingBar.utilization"
            :resets-at="grokMonthlyBillingBar.resetsAt"
            :window-stats="grokMonthlyBillingBar.windowStats"
            :show-now-when-idle="true"
            color="indigo"
          />
          <div
            v-if="grokPrepaidMoneyLine"
            class="flex flex-wrap items-center gap-1 text-[10px] text-gray-500 dark:text-gray-400"
          >
            <span
              v-if="grokPrepaidMoneyLine.showPrepaid"
              class="rounded bg-emerald-50 px-1 py-0.5 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300"
              :title="t('admin.accounts.usageWindow.grokPrepaid')"
            >
              {{ t('admin.accounts.usageWindow.grokPrepaid') }} ${{ grokPrepaidMoneyLine.prepaid }}
            </span>
            <span
              v-if="grokPrepaidMoneyLine.showUsedLimit"
              :title="t('admin.accounts.usageWindow.grokMonthlyLimit')"
            >
              {{ t('admin.accounts.usageWindow.grokUsed') }}
              {{ grokPrepaidMoneyLine.used }}/{{ grokPrepaidMoneyLine.limit }}
            </span>
          </div>
          <div v-if="grokQuotaUnknown" class="text-[10px] text-gray-500 dark:text-gray-400">
            {{ grokQuotaUnknownLabel }}
          </div>
        </template>
        <div v-if="usageInfo.error" class="truncate text-xs text-amber-600 dark:text-amber-400 max-w-[200px]" :title="usageInfo.error">
          {{ usageErrorLabel }}
        </div>
        <div v-if="grokRetryAfterLabel" class="text-[10px] text-amber-600 dark:text-amber-400">
          {{ t('admin.accounts.usageWindow.grokRetryAfter', { time: grokRetryAfterLabel }) }}
        </div>
        <GrokQuotaProbeCell :account="account" compact @probed="handleGrokProbed" />
      </div>
      <div v-else class="space-y-1">
        <div class="text-xs text-gray-400">-</div>
        <GrokQuotaProbeCell :account="account" compact @probed="handleGrokProbed" />
      </div>
    </template>

    <!-- Devin：复用订阅用量展示结构（与 Anthropic/OpenAI 同一套骨架）：
         skeleton → 错误行 → UsageProgressBar 双窗口 → 查询入口。窗口标签只翻译展示。 -->
    <template v-else-if="account.platform === 'devin'">
      <div v-if="loading" class="space-y-1.5">
        <div class="flex items-center gap-1">
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-1.5 w-8 animate-pulse rounded-full bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        </div>
        <div class="flex items-center gap-1">
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-1.5 w-8 animate-pulse rounded-full bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        </div>
      </div>

      <div v-else class="space-y-1">
        <div
          v-if="devinQueryError"
          data-test="devin-query-error"
          class="truncate text-xs text-amber-600 dark:text-amber-400"
          :title="devinQueryError"
        >
          {{ t('admin.accounts.usageWindow.queryFailed', { reason: devinQueryError }) }}
        </div>

        <template v-if="devinUsage">
          <div class="flex flex-wrap items-center gap-1">
            <span
              v-if="devinPlan"
              class="inline-block rounded px-1.5 py-0.5 text-[10px] font-medium bg-indigo-100 text-indigo-700 dark:bg-indigo-900/40 dark:text-indigo-300"
            >
              {{ devinPlan }}
            </span>
            <span class="text-[10px] text-gray-500 dark:text-gray-400">{{ devinBalance }}</span>
          </div>

          <UsageProgressBar
            v-if="devinDailyBar"
            :label="t('admin.accounts.usageWindow.windows.daily')"
            :title="t('admin.accounts.usageWindow.windows.daily')"
            :utilization="devinDailyBar.utilization"
            :remaining-percent="devinDailyBar.remainingPercent"
            :exhausted="devinDailyExhausted"
            :stale="devinDataStale || Boolean(devinQueryError)"
            :resets-at="devinDailyBar.resetsAt"
            :window-stats="todayStats ?? null"
            color="indigo"
          />
          <div v-else data-test="devin-daily-unavailable" class="text-[10px] text-gray-400">
            {{ t('admin.accounts.usageWindow.windowDataUnavailable') }} · {{ t('admin.accounts.usageWindow.windows.daily') }}
          </div>
          <UsageProgressBar
            v-if="devinWeeklyBar"
            :label="t('admin.accounts.usageWindow.windows.weekly')"
            :title="t('admin.accounts.usageWindow.windows.weekly')"
            :utilization="devinWeeklyBar.utilization"
            :remaining-percent="devinWeeklyBar.remainingPercent"
            :exhausted="devinWeeklyExhausted"
            :stale="devinDataStale || Boolean(devinQueryError)"
            :resets-at="devinWeeklyBar.resetsAt"
            color="emerald"
          />
          <UsageProgressBar
            v-else-if="devinWeeklyResetOnly"
            :label="t('admin.accounts.usageWindow.windows.weekly')"
            :title="t('admin.accounts.usageWindow.windows.weekly')"
            :utilization="0"
            :resets-at="devinWeeklyResetOnly.resetsAt"
            :stale="devinDataStale || Boolean(devinQueryError)"
            color="emerald"
            :reset-only="true"
          />
          <div v-else data-test="devin-weekly-unavailable" class="text-[10px] text-gray-400">
            {{ t('admin.accounts.usageWindow.windowDataUnavailable') }} · {{ t('admin.accounts.usageWindow.windows.weekly') }}
          </div>
          <div
            v-if="devinFetchedAtLabel"
            data-test="devin-freshness"
            class="text-[10px] text-gray-400"
            :title="devinFetchedAtLabel"
          >
            {{ t('admin.accounts.usageWindow.fetchedAt', { time: devinFetchedAtLabel }) }}
            <span v-if="devinDataStale" class="text-amber-600 dark:text-amber-400">
              · {{ t('admin.accounts.usageWindow.stale') }}
            </span>
          </div>

          <!-- 全部模型用量都在明细里；只有官方显示 0 的免费模型带本站折算金额 -->
          <button
            v-if="devinHasModelDetail"
            type="button"
            data-test="devin-usage-detail-btn"
            class="mt-0.5 inline-flex items-center gap-0.5 rounded px-1.5 py-0.5 text-[9px] font-medium text-blue-600 hover:bg-blue-50 dark:text-blue-400 dark:hover:bg-blue-900/30 transition-colors"
            @click="showDevinDetail = true"
          >
            用量详情
          </button>

        <BaseDialog
          :show="showDevinDetail"
          title="用量详情 · 按模型分流"
          width="wide"
          @close="showDevinDetail = false"
        >
          <div class="space-y-5">
            <p class="text-xs text-gray-500 dark:text-gray-400">
              表格列出全部模型的用量和金额。金额是按官方公开价 × 网关 token 估算的参考值，不是官方账单；官方只给日/周百分比，额度以进度条为准。
            </p>
            <section v-for="w in devinDetailWindows" :key="w.label">
              <h4 class="mb-2 text-sm font-semibold text-gray-800 dark:text-gray-100">
                {{ w.label }} · {{ w.text }}
              </h4>
              <div class="overflow-x-auto rounded-lg border border-gray-200 dark:border-dark-600">
                <table class="w-full min-w-[520px] text-left text-xs">
                  <thead class="bg-gray-50 text-gray-500 dark:bg-dark-700/50 dark:text-gray-400">
                    <tr>
                      <th class="px-3 py-2 font-medium">模型</th>
                      <th class="px-3 py-2 font-medium">Token</th>
                      <th class="px-3 py-2 font-medium">请求次数</th>
                      <th class="px-3 py-2 font-medium">折算费用</th>
                    </tr>
                  </thead>
                  <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
                    <tr
                      v-for="m in w.models"
                      :key="m.model"
                      class="text-gray-700 dark:text-gray-200"
                    >
                      <td class="px-3 py-2 font-mono text-[11px]">{{ m.model }}</td>
                      <td class="px-3 py-2" :title="`${(m.tokens ?? 0).toLocaleString()} token`">
                        {{ formatTokenCompact(m.tokens ?? 0) }}
                      </td>
                      <td class="px-3 py-2">{{ (m.requests ?? 0).toLocaleString() }}</td>
                      <td class="px-3 py-2">
                        <template v-if="m.localCostApplicable">
                          ${{ (m.usd ?? 0).toFixed(4) }}
                          <span
                            v-if="!m.quotaExempt"
                            class="ml-0.5 text-[10px] text-gray-400"
                            title="按公开价估算，官方额度已计入进度条"
                          >估</span>
                        </template>
                        <span v-else>—</span>
                      </td>
                    </tr>
                  </tbody>
                </table>
              </div>
            </section>
          </div>
        </BaseDialog>

        </template>
        <div v-else class="text-xs text-gray-400">-</div>

        <!-- 查询入口：与订阅用量同一按钮 -->
        <button
          type="button"
          class="inline-flex items-center gap-0.5 rounded px-1.5 py-0.5 text-[9px] font-medium text-blue-600 hover:bg-blue-50 dark:text-blue-400 dark:hover:bg-blue-900/30 transition-colors disabled:cursor-not-allowed disabled:opacity-50"
          :disabled="activeQueryLoading"
          @click="loadActiveUsage"
        >
          <svg
            class="h-2.5 w-2.5"
            :class="{ 'animate-spin': activeQueryLoading }"
            fill="none"
            stroke="currentColor"
            viewBox="0 0 24 24"
          >
            <path
              stroke-linecap="round"
              stroke-linejoin="round"
              stroke-width="2"
              d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15"
            />
          </svg>
          {{ t('admin.accounts.usageWindow.activeQuery') }}
        </button>
      </div>
    </template>

    <!-- CN providers (Kimi / Zhipu / DeepSeek / MiniMax / 火山方舟订阅号 base_url 命中 volces): coding-plan quota or payg balance -->
    <!--
      F01（BAL-GATE-D4）：父门（showUsageWindows）已按能力放行 probe 账号，此处
      v-else-if 同步追加能力项，使"叶子组件可显示、列表入口不可达"的平行闸贯通：
      ① 能力账号（balance_probe enabled）从父门贯通到 CN 子单元格；
      ② 排除 gemini——其专有分支（:531）在 CN 分支之后，若被 CN 分支捕获会失去
         gemini 用量展示；
      ③ openai-oauth 等专有分支在 CN 分支之前，v-else-if 优先级天然不受影响；
         openai apikey 等无专有分支的账号原先落兜底占位，进入 CN 块后 quota 单元格
         自门控（CNProviderQuotaCell 的 cnQuotaCellVisible 对非 CN 平台为 false，
         不渲染），余额单元格按能力显示——无既有展示损失。
    -->
    <!-- Web 控制台额度上游（compshare / sensenova / longcat）：
         后端 ResolveWebConsoleQuotaProvider 唯一投影字段驱动，优先于 CN 子单元格，
         避免其被误渲染为通用 CN 余额/额度单元格。 -->
    <template v-else-if="account.web_console_quota_provider">
      <WebConsoleQuotaCell
        :account="account"
        @updated="emit('account-updated', account)"
        @relogin="emit('relogin', account)"
      />
    </template>

    <template v-else-if="account.platform === 'kimi' || account.platform === 'zhipu' || account.platform === 'deepseek' || account.platform === 'minimax' || isVolcanoAccount || (cnBalanceCellVisible && account.platform !== 'gemini')">
      <!-- 挂在 CN 平台下的 Ollama Cloud 账号（资格由后端下发 eligible）：用量由
           Ollama 用量窗口负责。这类账号不是国产厂商订阅，CN 的额度/余额探测端点由
           base_url 衍生，对 ollama.com 会被后端出站 URL 白名单拒绝，渲染出来只会
           给用户一行探测报错，因此不再渲染 CN 子单元格与占位符。 -->
      <OllamaCloudUsageCell
        v-if="account.ollama_cloud_usage?.eligible"
        :account="account"
        @updated="handleOllamaCloudUsageUpdated"
      />
      <div v-else class="space-y-1">
        <!-- TH / Kira 账号（base_url 是唯一事实源）：用量显示走 L5 互斥组件——
             TH 有 Pass 快照只渲染订阅用量窗口（Pass 档位/到期倒计时/today·7d·30d
             切换/状态），TH 无 Pass 只渲染 7 天滚动已用计数，Kira 只渲染当日免费
             进度条 + reset_at 倒计时 + VND 余额。三条路径在组件内 v-if/v-else
             互斥，不混算（方案 §4.3 / D-QL-005）。 -->
        <template v-if="isTokenHarbor || isKiraAccount">
          <CNQuotaUsageCell :account="account" />
        </template>
        <!-- 子单元格各自按 模式×平台 判定可见；两者都不可见时（智谱 payg 无公开
             余额端点、coding 探测也不适用）才回落到占位符。 -->
        <template v-else>
          <div
            v-if="!cnQuotaCellVisible && !cnBalanceCellVisible"
            class="text-xs text-gray-400"
            :title="t('admin.accounts.cnProviders.noBalanceEndpoint')"
          >-</div>
          <CNProviderQuotaCell :account="account" />
          <CNProviderBalanceCell :account="account" />
        </template>
      </div>
    </template>

    <!-- Gemini platform: show quota + local usage window -->
    <template v-else-if="account.platform === 'gemini'">
      <!-- Auth Type + Tier Badge (first line) -->
      <div v-if="geminiAuthTypeLabel" class="mb-1 flex items-center gap-1">
        <span
          :class="[
            'inline-block rounded px-1.5 py-0.5 text-[10px] font-medium',
            geminiTierClass
          ]"
        >
          {{ geminiAuthTypeLabel }}
        </span>
        <!-- Help icon -->
        <span
          v-if="showGeminiQuotaPolicy"
          class="group relative cursor-help"
        >
          <svg
            class="h-3.5 w-3.5 text-gray-400 hover:text-gray-600 dark:text-gray-500 dark:hover:text-gray-300"
            fill="currentColor"
            viewBox="0 0 20 20"
          >
            <path
              fill-rule="evenodd"
              d="M18 10a8 8 0 11-16 0 8 8 0 0116 0zm-8-3a1 1 0 00-.867.5 1 1 0 11-1.731-1A3 3 0 0113 8a3.001 3.001 0 01-2 2.83V11a1 1 0 11-2 0v-1a1 1 0 011-1 1 1 0 100-2zm0 8a1 1 0 100-2 1 1 0 000 2z"
              clip-rule="evenodd"
            />
          </svg>
          <span
            class="pointer-events-none absolute left-0 top-full z-50 mt-1 w-80 whitespace-normal break-words rounded bg-gray-900 px-3 py-2 text-xs leading-relaxed text-white opacity-0 shadow-lg transition-opacity group-hover:opacity-100 dark:bg-gray-700"
          >
            <div class="font-semibold mb-1">{{ t('admin.accounts.gemini.quotaPolicy.title') }}</div>
            <div class="mb-2 text-gray-300">{{ t('admin.accounts.gemini.quotaPolicy.note') }}</div>
            <div class="space-y-1">
              <div><strong>{{ geminiQuotaPolicyChannel }}:</strong></div>
              <div class="pl-2">• {{ geminiQuotaPolicyLimits }}</div>
              <div class="mt-2">
                <a :href="geminiQuotaPolicyDocsUrl" target="_blank" rel="noopener noreferrer" class="text-blue-400 hover:text-blue-300 underline">
                  {{ t('admin.accounts.gemini.quotaPolicy.columns.docs') }} →
                </a>
              </div>
            </div>
          </span>
        </span>
      </div>

      <!-- Usage data or unlimited flow -->
      <div class="space-y-1">
        <div
          v-if="showGeminiTodayStats && todayStats"
          class="mb-0.5 flex items-center"
        >
          <div class="flex items-center gap-1.5 text-[9px] text-gray-500 dark:text-gray-400">
            <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
              {{ formatKeyRequests }} req
            </span>
            <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
              {{ formatKeyTokens }}
            </span>
            <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800" :title="t('usage.accountBilled')">
              A ${{ formatKeyCost }}
            </span>
            <span
              v-if="todayStats.user_cost != null"
              class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800"
              :title="t('usage.userBilled')"
            >
              U ${{ formatKeyUserCost }}
            </span>
          </div>
        </div>
        <div
          v-else-if="showGeminiTodayStats && todayStatsLoading"
          class="mb-0.5 flex items-center gap-1"
        >
          <div class="h-3 w-10 animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-8 animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-12 animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        </div>
        <!-- Vertex 设置了配额上限：显示配额进度条 -->
        <template v-if="isGeminiVertex">
          <UsageProgressBar
            v-if="quotaDailyBar"
            label="1d"
            :utilization="quotaDailyBar.utilization"
            :resets-at="quotaDailyBar.resetsAt"
            color="indigo"
          />
          <UsageProgressBar
            v-if="quotaWeeklyBar"
            label="7d"
            :utilization="quotaWeeklyBar.utilization"
            :resets-at="quotaWeeklyBar.resetsAt"
            color="emerald"
          />
          <UsageProgressBar
            v-if="quotaTotalBar"
            label="total"
            :utilization="quotaTotalBar.utilization"
            color="purple"
          />
        </template>
        <div v-if="loading" class="space-y-1">
          <div class="flex items-center gap-1">
            <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
            <div class="h-1.5 w-8 animate-pulse rounded-full bg-gray-200 dark:bg-gray-700"></div>
            <div class="h-3 w-[32px] animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          </div>
        </div>
        <div v-else-if="error" class="text-xs text-red-500">
          {{ error }}
        </div>
        <!-- Gemini: show daily usage bars when available -->
        <div v-else-if="geminiUsageAvailable" class="space-y-1">
          <UsageProgressBar
            v-for="bar in geminiUsageBars"
            :key="bar.key"
            :label="bar.label"
            :utilization="bar.utilization"
            :resets-at="bar.resetsAt"
            :window-stats="bar.windowStats"
            :color="bar.color"
          />
          <p class="mt-1 text-[9px] leading-tight text-gray-400 dark:text-gray-500 italic">
            * {{ t('admin.accounts.gemini.quotaPolicy.simulatedNote') || 'Simulated quota' }}
          </p>
        </div>
        <!-- AI Studio Client OAuth: show unlimited flow (no usage tracking) -->
        <div v-else-if="!showGeminiTodayStats" class="text-xs text-gray-400">
          {{ t('admin.accounts.gemini.rateLimit.unlimited') }}
        </div>
      </div>
    </template>

    <!-- Other accounts: no usage window -->
    <template v-else>
      <div class="text-xs text-gray-400">-</div>
    </template>
  </div>

    <!-- Non-OAuth/Setup-Token accounts -->
    <div ref="rootRef" v-else>
      <!-- Muse and OpenCode Go opt-in accounts share the upstream three-window usage. -->
      <template v-if="account.platform === 'muse' || hasOpenCodeGoUsageProbe">
        <div v-if="museUsage" class="space-y-1">
          <UsageProgressBar
            v-if="museUsage.rolling"
            label="R"
            :utilization="museUsage.rolling.percent"
            :resets-at="museUsage.rolling.resets_at ?? null"
            color="indigo"
          />
          <UsageProgressBar
            v-if="museUsage.weekly"
            label="7d"
            :utilization="museUsage.weekly.percent"
            :resets-at="museUsage.weekly.resets_at ?? null"
            color="emerald"
          />
          <UsageProgressBar
            v-if="museUsage.monthly"
            label="30d"
            :utilization="museUsage.monthly.percent"
            :resets-at="museUsage.monthly.resets_at ?? null"
            color="purple"
          />
          <!-- 暂停态：任一窗口打满且未到期（unschedulable_until 有值）→ 展示暂停徽章与恢复时间 -->
          <div v-if="museUsage.unschedulable_until" class="mt-0.5 flex flex-wrap items-center gap-1 text-[10px]">
            <span class="inline-block rounded px-1.5 py-0.5 font-medium bg-red-100 text-red-700 dark:bg-red-900/40 dark:text-red-300">
              {{ t('admin.accounts.usageWindow.musePaused') }}
            </span>
            <span class="text-gray-500 dark:text-gray-400">
              {{ t('admin.accounts.usageWindow.museResumeAt', { time: formatDateOnly(museUsage.unschedulable_until) }) }}
            </span>
          </div>
        </div>
        <div v-else class="text-xs text-gray-400">-</div>
      </template>
      <!-- Gemini API Key accounts: show quota info（第三方上游 API Key 无模拟配额，走下方面板） -->
      <AccountQuotaInfo v-else-if="account.platform === 'gemini' && !isGeminiThirdPartyApiKey" :account="account" />
    <!-- Key/Bedrock accounts: show today stats + optional quota bars -->
    <div v-else class="space-y-1">
      <OllamaCloudUsageCell
        v-if="account.ollama_cloud_usage?.eligible"
        :account="account"
        @updated="handleOllamaCloudUsageUpdated"
      />
      <!-- 网页逆向平台（W6）：免费额度无标准查询接口，展示本地今日用量统计；
           失败/冷却状态由账号状态徽标承载，不在此重复。 -->
      <template v-if="isWebProviderAccount">
        <div
          v-if="todayStats"
          class="mb-0.5 flex items-center"
        >
          <div class="flex items-center gap-1.5 text-[9px] text-gray-500 dark:text-gray-400">
            <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
              {{ formatKeyRequests }} req
            </span>
            <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
              {{ formatKeyTokens }}
            </span>
            <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800" :title="t('usage.accountBilled')">
              A ${{ formatKeyCost }}
            </span>
          </div>
        </div>
        <div
          v-else-if="todayStatsLoading"
          class="mb-0.5 flex items-center gap-1"
        >
          <div class="h-3 w-10 animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-8 animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
          <div class="h-3 w-12 animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        </div>
        <div v-else class="text-xs text-gray-400">-</div>
      </template>

      <!-- Today stats row (requests, tokens, cost, user_cost) -->
      <div
        v-if="!isWebProviderAccount && todayStats"
        class="mb-0.5 flex items-center"
      >
        <div class="flex items-center gap-1.5 text-[9px] text-gray-500 dark:text-gray-400">
          <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
            {{ formatKeyRequests }} req
          </span>
          <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
            {{ formatKeyTokens }}
          </span>
          <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800" :title="t('usage.accountBilled')">
            A ${{ formatKeyCost }}
          </span>
          <span
            v-if="todayStats.user_cost != null"
            class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800"
            :title="t('usage.userBilled')"
          >
            U ${{ formatKeyUserCost }}
          </span>
        </div>
      </div>
      <!-- Loading skeleton for today stats -->
      <div
        v-else-if="!isWebProviderAccount && todayStatsLoading"
        class="mb-0.5 flex items-center gap-1"
      >
        <div class="h-3 w-10 animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        <div class="h-3 w-8 animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
        <div class="h-3 w-12 animate-pulse rounded bg-gray-200 dark:bg-gray-700"></div>
      </div>

      <!-- API Key accounts with quota limits: show progress bars -->
      <UsageProgressBar
        v-if="!isWebProviderAccount && quotaDailyBar"
        label="1d"
        :utilization="quotaDailyBar.utilization"
        :resets-at="quotaDailyBar.resetsAt"
        color="indigo"
      />
      <UsageProgressBar
        v-if="!isWebProviderAccount && quotaWeeklyBar"
        label="7d"
        :utilization="quotaWeeklyBar.utilization"
        :resets-at="quotaWeeklyBar.resetsAt"
        color="emerald"
      />
      <UsageProgressBar
        v-if="!isWebProviderAccount && quotaTotalBar"
        label="total"
        :utilization="quotaTotalBar.utilization"
        color="purple"
      />

      <!-- Optional controlled balance probe for custom API-key upstreams -->
      <div
        v-if="!isWebProviderAccount && account.balance_probe?.enabled"
        class="flex flex-wrap items-center gap-1.5"
      >
        <span
          class="text-[10px] font-medium leading-4 text-emerald-600 dark:text-emerald-300"
          :title="balanceProbe?.error || t('admin.accounts.balanceProbe.title')"
        >
          {{ balanceProbeLabel }}
        </span>
        <button
          type="button"
          class="inline-flex items-center gap-0.5 whitespace-nowrap rounded px-1.5 py-0.5 text-[10px] font-medium leading-4 text-blue-600 transition-colors hover:bg-blue-50 disabled:cursor-not-allowed disabled:opacity-50 dark:text-blue-400 dark:hover:bg-blue-900/30"
          :disabled="balanceProbeLoading"
          @click="loadBalanceProbe"
        >
          <svg
            class="h-2.5 w-2.5"
            :class="{ 'animate-spin': balanceProbeLoading }"
            fill="none"
            stroke="currentColor"
            viewBox="0 0 24 24"
          >
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15" />
          </svg>
          {{ t('admin.accounts.cnProviders.probe') }}
        </button>
      </div>

      <!-- No data at all -->
      <div
        v-if="!isWebProviderAccount && !todayStats && !todayStatsLoading && !hasApiKeyQuota && !account.ollama_cloud_usage?.eligible"
        class="text-xs text-gray-400"
      >-</div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onBeforeUnmount, onUnmounted, watch } from 'vue'
import { useIntervalFn } from '@vueuse/core'
import { useI18n } from 'vue-i18n'
import { adminAPI } from '@/api/admin'
import type { Account, AccountUsageInfo, GeminiCredentials, WindowStats } from '@/types'
import { buildOpenAIUsageRefreshKey } from '@/utils/accountUsageRefresh'
import { enqueueUsageRequest } from '@/utils/usageLoadQueue'
import { formatCompactNumber, formatDateOnly } from '@/utils/format'
import { parseCodeBuddyCredit, parseCodeBuddyCreditError } from '@/utils/codebuddyCredit'
import { isOfficialGeminiBaseUrl } from '@/utils/geminiExplicitCache'
import { supportsAccountQuota } from '@/utils/accountQuota'
import BaseDialog from '@/components/common/BaseDialog.vue'
import UsageProgressBar from './UsageProgressBar.vue'
import AccountQuotaInfo from './AccountQuotaInfo.vue'
import OpenAIQuotaResetCell from './OpenAIQuotaResetCell.vue'
import GrokQuotaProbeCell from './GrokQuotaProbeCell.vue'
import CNProviderQuotaCell from './CNProviderQuotaCell.vue'
import CNProviderBalanceCell from './CNProviderBalanceCell.vue'
import CNQuotaUsageCell from './CNQuotaUsageCell.vue'
import OllamaCloudUsageCell from './OllamaCloudUsageCell.vue'
import WebConsoleQuotaCell from './WebConsoleQuotaCell.vue'
import {
  cnQuotaCellVisible as cnQuotaCellVisibleFn,
  cnBalanceCellVisible as cnBalanceCellVisibleFn,
  resolveAccountBaseURL,
  isVolcanoBaseURL,
  isTokenHarborAccount,
  isMultiProtocolApiKeyPlatform
} from './credentialsBuilder'
// w37 conflict-resolution fusion (second wave, B10 — funds_or_state / semantic_conflict)
// 冲突注记：[COMPILE] 我方可见性函数改三参，上游改单参 account，同一 computed 互斥（见 U8）。
//
// 开工判别：本文件工作树 = b0-ours 的代码状态（三参可见性、四平台+isVolcanoAccount 分支、W6 web
//   分支等一律在位），仅在 base/ours 之上追加了本 w37 notes 注释块（故工作树 blob 非 b0-ours 字节
//   相同，而代码层与 b0-ours 一致）；上游相对 base 的 11 个 hunk 一个都没灌进代码层 —— 属"零灌入"
//   形态，所以下面每条 keep OURS 都是**预防性
//   现状锁**（防 B11 原样灌回），不是"回退已被机械合并带入的改动"。
// 三方取证：git merge-file -p --diff3（ours/base/upstream）得 6 个冲突块，依次落在 CN 分支入口、
//   非 CN 分支的 OpenCode/web 同位、兜底短横线 v-if、import 段、showUsageWindows、可见性 computed。
//   上游另有 4 处改动位于非冲突区（U1 主体、U3、U6 的 Claude import 行、U9），机械合并会把它们
//   直接带进来 —— 本树未发生（零灌入），但 B11 跑真 merge 时会，故逐条判"吸收/回退"如下。
// 缺席取证（本树 grep 命中数，六项全 0）：isMultiProtocolApiKeyPlatform / getProviderProfile /
//   getProviderMode / cnUsageCellAccountMode / OFFICIAL_ACCOUNT_API_PLATFORMS /
//   officialAccountAPISupported；缺席字段 Account.opencode_go_usage（types 目录 0 命中）；
//   缺席文件 ClaudeResetCreditsCell.vue 与 OpenCodeGoUsageCell.vue（b0-base、b0-ours 皆无该路径，
//   工作树亦无）。CNUsageCellAccount 在本树的 3 处命中全是我方注释与断言文本（w38 的 notes 块
//   与其 spec 的缺席哨兵），不是类型定义。
// 整组暂缓的依据（变体 A 实测，非推测）：ours + 上游全量（git merge-file -p --theirs，零残留
//   冲突标记）在 vitest collect 阶段即断 —— Failed to resolve import "./ClaudeResetCreditsCell.vue"
//   （该形态的 import 段第 830 行）。整文件报废会把我方现有 62 例一并拖死（AccountUsageCell.spec.ts
//   47 + AccountUsageCell.muse.spec.ts 9 + AccountUsageCell.codebuddy.spec.ts 6），故按前端批规则
//   整组暂缓，不允许只挑能跑的部分落地。
// 后果分层（变体 B 实测）：只落 U2/U5/U7/U8 而不引上游新文件时，模块 import 照样成功
//   （vite 不因"缺失具名导出"而断），失败发生在**运行期** render —— isMultiProtocolApiKeyPlatform
//   为 undefined → TypeError；U8 的单参调用打到三参实现上，baseURL 落默认值 '' → 火山订阅号
//   配额单元格静默消失（错渲染，不报错）；U5 只挂 vue-tsc 的类型层。三种失败层次不同，
//   不能一概写成"会让整文件解析失败"。
//
// 逐组裁决（U1-U11 编号对应上游相对 base 的 11 个 hunk）：
// U1) TAKE UPSTREAM（暂缓，跨卡依赖）— Anthropic OAuth 段把「passive 采样标签 + 主动查询按钮」
//     收进常驻的 ClaudeResetCreditsCell 的 pre-actions 具名槽（顺带把按钮 text-[9px] 提到
//     text-[10px] 并加 disabled 光标/透明度类），意图是"用量仍在加载时发起的重置信用查询
//     不因 DOM 重建而丢"。依赖缺席文件 ClaudeResetCreditsCell.vue 及其 redeemed 事件 /
//     pre-actions 槽契约。我方该区未改（该 hunk 在非冲突区）→ 收敛时由 B11 原样取上游形态。
// U2) KEEP OURS — CN 分支入口条件保持我方的"四平台或式 + isVolcanoAccount"；上游换成
//     isMultiProtocolApiKeyPlatform(account.platform)（依赖缺席符号）。我方多出的 isVolcanoAccount
//     按 base_url 识别火山方舟订阅号（与 platform 解耦，账号仍存为 deepseek），上游的纯平台
//     函数式判定拿不到这个维度。
// U3) TAKE UPSTREAM（暂缓）— CN 分支内 OllamaCloudUsageCell 之后插入 OpenCodeGoUsageCell 的
//     v-else-if 分支（含上游"同源双份探测/白名单拒绝"那段抑制说明注释）。依赖缺席文件
//     OpenCodeGoUsageCell.vue + 缺席字段 Account.opencode_go_usage。
// U4) TAKE UPSTREAM（暂缓）— 非 CN 的 v-else 分支内对称位置的同款 OpenCodeGoUsageCell。
//     该处与我方 W6 网页逆向分支撞在同一位置（冲突块 2），我方整块（web 专用 today stats
//     展示 + 骨架屏 + 7 处 !isWebProviderAccount 守卫 + 1 处 v-if 正向使用）必须保留，
//     上游块暂缓。注意上游该分支的注释自称"v-else-if 只是结构性互斥保证，不改变实际渲染结果"
//     —— 该声称只在上游自己的平台集合下成立，与我方 web 分支并存时不成立，收敛时要复核。
// U5) TAKE UPSTREAM（暂缓）— 兜底短横线 v-if 追加 !account.opencode_go_usage?.eligible。
//     它只依赖缺席字段（类型层），但是 U3/U4 的配套抑制项：单独落地会得到"OpenCode 账号
//     既不渲染单元格、也没有占位符"的空档 → 与 U3/U4 同组收敛。我方该行另有
//     !isWebProviderAccount 前缀（W6 语义），保留。
// U6) KEEP OURS（import 段）— 我方块含 resolveAccountBaseURL / isVolcanoBaseURL /
//     isTokenHarborAccount 与 CNQuotaUsageCell（TH/Kira 线），上游块含 isMultiProtocolApiKeyPlatform
//     与两个上游新组件。收敛时取两侧并集：上游三项随 U1/U3/U4 补入，我方五项一字不动。
// U7) KEEP OURS — showUsageWindows 内我方三条前置分支全保留：web 账号 return true（W6）、
//     deepseek apikey + 凭证 usage_probe=opencode_zen return false（镜像 muse，判定用请求前
//     可得的凭证字段，禁用请求后才存在的 muse_usage 以免循环依赖）、CN 四平台 + isVolcanoAccount
//     return true。上游把第三条换成 isMultiProtocolApiKeyPlatform，随 U2 同组收敛。
// U8) KEEP OURS —【派发单点名的 COMPILE 冲突】两个可见性 computed 保持我方三参形态
//     （platform, accountMode, baseURL 三实参齐传），并保留配套的 cnAccountMode 与
//     accountBaseURL 两个中间 computed（上游把三者整组删掉换成 account 单参）。
//     依据：函数**定义**在 credentialsBuilder.ts，属 w41 卡 —— 本卡只改调用/消费，不改方法体。
//     该定义文件的工作树现状 = b0-ours 的三参签名（第三参 baseURL 带 '' 默认值），w41 manifest
//     登记的 blob 1d29d8af14c66ef64b6444ba7d4d56670713ae5e 在本地对象库缺失（git cat-file 报
//     could not get object info），故按"基准缺失则以 b0-ours + 工作树现状双取证"的对齐纪律取三参。
//     上游单参版还额外依赖四项缺席符号（见上面的缺席取证段）。本裁决与兄弟卡 w38 收敛一致 ——
//     CNProviderBalanceCell.vue 的 w38 notes 同样 keep OURS 三参、take UPSTREAM 单参（暂缓）。
//     后果分层见开头段：定义侧若仍是三参而本文件被改成单参调用，是"错渲染不报错"，比编译失败
//     更难发现，这正是本条现状锁要挡的。
// U9) TAKE UPSTREAM（暂缓）— handleOpenCodeGoUsageUpdated（emit account-updated 带
//     opencode_go_usage 快照）。依赖缺席字段，随 U3/U4/U5 同组。
// U10) KEEP OURS — 我方 cnAccountMode 保留（上游随 U8 删除它），它是三参调用的第二个实参来源。
// U11) funds 数值登记 — 本文件不含价格/倍率/汇率/冷却时长常量；唯一数值口径是用量缓存 TTL
//     USAGE_CACHE_TTL，三方值相同（5 分钟，base:668 / ours:848 / upstream:702），按权威表第 7 条
//     登记为"无冲突"。
//
// 附带发现（我方既有缺陷，非本卡冲突，本卡不修）：W6 的 web 专用块（template v-if 判 isWebProviderAccount
//     的那一块，含 7 处 !isWebProviderAccount 守卫）在当前我方代码里**不可达** —— showUsageWindows
//     对 web 账号早返回 true，把它路由进根 v-if 子树（该子树的分支链最终落到"Other accounts: no usage
//     window"），而 web 专用块位于根 v-else 子树（Non-OAuth/Setup-Token 段）内，两棵子树互斥。
//     取证：mount access_mode=web 的 apikey 账号（platform 分别为 other / anthropic）只渲染一个短横线
//     div，三枚徽章一枚都不出现；同平台去掉 access_mode 则 A/U 双徽章齐现。两条已钉成 A4 行为用例。
//     与上游的关系：U4 的 OpenCodeGoUsageCell 恰好也插在同一棵根 v-else 子树里（OllamaCloudUsageCell
//     之后），落地后同样不可达 —— 上游那句"v-else-if 只是结构性互斥保证，不改变实际渲染结果"在这个
//     意义上反而成立，但理由与上游写的（host 互斥）不是同一个，收敛时要复核而不是照抄。
//     不修的理由：改动 showUsageWindows 的 web 早返回、或把 web 块搬进根 v-if 子树，都会改变 W6 的
//     对外可见行为，超出"解冲突"范围且属我方 W6 卡的语义；本卡只登记 + 用现状锁防止 B11 误以为
//     该块有覆盖。
//
// 收敛单元与 owner：
//   (a) 上游独有文件 ClaudeResetCreditsCell.vue / OpenCodeGoUsageCell.vue —— 无任何 wave2 卡认领
//       （cards 目录全量 grep 0 命中），owner = B11 merge index，由 git merge 自然带入。
//   (b) credentialsBuilder.ts 的 isMultiProtocolApiKeyPlatform 与单参可见性函数 —— owner = w41。
//       若定义侧终局取上游单参，则调用侧必须同时改写，跨卡联动清单：w37 本文件、
//       w38 CNProviderBalanceCell.vue、w39 CNProviderQuotaCell.vue（三处一起动，动一处即错）。
//   (c) types 的 Account.opencode_go_usage 字段 —— 无 wave2 卡认领 types 入口（w45 notes 已登记
//       该字段为"上游单方新增且本 spec 零消费"）→ owner = B11。
//   (d) i18n —— 本卡零上游新键：上游 48 个静态键全是我方 65 个键的子集（comm -23 为空），
//       我方独有 17 键（codebuddy 额度/套餐 14 键 + muse 2 键 + balanceProbe 等）不受影响，
//       无 locale 联动。
// 验证锚点：新增 __tests__/AccountUsageCell.fusion.spec.ts —— 缺席哨兵组在 (a)(b)(c) 任一落地后
//   必然失败（设计中的报警），届时的动作是按上面 U1-U9 把上游形态补回本文件并删掉对应哨兵，
//   而不是把断言反过来写。行为组（火山三参可见性、TH/Kira 互斥、deepseek opencode_zen 路由）
//   是 U7/U8 的现状锁；变体 A / 变体 B 两份 fixture 已用于变异验证，证明它们非空洞。

// Module-level cache shared across all AccountUsageCell instances
const _usageCache = new Map<number, { data: AccountUsageInfo; ts: number }>()
const USAGE_CACHE_TTL = 5 * 60 * 1000 // 5 minutes

const props = withDefaults(
  defineProps<{
    account: Account
    todayStats?: WindowStats | null
    todayStatsLoading?: boolean
    manualRefreshToken?: number
    batchedUsage?: AccountUsageInfo | null
    batchedUsageError?: string | null
    batchedUsageLoading?: boolean
    requestBatchedUsage?: ((account: Account, options?: { force?: boolean }) => void) | null
  }>(),
  {
    todayStats: null,
    todayStatsLoading: false,
    manualRefreshToken: 0,
    batchedUsage: null,
    batchedUsageError: null,
    batchedUsageLoading: false,
    requestBatchedUsage: null
  }
)

const emit = defineEmits<{
  'account-updated': [account: Account]
  'usage-loaded': [usage: AccountUsageInfo]
  // 控制台登录失效时冒泡到列表页：登录画面在服务端，需要打开编辑弹窗重新登录。
  relogin: [account: Account]
}>()

const { t } = useI18n()
const desktopViewportQuery = '(min-width: 768px)'

const unmounted = ref(false)
onBeforeUnmount(() => { unmounted.value = true })

const loading = ref(false)
const activeQueryLoading = ref(false)
const error = ref<string | null>(null)
const usageInfo = ref<AccountUsageInfo | null>(null)
const balanceProbeLoading = ref(false)
const balanceProbe = computed(() => usageInfo.value?.balance_probe)
const persistedBalanceProbe = computed(() => {
  const raw = props.account.extra?.balance_probe_snapshot
  if (!raw || typeof raw !== 'object') return null
  return raw as NonNullable<AccountUsageInfo['balance_probe']>
})
const effectiveBalanceProbe = computed(() => balanceProbe.value ?? persistedBalanceProbe.value)
const balanceProbeLabel = computed(() => {
  if (!effectiveBalanceProbe.value?.success) {
    return effectiveBalanceProbe.value?.error || t('admin.accounts.balanceProbe.notQueried')
  }
  const remaining = effectiveBalanceProbe.value.remaining ?? 0
  return `${remaining.toFixed(2)} ${effectiveBalanceProbe.value.unit || 'USD'}`
})
watch(usageInfo, (usage) => {
  if (usage) emit('usage-loaded', usage)
})
const rootRef = ref<HTMLElement | null>(null)
const isDesktopViewport = ref(
  typeof window === 'undefined' ? true : window.matchMedia(desktopViewportQuery).matches
)
const hasEnteredViewport = ref(false)
const pendingAutoLoad = ref(false)
const pendingAutoLoadSource = ref<'passive' | 'active' | undefined>(undefined)

let desktopViewportMediaQuery: MediaQueryList | null = null
let desktopViewportListener: ((event: MediaQueryListEvent) => void) | null = null
let visibilityObserver: IntersectionObserver | null = null

// Gemini 第三方上游 API Key：没有 AI Studio 等级与本地模拟配额
const isGeminiThirdPartyApiKey = computed(() => {
  if (props.account.platform !== 'gemini' || props.account.type !== 'apikey') return false
  const creds = props.account.credentials as GeminiCredentials | undefined
  return !isOfficialGeminiBaseUrl(creds?.base_url)
})

const isGeminiVertex = computed(() => {
  return props.account.platform === 'gemini' && props.account.type === 'service_account'
})

// Show usage windows for OAuth and Setup Token accounts
// 网页接入模式账号（平台归并 PR-3：官方 CN 平台 + credentials["access_mode"]="web"）：
// 专用展示分支。
const isWebProviderAccount = computed(() => isWebAccessModeAccount.value)
const isWebAccessModeAccount = computed(() => {
  const mode = props.account.credentials?.access_mode
  return props.account.type === 'apikey' && typeof mode === 'string' && mode === 'web'
})
const hasOpenCodeGoUsageProbe = computed(() =>
  props.account.type === 'apikey' && props.account.credentials?.usage_probe === 'opencode_zen'
)

const showUsageWindows = computed(() => {
  // Devin（apikey）：plan/余额/日周重置由后端 devin_usage 下发，
  // 列表用量单元格恒定放行展示（不改变其它平台分支）。
  if (props.account.platform === 'devin') return true
  // Gemini: we can always compute local usage windows from DB logs (simulated quotas).
  // 第三方上游 API Key 没有模拟配额，按普通 Key 账号展示今日统计与额度进度条。
  if (props.account.platform === 'gemini') return !isGeminiThirdPartyApiKey.value
  // 网页接入模式（W6）：免费额度无标准查询接口，不做探测；但账号参与调度，
  // 展示本地今日用量统计（web 专用分支，见下方 non-OAuth 分支）。
  if (isWebAccessModeAccount.value) {
    return true
  }
  // The opt-in credential is available before fetching usage and selects the Go window display.
  if (hasOpenCodeGoUsageProbe.value) {
    return false
  }
  // CN providers: apikey 账号也有滚动用量窗口（coding plan）或余额（payg），
  // 由 CNProviderQuotaCell / CNProviderBalanceCell 自行探测与展示。火山方舟订阅号
  // 按 base_url 识别（与 platform 解耦，账号仍存为 deepseek 平台）。
  if (
    isMultiProtocolApiKeyPlatform(props.account.platform) ||
    isVolcanoAccount.value
  ) {
    return true
  }
  // F01（BAL-GATE-D4）：父级平台门能力贯通。能力账号（balance_probe enabled）从
  // 此处父门放行到 CN 块分支（:508 同步追加同款能力项），消除"叶子组件可显示、
  // 列表入口不可达"的平行闸。gemini 已在最上方（:939）return true 先行放行，
  // 故此处无需再排除——其专有分支在 CN 分支之后，不被本能力项捕获。
  if (cnBalanceCellVisible.value) return true
  return props.account.type === 'oauth' || props.account.type === 'setup-token'
})

const shouldFetchUsage = computed(() => {
  // Devin：与后端 GetUsageForAccount 的 devin 分支一致（批量接口已覆盖，此为单账号兜底）。
  if (props.account.platform === 'devin') return props.account.type === 'apikey'
  if (props.account.platform === 'anthropic') {
    return props.account.type === 'oauth' || props.account.type === 'setup-token'
  }
  if (props.account.platform === 'gemini') {
    return !isGeminiThirdPartyApiKey.value && !isGeminiVertex.value
  }
  if (props.account.platform === 'antigravity') {
    return props.account.type === 'oauth'
  }
  if (props.account.platform === 'grok') {
    return props.account.type === 'oauth'
  }
  if (props.account.platform === 'openai') {
    return props.account.type === 'oauth'
  }
  if (props.account.platform === 'codebuddy') {
    return props.account.type === 'oauth'
  }
  if (props.account.platform === 'muse') {
    return props.account.type === 'apikey'
  }
  if (hasOpenCodeGoUsageProbe.value) {
    return true
  }
  // 网页接入模式（W6）：不做额度探测（免费额度无标准查询接口），仅本地今日统计，
  // 不应触发 getUsage 请求（后端对 web 无用量分支）。
  if (isWebAccessModeAccount.value) {
    return false
  }
  return false
})

// CN 供应商子单元格可见性（与 CNProviderQuotaCell / CNProviderBalanceCell 共用
// credentialsBuilder 的单一实现）：都不可见时显示 `-` 占位符。
const cnAccountMode = computed(() => {
  const mode = props.account.credentials?.account_mode
  return typeof mode === 'string' ? mode : ''
})
const accountBaseURL = computed(() => resolveAccountBaseURL(props.account.credentials))
const isVolcanoAccount = computed(() => isVolcanoBaseURL(accountBaseURL.value))
const cnQuotaCellVisible = computed(() =>
  cnQuotaCellVisibleFn(props.account.platform, cnAccountMode.value, accountBaseURL.value)
)
const cnBalanceCellVisible = computed(() => {
  // 与 CNProviderBalanceCell 共用同一判定与取值（方案乙 / BAL-GATE-D5）：后端投影字段
  // account.balance_probe_capable（即 RelayProbeTargetURL 的有效探测能力，非配置开关）
  // 为真时优先于火山排除，使已具备余额能力的账号不再被前端恒隐藏（消除平行闸）。
  // 火山排除只守旧规则。第五实参为 credentials.balance_probe.enabled 配置开关，
  // 放行挂在 zhipu / minimax 下的中转型账号（有 /v1/usage 端点）。
  const capable = props.account.balance_probe_capable === true
  return cnBalanceCellVisibleFn(
    props.account.platform,
    cnAccountMode.value,
    accountBaseURL.value,
    capable,
    props.account.balance_probe?.enabled === true
  )
})

// TokenHarbor 免费档账号（base_url 含 tokenharbor.ai）：用量窗口列走 L5 互斥组件
// CNQuotaUsageCell（有 Pass→订阅窗口；无 Pass→7 天滚动已用）。
const isTokenHarbor = computed(() => isTokenHarborAccount(props.account))

// Kira（kiraai.vn）上游账号：platform 常被存为 kimi/deepseek/zhipu，base_url 是
// 唯一事实源（与后端 isKiraBaseURL 同口径，大小写不敏感包含）。同样走互斥组件。
const isKiraAccount = computed(() => accountBaseURL.value.toLowerCase().includes('kiraai.vn'))

const isBatchManaged = computed(() => typeof props.requestBatchedUsage === 'function')

// Vertex 没有本地模拟配额，用量窗口展示今日统计
const showGeminiTodayStats = computed(() => {
  return isGeminiVertex.value
})

const geminiUsageAvailable = computed(() => {
  return (
    !!usageInfo.value?.gemini_shared_daily ||
    !!usageInfo.value?.gemini_pro_daily ||
    !!usageInfo.value?.gemini_flash_daily ||
    !!usageInfo.value?.gemini_shared_minute ||
    !!usageInfo.value?.gemini_pro_minute ||
    !!usageInfo.value?.gemini_flash_minute
  )
})

const hasOpenAIUsageFallback = computed(() => {
  if (props.account.platform !== 'openai' || props.account.type !== 'oauth') return false
  return !!usageInfo.value?.five_hour || !!usageInfo.value?.seven_day
})

const openAISevenDayEstimatedTotalCost = computed(() => {
  const sevenDay = usageInfo.value?.seven_day
  const utilization = sevenDay?.utilization
  const currentCost = sevenDay?.window_stats?.cost
  if (
    typeof utilization !== 'number' ||
    typeof currentCost !== 'number' ||
    !Number.isFinite(utilization) ||
    !Number.isFinite(currentCost) ||
    utilization <= 0 ||
    currentCost <= 0
  ) {
    return null
  }

  const estimate = (currentCost * 100) / utilization
  return Number.isFinite(estimate) && estimate > 0 ? estimate : null
})

const openAIUsageRefreshKey = computed(() => buildOpenAIUsageRefreshKey(props.account))

const shouldAutoLoadUsageOnMount = computed(() => {
  return shouldFetchUsage.value
})

const shouldLazyLoadOnMobile = computed(() => {
  return shouldFetchUsage.value && !isDesktopViewport.value
})

// Antigravity quota types (用于 API 返回的数据)
interface AntigravityUsageResult {
  utilization: number
  resetTime: string | null
}

// ===== Antigravity quota from API (usageInfo.antigravity_quota) =====

// 模型级冷却（与调度同一事实源：account.extra.model_rate_limits）。
//
// 用量接口只回答「模型额度池还剩多少」，不回答「这个账号的个人订阅额度是否耗尽」：
// 上游 429 报 Individual quota reached 时 remainingFraction 仍然是 1，面板于是画出
// 一个绿色的 0%，而调度层早已把该账号排除，请求全部 503。两个口径冲突时必须让
// 调度口径优先，否则界面就是在骗人。
const activeCoolingResetForModels = (modelNames: string[]): string | null => {
  const extra = props.account?.extra as Record<string, unknown> | undefined
  const limits = extra?.model_rate_limits as
    | Record<string, { rate_limit_reset_at?: string }>
    | undefined
  if (!limits) return null
  const now = Date.now()
  let latest = 0
  let resetAt: string | null = null
  for (const [scope, info] of Object.entries(limits)) {
    const raw = info?.rate_limit_reset_at
    if (!raw) continue
    const resetMs = new Date(raw).getTime()
    if (!Number.isFinite(resetMs) || resetMs <= now) continue
    // 精确模型键命中，或家族键 antigravity:gemini 命中（该键一挂，整个 gemini
    // 文本模型家族都不可调度，见后端 modelRateLimitKeysForRequest）。
    const hit =
      modelNames.includes(scope) ||
      (scope === 'antigravity:gemini' && modelNames.some(name => name.startsWith('gemini-')))
    if (!hit) continue
    if (resetMs > latest) {
      latest = resetMs
      resetAt = raw
    }
  }
  return resetAt
}

// 检查是否有从 API 获取的配额数据
const hasAntigravityQuotaFromAPI = computed(() => {
  return usageInfo.value?.antigravity_quota && Object.keys(usageInfo.value.antigravity_quota).length > 0
})

// 即使配额接口没返回数据，只要调度层记着冷却，也必须把这一行渲染出来，
// 否则会出现「账号被排除但界面上什么都没有」。
const hasAntigravityCooling = computed(() => {
  const extra = props.account?.extra as Record<string, unknown> | undefined
  const limits = extra?.model_rate_limits as
    | Record<string, { rate_limit_reset_at?: string }>
    | undefined
  if (!limits) return false
  const now = Date.now()
  return Object.values(limits).some((info) => {
    const raw = info?.rate_limit_reset_at
    return raw ? new Date(raw).getTime() > now : false
  })
})

// 从 API 配额数据中获取使用率（多模型取最高使用率）
const getAntigravityUsageFromAPI = (
  modelNames: string[]
): AntigravityUsageResult | null => {
  // 调度层已判定该模型家族冷却：直接按 100% 呈现并给出真实恢复时间，
  // 不能被上游返还的 remainingFraction 覆盖成绿色的 0%。
  const coolingReset = activeCoolingResetForModels(modelNames)
  if (coolingReset) {
    return { utilization: 100, resetTime: coolingReset }
  }

  const quota = usageInfo.value?.antigravity_quota
  if (!quota) return null

  let maxUtilization = 0
  let earliestReset: string | null = null

  for (const model of modelNames) {
    const modelQuota = quota[model]
    if (!modelQuota) continue

    if (modelQuota.utilization > maxUtilization) {
      maxUtilization = modelQuota.utilization
    }
    if (modelQuota.reset_time) {
      if (!earliestReset || modelQuota.reset_time < earliestReset) {
        earliestReset = modelQuota.reset_time
      }
    }
  }

  // 如果没有找到任何匹配的模型
  if (maxUtilization === 0 && earliestReset === null) {
    const hasAnyData = modelNames.some((m) => quota[m])
    if (!hasAnyData) return null
  }

  return {
    utilization: maxUtilization,
    resetTime: earliestReset
  }
}

// Gemini 4 Argon from API
const antigravity4ArgonUsageFromAPI = computed(() =>
  getAntigravityUsageFromAPI([
    'gemini-4-argon',
    'gemini-4-argon-high',
    'gemini-4-argon-medium',
    'gemini-4-argon-low'
  ])
)

// Gemini 3 Pro from API
const antigravity3ProUsageFromAPI = computed(() =>
  getAntigravityUsageFromAPI(['gemini-3-pro-low', 'gemini-3-pro-high', 'gemini-3-pro-preview'])
)

// Gemini 3 Flash from API
const antigravity3FlashUsageFromAPI = computed(() =>
  getAntigravityUsageFromAPI([
    'gemini-3-flash',
    'gemini-3.8-flash',
    'gemini-3.8-flash-high',
    'gemini-3.8-flash-medium',
    'gemini-3.8-flash-low',
    'gemini-3.8-flash-tiered',
    'gemini-3.7-flash',
    'gemini-3.7-flash-high',
    'gemini-3.7-flash-medium',
    'gemini-3.7-flash-low',
    'gemini-3.6-flash',
    'gemini-3.5-flash',
    'gemini-3.5-flash-lite',
    'gemini-3.1-flash-lite',
    'gemini-2.5-flash'
  ])
)

// Gemini Image from API
const antigravity3ImageUsageFromAPI = computed(() =>
  getAntigravityUsageFromAPI(['gemini-2.5-flash-image', 'gemini-3.1-flash-image', 'gemini-3-pro-image'])
)

// Claude from API (all Claude model variants)
const antigravityClaudeUsageFromAPI = computed(() =>
  getAntigravityUsageFromAPI([
    'claude-sonnet-5-5-high',
    'claude-sonnet-5-5-medium',
    'claude-sonnet-5-5-low',
    'claude-opus-5-5-high',
    'claude-opus-5-5-medium',
    'claude-opus-5-5-low',
    'claude-opus-5-5',
    'claude-sonnet-5-5',
    'claude-opus-5',
    'claude-sonnet-5',
    'claude-fable-5-1',
    'claude-fable-5',
    'claude-sonnet-4-5',
    'claude-opus-4-5-thinking',
    'claude-sonnet-4-6',
    'claude-opus-4-6',
    'claude-opus-4-6-thinking',
    'claude-opus-4-7',
    'claude-opus-4-8'
  ])
)

const aiCreditsDisplay = computed(() => {
  const credits = usageInfo.value?.ai_credits
  if (!credits || credits.length === 0) return null
  const total = credits.reduce((sum, credit) => sum + (credit.amount ?? 0), 0)
  if (total <= 0) return null
  return total.toFixed(0)
})

// ===== Muse 三窗口额度（后端透传 usageInfo.muse_usage） =====
const museUsage = computed(() => usageInfo.value?.muse_usage ?? null)

// ===== Devin 用量：窗口快照优先，缺失窗口用上游耗尽信号补全 =====
// 上游 GetUserStatus 的 billing block 实测只有 field 14（daily 剩余百分比）、
// 17/18（daily/weekly 重置时间），**没有 field 15（weekly 剩余百分比）**。
// 因此 weekly 耗尽状态来自真实对话流 failed_precondition 的窗口归因；
// 一旦快照给出 weekly 百分比，就以快照为准（不让旧 marker 覆盖新数据）。
const devinUsage = computed(() => usageInfo.value?.devin_usage ?? null)
const devinPlan = computed(() => devinUsage.value?.plan || '')
const devinBalance = computed(() => {
  const balance = devinUsage.value?.balance_usd
  return balance != null ? `$${balance.toFixed(2)}` : '—'
})

// 停调 marker：后端已投影为 devin_quota_exhausted；兼容未带该字段的旧快照。
function hasDevinQuotaMarker(reason: string | null | undefined): boolean {
  if (!reason) return false
  if (reason.includes('devin_upstream_quota_exhausted')) return true
  try {
    const parsed = JSON.parse(reason) as { matched_keyword?: string }
    return parsed?.matched_keyword === 'devin_upstream_quota_exhausted'
  } catch {
    return false
  }
}
const devinQuotaMarker = computed(
  () =>
    props.account.platform === 'devin' &&
    (props.account.devin_quota_exhausted === true ||
      hasDevinQuotaMarker(props.account.temp_unschedulable_reason))
)
// 旧后端快照未带归因字段时，从 reason JSON 里读 quota_window（与 marker 同一来源）。
const devinQuotaWindow = computed(() => {
  if (props.account.devin_quota_exhausted_window) return props.account.devin_quota_exhausted_window
  const reason = props.account.temp_unschedulable_reason
  if (!reason || !hasDevinQuotaMarker(reason)) return ''
  try {
    return (JSON.parse(reason) as { quota_window?: string }).quota_window || ''
  } catch {
    return ''
  }
})
const devinDailyMarkerExhausted = computed(
  () => devinQuotaMarker.value && devinQuotaWindow.value === 'daily'
)
const devinWeeklyMarkerExhausted = computed(
  () => devinQuotaMarker.value && devinQuotaWindow.value === 'weekly'
)
// 后端下发「剩余百分比」；utilization 为 0–100 已用百分数（共享组件契约）。
// 缺失（undefined / 非有限数）不构造进度条，模板显示「窗口数据未获取」，
// 绝不把缺失数据渲染成 0% 或 100%。
interface DevinWindowBar {
  utilization: number
  remainingPercent: number
  resetsAt: string | null
  exhausted: boolean
  /** 来自上游 failed_precondition 归因，不依赖 GetUserStatus 快照新鲜度 */
  fromMarker: boolean
}
function devinWindowBar(
  remainingPercent: number | undefined,
  resetsAt: string | null | undefined
): DevinWindowBar | null {
  if (typeof remainingPercent !== 'number' || !Number.isFinite(remainingPercent)) return null
  const remaining = Math.min(100, Math.max(0, remainingPercent))
  return {
    utilization: Math.min(100, Math.max(0, 100 - remaining)),
    remainingPercent: remaining,
    resetsAt: resetsAt ?? null,
    exhausted: remaining <= 0,
    fromMarker: false
  }
}
// GetUserStatus 不返回 weekly 剩余百分比时，用上游真实耗尽信号构造窗口条。
// 一旦快照给出百分比就走快照分支，marker 不覆盖。
function devinMarkerBar(resetsAt: string | null | undefined): DevinWindowBar {
  return {
    utilization: 100,
    remainingPercent: 0,
    resetsAt: resetsAt ?? null,
    exhausted: true,
    fromMarker: true
  }
}

const devinDailyBar = computed(() => {
  const fromSnapshot = devinWindowBar(
    devinUsage.value?.daily_remaining_percent,
    devinUsage.value?.daily_reset_at
  )
  if (fromSnapshot) return fromSnapshot
  return devinDailyMarkerExhausted.value
    ? devinMarkerBar(devinUsage.value?.daily_reset_at)
    : null
})
const devinWeeklyBar = computed(() => {
  const fromSnapshot = devinWindowBar(
    devinUsage.value?.weekly_remaining_percent,
    devinUsage.value?.weekly_reset_at
  )
  if (fromSnapshot) return fromSnapshot
  return devinWeeklyMarkerExhausted.value
    ? devinMarkerBar(devinUsage.value?.weekly_reset_at)
    : null
})
// 周剩余百分比上游不提供，但重置时间（field 18）会给：解耦进度条与倒计时，
// 没有百分比可画时不画进度条，只显示恢复倒计时。
const devinWeeklyResetOnly = computed(() => {
  if (devinWeeklyBar.value) return null
  const resetsAt = devinUsage.value?.weekly_reset_at
  return resetsAt ? { resetsAt } : null
})
// 查询失败与「确实耗尽」分开：错误单独一行展示，窗口条置灰。
// 本站费用折算失败（local_cost）只影响费用行，不否定已成功获取的额度快照。
const devinQueryError = computed(() => {
  const local = error.value?.trim()
  if (local) return local
  const fromUsage = usageInfo.value?.error?.trim()
  if (!fromUsage) return null
  if (usageInfo.value?.error_kind === 'local_cost') return null
  return fromUsage
})
// 数据新鲜度：复用项目已有的 vueuse 定时器做响应式；只为带 fetched_at 的 Devin 行启动。
const DEVIN_USAGE_STALE_MS = 30 * 60 * 1000
const devinNow = ref(Date.now())
const { pause: pauseDevinClock, resume: resumeDevinClock } = useIntervalFn(
  () => {
    devinNow.value = Date.now()
  },
  60_000,
  { immediate: false }
)
watch(
  () => [props.account.platform, devinUsage.value?.fetched_at] as const,
  ([platform, fetchedAt]) => {
    if (platform === 'devin' && fetchedAt) resumeDevinClock()
    else pauseDevinClock()
  },
  { immediate: true }
)
const devinFetchedAt = computed(() => devinUsage.value?.fetched_at ?? null)
const devinFetchedAtLabel = computed(() => {
  const raw = devinFetchedAt.value
  if (!raw) return null
  return Number.isFinite(new Date(raw).getTime()) ? new Date(raw).toLocaleString() : null
})
const devinDataStale = computed(() => {
  const raw = devinFetchedAt.value
  if (!raw) return false
  const time = new Date(raw).getTime()
  return Number.isFinite(time) && devinNow.value - time > DEVIN_USAGE_STALE_MS
})

// 只有「新鲜且查询成功」的快照才能判定当前额度状态。
// 过期或查询失败的历史快照（即使 remaining_percent=0）不能冒充当前已确认耗尽。
const devinSnapshotTrustworthy = computed(() => !devinDataStale.value && !devinQueryError.value)
// marker 归因的耗尽来自账号状态（有自己的时间戳），不受 usage 快照新鲜度影响；
// 快照给出的耗尽仍必须来自可信快照。
const devinDailyExhausted = computed(
  () =>
    (devinDailyBar.value?.exhausted ?? false) &&
    (devinDailyBar.value?.fromMarker === true || devinSnapshotTrustworthy.value)
)
const devinWeeklyExhausted = computed(
  () =>
    (devinWeeklyBar.value?.exhausted ?? false) &&
    (devinWeeklyBar.value?.fromMarker === true || devinSnapshotTrustworthy.value)
)

// 用量明细：后端 devin_usage.local_cost.models 包含所有模型的 token/次数；
// 有官方单价的模型都带按公开价估算的金额（local_cost_applicable=true）。
// quota_exempt=true 表示官方显示 0、金额是本站补算的；否则官方进度条已经计过。
// 金额是参考值，不是官方账单。
// 只在「用量详情」弹窗里展示；某个窗口无有效 usd 时该窗口不出明细，不伪装成 0。
function devinCostDisplay(cost: {
  window_start?: string
  window_end?: string
  usd?: number
  priced_models?: string[] | null
  unpriced_models?: string[] | null
  models?: Array<{
    model?: string
    requests?: number
    tokens?: number
    usd?: number
    priced?: boolean
    local_cost_applicable?: boolean
    quota_exempt?: boolean
  }> | null
} | null | undefined) {
  if (!cost || typeof cost.usd !== 'number' || !Number.isFinite(cost.usd)) return null
  const unpriced = cost.unpriced_models ?? []
  const hasUnpriced = unpriced.length > 0
  const windowStart = cost.window_start ?? ''
  const windowEnd = cost.window_end ?? ''
  // per-model 明细：按 token 倒序。有官方单价的模型都带估算金额。
  const models = [...(cost.models ?? [])]
    .filter((m) => Boolean(m.model))
    .sort((a, b) => (b.tokens ?? 0) - (a.tokens ?? 0))
    .map((m) => ({
      model: String(m.model),
      requests: m.requests ?? 0,
      tokens: m.tokens ?? 0,
      usd: m.usd ?? 0,
      priced: m.priced ?? false,
      localCostApplicable: m.local_cost_applicable ?? false,
      quotaExempt: m.quota_exempt ?? false,
      label: `${m.model} ${formatTokenCompact(m.tokens ?? 0)} · ${m.requests ?? 0}次`,
      title: `${m.model}: ${(m.tokens ?? 0).toLocaleString()} token / ${m.requests ?? 0} 次${
        m.local_cost_applicable
          ? ` / 估算 ${(m.usd ?? 0).toFixed(4)} USD`
          : ' / 无官方单价'
      }${m.quota_exempt ? '（官方显示 0，本站补算）' : '（官方额度已计）'}`
    }))
  return {
    text: `公开价估算 ≈ $${cost.usd.toFixed(4)}`,
    unpricedText: hasUnpriced ? `（无价: ${unpriced.join('、')}）` : '',
    title: `按官方公开价 × 本网关 token 估算的参考值，不是官方账单（窗口：${windowStart} → ${windowEnd}）${hasUnpriced ? '；无价模型不计入' : ''}`,
    models
  }
}

// token 紧凑显示：>=1e6 用 M，>=1e3 用 K，保留 2 位。
function formatTokenCompact(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}K`
  return String(n)
}

const devinDailyCost = computed(() => devinCostDisplay(devinUsage.value?.local_cost?.daily))
const devinWeeklyCost = computed(() => devinCostDisplay(devinUsage.value?.local_cost?.weekly))

// 明细默认不铺在列表里（太占列宽），仅在管理员点「用量详情」时弹窗展示。
const showDevinDetail = ref(false)
const devinHasModelDetail = computed(
  () => Boolean(devinDailyCost.value?.models?.length || devinWeeklyCost.value?.models?.length)
)
const devinDetailWindows = computed(() =>
  [
    { label: t('admin.accounts.usageWindow.windows.daily'), cost: devinDailyCost.value },
    { label: t('admin.accounts.usageWindow.windows.weekly'), cost: devinWeeklyCost.value }
  ]
    .filter((w) => Boolean(w.cost?.models?.length))
    .map((w) => ({ label: w.label, text: w.cost!.text, models: w.cost!.models }))
)

// ===== CodeBuddy 积分额度（后端周期探测写入 account.Extra） =====
// 解析逻辑抽到 @/utils/codebuddyCredit：影子行的「母账号余额」指示（AccountsView，方案 N6）
// 读的是同一套字段，共用一个纯函数才能保证两处不漂移。
const codebuddyCredit = computed(() => parseCodeBuddyCredit(props.account.extra))

// 错误键单独读取：探测失败时保留上次成功快照，仅额外追加错误行（不整块替换）。
const codebuddyCreditError = computed(() => parseCodeBuddyCreditError(props.account.extra))


// Antigravity 账户类型（从 load_code_assist 响应中提取）
const antigravityTier = computed(() => {
  const extra = props.account.extra as Record<string, unknown> | undefined
  if (!extra) return null

  const loadCodeAssist = extra.load_code_assist as Record<string, unknown> | undefined
  if (!loadCodeAssist) return null

  // 优先取 paidTier，否则取 currentTier
  const paidTier = loadCodeAssist.paidTier as Record<string, unknown> | undefined
  if (paidTier && typeof paidTier.id === 'string') {
    return paidTier.id
  }

  const currentTier = loadCodeAssist.currentTier as Record<string, unknown> | undefined
  if (currentTier && typeof currentTier.id === 'string') {
    return currentTier.id
  }

  return null
})

// Gemini 账户类型（从 credentials 中提取）
const geminiTier = computed(() => {
  if (props.account.platform !== 'gemini') return null
  const creds = props.account.credentials as GeminiCredentials | undefined
  return creds?.tier_id || null
})

const geminiOAuthType = computed(() => {
  if (props.account.platform !== 'gemini') return null
  const creds = props.account.credentials as GeminiCredentials | undefined
  return (creds?.oauth_type || '').trim() || null
})

const showGeminiQuotaPolicy = computed(() => {
  return !isGeminiVertex.value
})

// Gemini 是否为 Code Assist OAuth
const isGeminiCodeAssist = computed(() => {
  if (props.account.platform !== 'gemini') return false
  const creds = props.account.credentials as GeminiCredentials | undefined
  return creds?.oauth_type === 'code_assist' || (!creds?.oauth_type && !!creds?.project_id)
})

const geminiChannelShort = computed((): 'ai studio' | 'vertex' | 'gcp' | 'google one' | 'client' | null => {
  if (props.account.platform !== 'gemini') return null

  if (isGeminiVertex.value) return 'vertex'
  // API Key accounts are AI Studio.
  if (props.account.type === 'apikey') return 'ai studio'

  if (geminiOAuthType.value === 'google_one') return 'google one'
  if (isGeminiCodeAssist.value) return 'gcp'
  if (geminiOAuthType.value === 'ai_studio') return 'client'

  // Fallback (unknown legacy data): treat as AI Studio.
  return 'ai studio'
})

const geminiUserLevel = computed((): string | null => {
  if (props.account.platform !== 'gemini') return null
  if (isGeminiVertex.value) return null

  const tier = (geminiTier.value || '').toString().trim()
  const tierLower = tier.toLowerCase()
  const tierUpper = tier.toUpperCase()

  // Google One: free / pro / ultra
  if (geminiOAuthType.value === 'google_one') {
    if (tierLower === 'google_one_free') return 'free'
    if (tierLower === 'google_ai_pro') return 'pro'
    if (tierLower === 'google_ai_ultra') return 'ultra'

    // Backward compatibility (legacy tier markers)
    if (tierUpper === 'AI_PREMIUM' || tierUpper === 'GOOGLE_ONE_STANDARD') return 'pro'
    if (tierUpper === 'GOOGLE_ONE_UNLIMITED') return 'ultra'
    if (tierUpper === 'FREE' || tierUpper === 'GOOGLE_ONE_BASIC' || tierUpper === 'GOOGLE_ONE_UNKNOWN' || tierUpper === '') return 'free'

    return null
  }

  // GCP Code Assist: standard / enterprise
  if (isGeminiCodeAssist.value) {
    if (tierLower === 'gcp_enterprise') return 'enterprise'
    if (tierLower === 'gcp_standard') return 'standard'

    // Backward compatibility
    if (tierUpper.includes('ULTRA') || tierUpper.includes('ENTERPRISE')) return 'enterprise'
    return 'standard'
  }

  // AI Studio (API Key) and Client OAuth: free / paid
  if (props.account.type === 'apikey' || geminiOAuthType.value === 'ai_studio') {
    if (tierLower === 'aistudio_paid') return 'paid'
    if (tierLower === 'aistudio_free') return 'free'

    // Backward compatibility
    if (tierUpper.includes('PAID') || tierUpper.includes('PAYG') || tierUpper.includes('PAY')) return 'paid'
    if (tierUpper.includes('FREE')) return 'free'
    if (props.account.type === 'apikey') return 'free'
    return null
  }

  return null
})

// Gemini 认证类型（按要求：授权方式简称 + 用户等级）
const geminiAuthTypeLabel = computed(() => {
  if (props.account.platform !== 'gemini') return null
  if (!geminiChannelShort.value) return null
  return geminiUserLevel.value ? `${geminiChannelShort.value} ${geminiUserLevel.value}` : geminiChannelShort.value
})

// Gemini 账户类型徽章样式（统一样式）
const geminiTierClass = computed(() => {
  // Use channel+level to choose a stable color without depending on raw tier_id variants.
  const channel = geminiChannelShort.value
  const level = geminiUserLevel.value

  if (channel === 'client' || channel === 'ai studio' || channel === 'vertex') {
    return 'bg-blue-100 text-blue-600 dark:bg-blue-900/40 dark:text-blue-300'
  }

  if (channel === 'google one') {
    if (level === 'ultra') return 'bg-purple-100 text-purple-600 dark:bg-purple-900/40 dark:text-purple-300'
    if (level === 'pro') return 'bg-blue-100 text-blue-600 dark:bg-blue-900/40 dark:text-blue-300'
    return 'bg-gray-100 text-gray-600 dark:bg-gray-700 dark:text-gray-300'
  }

  if (channel === 'gcp') {
    if (level === 'enterprise') return 'bg-purple-100 text-purple-600 dark:bg-purple-900/40 dark:text-purple-300'
    return 'bg-blue-100 text-blue-600 dark:bg-blue-900/40 dark:text-blue-300'
  }

  return ''
})

// Gemini 配额政策信息
const geminiQuotaPolicyChannel = computed(() => {
  if (geminiOAuthType.value === 'google_one') {
    return t('admin.accounts.gemini.quotaPolicy.rows.googleOne.channel')
  }
  if (isGeminiCodeAssist.value) {
    return t('admin.accounts.gemini.quotaPolicy.rows.gcp.channel')
  }
  return t('admin.accounts.gemini.quotaPolicy.rows.aiStudio.channel')
})

const geminiQuotaPolicyLimits = computed(() => {
  const tierLower = (geminiTier.value || '').toString().trim().toLowerCase()

  if (geminiOAuthType.value === 'google_one') {
    if (tierLower === 'google_ai_ultra' || geminiUserLevel.value === 'ultra') {
      return t('admin.accounts.gemini.quotaPolicy.rows.googleOne.limitsUltra')
    }
    if (tierLower === 'google_ai_pro' || geminiUserLevel.value === 'pro') {
      return t('admin.accounts.gemini.quotaPolicy.rows.googleOne.limitsPro')
    }
    return t('admin.accounts.gemini.quotaPolicy.rows.googleOne.limitsFree')
  }

  if (isGeminiCodeAssist.value) {
    if (tierLower === 'gcp_enterprise' || geminiUserLevel.value === 'enterprise') {
      return t('admin.accounts.gemini.quotaPolicy.rows.gcp.limitsEnterprise')
    }
    return t('admin.accounts.gemini.quotaPolicy.rows.gcp.limitsStandard')
  }

  // AI Studio (API Key / custom OAuth)
  if (tierLower === 'aistudio_paid' || geminiUserLevel.value === 'paid') {
    return t('admin.accounts.gemini.quotaPolicy.rows.aiStudio.limitsPaid')
  }
  return t('admin.accounts.gemini.quotaPolicy.rows.aiStudio.limitsFree')
})

const geminiQuotaPolicyDocsUrl = computed(() => {
  if (geminiOAuthType.value === 'google_one' || isGeminiCodeAssist.value) {
    return 'https://developers.google.com/gemini-code-assist/resources/quotas'
  }
  return 'https://ai.google.dev/pricing'
})

const geminiUsesSharedDaily = computed(() => {
  if (props.account.platform !== 'gemini') return false
  // Per requirement: Google One & GCP are shared RPD pools (no per-model breakdown).
  return (
    !!usageInfo.value?.gemini_shared_daily ||
    !!usageInfo.value?.gemini_shared_minute ||
    geminiOAuthType.value === 'google_one' ||
    isGeminiCodeAssist.value
  )
})

const geminiUsageBars = computed(() => {
  if (props.account.platform !== 'gemini') return []
  if (!usageInfo.value) return []

  const bars: Array<{
    key: string
    label: string
    utilization: number
    resetsAt: string | null
    windowStats?: WindowStats | null
    color: 'indigo' | 'emerald'
  }> = []

  if (geminiUsesSharedDaily.value) {
    const sharedDaily = usageInfo.value.gemini_shared_daily
    if (sharedDaily) {
      bars.push({
        key: 'shared_daily',
        label: '1d',
        utilization: sharedDaily.utilization,
        resetsAt: sharedDaily.resets_at,
        windowStats: sharedDaily.window_stats,
        color: 'indigo'
      })
    }
    return bars
  }

  const pro = usageInfo.value.gemini_pro_daily
  if (pro) {
    bars.push({
      key: 'pro_daily',
      label: 'pro',
      utilization: pro.utilization,
      resetsAt: pro.resets_at,
      windowStats: pro.window_stats,
      color: 'indigo'
      })
  }

  const flash = usageInfo.value.gemini_flash_daily
  if (flash) {
    bars.push({
      key: 'flash_daily',
      label: 'flash',
      utilization: flash.utilization,
      resetsAt: flash.resets_at,
      windowStats: flash.window_stats,
      color: 'emerald'
    })
  }

  return bars
})

interface GrokQuotaBarInfo {
  utilization: number
  resetsAt: string | null
  windowStats?: WindowStats | null
}

const grokBilling = computed(() => usageInfo.value?.grok_billing || null)
const grokLocalUsage7d = computed(() => (
  usageInfo.value?.grok_local_usage_7d || usageInfo.value?.seven_day?.window_stats || null
))
const grokLocalUsageMonthly = computed(() => (
  usageInfo.value?.grok_local_usage_monthly || usageInfo.value?.thirty_day?.window_stats || null
))
const grokWeeklyBillingBar = computed((): GrokQuotaBarInfo | null => {
  const billing = grokBilling.value
  if (billing?.period_type?.toLowerCase() !== 'weekly' || billing.usage_percent == null) {
    return null
  }
  return {
    utilization: Math.min(100, Math.max(0, billing.usage_percent)),
    resetsAt: billing.period_end || null,
    windowStats: grokLocalUsage7d.value
  }
})
// Monthly used/limit % from billing probe (used_percent or derived from cents).
const grokMonthlyBillingBar = computed((): GrokQuotaBarInfo | null => {
  const billing = grokBilling.value
  if (!billing) return null
  let utilization: number | null = null
  if (billing.used_percent != null && Number.isFinite(billing.used_percent)) {
    utilization = billing.used_percent
  } else if (
    billing.monthly_limit_cents != null &&
    billing.monthly_limit_cents > 0 &&
    billing.used_cents != null
  ) {
    utilization = (billing.used_cents / billing.monthly_limit_cents) * 100
  }
  if (utilization == null) return null
  // Avoid duplicating the weekly bar when period_type is weekly-only without monthly.
  if (billing.period_type?.toLowerCase() === 'weekly' && billing.monthly_limit_cents == null) {
    return null
  }
  return {
    utilization: Math.min(100, Math.max(0, utilization)),
    resetsAt: billing.billing_period_end || billing.period_end || null,
    windowStats: grokLocalUsageMonthly.value
  }
})
const formatGrokMoney = (value?: number | null) => {
  if (value == null || Number.isNaN(value)) return '0'
  if (value >= 1000) return formatCompactNumber(value)
  if (value >= 100) return value.toFixed(0)
  if (value >= 10) return value.toFixed(1)
  return value.toFixed(2)
}
// Prepaid chip only when there is a positive prepaid balance.
// Used/limit only when monthly limit is a positive number (0 means unlimited / unset).
const grokPrepaidMoneyLine = computed(() => {
  const billing = grokBilling.value
  if (!billing) return null
  const prepaid = billing.prepaid_balance
  const showPrepaid = prepaid != null && Number.isFinite(prepaid) && prepaid > 0
  const limitRaw =
    billing.monthly_limit != null
      ? billing.monthly_limit
      : billing.monthly_limit_cents != null
        ? billing.monthly_limit_cents / 100
        : null
  const showUsedLimit = limitRaw != null && Number.isFinite(limitRaw) && limitRaw > 0
  if (!showPrepaid && !showUsedLimit) return null
  const used =
    billing.monthly_used != null
      ? billing.monthly_used
      : billing.used_cents != null
        ? billing.used_cents / 100
        : 0
  return {
    showPrepaid,
    showUsedLimit,
    prepaid: showPrepaid ? formatGrokMoney(prepaid) : null,
    used: showUsedLimit ? formatGrokMoney(used) : null,
    limit: showUsedLimit ? formatGrokMoney(limitRaw) : null
  }
})
const grokPlanLabelIsFree = (value: string) => value.includes('free') || value.includes('basic')
const grokPlanLabelIsPaid = (value: string) => {
  return value !== '' && !grokPlanLabelIsFree(value) && !value.includes('unknown')
}
const grokIsFree = computed(() => {
  if (props.account.platform !== 'grok' || props.account.type !== 'oauth') return false
  const billing = grokBilling.value
  const plan = (billing?.plan || '').trim().toLowerCase()
  const tier = (usageInfo.value?.subscription_tier || '').trim().toLowerCase()
  const entitlement = (usageInfo.value?.grok_entitlement_status || '').toLowerCase()
  if (grokPlanLabelIsFree(tier)) return true
  if (grokPlanLabelIsPaid(tier)) return false
  if (
    billing?.usage_percent != null ||
    billing?.used_percent != null ||
    (billing?.monthly_limit_cents != null && billing.monthly_limit_cents > 0)
  ) return false
  if (grokPlanLabelIsPaid(plan)) return false
  if (
    grokPlanLabelIsFree(plan) ||
    grokPlanLabelIsFree(entitlement)
  ) return true
  return billing != null
})
const grokFreeQuotaUsage = computed(() => usageInfo.value?.grok_local_usage_24h || null)
const grokFreeTokenBar = computed(() => {
  if (!grokIsFree.value || !grokFreeQuotaUsage.value) return null
  const limit = usageInfo.value?.grok_free_token_limit
  if (typeof limit !== 'number' || limit <= 0) return null
  const used = Math.max(0, grokFreeQuotaUsage.value.tokens || 0)
  return { utilization: Math.min(100, (used / limit) * 100), limit }
})
const grokQuotaUnknown = computed(() => {
  if (props.account.platform !== 'grok') return false
  if (grokIsFree.value) {
    return !grokFreeTokenBar.value
  }
  if (grokWeeklyBillingBar.value || grokMonthlyBillingBar.value || grokPrepaidMoneyLine.value) {
    return false
  }
  return usageInfo.value?.grok_quota_snapshot_state !== 'observed'
})
const grokQuotaUnknownLabel = computed(() => {
  return usageInfo.value?.grok_quota_snapshot_state === 'no_headers'
    ? t('admin.accounts.usageWindow.grokNoHeaders')
    : t('admin.accounts.usageWindow.grokUnknown')
})
const grokRetryAfterLabel = computed(() => {
  const seconds = usageInfo.value?.grok_retry_after_seconds
  if (seconds == null || seconds <= 0) return null
  if (seconds < 60) return `${seconds}s`
  const minutes = Math.ceil(seconds / 60)
  return `${minutes}m`
})

// 账户类型显示标签
const antigravityTierLabel = computed(() => {
  switch (antigravityTier.value) {
    case 'free-tier':
      return t('admin.accounts.tier.free')
    case 'g1-pro-tier':
      return t('admin.accounts.tier.pro')
    case 'g1-ultra-tier':
      return t('admin.accounts.tier.ultra')
    default:
      return null
  }
})

// 账户类型徽章样式
const antigravityTierClass = computed(() => {
  switch (antigravityTier.value) {
    case 'free-tier':
      return 'bg-gray-100 text-gray-600 dark:bg-gray-700 dark:text-gray-300'
    case 'g1-pro-tier':
      return 'bg-blue-100 text-blue-600 dark:bg-blue-900/40 dark:text-blue-300'
    case 'g1-ultra-tier':
      return 'bg-purple-100 text-purple-600 dark:bg-purple-900/40 dark:text-purple-300'
    default:
      return ''
  }
})

// 检测账户是否有不合格状态（ineligibleTiers）
const hasIneligibleTiers = computed(() => {
  const extra = props.account.extra as Record<string, unknown> | undefined
  if (!extra) return false

  const loadCodeAssist = extra.load_code_assist as Record<string, unknown> | undefined
  if (!loadCodeAssist) return false

  const ineligibleTiers = loadCodeAssist.ineligibleTiers as unknown[] | undefined
  return Array.isArray(ineligibleTiers) && ineligibleTiers.length > 0
})

// Antigravity 403 forbidden 状态
const isForbidden = computed(() => !!usageInfo.value?.is_forbidden)
const forbiddenType = computed(() => usageInfo.value?.forbidden_type || 'forbidden')
const validationURL = computed(() => usageInfo.value?.validation_url || '')

// 需要重新授权（401）
const needsReauth = computed(() => !!usageInfo.value?.needs_reauth)

// 降级错误标签（rate_limited / network_error）
const usageErrorLabel = computed(() => {
  const code = usageInfo.value?.error_code
  if (code === 'rate_limited') return t('admin.accounts.rateLimited')
  return t('admin.accounts.usageError')
})

const forbiddenLabel = computed(() => {
  switch (forbiddenType.value) {
    case 'validation':
      return t('admin.accounts.forbiddenValidation')
    case 'violation':
      return t('admin.accounts.forbiddenViolation')
    default:
      return t('admin.accounts.forbidden')
  }
})

const forbiddenBadgeClass = computed(() => {
  if (forbiddenType.value === 'validation') {
    return 'bg-yellow-100 text-yellow-700 dark:bg-yellow-900/40 dark:text-yellow-300'
  }
  return 'bg-red-100 text-red-700 dark:bg-red-900/40 dark:text-red-300'
})

const linkCopied = ref(false)
const copyValidationURL = async () => {
  if (!validationURL.value) return
  try {
    await navigator.clipboard.writeText(validationURL.value)
    linkCopied.value = true
    setTimeout(() => { linkCopied.value = false }, 2000)
  } catch {
    // fallback: ignore
  }
}

const isAnthropicOAuthOrSetupToken = computed(() => {
  return props.account.platform === 'anthropic' && (props.account.type === 'oauth' || props.account.type === 'setup-token')
})

const requestParentBatchUsage = (options?: { force?: boolean }) => {
  if (!isBatchManaged.value || !shouldFetchUsage.value) return
  props.requestBatchedUsage?.(props.account, options)
}

const syncManagedUsageState = () => {
  if (!isBatchManaged.value) return
  usageInfo.value = props.batchedUsage ?? null
  error.value = props.batchedUsageError ?? null
  loading.value = props.batchedUsageLoading === true
}

const loadUsage = async (options?: { source?: 'passive' | 'active'; bypassCache?: boolean }) => {
  if (!shouldFetchUsage.value) return
  if (isBatchManaged.value) {
    requestParentBatchUsage({ force: options?.bypassCache === true })
    return
  }

  // Check cache
  if (!options?.bypassCache) {
    const cached = _usageCache.get(props.account.id)
    if (cached && Date.now() - cached.ts < USAGE_CACHE_TTL) {
      usageInfo.value = cached.data
      loading.value = false
      return
    }
  }

  loading.value = true
  error.value = null

  try {
		const fetchFn = () => options?.source
			? adminAPI.accounts.getUsage(props.account.id, options.source, options.bypassCache === true)
			: adminAPI.accounts.getUsage(props.account.id)
    const result = await enqueueUsageRequest(props.account, fetchFn)
    if (!unmounted.value) {
      usageInfo.value = result
      _usageCache.set(props.account.id, { data: result, ts: Date.now() })
    }
  } catch (e: any) {
    if (!unmounted.value) {
      error.value = t('common.error')
      console.error('Failed to load usage:', e)
    }
  } finally {
    if (!unmounted.value) loading.value = false
  }
}

const flushPendingAutoLoad = () => {
  if (!pendingAutoLoad.value) return
  const source = pendingAutoLoadSource.value
  pendingAutoLoad.value = false
  pendingAutoLoadSource.value = undefined
  loadUsage({ source }).catch((e) => {
    console.error('Failed to load deferred usage:', e)
  })
}

const requestAutoLoad = (source?: 'passive' | 'active') => {
  if (!shouldFetchUsage.value) return
  if (shouldLazyLoadOnMobile.value && !hasEnteredViewport.value) {
    pendingAutoLoad.value = true
    pendingAutoLoadSource.value = source
    return
  }
  loadUsage({ source }).catch((e) => {
    console.error('Failed to auto load usage:', e)
  })
}

const detachVisibilityObserver = () => {
  visibilityObserver?.disconnect()
  visibilityObserver = null
}

const attachVisibilityObserver = () => {
  detachVisibilityObserver()
  if (!shouldLazyLoadOnMobile.value || hasEnteredViewport.value) return
  if (typeof window === 'undefined' || typeof IntersectionObserver === 'undefined') {
    hasEnteredViewport.value = true
    flushPendingAutoLoad()
    return
  }
  if (!rootRef.value) return

  visibilityObserver = new IntersectionObserver((entries) => {
    if (!entries.some((entry) => entry.isIntersecting)) return
    hasEnteredViewport.value = true
    detachVisibilityObserver()
    flushPendingAutoLoad()
  }, {
    root: null,
    rootMargin: '200px 0px',
    threshold: 0.01
  })
  visibilityObserver.observe(rootRef.value)
}

const loadActiveUsage = async () => {
  activeQueryLoading.value = true
  try {
    const result = await adminAPI.accounts.getUsage(props.account.id, 'active', true)
    usageInfo.value = result
    // 批量托管模式下同步回父级，避免下一次父级重渲染用旧快照覆盖刚刷新的结果。
    emit('usage-loaded', result)
    // CodeBuddy 的额度快照由后端探针写入 account.extra（卡片按 extra 渲染），
    // usage 返回体只承载探测结果本身；刷新后重取一次账号详情把新快照推回列表行。
    if (props.account.platform === 'codebuddy') {
      try {
        const fresh = await adminAPI.accounts.getById(props.account.id)
        emit('account-updated', fresh)
      } catch (refreshError) {
        console.error('Failed to refresh codebuddy credit snapshot:', refreshError)
      }
    }
  } catch (e: any) {
    console.error('Failed to load active usage:', e)
  } finally {
    activeQueryLoading.value = false
  }
}

const loadBalanceProbe = async () => {
  balanceProbeLoading.value = true
  try {
    const result = await adminAPI.accounts.getUsage(props.account.id, 'balance-probe', true)
    usageInfo.value = result
    if (result.balance_probe) {
      emit('account-updated', {
        ...props.account,
        extra: { ...props.account.extra, balance_probe_snapshot: result.balance_probe }
      })
    }
    emit('usage-loaded', result)
  } catch (e: any) {
    console.error('Failed to load balance probe:', e)
  } finally {
    balanceProbeLoading.value = false
  }
}

// The probe persists upstream quota state; refresh this cell so its compact
// bars and entitlement status reflect the newly observed snapshot.
const handleGrokProbed = async () => {
  await loadUsage({ source: 'active', bypassCache: true })
}

// ===== API Key quota progress bars =====

interface QuotaBarInfo {
  utilization: number
  resetsAt: string | null
}

const makeQuotaBar = (
  used: number,
  limit: number,
  startKey?: string
): QuotaBarInfo => {
  const utilization = limit > 0 ? (used / limit) * 100 : 0
  let resetsAt: string | null = null
  if (startKey) {
    const extra = props.account.extra as Record<string, unknown> | undefined
    const isDaily = startKey.includes('daily')
    const mode = isDaily
      ? (extra?.quota_daily_reset_mode as string) || 'rolling'
      : (extra?.quota_weekly_reset_mode as string) || 'rolling'

    if (mode === 'fixed') {
      // Use pre-computed next reset time for fixed mode
      const resetAtKey = isDaily ? 'quota_daily_reset_at' : 'quota_weekly_reset_at'
      resetsAt = (extra?.[resetAtKey] as string) || null
    } else {
      // Rolling mode: compute from start + period
      const startStr = extra?.[startKey] as string | undefined
      if (startStr) {
        const startDate = new Date(startStr)
        const periodMs = isDaily ? 24 * 60 * 60 * 1000 : 7 * 24 * 60 * 60 * 1000
        resetsAt = new Date(startDate.getTime() + periodMs).toISOString()
      }
    }
  }
  return { utilization, resetsAt }
}

const hasApiKeyQuota = computed(() => {
  if (!supportsAccountQuota(props.account.type)) return false
  return (
    (props.account.quota_daily_limit ?? 0) > 0 ||
    (props.account.quota_weekly_limit ?? 0) > 0 ||
    (props.account.quota_limit ?? 0) > 0
  )
})

const quotaDailyBar = computed((): QuotaBarInfo | null => {
  const limit = props.account.quota_daily_limit ?? 0
  if (limit <= 0) return null
  return makeQuotaBar(props.account.quota_daily_used ?? 0, limit, 'quota_daily_start')
})

const quotaWeeklyBar = computed((): QuotaBarInfo | null => {
  const limit = props.account.quota_weekly_limit ?? 0
  if (limit <= 0) return null
  return makeQuotaBar(props.account.quota_weekly_used ?? 0, limit, 'quota_weekly_start')
})

const quotaTotalBar = computed((): QuotaBarInfo | null => {
  const limit = props.account.quota_limit ?? 0
  if (limit <= 0) return null
  return makeQuotaBar(props.account.quota_used ?? 0, limit)
})

const handleQuotaResetAccountUpdated = (account: Account) => {
  emit('account-updated', account)
}

const handleOllamaCloudUsageUpdated = (state: NonNullable<Account['ollama_cloud_usage']>) => {
  emit('account-updated', { ...props.account, ollama_cloud_usage: state })
}

// ===== Key account today stats formatters =====

const formatKeyRequests = computed(() => {
  if (!props.todayStats) return ''
  return formatCompactNumber(props.todayStats.requests, { allowBillions: false })
})

const formatKeyTokens = computed(() => {
  if (!props.todayStats) return ''
  return formatCompactNumber(props.todayStats.tokens)
})

const formatKeyCost = computed(() => {
  if (!props.todayStats) return '0.00'
  return props.todayStats.cost.toFixed(2)
})

const formatKeyUserCost = computed(() => {
  if (!props.todayStats || props.todayStats.user_cost == null) return '0.00'
  return props.todayStats.user_cost.toFixed(2)
})

onMounted(() => {
  if (typeof window !== 'undefined') {
    desktopViewportMediaQuery = window.matchMedia(desktopViewportQuery)
    isDesktopViewport.value = desktopViewportMediaQuery.matches
    desktopViewportListener = (event: MediaQueryListEvent) => {
      isDesktopViewport.value = event.matches
    }
    if (typeof desktopViewportMediaQuery.addEventListener === 'function') {
      desktopViewportMediaQuery.addEventListener('change', desktopViewportListener)
    } else {
      desktopViewportMediaQuery.addListener(desktopViewportListener)
    }
  }

  if (isBatchManaged.value) {
    syncManagedUsageState()
    requestParentBatchUsage()
    return
  }

  if (!shouldAutoLoadUsageOnMount.value) return
  const source = isAnthropicOAuthOrSetupToken.value ? 'passive' : undefined
  requestAutoLoad(source)
})

watch(
  () => [props.batchedUsage, props.batchedUsageError, props.batchedUsageLoading, isBatchManaged.value] as const,
  () => {
    syncManagedUsageState()
  },
  { immediate: true, deep: true }
)

watch(isBatchManaged, (managed, wasManaged) => {
  if (managed && !wasManaged) {
    syncManagedUsageState()
    requestParentBatchUsage()
  }
})

watch(
  () => [props.account.id, props.account.platform, props.account.type, isBatchManaged.value] as const,
  ([accountID, platform, accountType, managed], [previousAccountID, previousPlatform, previousAccountType]) => {
    if (
      accountID === previousAccountID &&
      platform === previousPlatform &&
      accountType === previousAccountType
    ) {
      return
    }
    if (!managed || !shouldFetchUsage.value) return
    syncManagedUsageState()
    requestParentBatchUsage()
  },
  { flush: 'post' }
)

watch(openAIUsageRefreshKey, (nextKey, prevKey) => {
  if (!prevKey || nextKey === prevKey) return
  if (props.account.platform !== 'openai' || props.account.type !== 'oauth') return

  if (isBatchManaged.value) {
    requestParentBatchUsage({ force: true })
    return
  }

  _usageCache.delete(props.account.id)
  requestAutoLoad()
})

watch(
  () => props.manualRefreshToken,
  (nextToken, prevToken) => {
    if (nextToken === prevToken) return
    if (!shouldFetchUsage.value) return

    if (isBatchManaged.value) {
      requestParentBatchUsage({ force: true })
      return
    }

    const source = isAnthropicOAuthOrSetupToken.value ? 'passive' : undefined
    _usageCache.delete(props.account.id)
    loadUsage({ source, bypassCache: true }).catch((e) => {
      console.error('Failed to refresh usage after manual refresh:', e)
    })
  }
)

watch(
  [rootRef, shouldLazyLoadOnMobile],
  () => {
    if (shouldLazyLoadOnMobile.value) {
      attachVisibilityObserver()
      return
    }
    detachVisibilityObserver()
  },
  { immediate: true, flush: 'post' }
)

watch(isDesktopViewport, (isDesktop) => {
  if (isDesktop) {
    detachVisibilityObserver()
    hasEnteredViewport.value = true
    flushPendingAutoLoad()
    return
  }
  hasEnteredViewport.value = false
  attachVisibilityObserver()
})

onUnmounted(() => {
  detachVisibilityObserver()
  if (desktopViewportMediaQuery && desktopViewportListener) {
    if (typeof desktopViewportMediaQuery.removeEventListener === 'function') {
      desktopViewportMediaQuery.removeEventListener('change', desktopViewportListener)
    } else {
      desktopViewportMediaQuery.removeListener(desktopViewportListener)
    }
  }
  desktopViewportListener = null
  desktopViewportMediaQuery = null
})
</script>
