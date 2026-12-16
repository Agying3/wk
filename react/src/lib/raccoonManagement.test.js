import test from 'node:test';
import assert from 'node:assert/strict';
import { providerAccountReason, providerAccountView, raccoonDetailSections } from './providerAccounts.js';

const disabled = extra => providerAccountView({ provider: 'raccoon', account_id: 'rc_test', groups: [], enabled: false, availability_reason: 'disabled', ...extra });

test('Raccoon distinguishes import, manual, automatic and unknown disable origins', () => {
  assert.equal(providerAccountReason(disabled({ disabled_reason: 'manual' })), '管理员手动停用');
  assert.equal(providerAccountReason(disabled({ disabled_reason: 'import_pending' })), '导入后等待启用');
  assert.match(providerAccountReason(disabled({ disabled_reason: 'account_restricted', next_recovery_at: 1 })), /上游受限/);
  assert.equal(providerAccountReason(disabled({})), '已停用，原因为未知');
  assert.equal(providerAccountReason(disabled({ disabled_reason: 'future_reason' })), '已停用，原因为未知');
  assert.equal(providerAccountReason(disabled({ disabled_reason: 'manual', availability_reason: 'deletion_pending' })), '删除尚未完成，请重试');
  assert.equal(providerAccountReason(disabled({ disabled_reason: 'account_restricted', availability_reason: 'deletion_pending' })), '删除尚未完成，请重试');
  assert.equal(providerAccountReason(disabled({ disabled_reason: 'import_pending', availability_reason: 'group_required' })), '分组待补办，请再次导入或手动设置');
});

test('Raccoon detail displays disable timestamp and preserves unknown history', () => {
  const rows = account => Object.fromEntries(raccoonDetailSections(account)[0].rows.map(row => [row.key, row.value]));
  const when = 1800000000;
  const manual = rows(disabled({ disabled_reason: 'manual', disabled_at: when }));
  assert.equal(manual.disabled_reason, '管理员手动停用');
  assert.equal(manual.disabled_at, new Date(when * 1000).toLocaleString());
  const historical = rows(disabled({}));
  assert.equal(historical.disabled_reason, '已停用，原因为未知');
  assert.equal(historical.disabled_at, '无记录');
  const pending = rows(disabled({ disabled_reason: 'import_pending', availability_reason: 'group_required' }));
  assert.equal(pending.disabled_reason, '导入后等待启用');
  const enabled = rows(disabled({ enabled: true, availability_reason: 'available' }));
  assert.equal(enabled.disabled_reason, '未停用');
});
