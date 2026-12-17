import { createContext, useContext, useEffect, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { API_BASE } from '../api/client';
import { queryKeys } from '../api/queries';
import type { EventEnvelope } from '../api/types';

export type StreamState = 'connecting' | 'connected' | 'disconnected';

export interface EventStreamInfo {
  state: StreamState;
  lastEventAt?: string;
  serverTime?: string;
  lastLowerDataAt?: string;
}

const DEFAULT_STREAM_INFO: EventStreamInfo = { state: 'connecting' };

export const EventStreamContext = createContext<EventStreamInfo>(DEFAULT_STREAM_INFO);

export function useEventStreamInfo(): EventStreamInfo {
  return useContext(EventStreamContext);
}

const EVENT_NAMES = [
  'source.status',
  'source.sample',
  'source.event',
  'group.changed',
  'selection.changed',
  'session.changed',
  'command.changed',
  'catalog.changed',
  'alarm.changed',
  'management.audit',
  'configuration.changed',
  'resync',
];

const INITIAL_RECONNECT_DELAY_MS = 1_000;
const MAX_RECONNECT_DELAY_MS = 30_000;
export const SAMPLE_THROTTLE_MS = 2_500;
export const HEARTBEAT_TIMEOUT_MS = 45_000;
export const HEARTBEAT_CHECK_INTERVAL_MS = 10_000;

export function nextReconnectDelayMs(attempt: number, random = Math.random()): number {
  const base = Math.min(MAX_RECONNECT_DELAY_MS, INITIAL_RECONNECT_DELAY_MS * 2 ** Math.max(0, attempt));
  const jitter = 0.8 + Math.min(1, Math.max(0, random)) * 0.4;
  return Math.min(MAX_RECONNECT_DELAY_MS, Math.round(base * jitter));
}

export function eventInvalidatesPoints(type: string): boolean {
  return type.includes('sample') || type.includes('catalog') || type.includes('selection') ||
    type === 'source.status' || type === 'group.changed';
}

export function eventInvalidatesSessions(type: string): boolean {
  return type.includes('session') || type.includes('selection') ||
    type === 'group.changed' || type === 'source.status' || type.includes('catalog');
}

export function eventInvalidatesSourceEvents(type: string): boolean {
  return type === 'source.event';
}

export function eventInvalidatesManagementAudit(type: string): boolean {
  return type === 'management.audit';
}

export function useEventStream(): EventStreamInfo {
  const queryClient = useQueryClient();
  const [info, setInfo] = useState<EventStreamInfo>({ state: 'connecting' });
  const hadError = useRef(false);
  const lastActivityAtRef = useRef(0);

  useEffect(() => {
    hadError.current = false;
    lastActivityAtRef.current = Date.now();
    let disposed = false;
    let source: EventSource | null = null;
    let isConnected = false;
    let reconnectTimer: number | undefined;
    let sampleTimer: number | undefined;
    let watchdogTimer: number | undefined;
    let lastSampleInvalidateAt = 0;
    let hasConnectedOnce = false;
    let reconnectAttempt = 0;

    const clearWatchdog = () => {
      if (watchdogTimer !== undefined) {
        window.clearInterval(watchdogTimer);
        watchdogTimer = undefined;
      }
    };

    const startWatchdog = () => {
      if (watchdogTimer !== undefined || disposed) return;
      watchdogTimer = window.setInterval(() => {
        if (disposed || !isConnected) return;
        if (Date.now() - lastActivityAtRef.current > HEARTBEAT_TIMEOUT_MS) {
          hadError.current = true;
          cleanupSource();
          setInfo((prev) => ({ ...prev, state: 'disconnected' }));
          scheduleReconnect();
        }
      }, HEARTBEAT_CHECK_INTERVAL_MS);
    };

    const clearSampleTimer = () => {
      if (sampleTimer !== undefined) {
        window.clearTimeout(sampleTimer);
        sampleTimer = undefined;
      }
    };

    const flushSampleInvalidation = () => {
      lastSampleInvalidateAt = Date.now();
      void queryClient.invalidateQueries({ queryKey: queryKeys.overview });
      void queryClient.invalidateQueries({ queryKey: queryKeys.allPoints, refetchType: 'active' });
      void queryClient.invalidateQueries({ queryKey: queryKeys.allSources, refetchType: 'active' });
      void queryClient.invalidateQueries({ queryKey: queryKeys.groups, refetchType: 'active' });
    };

    const scheduleSampleInvalidation = () => {
      const now = Date.now();
      const elapsed = now - lastSampleInvalidateAt;
      if (lastSampleInvalidateAt === 0 || elapsed >= SAMPLE_THROTTLE_MS) {
        clearSampleTimer();
        flushSampleInvalidation();
        return;
      }
      if (sampleTimer !== undefined) return;
      sampleTimer = window.setTimeout(() => {
        sampleTimer = undefined;
        if (!disposed) flushSampleInvalidation();
      }, SAMPLE_THROTTLE_MS - elapsed);
    };

    const handleHeartbeat = (event: MessageEvent<string>) => {
      if (disposed) return;
      lastActivityAtRef.current = Date.now();
      isConnected = true;
      startWatchdog();
      const nowIso = new Date().toISOString();
      let serverTime: string | undefined;
      let lastLowerDataAt: string | undefined;
      try {
        const parsed = JSON.parse(event.data) as { server_time?: string; last_lower_data_at?: string };
        serverTime = parsed.server_time || undefined;
        lastLowerDataAt = parsed.last_lower_data_at || undefined;
      } catch {
        // Malformed heartbeat still proves stream liveness.
      }
      setInfo((prev) => ({
        ...prev,
        state: 'connected',
        lastEventAt: nowIso,
        serverTime: serverTime ?? prev.serverTime,
        lastLowerDataAt: lastLowerDataAt ?? prev.lastLowerDataAt,
      }));
    };

    const invalidate = (event: MessageEvent<string>) => {
      if (disposed) return;
      lastActivityAtRef.current = Date.now();
      const nowIso = new Date().toISOString();
      setInfo((prev) => ({ ...prev, lastEventAt: nowIso }));

      let envelope: EventEnvelope = { type: event.type || 'message' };
      try {
        envelope = { ...envelope, ...(JSON.parse(event.data) as EventEnvelope) };
      } catch {
        // Event name is still enough to choose the affected query families.
      }

      const type = envelope.type || event.type;
      if (type === 'resync' || type.includes('configuration')) {
        clearSampleTimer();
        lastSampleInvalidateAt = Date.now();
        void queryClient.invalidateQueries();
        return;
      }
      if (type === 'source.sample') {
        scheduleSampleInvalidation();
        return;
      }
      void queryClient.invalidateQueries({ queryKey: queryKeys.overview });
      if (type === 'source.status' || type.includes('catalog')) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.allSources });
        void queryClient.invalidateQueries({ queryKey: queryKeys.groups });
        void queryClient.invalidateQueries({ queryKey: queryKeys.allAlarms });
      }
      if (eventInvalidatesSourceEvents(type)) void queryClient.invalidateQueries({ queryKey: queryKeys.allSourceEvents });
      if (eventInvalidatesPoints(type)) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.allPoints, refetchType: 'active' });
      }
      if (type.includes('group') || type.includes('selection')) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.groups });
      }
      if (type === 'group.changed') {
        void queryClient.invalidateQueries({ queryKey: queryKeys.allSources });
      }
      if (eventInvalidatesSessions(type)) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.sessions });
      }
      if (type.includes('command')) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.allCommands, refetchType: 'active' });
        void queryClient.invalidateQueries({ queryKey: queryKeys.groups, refetchType: 'active' });
      }
      if (type.includes('alarm')) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.allAlarms });
      }
      if (eventInvalidatesManagementAudit(type)) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.allManagementAudit, refetchType: 'active' });
      }
      if (
        type === 'catalog.changed'
        || type === 'source.status'
        || type === 'alarm.changed'
        || type === 'command.changed'
        || type === 'management.audit'
      ) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.health, refetchType: 'active' });
        void queryClient.invalidateQueries({ queryKey: queryKeys.system, refetchType: 'active' });
      }
    };

    const cleanupSource = () => {
      isConnected = false;
      clearWatchdog();
      if (!source) return;
      source.onopen = null;
      source.onerror = null;
      source.onmessage = null;
      source.removeEventListener('heartbeat', handleHeartbeat as EventListener);
      for (const name of EVENT_NAMES) source.removeEventListener(name, invalidate as EventListener);
      source.close();
      source = null;
    };

    const scheduleReconnect = () => {
      if (disposed || reconnectTimer !== undefined) return;
      const delay = nextReconnectDelayMs(reconnectAttempt);
      reconnectAttempt += 1;
      reconnectTimer = window.setTimeout(() => {
        reconnectTimer = undefined;
        if (!disposed) connect();
      }, delay);
    };

    const connect = () => {
      if (disposed) return;
      cleanupSource();
      const current = new EventSource(`${API_BASE}/events`, { withCredentials: true });
      source = current;

      current.onopen = () => {
        if (disposed || source !== current) return;
        reconnectAttempt = 0;
        lastActivityAtRef.current = Date.now();
        isConnected = true;
        startWatchdog();
        setInfo((prev) => ({ ...prev, state: 'connected', lastEventAt: prev.lastEventAt ?? new Date().toISOString() }));
        if (hasConnectedOnce || hadError.current) {
          hadError.current = false;
          hasConnectedOnce = true;
          clearSampleTimer();
          lastSampleInvalidateAt = Date.now();
          void queryClient.invalidateQueries();
        } else {
          hasConnectedOnce = true;
        }
      };

      current.onerror = () => {
        if (disposed || source !== current) return;
        hadError.current = true;
        isConnected = false;
        clearWatchdog();
        setInfo((prev) => ({ ...prev, state: 'disconnected' }));
        const closedState = typeof EventSource !== 'undefined' && typeof EventSource.CLOSED === 'number' ? EventSource.CLOSED : 2;
        if (current.readyState === closedState) {
          cleanupSource();
          scheduleReconnect();
        }
      };

      current.onmessage = invalidate;
      current.addEventListener('heartbeat', handleHeartbeat as EventListener);
      for (const name of EVENT_NAMES) current.addEventListener(name, invalidate as EventListener);
    };

    connect();

    return () => {
      disposed = true;
      if (reconnectTimer !== undefined) {
        window.clearTimeout(reconnectTimer);
        reconnectTimer = undefined;
      }
      clearSampleTimer();
      cleanupSource();
    };
  }, [queryClient]);

  return info;
}
