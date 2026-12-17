import { createContext, useContext } from 'react';

/**
 * Estimated clock offset in milliseconds: `serverTimeMs - clientTimeMs`.
 * Defaults to `0` when rendered outside `AppShell` (e.g. isolated unit tests).
 */
export const ServerClockContext = createContext<number>(0);

export function useServerOffsetMs(): number {
  return useContext(ServerClockContext);
}
