import { useQuery } from '@tanstack/react-query';
import { ApiError, request } from './client';
import { operationKeys, type OperationsTarget } from './operations';

export interface Traffic { received_bytes: number; completed_transmit_bytes: number; decoded_frames: number; decode_errors: number; last_byte_at?: string; last_decoded_at?: string; last_transmit_at?: string }
export interface CommunicationPort {
  port_id: string; device: string; enabled: boolean; baud_rate: number; data_bits: number; parity: string; stop_bits: number;
  tasks: { id: string; enabled: boolean; protocol: string }[]; receive_state: string; last_error: string; reconnects: number;
  rejected_frames: number; discarded_bytes: number; partial_timeouts: number; traffic: Traffic;
  transmit?: {
    revision?: number;
    input_mode?: 'atomic' | 'individual';
    single_write_allowed?: boolean;
    last_complete_filled_inputs?: number | null;
    last_complete_revision?: number | null;
    transmit_enabled: boolean; transmit_state: string; send_ready: boolean; send_wait_reason: string; change_pending: boolean; required_inputs: number; received_inputs: number; missing_inputs: number; stale_inputs: number; filled_inputs: number; complete_writes: number; last_send_error: string; tx_result_unknown: boolean; send_on_change: boolean; missing_input_policy: string; input_expiry_enabled: boolean };
}
export interface CommunicationStatus { source_id: string; source_revision: number; schema_version: number; instance_id: string; software_version: string; captured_at: string; generation: string; ports: CommunicationPort[] }
export interface CommunicationPoint { name: string; node_id: string; description: string; direction: 'rx' | 'tx'; data_type: string; writable: boolean; value: unknown; quality: string; source_timestamp?: string; error: string }
export interface CommunicationFrame { id: string; port_id: string; direction: 'rx' | 'tx'; state: string; observed_at: string; finished_at?: string; wire_length: number; wire_hex: string; payload_length: number; block_id?: number | null; payload_hex: string; truncated: boolean; error: string }
export interface CommunicationPage<T> { source_id: string; source_revision: number; total: number; offset: number; limit: number; items: T[]; captured_at: string }
export interface FramePage extends CommunicationPage<CommunicationFrame> { generation: string; snapshot_sequence: string; capacity: number; evicted: number }
export interface CommunicationFilter { port_id: string; direction?: string; q?: string; offset: number; limit: number; generation?: string; before_sequence?: string }
const base = (id: string) => `/sources/${encodeURIComponent(id)}/communication`;
async function read<T extends { source_id: string; source_revision: number }>(target: OperationsTarget, part: string, signal?: AbortSignal, filter?: CommunicationFilter): Promise<T> {
  const query = new URLSearchParams({ source_revision: String(target.revision) });
  if (filter) for (const [key, value] of Object.entries(filter)) if (value !== '' && value !== undefined) query.set(key, String(value));
  const raw = await request(`${base(target.id)}/${part}?${query}`, { signal });
  if (!raw || typeof raw !== 'object' || !('source_id' in raw) || !('source_revision' in raw)) throw new ApiError(502, { message: '下级返回了无效的通信诊断' }, '无效诊断');
  const result = raw as T;
  if (result.source_id !== target.id || result.source_revision !== target.revision) throw new ApiError(409, { message: '来源配置已变化，请刷新后重新选择' }, '来源配置已变化');
  return result;
}
export const communicationApi = {
  status: (target: OperationsTarget, signal?: AbortSignal) => read<CommunicationStatus>(target, 'status', signal),
  points: (target: OperationsTarget, filter: CommunicationFilter, signal?: AbortSignal) => read<CommunicationPage<CommunicationPoint>>(target, 'points', signal, filter),
  frames: (target: OperationsTarget, filter: CommunicationFilter, signal?: AbortSignal) => read<FramePage>(target, 'frames', signal, filter),
};
const options = { retry: false, refetchOnWindowFocus: false, refetchOnReconnect: false } as const;
export const communicationKeys = {
  source: (target: OperationsTarget) => [...operationKeys.source(target), 'communication'] as const,
};
export function useCommunicationStatus(target: OperationsTarget, enabled: boolean, poll: boolean) {
  return useQuery({ ...options, queryKey: [...communicationKeys.source(target), 'status'], queryFn: ({ signal }) => communicationApi.status(target, signal), enabled, refetchInterval: enabled && poll ? 2000 : false });
}
export function useCommunicationPoints(target: OperationsTarget, filter: CommunicationFilter, enabled: boolean, poll: boolean) {
  return useQuery({ ...options, queryKey: [...communicationKeys.source(target), 'points', filter], queryFn: ({ signal }) => communicationApi.points(target, filter, signal), enabled, refetchInterval: enabled && poll ? 2000 : false });
}
export function useCommunicationFrames(target: OperationsTarget, filter: CommunicationFilter, enabled: boolean, poll: boolean) {
  return useQuery({ ...options, queryKey: [...communicationKeys.source(target), 'frames', filter], queryFn: ({ signal }) => communicationApi.frames(target, filter, signal), enabled, refetchInterval: enabled && poll ? 2000 : false });
}
