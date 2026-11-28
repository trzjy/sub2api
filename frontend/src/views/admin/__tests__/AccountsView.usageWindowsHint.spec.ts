import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

import AccountsView from '../AccountsView.vue'

// isDesktopViewport 在 AccountsView 模块求值时读取 matchMedia，必须在 import 前就位。
vi.hoisted(() => {
  Object.defineProperty(window, 'matchMedia', {
    writable: true,
    value: (query: string) => ({
      matches: true,
      media: query,
      onchange: null,
      addListener: () => {},
      removeListener: () => {},
      addEventListener: () => {},
      removeEventListener: () => {},
      dispatchEvent: () => true
    })
  })
})

const autoRefreshCallbacks: Array<{ cb: () => unknown; interval: number }> = []

vi.mock('@vueuse/core', async () => {
  const actual = await vi.importActual<typeof import('@vueuse/core')>('@vueuse/core')
  return {
    ...actual,
    useIntervalFn: vi.fn((cb: () => unknown, interval: number) => {
      autoRefreshCallbacks.push({ cb, interval })
      return { pause: vi.fn(), resume: vi.fn() }
    })
  }
})

const {
  listAccounts,
  listWithEtag,
  getBatchTodayStats,
  getBatchUsage,
  getAllProxies,
  getAllGroups
} = vi.hoisted(() => ({
  listAccounts: vi.fn(),
  listWithEtag: vi.fn(),
  getBatchTodayStats: vi.fn(),
  getBatchUsage: vi.fn(),
  getAllProxies: vi.fn(),
  getAllGroups: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      list: listAccounts,
      listWithEtag,
      getBatchTodayStats,
      getBatchUsage,
      getUpstreamBillingProbeSettings: vi.fn().mockResolvedValue({ enabled: true, interval_minutes: 30 }),
      delete: vi.fn(),
      batchClearError: vi.fn(),
      batchRefresh: vi.fn(),
      toggleSchedulable: vi.fn()
    },
    proxies: {
      getAll: getAllProxies
    },
    groups: {
      getAll: getAllGroups
    }
  }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    showError: vi.fn(),
    showSuccess: vi.fn(),
    showInfo: vi.fn()
  })
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({
    token: 'test-token'
  })
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

// Render the per-column header slots so we can assert the usage-window header hint.
const DataTableStub = {
  props: ['columns', 'data'],
  template: `
    <div data-test="data-table">
      <template v-for="column in columns" :key="column.key">
        <div v-if="column.key === 'usage'" data-test="usage-header">
          <slot :name="'header-' + column.key" :column="column" />
        </div>
        <div v-if="column.key === 'upstream_billing_rate'" data-test="upstream-billing-header">
          <slot :name="'header-' + column.key" :column="column" />
        </div>
      </template>
      <div v-for="row in data" :key="row.id">
        <div data-test="account-rate"><slot name="cell-rate_multiplier" :row="row" /></div>
        <slot name="cell-usage" :row="row" />
      </div>
    </div>
  `
}

// Expose the content passed to HelpTooltip without dealing with its <Teleport>.
const HelpTooltipStub = {
  props: ['content', 'widthClass'],
  template: '<span data-test="usage-windows-hint">{{ content }}</span>'
}

// Expose the manual-refresh token handed to each usage cell so the auto-refresh
// path can be asserted without rendering the real cell.
const UsageCellStub = {
  props: ['account', 'todayStats', 'manualRefreshToken', 'batchedUsage', 'batchedUsageError', 'requestBatchedUsage'],
  template: `<div data-test="usage-cell"
    :data-refresh-token="manualRefreshToken"
    :data-usage="batchedUsage && batchedUsage.devin_usage ? String(batchedUsage.devin_usage.daily_remaining_percent) : 'none'"
    :data-usage-error="batchedUsageError || ''"></div>`
}

