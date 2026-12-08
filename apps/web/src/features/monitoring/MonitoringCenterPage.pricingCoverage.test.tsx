import type { ReactNode } from 'react';
import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MonitoringCenterPage } from './MonitoringCenterPage';

(
  globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }
).IS_REACT_ACT_ENVIRONMENT = true;

const mocks = vi.hoisted(() => ({
  coverage: {
    scope: 'time_range' as const,
    mode: 'mixed' as const,
    raw_complete: true,
    core_aggregate_used: true,
    raw_event_count: 10,
    raw_deleted_event_count: 0,
    min_deleted_timestamp_ms: 0,
    max_deleted_timestamp_ms: 0,
    fidelity_limitations: ['pricing_metrics_unavailable'],
    pricing_unavailable: true,
    pricing_degraded_reason: 'model_identity_mismatch',
    pricing_degraded_detail: 'core_models=[gpt-5.6-sol-tw] pricing_models=[gpt-5.6-sol]',
    pricing_affected_from_ms: Date.UTC(2026, 6, 2, 1, 0, 0),
    pricing_affected_to_ms: Date.UTC(2026, 6, 2, 2, 0, 0),
    pricing_affected_models: ['gpt-5.6-sol', 'gpt-5.6-sol-tw'],
  },
}));

vi.mock('react-router-dom', () => ({
  Link: ({ children, to }: { children?: ReactNode; to?: string }) => (
    <a href={typeof to === 'string' ? to : ''}>{children}</a>
  ),
  useLocation: () => ({ pathname: '/monitoring', search: '', hash: '', state: null, key: 'test' }),
}));

vi.mock('react-i18next', () => ({
  initReactI18next: { type: '3rdParty', init: () => {} },
  useTranslation: () => ({
    t: (key: string) => key,
    i18n: { language: 'en' },
  }),
}));

vi.mock('@/stores', () => ({
  useAuthStore: (selector: (state: Record<string, unknown>) => unknown) =>
    selector({
      apiBase: 'http://cpa-a.local:8317',
      managementKey: 'manager-key-a',
      connectionStatus: 'connected',
    }),
  useConfigStore: (selector: (state: Record<string, unknown>) => unknown) =>
    selector({ config: {} }),
  useNotificationStore: (selector: (state: Record<string, unknown>) => unknown) =>
    selector({ showNotification: vi.fn(), showConfirmation: vi.fn() }),
  useQuotaStore: (selector: (state: Record<string, unknown>) => unknown) =>
    selector({
      antigravityQuota: {},
      claudeQuota: {},
      codexQuota: {},
      devinQuota: {},
      kimiQuota: {},
      xaiQuota: {},
      setAntigravityQuota: vi.fn(),
      setClaudeQuota: vi.fn(),
      setCodexQuota: vi.fn(),
      setDevinQuota: vi.fn(),
      setKimiQuota: vi.fn(),
      setXaiQuota: vi.fn(),
    }),
}));

vi.mock('@/stores/useUsageHeaderSnapshotStore', () => ({
  useUsageHeaderSnapshotStore: (selector: (state: Record<string, unknown>) => unknown) =>
    selector({ items: [], generatedAtMs: 0 }),
}));

vi.mock('@/features/monitoring/hooks/useHeaderSnapshotsLoader', () => ({
  useHeaderSnapshotsLoader: () => vi.fn(async () => undefined),
}));

vi.mock('@/hooks/useHeaderRefresh', () => ({
  useHeaderRefresh: vi.fn(),
}));

vi.mock('@/hooks/useInterval', () => ({
  useInterval: vi.fn(),
}));

vi.mock('@/hooks/useRequestMonitoringAvailability', () => ({
  useRequestMonitoringAvailability: () => ({
    checking: false,
    available: true,
    serviceBase: 'http://manager.local:8318',
    modelPricesAvailable: true,
    reason: '',
  }),
}));

vi.mock('@/components/common/PageTransitionLayer', () => ({
  usePageTransitionLayer: () => null,
}));

