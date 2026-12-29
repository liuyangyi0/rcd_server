import { useEffect, useState } from 'react';

export function useRelativeTick(intervalMs = 10000): number {
  const [tick, setTick] = useState(0);

  useEffect(() => {
    if (intervalMs <= 0) return;
    const timer = window.setInterval(() => {
      setTick((value) => value + 1);
    }, intervalMs);
    return () => window.clearInterval(timer);
  }, [intervalMs]);

  return tick;
}
