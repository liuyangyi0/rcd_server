import { describe, expect, it } from 'vitest';
import type { ConfigDocument } from '../../api/operations';
import { configurationEditRecord, discardConfigurationDrafts, readConfigurationDraft, rememberConfigurationDraft, rememberedConfigurationFile } from './configurationDrafts';

const baseline: ConfigDocument = { source_id: 'source-a', source_revision: 3, name: 'serial.csv', kind: 'csv', content: 'original', revision: 'file-1', active_revision: 'file-1', restart_required: false, size_bytes: 8, backups: [] };
const draft = { baseline, content: 'unsaved', loadedBackup: '', parameterEdits: { retry_count: '5' } };
const target = { id: 'source-a', revision: 3 };

describe('temporary lower configuration recovery', () => {
  it('exports the original target, baseline, raw draft and unmerged edits as a JSON edit record', () => {
    const record = JSON.parse(configurationEditRecord({ ...draft, loadedBackup: 'backup-1', content: '# unfinished\nretry_count = 3\n' }));
    expect(record).toMatchObject({
      schema_version: 1,
      kind: 'rcd-configuration-edit-record',
      source: { id: 'source-a', revision: 3 },
      file: { name: 'serial.csv', revision: 'file-1' },
      baseline,
      draft: { content: '# unfinished\nretry_count = 3\n', parameter_edits: { retry_count: '5' }, loaded_backup_id: 'backup-1' },
    });
    expect(record.notice).toContain('尚未合并为可下发配置');
    expect(record.notice).toContain('不要将此 JSON 作为 TOML 或 CSV 下发');
    expect(draft.parameterEdits).toEqual({ retry_count: '5' });
  });
  it('isolates source, revision, file and query client instead of reusing an edit for another target', () => {
    const client = {}; rememberConfigurationDraft(client, target, draft);
    expect(readConfigurationDraft(client, target, 'serial.csv')).toBe(draft);
    expect(rememberedConfigurationFile(client, target)).toBe('serial.csv');
    expect(readConfigurationDraft({}, target, 'serial.csv')).toBeUndefined();
    expect(readConfigurationDraft(client, { ...target, revision: 4 }, 'serial.csv')).toBeUndefined();
    expect(readConfigurationDraft(client, { id: 'source-b', revision: 3 }, 'serial.csv')).toBeUndefined();
    expect(readConfigurationDraft(client, target, 'config.toml')).toBeUndefined();
  });
  it('clears an explicitly discarded target and clears all recovery data at logout', () => {
    const client = {}; rememberConfigurationDraft(client, target, draft);
    discardConfigurationDrafts(client, target);
    expect(readConfigurationDraft(client, target, 'serial.csv')).toBeUndefined();
    rememberConfigurationDraft(client, target, draft);
    window.dispatchEvent(new Event('rcd-auth-cleared'));
    expect(readConfigurationDraft(client, target, 'serial.csv')).toBeUndefined();
  });
});