vi.mock('@/components/common/useDatabaseMaintenance', () => ({
  useDatabaseMaintenance: () => ({ status: null }),
}));

vi.mock('@/features/monitoring/hooks/useUsageData', () => ({
  useUsageData: () => ({
    loading: false,
    error: '',
    modelPrices: {
      'gpt-5': { prompt: 10, completion: 20, cache: 1 },
    },
    apiKeyAliases: {},
    loadApiKeyAliases: vi.fn(async () => undefined),
    exportUsage: vi.fn(),
    importUsage: vi.fn(),
    cancelUsageImport: vi.fn(),
  }),
}));

vi.mock('@/features/monitoring/hooks/useMonitoringData', () => {
  const accountRows = [
    {
      id: 'account-older',
      account: 'older@example.com',
      displayAccount: 'older@example.com',
      accountMasked: 'old***@example.com',
      authLabels: ['alpha'],
      authIndices: ['1'],
      channels: ['default'],
      totalCalls: 5,
      successCalls: 5,
      failureCalls: 0,
      successRate: 1,
      inputTokens: 100,
      outputTokens: 50,
      cachedTokens: 0,
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      totalTokens: 150,
      totalCost: 0,
      averageLatencyMs: 120,
      lastSeenAt: 1_780_000_000_000,
      recentPattern: [true],
      models: [
        {
          model: 'gpt-5',
          totalCalls: 5,
          successCalls: 5,
          failureCalls: 0,
          successRate: 1,
          inputTokens: 100,
          outputTokens: 50,
          cachedTokens: 0,
          cacheReadTokens: 0,
          cacheCreationTokens: 0,
          totalTokens: 150,
          totalCost: 0,
          lastSeenAt: 1_780_000_000_000,
        },
      ],
    },
  ];
  const apiKeyRows = [
    {
      id: 'hash-1',
      apiKeyHash: 'hash-1',
      apiKeyLabel: 'Team Key',
      apiKeyMasked: 'sk-...1',
      isUnknown: false,
      authLabels: ['alpha'],
      sourceLabels: ['alpha'],
      channels: ['default'],
      totalCalls: 5,
      successCalls: 5,
      failureCalls: 0,
      successRate: 1,
      inputTokens: 100,
      outputTokens: 50,
      cachedTokens: 0,
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      totalTokens: 150,
      totalCost: 0,
      averageLatencyMs: 120,
      lastSeenAt: 1_780_000_000_000,
      models: accountRows[0].models,
    },
  ];
  const filteredRows = [
    {
      id: 'evt-1',
      timestampMs: 1_780_000_000_000,
      timestampLabel: '12:00:00',
      model: 'gpt-5',
      requestedModel: 'gpt-5',
      resolvedModel: 'gpt-5',
      provider: 'openai',
      channel: 'default',
      channelHost: 'api.openai.com',
      source: 'alpha',
      sourceMasked: 'alpha',
      account: 'older@example.com',
      accountMasked: 'old***@example.com',
      apiKeyHash: 'hash-1',
      apiKeyLabel: 'Team Key',
      apiKeyMasked: 'sk-...1',
      authIndex: '1',
      failed: false,
      inputTokens: 100,
      outputTokens: 50,
      reasoningTokens: 0,
      cachedTokens: 0,
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      totalTokens: 150,
      totalCost: 0.42,
      latencyMs: 120,
      ttftMs: 50,
      headerTraceId: '',
      serviceTier: '',
      executorType: 'openai',
      statusCode: 200,
    },
  ];
  return {
    buildRealtimeMonitorRows: () => [],
    getRangeBounds: () => ({ startMs: 0, endMs: Date.now() }),
    useMonitoringData: () => ({
      loading: false,
      error: '',
      coverage: mocks.coverage,
      authFiles: [],
      channels: [],
      summary: {
        totalCalls: 5,
        successCalls: 5,
        failureCalls: 0,
        successRate: 1,
        inputTokens: 100,
        outputTokens: 50,
        reasoningTokens: 0,
        cachedTokens: 0,
        cacheReadTokens: 0,
        cacheCreationTokens: 0,
        totalTokens: 150,
        totalCost: 0,
        averageLatencyMs: 120,
        rpm30m: 0,
        tpm30m: 0,
        avgDailyRequests: 0,
        avgDailyTokens: 0,
        approxTasks: 0,
        approxTaskFailures: 0,
        approxTaskSuccessRate: 0,
        zeroTokenCalls: 0,
        zeroTokenModels: [],
      },
      metadata: {
        totalAuthFiles: 0,
        activeAuthFiles: 0,
        unavailableAuthFiles: 0,
        runtimeOnlyAuthFiles: 0,
        totalChannels: 0,
        enabledChannels: 0,
        configuredModels: 1,
        planTypes: [],
      },
      statusChips: [],
      timeline: [],
      timelineGranularity: 'hour' as const,
      hourlyDistribution: [],
      modelShareRows: [],
      channelRows: [],
      modelRows: [],
      failureSourceRows: [],
      taskBuckets: [],
      recentFailures: [],
      accountRows,
      apiKeyRows,
      filterOptions: {
        accountRows,
        apiKeyRows,
        providers: ['openai'],
        models: ['gpt-5'],
        channels: ['default'],
        headerTraceIds: [],
      },
      filteredRows,
      eventsHasMore: false,
      eventsLoadingMore: false,
      eventsRetentionLimited: false,
      eventsTotalCount: 1,
      eventsLoadedCount: 1,
      lastRefreshedAt: new Date(1_780_000_000_000),
      isTransitioningScope: false,
      hasPresentationSnapshot: true,
      refreshMeta: vi.fn(async () => undefined),
      loadMoreEvents: vi.fn(),
    }),
  };
});