function mountView() {
  return mount(AccountsView, {
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        TablePageLayout: {
          template: '<div><slot name="filters" /><slot name="table" /><slot name="pagination" /></div>'
        },
        DataTable: DataTableStub,
        HelpTooltip: HelpTooltipStub,
        Pagination: true,
        ConfirmDialog: true,
        AccountTableActions: { template: '<div><slot name="beforeCreate" /><slot name="after" /></div>' },
        AccountTableFilters: {
          props: ['groups'],
          template: '<div data-test="account-filters" :data-group-count="groups.length"></div>'
        },
        AccountBulkActionsBar: true,
        AccountActionMenu: true,
        ImportDataModal: true,
        ReAuthAccountModal: true,
        AccountTestModal: true,
        AccountStatsModal: true,
        ScheduledTestsPanel: true,
        SyncFromCrsModal: true,
        TempUnschedStatusModal: true,
        ErrorPassthroughRulesModal: true,
        TLSFingerprintProfilesModal: true,
        CreateAccountModal: true,
        EditAccountModal: true,
        BulkEditAccountModal: true,
        PlatformTypeBadge: true,
        AccountCapacityCell: true,
        AccountStatusIndicator: true,
        AccountTodayStatsCell: true,
        AccountGroupsCell: true,
        AccountUsageCell: UsageCellStub,
        Icon: true
      }
    }
  })
}

