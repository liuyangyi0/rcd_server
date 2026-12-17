import { describe, expect, it } from 'vitest';
import { hasSignificantWhitespace } from '../lib/format';
import { isMethodPoint, isWritableOrMethod, normalizePointSearchQuery } from './PointsPage';

describe('point search and NodeId whitespace preservation', () => {
  it('preserves leading, trailing, and repeated spaces on non-blank queries', () => {
    expect(normalizePointSearchQuery('KKS ')).toBe('KKS ');
    expect(normalizePointSearchQuery(' KKS  01 ')).toBe(' KKS  01 ');
    expect(normalizePointSearchQuery('')).toBe('');
    expect(normalizePointSearchQuery('   \t  ')).toBe('');
  });

  it('detects identifiers with leading, trailing, or repeated whitespace', () => {
    expect(hasSignificantWhitespace('KKS ')).toBe(true);
    expect(hasSignificantWhitespace(' KKS')).toBe(true);
    expect(hasSignificantWhitespace('KKS  01')).toBe(true);
    expect(hasSignificantWhitespace('KKS-001')).toBe(false);
    expect(hasSignificantWhitespace('KKS 01')).toBe(false);
  });

  it('identifies writable points and control methods accurately', () => {
    const base = {
      nodeId: 'P1', browseName: 'P1', nodeClass: 'Variable', groupId: 'g', sourceIds: ['s1'],
      dataType: 'String', valueRank: -1, writable: false, inputArguments: [], outputArguments: [],
      statusCode: 'Good', sourcePresent: true, deleted: false,
    };
    expect(isWritableOrMethod(base)).toBe(false);
    expect(isWritableOrMethod({ ...base, writable: true })).toBe(true);
    expect(isMethodPoint({ ...base, nodeClass: 'Method' })).toBe(true);
    expect(isWritableOrMethod({ ...base, nodeClass: 'Method' })).toBe(true);
  });
});