const getText = (node: ReactTestInstance): string =>
  node.children
    .map((child) => {
      if (typeof child === 'string' || typeof child === 'number') return String(child);
      return getText(child);
    })
    .join('');

let renderer: ReactTestRenderer | null = null;

afterEach(async () => {
  if (renderer) {
    const active = renderer;
    renderer = null;
    await act(async () => {
      active.unmount();
    });
  }
});

describe('MonitoringCenterPage pricing coverage degradation', () => {
  it('replaces $0.00 KPI and table costs with unavailable markers across all tabs', async () => {
    await act(async () => {
      renderer = create(<MonitoringCenterPage />);
    });
    if (!renderer) throw new Error('renderer not created');

    const accountsText = getText(renderer.root);
    expect(accountsText).toContain('monitoring.pricing_degraded_title');
    expect(accountsText).toContain('usage_analytics.pricing_unavailable_short');
    expect(accountsText).toContain('—');
    expect(accountsText).not.toContain('$0.00');
    expect(accountsText).not.toContain('monitoring.estimated_cost_missing');

    const sortHeaders = renderer.root
      .findAllByType('th')
      .filter((th) => Boolean(th.props['aria-sort']));
    expect(
      sortHeaders.some((th) => getText(th).includes('monitoring.account_overview_col_cost'))
    ).toBe(false);

    const apiKeyTab = renderer.root
      .findAllByType('button')
      .find((button) => button.props.role === 'tab' && button.props.id?.endsWith('-apiKeys'));
    if (!apiKeyTab) throw new Error('API key tab button not found');
    await act(async () => {
      apiKeyTab.props.onClick();
    });
    const apiKeyText = getText(renderer.root);
    expect(apiKeyText).toContain('Team Key');
    expect(apiKeyText).toContain('—');
    expect(apiKeyText).not.toContain('$0.00');

    const realtimeTab = renderer.root
      .findAllByType('button')
      .find((button) => button.props.role === 'tab' && button.props.id?.endsWith('-realtime'));
    if (!realtimeTab) throw new Error('Realtime tab button not found');
    await act(async () => {
      realtimeTab.props.onClick();
    });
    const realtimeText = getText(renderer.root);
    expect(realtimeText).toContain('—');
    expect(realtimeText).not.toContain('$0.420');
    expect(realtimeText).not.toContain('$0.00');
  });
});