describe('admin AccountsView usage windows hint', () => {
  beforeEach(() => {
    localStorage.clear()
    autoRefreshCallbacks.length = 0
    Object.defineProperty(window, 'matchMedia', {
      writable: true,
      value: vi.fn().mockImplementation((query: string) => ({
        matches: true,
        media: query,
        onchange: null,
        addListener: vi.fn(),
        removeListener: vi.fn(),
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
        dispatchEvent: vi.fn()
      }))
    })

    listAccounts.mockReset()
    listWithEtag.mockReset()
    getBatchTodayStats.mockReset()
    getBatchUsage.mockReset()
    getBatchUsage.mockResolvedValue({ usage: {}, errors: {} })
    getAllProxies.mockReset()
    getAllGroups.mockReset()

    listAccounts.mockResolvedValue({
      items: [],
      total: 0,
      page: 1,
      page_size: 20,
      pages: 0
    })
    listWithEtag.mockResolvedValue({
      notModified: true,
      etag: null,
      data: null
    })
    getBatchTodayStats.mockResolvedValue({ stats: {} })
    getAllProxies.mockResolvedValue([])
    getAllGroups.mockResolvedValue([])
  })

  it('keeps groups available when loading proxies fails', async () => {
    getAllProxies.mockRejectedValue(new Error('proxy service unavailable'))
    getAllGroups.mockResolvedValue([{ id: 7, name: 'production' }])

    const wrapper = mountView()
    await flushPromises()

    expect(wrapper.get('[data-test="account-filters"]').attributes('data-group-count')).toBe('1')
  })

  it('renders an explanatory tooltip next to the usage windows column header', async () => {
    const wrapper = mountView()
    await flushPromises()

    const header = wrapper.find('[data-test="usage-header"]')
    expect(header.exists()).toBe(true)
    // Column label is still shown alongside the help icon.
    expect(header.text()).toContain('admin.accounts.columns.usageWindows')

    const hint = wrapper.find('[data-test="usage-windows-hint"]')
    expect(hint.exists()).toBe(true)
    expect(hint.text()).toBe('admin.accounts.usageWindowsHint')
  })

  it('keeps Ollama Cloud in the single usage column and ignores legacy column preferences', async () => {
    localStorage.setItem('account-hidden-columns', JSON.stringify(['ollama_cloud_usage']))
    const wrapper = mountView()
    await flushPromises()

    const columns = wrapper.getComponent(DataTableStub).props('columns') as Array<{ key: string }>
    expect(columns.filter(column => column.key === 'usage')).toHaveLength(1)
    expect(columns.some(column => column.key === 'ollama_cloud_usage')).toBe(false)
  })

  it('renders the upstream billing trust warning next to the declared-rate column', async () => {
    const wrapper = mountView()
    await flushPromises()

    const header = wrapper.find('[data-test="upstream-billing-header"]')
    expect(header.exists()).toBe(true)
    expect(header.text()).toContain('admin.accounts.columns.upstreamBillingRate')
    expect(wrapper.findAll('[data-test="usage-windows-hint"]').some(node =>
      node.text() === 'admin.accounts.upstreamBilling.trustWarning'
    )).toBe(true)
    const columns = wrapper.getComponent(DataTableStub).props('columns') as Array<{ key: string; sortable: boolean }>
    expect(columns.find(column => column.key === 'upstream_billing_rate')?.sortable).toBe(true)
  })

  it('per-account usage failure keeps the last successful snapshot instead of wiping it', async () => {
    listAccounts.mockResolvedValue({
      items: [{
        id: 992,
        name: 'devin-992',
        platform: 'devin',
        type: 'apikey',
        status: 'active',
        schedulable: true,
        created_at: '2026-11-28T00:00:00Z',
        updated_at: '2026-11-28T00:00:00Z'
      }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1
    })
    getBatchUsage.mockResolvedValueOnce({
      usage: {
        '992': {
          source: 'active',
          devin_usage: { daily_remaining_percent: 40, weekly_remaining_percent: 60 }
        }
      },
      errors: {}
    })
    const wrapper = mountView()
    await flushPromises()
    const cell = wrapper.getComponent(UsageCellStub)
    const requestUsage = cell.props('requestBatchedUsage') as (account: unknown, opts?: unknown) => void

    requestUsage({ id: 992, platform: 'devin', type: 'apikey' })
    await new Promise((resolve) => setTimeout(resolve, 0))
    await flushPromises()
    expect(wrapper.get('[data-test="usage-cell"]').attributes('data-usage')).toBe('40')

    // 上游查询失败：后端只给 errors，不给 usage；旧成功快照必须保留。
    getBatchUsage.mockResolvedValueOnce({
      usage: { '992': null },
      errors: { '992': 'devin status query failed' }
    })
    requestUsage({ id: 992, platform: 'devin', type: 'apikey' }, { force: true })
    await new Promise((resolve) => setTimeout(resolve, 0))
    await flushPromises()

    const usageCell = wrapper.get('[data-test="usage-cell"]')
    expect(usageCell.attributes('data-usage')).toBe('40')
    expect(usageCell.attributes('data-usage-error')).toBe('devin status query failed')
  })

  it('auto refresh also advances the usage refresh token so Devin batch quota is refetched', async () => {
    localStorage.setItem(
      'account-auto-refresh',
      JSON.stringify({ enabled: true, interval_seconds: 5 })
    )
    listAccounts.mockResolvedValue({
      items: [{
        id: 992,
        name: 'devin-992',
        platform: 'devin',
        type: 'apikey',
        status: 'active',
        schedulable: true,
        created_at: '2026-11-28T00:00:00Z',
        updated_at: '2026-11-28T00:00:00Z'
      }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1
    })
    listWithEtag.mockResolvedValue({
      notModified: false,
      etag: 'etag-1',
      data: {
        items: [{
          id: 992,
          name: 'devin-992',
          platform: 'devin',
          type: 'apikey',
          status: 'active',
          schedulable: true,
          created_at: '2026-11-28T00:00:00Z',
          updated_at: '2026-11-28T00:00:00Z'
        }],
        total: 1,
        page: 1,
        page_size: 20,
        pages: 1
      }
    })

    const wrapper = mountView()
    await flushPromises()
    const tokenBefore = Number(wrapper.get('[data-test="usage-cell"]').attributes('data-refresh-token'))

    const tick = autoRefreshCallbacks.find((entry) => entry.interval === 1000)
    expect(tick).toBeDefined()
    // Countdown starts at 5s; 6 one-second ticks cross zero and trigger the refresh.
    for (let i = 0; i < 6; i += 1) {
      await tick!.cb()
      await flushPromises()
    }

    const tokenAfter = Number(wrapper.get('[data-test="usage-cell"]').attributes('data-refresh-token'))
    expect(tokenAfter).toBeGreaterThan(tokenBefore)
  })

  it('shows account multipliers with enough precision to match declared rates', async () => {
    listAccounts.mockResolvedValueOnce({
      items: [{
        id: 7,
        name: 'precision-account',
        platform: 'gemini',
        type: 'apikey',
        status: 'active',
        schedulable: true,
        rate_multiplier: 0.065,
        extra: {
          upstream_billing_probe_enabled: true,
          upstream_billing_rate_sync_enabled: true
        },
        created_at: '2026-07-13T00:00:00Z',
        updated_at: '2026-07-13T00:00:00Z'
      }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1
    })

    const wrapper = mountView()
    await flushPromises()

    expect(wrapper.get('[data-test="account-rate"]').text()).toBe('0.065x')
    const indicator = wrapper.get('[data-testid="account-rate-sync-indicator"]')
    expect(indicator.attributes('title')).toBe('admin.accounts.upstreamBilling.syncedRateTooltip')
  })
})
