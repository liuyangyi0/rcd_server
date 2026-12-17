import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, renderHook } from '@testing-library/react';
import { createElement, type ReactNode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { queryKeys } from '../api/queries';
import {
  eventInvalidatesManagementAudit,
  eventInvalidatesPoints,
  eventInvalidatesSessions,
  eventInvalidatesSourceEvents,
  nextReconnectDelayMs,
  SAMPLE_THROTTLE_MS,
  useEventStream,
} from './useEventStream';

class FakeEventSource {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  static instances: FakeEventSource[] = [];

  readonly url: string;
  readonly init?: EventSourceInit;
  readyState = FakeEventSource.CONNECTING;
  closed = false;
  onopen: ((event: Event) => void) | null = null;
  onerror: ((event: Event) => void) | null = null;
  onmessage: ((event: MessageEvent<string>) => void) | null = null;
  private listeners = new Map<string, Set<EventListener>>();

  constructor(url: string, init?: EventSourceInit) {
    this.url = url;
    this.init = init;
    FakeEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: EventListener): void {
    const set = this.listeners.get(type) ?? new Set<EventListener>();
    set.add(listener);
    this.listeners.set(type, set);
  }

  removeEventListener(type: string, listener: EventListener): void {
    this.listeners.get(type)?.delete(listener);
  }

  close(): void {
    this.closed = true;
    this.readyState = FakeEventSource.CLOSED;
  }

  emitOpen(): void {
    this.readyState = FakeEventSource.OPEN;
    this.onopen?.(new Event('open'));
  }

  emitError(nextReadyState = FakeEventSource.CLOSED): void {
    this.readyState = nextReadyState;
    this.onerror?.(new Event('error'));
  }

  emitNamedEvent(type: string, payload: Record<string, unknown> = {}): void {
    const event = new MessageEvent<string>(type, { data: JSON.stringify({ type, ...payload }) });
    for (const listener of this.listeners.get(type) ?? []) {
      listener(event);
    }
  }

  emitRawNamedEvent(type: string, payload: Record<string, unknown>): void {
    const event = new MessageEvent<string>(type, { data: JSON.stringify(payload) });
    for (const listener of this.listeners.get(type) ?? []) {
      listener(event);
    }
  }

  emitMalformedNamedEvent(type: string, raw: string): void {
    const event = new MessageEvent<string>(type, { data: raw });
    for (const listener of this.listeners.get(type) ?? []) {
      listener(event);
    }
  }

  hasListener(type: string): boolean {
    return (this.listeners.get(type)?.size ?? 0) > 0;
  }
}

afterEach(() => {
  FakeEventSource.instances = [];
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function createWrapper(client: QueryClient) {
  return ({ children }: { children: ReactNode }) => createElement(QueryClientProvider, { client }, children);
}

describe('point query invalidation', () => {
  it('refreshes points when route, catalog, sample, or connection quality changes', () => {
    for (const type of ['source.sample', 'source.status', 'catalog.changed', 'selection.changed', 'group.changed']) {
      expect(eventInvalidatesPoints(type), type).toBe(true);
    }
  });

  it('does not refresh the large point query for unrelated audit-only events', () => {
    expect(eventInvalidatesPoints('source.event')).toBe(false);
    expect(eventInvalidatesPoints('command.changed')).toBe(false);
  });

  it('does not turn high-frequency samples into SQLite history queries', () => {
    expect(eventInvalidatesSourceEvents('source.sample')).toBe(false);
    expect(eventInvalidatesManagementAudit('source.sample')).toBe(false);
    expect(eventInvalidatesSourceEvents('source.event')).toBe(true);
    expect(eventInvalidatesManagementAudit('management.audit')).toBe(true);
  });

  it('invalidates sessions when group, source status, catalog, or selection changes', () => {
    for (const type of ['group.changed', 'source.status', 'catalog.changed', 'session.changed', 'selection.changed']) {
      expect(eventInvalidatesSessions(type), type).toBe(true);
    }
    expect(eventInvalidatesSessions('source.sample')).toBe(false);
  });

  it('caps jittered reconnect backoff at 30 seconds', () => {
    expect(nextReconnectDelayMs(0, 0.5)).toBe(1_000);
    expect(nextReconnectDelayMs(1, 0.5)).toBe(2_000);
    expect(nextReconnectDelayMs(2, 0.5)).toBe(4_000);
    expect(nextReconnectDelayMs(10, 1)).toBe(30_000);
  });
});

describe('useEventStream lifecycle and named heartbeat', () => {
  it('handles named heartbeat events without invalidating queries and updates serverTime/lastLowerDataAt', () => {
    vi.stubGlobal('EventSource', FakeEventSource);
    const client = new QueryClient();
    const invalidateSpy = vi.spyOn(client, 'invalidateQueries').mockResolvedValue();

    const { result } = renderHook(() => useEventStream(), { wrapper: createWrapper(client) });
    const source = FakeEventSource.instances[0];
    act(() => source.emitOpen());
    expect(result.current.state).toBe('connected');

    act(() => {
      source.emitRawNamedEvent('heartbeat', {
        server_time: '2026-08-25T12:00:00Z',
        last_lower_data_at: '2026-08-25T11:59:58Z',
      });
    });

    expect(result.current.serverTime).toBe('2026-08-25T12:00:00Z');
    expect(result.current.lastLowerDataAt).toBe('2026-08-25T11:59:58Z');
    expect(result.current.lastEventAt).toBeDefined();
    expect(invalidateSpy).not.toHaveBeenCalled();
  });

  it('skips full invalidation on initial open, reconnects after EventSource.CLOSED, and cleans up on unmount', () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.stubGlobal('EventSource', FakeEventSource);

    const client = new QueryClient();
    const invalidateSpy = vi.spyOn(client, 'invalidateQueries').mockResolvedValue();

    const { result, unmount } = renderHook(() => useEventStream(), { wrapper: createWrapper(client) });
    expect(FakeEventSource.instances).toHaveLength(1);
    const first = FakeEventSource.instances[0];

    act(() => first.emitOpen());
    expect(result.current.state).toBe('connected');
    expect(invalidateSpy).not.toHaveBeenCalled();

    act(() => first.emitError(FakeEventSource.CLOSED));
    expect(result.current.state).toBe('disconnected');
    expect(first.closed).toBe(true);

    act(() => {
      vi.advanceTimersByTime(999);
    });
    expect(FakeEventSource.instances).toHaveLength(1);

    act(() => {
      vi.advanceTimersByTime(1);
    });
    expect(FakeEventSource.instances).toHaveLength(2);
    const second = FakeEventSource.instances[1];

    act(() => second.emitError(FakeEventSource.CLOSED));
    act(() => {
      vi.advanceTimersByTime(2_000);
    });
    expect(FakeEventSource.instances).toHaveLength(3);
    const third = FakeEventSource.instances[2];

    act(() => third.emitOpen());
    expect(result.current.state).toBe('connected');
    expect(invalidateSpy).toHaveBeenCalledTimes(1);
    expect(invalidateSpy).toHaveBeenCalledWith();

    act(() => third.emitError(FakeEventSource.CLOSED));
    unmount();
    act(() => {
      vi.advanceTimersByTime(60_000);
    });
    expect(FakeEventSource.instances).toHaveLength(3);
  });

  it('throttles source.sample and invalidates commands on command.changed (ignoring legacy command.updated)', () => {
    vi.useFakeTimers();
    vi.stubGlobal('EventSource', FakeEventSource);

    const client = new QueryClient();
    const invalidateSpy = vi.spyOn(client, 'invalidateQueries').mockResolvedValue();

    renderHook(() => useEventStream(), { wrapper: createWrapper(client) });
    const source = FakeEventSource.instances[0];
    expect(source.hasListener('command.changed')).toBe(true);
    expect(source.hasListener('command.updated')).toBe(false);
    act(() => source.emitOpen());

    act(() => {
      source.emitNamedEvent('source.sample');
      vi.advanceTimersByTime(500);
      source.emitNamedEvent('source.sample');
    });
    expect(invalidateSpy).toHaveBeenCalledTimes(4);

    act(() => {
      vi.advanceTimersByTime(SAMPLE_THROTTLE_MS);
    });
    expect(invalidateSpy).toHaveBeenCalledTimes(8);

    invalidateSpy.mockClear();
    act(() => {
      source.emitNamedEvent('command.changed');
    });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: queryKeys.overview });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: queryKeys.allCommands, refetchType: 'active' });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: queryKeys.groups, refetchType: 'active' });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: queryKeys.health, refetchType: 'active' });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: queryKeys.system, refetchType: 'active' });
  });

  it('closes stale connection and schedules reconnect when heartbeat watchdog exceeds 45s', () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.stubGlobal('EventSource', FakeEventSource);

    const client = new QueryClient();
    const { result, unmount } = renderHook(() => useEventStream(), { wrapper: createWrapper(client) });
    const first = FakeEventSource.instances[0];
    act(() => first.emitOpen());
    expect(result.current.state).toBe('connected');

    // A heartbeat at 30s resets the inactivity window
    act(() => {
      vi.advanceTimersByTime(30_000);
      first.emitRawNamedEvent('heartbeat', { server_time: '2026-08-25T12:00:30Z' });
    });
    expect(result.current.state).toBe('connected');
    expect(first.closed).toBe(false);

    // 40s after that heartbeat: still connected
    act(() => {
      vi.advanceTimersByTime(40_000);
    });
    expect(result.current.state).toBe('connected');
    expect(first.closed).toBe(false);

    // 10s later (50s > 45s): watchdog trips, disconnects, closes source, schedules reconnect
    act(() => {
      vi.advanceTimersByTime(10_000);
    });
    expect(result.current.state).toBe('disconnected');
    expect(first.closed).toBe(true);
    expect(FakeEventSource.instances).toHaveLength(1);

    // Reconnect fires after initial 1s backoff
    act(() => {
      vi.advanceTimersByTime(1_000);
    });
    expect(FakeEventSource.instances).toHaveLength(2);
    unmount();
  });

  it('preserves previous lastLowerDataAt when empty, tolerates malformed JSON, and invalidates on alarm.changed/resync/configuration.changed', () => {
    vi.stubGlobal('EventSource', FakeEventSource);
    const client = new QueryClient();
    const invalidateSpy = vi.spyOn(client, 'invalidateQueries').mockResolvedValue();

    const { result } = renderHook(() => useEventStream(), { wrapper: createWrapper(client) });
    const source = FakeEventSource.instances[0];
    act(() => source.emitOpen());

    act(() => {
      source.emitRawNamedEvent('heartbeat', {
        server_time: '2026-08-25T12:00:00Z',
        last_lower_data_at: '2026-08-25T11:59:59Z',
      });
      source.emitRawNamedEvent('heartbeat', {
        server_time: '2026-08-25T12:00:15Z',
        last_lower_data_at: '',
      });
    });
    expect(result.current.serverTime).toBe('2026-08-25T12:00:15Z');
    expect(result.current.lastLowerDataAt).toBe('2026-08-25T11:59:59Z');

    // Malformed JSON on heartbeat and named event does not throw
    expect(() => {
      act(() => {
        source.emitMalformedNamedEvent('heartbeat', '{not-json');
        source.emitMalformedNamedEvent('alarm.changed', '{broken');
      });
    }).not.toThrow();
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: queryKeys.allAlarms });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: queryKeys.health, refetchType: 'active' });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: queryKeys.system, refetchType: 'active' });

    invalidateSpy.mockClear();
    act(() => source.emitNamedEvent('resync'));
    expect(invalidateSpy).toHaveBeenCalledWith();

    invalidateSpy.mockClear();
    act(() => source.emitNamedEvent('configuration.changed'));
    expect(invalidateSpy).toHaveBeenCalledWith();
  });

  it('invalidates all queries on first open if initial SSE connection errored', () => {
    vi.useFakeTimers();
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    vi.stubGlobal('EventSource', FakeEventSource);

    const client = new QueryClient();
    const invalidateSpy = vi.spyOn(client, 'invalidateQueries').mockResolvedValue();

    const { result } = renderHook(() => useEventStream(), { wrapper: createWrapper(client) });
    act(() => FakeEventSource.instances[0].emitError(FakeEventSource.CLOSED));
    expect(result.current.state).toBe('disconnected');

    act(() => {
      vi.advanceTimersByTime(1_000);
    });
    act(() => FakeEventSource.instances[1].emitOpen());

    expect(result.current.state).toBe('connected');
    expect(invalidateSpy).toHaveBeenCalledTimes(1);
    expect(invalidateSpy).toHaveBeenCalledWith();
  });
});
